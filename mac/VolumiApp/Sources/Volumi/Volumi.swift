import UniformTypeIdentifiers
import SwiftUI
import VolumiCore

@MainActor
final class Lifecycle: NSObject, NSApplicationDelegate {
    static var drive: DriveModel? {
        didSet {
            guard oldValue !== drive else { return }
            oldValue?.stopMonitoring()
            drive?.startMonitoring()
        }
    }
    func applicationShouldTerminateAfterLastWindowClosed(_ sender: NSApplication) -> Bool { false }
    static var showWindow: (() -> Void)?
    private static let itemKey = "statusItem"
    /// SwiftUI has no access to its own menu bar item.
    static var menuItem: NSStatusItem? {
        NSApp.windows.lazy.filter { $0.responds(to: Selector((itemKey))) }
            .compactMap { $0.value(forKey: itemKey) as? NSStatusItem }.first
    }
    /// From macOS 27 the menu stays open until its session is cancelled.
    static var closeMenu: () -> Void = {
        if #available(macOS 27, *) { menuItem?.expandedInterfaceSession?.cancel() }
    }
    /// Every way from the menu bar into the window.
    static func reveal(_ openWindow: OpenWindowAction) {
        closeMenu()
        openWindow(id: "drive")
        let window = NSApp.windows.first { $0.title == AppChannel.title && ($0.isVisible || $0.isMiniaturized) }
        if window?.isMiniaturized == true { window?.deminiaturize(nil) }
        window?.makeKeyAndOrderFront(nil)
        // A plain activate() lets the app in front keep the keyboard.
        if !ClickCheck.enabled { NSApp.activate(ignoringOtherApps: true) }
    }
    /// From macOS 27 AppKit accepts an assistive press on SwiftUI's menu bar item
    /// and does nothing. The main window has the same controls, so open that.
    /// An item with its own action keeps the system behavior.
    static func answerAssistivePress() {
        let press = #selector(NSButtonCell.accessibilityPerformPress)
        guard let cell = NSStatusBarButton.cellClass, let method = class_getInstanceMethod(cell, press) else { return }
        typealias Press = @convention(c) (AnyObject, Selector) -> Bool
        let system = unsafeBitCast(method_getImplementation(method), to: Press.self)
        let answer: @convention(block) (AnyObject) -> Bool = { target in
            MainActor.assumeIsolated {
                guard let cell = target as? NSButtonCell, cell.action == nil, let showWindow else { return system(target, press) }
                showWindow()
                return true
            }
        }
        class_replaceMethod(cell, press, imp_implementationWithBlock(answer), method_getTypeEncoding(method))
    }
    private var folderKey: Any?
    func applicationWillFinishLaunching(_ notification: Notification) {
        if CommandLine.arguments.contains("--check-menu") { NSApp.setActivationPolicy(.accessory) }
    }
    func applicationDidFinishLaunching(_ notification: Notification) {
        Self.answerAssistivePress()
        // A local event monitor also covers the table and search field when
        // AppKit routes the key equivalent to the active text responder.
        folderKey = NSEvent.addLocalMonitorForEvents(matching: .keyDown) { event in
            guard event.modifierFlags.intersection([.command,.control,.option,.shift]) == [.command,.shift],
                  event.charactersIgnoringModifiers?.lowercased() == "n",
                  let window = event.window, window.title == AppChannel.title,
                  window.attachedSheet == nil, let drive = Self.drive, drive.canCreateFolder,
                  !drive.busy else { return event }
            if !event.isARepeat { drive.folderRequest = UUID() }
            return nil
        }
        if ClickCheck.enabled {
            Task { await ClickCheck.run() }
            return
        }
        guard CommandLine.arguments.contains("--check-menu"),
              Bundle.main.bundleURL.lastPathComponent.hasPrefix("Volumi-Development-") else { return }
        Task { @MainActor in
            do {
                try await Task.sleep(for: .seconds(1))
                try await InterfaceCapture.liveMenu()
                print("PASS SwiftUI menu status item")
            } catch { print("FAIL SwiftUI menu status item", error); exit(1) }
            NSApp.terminate(nil)
        }
    }
    func applicationShouldTerminate(_ sender: NSApplication) -> NSApplication.TerminateReply {
        guard let drive = Self.drive else { return .terminateNow }
        if let reason = drive.quitBlock {
            if sender.activationPolicy() != .prohibited {
                let alert = NSAlert()
                alert.messageText = "Volumi is still running"
                alert.informativeText = reason
                alert.addButton(withTitle: "OK")
                sender.activate() // the request may come from the menu bar
                alert.runModal()
            }
            return .terminateCancel
        }
        // Disconnecting needs the server. Without it the journal keeps everything.
        // A test drive's earlier mount still needs the access this would revoke.
        guard drive.engine != nil, drive.remote != nil, !(drive.demo && drive.earlierMount) else { return .terminateNow }
        drive.busy = true
        Task {
            do {
                try await drive.disconnect()
                drive.busy = false
                sender.reply(toApplicationShouldTerminate: true)
            } catch {
                drive.busy = false
                drive.error = error.localizedDescription
                sender.reply(toApplicationShouldTerminate: false)
            }
        }
        return .terminateLater
    }
}

@MainActor @Observable
final class DriveModel {
    var addRequest: UUID?
    var welcome = true
    var reviewFailure: Int32 = 23
    var reviewIdentity: ServerIdentity?
    var approvedPin: String?
    var expectedWorkspace: String?
    /// The person accepted a new certificate for a saved drive.
    var certificateRenewed = false
    var reconnect = false
    private var leafPEM: String?
    private var pauseReconnect = false
    func skipIntro() async throws {
        try await helpers.skipWelcome()
        welcome = false
    }
    // The app owns the retries, so closing the window does not end them.
    @ObservationIgnored private var reconnection: Task<Void, Never>?
    func startReconnecting() {
        guard engine == nil, reconnection == nil else { return }
        reconnection = Task { [weak self] in
            await self?.restoreConnection()
            if !Task.isCancelled { self?.reconnection = nil }
        }
    }
    func stopReconnecting() {
        reconnection?.cancel()
        reconnection = nil
    }
    // No background mounts. A user disconnect pauses retries until next launch.
    func restoreConnection() async {
        await loadStorage()
        while !Task.isCancelled && !pauseReconnect && engine == nil {
            let automatic = saved.filter { $0.reconnect == true }
            guard automatic.count == 1, let entry = automatic.first,
                  let pin = entry.leafSHA256, let ws = entry.workspace else { return }
            if !busy {
                do {
                    let probe = try VolumiRemoteClient(endpoint: entry.endpoint, leafSHA256: pin)
                    let identity = try await probe.serverIdentity()
                    guard identity.workspace == ws else { throw DriveError.workspaceMismatch }
                    guard !Task.isCancelled, engine == nil, !busy, !pauseReconnect else { return }
                    busy = true
                    defer { busy = false }
                    approvedPin = pin
                    expectedWorkspace = ws
                    endpoint = entry.endpoint
                    driveName = entry.name
                    code = ""
                    reconnect = true
                    remember = true
                    try await connect(demo: false)
                    notice = nil
                    return
                } catch DriveError.unavailable {
                    if !Task.isCancelled, engine == nil { notice = "Waiting for your saved server. Check its connection or open Add Storage to verify its identity." }
                } catch {
                    if !Task.isCancelled { self.error = "Could not verify the saved connection. Check the server identity and sign in again." }
                    return
                }
            }
            do { try await Task.sleep(for: .seconds(20)) } catch { return }
        }
    }
    var finderRequest: UUID?
    var folderRequest: UUID?
    var endpoint = ""
    var driveName = "My Drive"
    var saved: [SavedStorage] = []
    func loadStorage() async {
        do {
            saved = try await helpers.storages()
            let skipped = try await helpers.skippedWelcome()
            welcome = saved.isEmpty && !skipped
        }
        catch { self.error = "Saved connections could not be verified. Check the storage address before connecting." }
    }
    var canCreateFolder: Bool {
        ready && checkout == nil && (mountPath == nil || (developerMount && developerWritable && nativeRemote))
    }
    var nativeRemote: Bool { !demo && engine?.client.leafSHA256 != nil }
    var mountProblem: String?
    /// The window says a failed mount once, as "Mount failed", until dismissed.
    var shownMountProblem: String? { engine != nil && mountPath == nil ? mountProblem : nil }
    var otherError: String? { error == shownMountProblem ? nil : error }
    /// "sending" is a save in progress, not a fault.
    var saveNeedsReview: Bool { bridgeStatus != "idle" && bridgeStatus != "sending" }
    var ready: Bool { remote != nil && !mountUnverified && !earlierMount && !localFirstUnsynced && bridgeStatus == "idle" && pending.isEmpty }
    // Only report the most recent journal observation. Editors and mounted
    // clients can still have buffered writes that Volumi has never seen.
    private var recentWrite = false
    var transferSummary: String {
        if earlierMount { return HelperError.previous.rawValue }
        if ejected { return "The drive was ejected outside Volumi. Choose Unmount to check its last changes." }
        if mountUnverified { return "Drive status unknown. Stop editing and check the mount." }
        if localFirstMount { return localSync?.summary ?? "Sync status unknown. Changes may be on this Mac only." }
        if localFirstUnsynced { 
            if busy { return "Checking which changes reached the server. Until then they are saved on this Mac only." }
            return localSync?.summary ?? "Some changes may be on this Mac only. Choose Finish Syncing."
        }
        if bridgeStatus == "conflict" || journal?.conflictCount ?? 0 > 0 || pending.contains(where: { $0.state == .conflict }) {
            return "Changes conflict. Keep both copies and review before retrying."
        }
        if bridgeStatus == "pending" || journal?.uncertainCount ?? 0 > 0 {
            return "Save unconfirmed. Check the server copy before retrying."
        }
        if !pending.isEmpty || journal?.stagedCount ?? 0 > 0 || journal?.dirtyBlockCount ?? 0 > 0 {
            return "Changes are waiting to sync. Keep Volumi open."
        }
        guard remote != nil else { return "Offline. Reconnect to check your changes." }
        if bridgeStatus == "sending" || (recentWrite && bridgeStatus == "idle" && journal != nil) {
            return "Syncing changes…"
        }
        guard bridgeStatus == "idle", journal != nil else {
            return "Sync status unknown. Check the connection and refresh."
        }
        if busy { return "Checking changes…" }
        return "No pending changes at last check."
    }
    var subtitle: String {
        if !ready && bridgeStatus != "sending" {return state}
        if mountPath == nil { return "Browse files here or mount in Finder" }
        if !developerMount {return "File transfers only"}
        return developerWritable ? "Mounted in Finder · Writable" : "Read-only in Finder"
    }
    var title: String { demo ? "Test Drive" : driveName }
    var needsAttention: Bool { mountUnverified || earlierMount || localFirstUnsynced || (localFirstMount && localSync?.needsAttention != false) || error != nil || mountProblem != nil || saveNeedsReview || !pending.isEmpty || (engine != nil && remote == nil) }
    func openInFinder() async throws {
        guard let path = mountPath else { throw HelperError.notMounted }
        guard !mountUnverified, try await helpers.mountHealth() else {
            mountUnverified = true
            throw HelperError.identity
        }
        guard NSWorkspace.shared.open(URL(fileURLWithPath: path, isDirectory: true)) else { throw HelperError.finder }
    }
    var code = ""
    var remember = false
    var budget = StorageSettings.previewBudget
    var error: String?
    var busy = false
    var trashHistory: [TrashUndo] = []
    var engine: VolumiSyncEngine? {
        didSet {
            if oldValue !== engine { trashHistory.removeAll() }
            if Lifecycle.drive === self && oldValue !== engine {
                stopMonitoring()
                startMonitoring()
            }
        }
    }
    var quitBlock: String? {
        if busy { return "Wait for the current operation to finish." }
        if mountUnverified { return "Check the drive and finish unmounting before quitting." }
        if hasMount { return "Close your files and unmount the drive before quitting." }
        if localFirstUnsynced { return HelperError.unsynced.rawValue }
        if checkout != nil { return "Finish editing the open file before quitting." }
        if remote != nil && (!pending.isEmpty || bridgeStatus != "idle" || (journal?.dirtyBlockCount ?? 0) > 0) {
            return "Review unfinished changes in Volumi before quitting."
        }
        return nil
    }
    var mountPath: String?
    var mountUnverified = false {
        didSet { if !mountUnverified { (ejected, ejectChecked) = (false, false) } }
    }
    /// Known to be gone from Finder, but its last changes are not checked yet.
    private(set) var ejected = false
    @ObservationIgnored private var ejectChecked = false
    /// Mounted by a session that ended. Its helper may still be writing.
    private(set) var earlierMount = false
    private func noteUnhealthy() async {
        mountUnverified = true
        let gone = await helpers.detached()
        guard gone, mountUnverified else { return }
        ejected = true
        // An eject in Finder skips the checks of Unmount. Do them now, once.
        guard !ejectChecked, remote != nil, pending.isEmpty, !busy else { return }
        ejectChecked = true
        perform {
            try await self.toggleMount(closedFiles: true)
            self.notice = self.notice ?? "Ejected. Volumi checked the last changes with the server."
        }
    }
    var driveCache: LocalHelpers.DriveCache?
    var localFirstOffered = false
    var localFirstMount = false
    /// Unmounted before the last sync was confirmed. Another writer would conflict.
    var localFirstUnsynced = false
    var localSync: LocalSyncStatus?
    /// Also runs while the server is away, when the drive watch does not.
    private func watchLocalSync() {
        Task { [weak self] in
            while let self, self.localFirstMount {
                let now = await self.helpers.localSync()
                if self.localFirstMount, self.localSync != now { self.localSync = now }
                try? await Task.sleep(for: .seconds(1))
            }
        }
    }
    var developerMount = false
    var developerWritable = false
    var confirmDeveloperUnmount = false
    var confirmOfflineUnmount = false
    var confirmStopWaiting = false
    var bridgeStatus = "idle"
    var pendingBridgeID: String?
    private(set) var backPaths: [String] = []
    private(set) var forwardPaths: [String] = []
    var directory = "/"
    var previewName = ""

    func navigate(_ target: String) async throws {
        let old = directory
        guard !old.utf8.elementsEqual(target.utf8) else { return }
        try await refresh(target)
        backPaths = Array((backPaths + [old]).suffix(64))
        forwardPaths.removeAll()
    }

    func travel(back: Bool) async throws {
        guard let target = back ? backPaths.last : forwardPaths.last else { return }
        let old = directory
        try await refresh(target)
        if back {
            backPaths.removeLast()
            forwardPaths.append(old)
        } else {
            forwardPaths.removeLast()
            backPaths.append(old)
        }
    }
    var files: [DriveEntry] = []
    var remote: DriveStatus?
    var journal: CacheJournalStatus?
    var pending: [PendingMutationRecord] = []
    var preview: String?
    var checkout: SyntheticCheckout?
    var notice: String?
    var demo = false
    var demos: [DemoReference] = []
    let helpers: LocalHelpers
    private let readLogin: (String) throws -> PairedDevice

    init(helpers: LocalHelpers = LocalHelpers(), readLogin: @escaping (String) throws -> PairedDevice = DeviceStore.load) {
        self.helpers = helpers
        self.readLogin = readLogin
    }

    // Exercise actual profile reload and HTTPS reconnect without persisting
    // credentials or accessing the user's Keychain in the synthetic runner.
    func verifyReturningProfile(device: PairedDevice, pin: String) async throws {
        guard ClickCheck.tailnet, var profile = saved.first, profile.workspace == device.workspace,
              profile.leafSHA256 == pin, engine == nil else { throw HelperError.invalid }
        profile.reconnect = true
        try await helpers.saveStorage(profile)
        let account = profile.endpoint + "#leaf-sha256=" + pin
        let returning = DriveModel(helpers: helpers) { key in
            guard key == account else { throw HelperError.invalid }
            return device
        }
        await returning.restoreConnection()
        guard !returning.welcome, returning.ready, returning.mountPath == nil,
              returning.engine?.client.identity?.device == device.device else {throw HelperError.invalid}
        try await returning.disconnect()
        await returning.restoreConnection()
        guard returning.engine == nil else {throw HelperError.invalid}
    }
    private var cache: LocalCacheJournal?
    private(set) var revision: UInt64 = 0

    var state: String {
        if ejected { return "Ejected, not checked" }
        if mountUnverified { return "Mount needs inspection" }
        if earlierMount { return "Still mounted" }
        if engine == nil { return "Disconnected" }
        if saveNeedsReview { return bridgeStatus == "pending" ? "Save pending" : bridgeStatus == "conflict" ? "Changes conflict" : "Check connection" }
        if pending.contains(where: { $0.state == .conflict }) { return "Conflict" }
        if !pending.isEmpty { return "Changes pending" }
        if remote == nil { return "Offline" }
        if mountPath != nil { return "Mounted" }
        return "Connected"
    }

    func perform(_ action: @escaping @MainActor () async throws -> Void) {
        guard !busy else { return }
        busy = true
        error = nil
        notice = nil
        Task {
            defer { busy = false }
            do { try await action() }
            catch {
                if let engine {
                    pending = (try? await engine.pending()) ?? pending
                    journal = (try? await engine.status()) ?? journal
                }
                if error as? DriveError == .unavailable { remote = nil }
                self.error = Self.message(error)
            }
        }
    }
    private static func message(_ error: any Error) -> String {
        (error as? LocalizedError)?.errorDescription ?? "The operation failed. Local changes were retained."
    }

    func loadDemos() async {
        do { demos = try await helpers.demos() }
        catch { self.error = "Cannot verify the saved demo list. Existing sessions were retained." }
    }

    func connect(demo: Bool, resuming saved: DemoReference? = nil) async throws {
        guard engine == nil else { throw DriveError.busy }
        let renewed = certificateRenewed && !demo
        defer { (code, certificateRenewed) = ("", false) }
        // Reject a bad install before spending a single-use server code.
        _ = try await helpers.stateDirectory()
        if demo {
            let launch = try await helpers.launchDemo(resuming: saved)
            endpoint = launch.0
            code = launch.1
        }
        do {
            let pin = demo ? nil : approvedPin
            let unauthenticated = try VolumiRemoteClient(endpoint: endpoint, leafSHA256: pin)
            leafPEM = nil
            if renewed, let expectedWorkspace { try await helpers.requireRenewable(expectedWorkspace) }
            if pin != nil {
                let identity = try await unauthenticated.serverIdentity()
                guard identity.workspace == expectedWorkspace else { throw DriveError.workspaceMismatch }
                leafPEM = identity.leafPEM
            }
            let device: PairedDevice
            var owned: PairedDevice?
            if demo, let saved { owned = try await helpers.ownedDevice(saved.workspace) }
            if let owned {
                device = owned // changes of an earlier session belong to it
            } else if code.isEmpty {
                device = try readLogin(unauthenticated.cacheEndpoint)
            } else {
                do { device = try await unauthenticated.pair(code: code) }
                catch DriveError.server("HTTP_400"), DriveError.server("HTTP_401") { throw HelperError.pairing }
                catch DriveError.server("HTTP_429") { throw HelperError.rate }
            }
            if demo { try await helpers.rememberDemoDevice(device) }
            if pin != nil && device.workspace != expectedWorkspace { throw DriveError.workspaceMismatch }
            let client = try VolumiRemoteClient(endpoint: endpoint, identity: device, leafSHA256: pin)
            let status = try await client.status()
            if demo { try await client.stable(revision: status.revision) }
            let local = try await helpers.cache(endpoint: client.cacheEndpoint, device: device, budget: budget, renewed: renewed)
            let sync = try VolumiSyncEngine(client: client, journal: local)
            bridgeStatus = try await helpers.selectBridgeJournal(for: device.workspace)
            if owned != nil {
                await helpers.reclaim(endpoint: client.endpoint, device: device)
                localFirstUnsynced = true // until the journal was checked
            }
            localFirstOffered = await helpers.localFirstOffered
            earlierMount = try await helpers.earlierMount()
            guard status.revision >= (try local.status().confirmedRevision) else { throw DriveError.server("ESTALE") }
            if remember && !demo && !code.isEmpty { try DeviceStore.save(device, endpoint: client.cacheEndpoint) }
            if !demo {
                driveName = driveName.trimmingCharacters(in: .whitespacesAndNewlines)
                if driveName.isEmpty { driveName = "My Drive" }
                do {try await helpers.saveStorage(SavedStorage(name: driveName, endpoint: endpoint, leafSHA256: pin, workspace: device.workspace, reconnect: pin != nil && remember && reconnect), renewed: renewed)}
                catch {notice = "Connected, but the drive name and address could not be saved."}
            }
            self.demo = demo
            cache = local
            engine = sync
            remote = status
            try await refresh()
        } catch {
            if demo && engine == nil { try? await helpers.disconnect() }
            remote = nil // nothing was listed yet, the drive watch retries
            throw error
        }
    }

    func refresh(_ path: String? = nil) async throws {
        guard let engine else { return }
        if mountPath != nil {
            do {
                if try await helpers.mountHealth() { mountUnverified = false } else { await noteUnhealthy() }
            } catch { mountUnverified = true; throw error }
        } else if !mountUnverified { earlierMount = try await helpers.earlierMount() }
        driveCache = developerMount && !mountUnverified ? await helpers.driveCache() : nil
        let report = try await saveReport(driveCache, helperRunning: mountPath != nil && !mountUnverified)
        bridgeStatus = report.state
        pendingBridgeID = report.id
        let target = path ?? directory
        pending = try await engine.pending()
        journal = try await engine.status()
        remote = try await engine.client.status()
        guard let remote, let journal, remote.revision >= journal.confirmedRevision else {
            throw DriveError.server("ESTALE")
        }
        let page = try await engine.client.list(target)
        directory = target
        files = page.entries
        revision = page.revision
    }

    // The app owns the watch. Closing a browser or popover must not cancel it.
    @ObservationIgnored private var observation: Task<Void, Never>?
    func startMonitoring() {
        guard engine != nil, observation == nil else { return }
        observation = Task { [weak self] in await self?.monitor() }
    }
    func stopMonitoring() {
        observation?.cancel()
        observation = nil
    }

    @ObservationIgnored private var judge = WatchJudge()
    private func saveReport(_ live: LocalHelpers.DriveCache?, helperRunning: Bool) async throws -> LocalHelpers.BridgeReport {
        guard let seen = live?.report else { return try await journalReport(helperRunning: helperRunning) }
        judge.helperAnswered(seen.state, id: seen.id)
        return seen
    }
    private func journalReport(helperRunning: Bool) async throws -> LocalHelpers.BridgeReport {
        let report = try await helpers.bridgeReport()
        return .init(state: judge.journalState(report.state, id: report.id, helperRunning: helperRunning), id: report.id)
    }

    /// The snapshot used for a checkout remains pinned until explicit publication.
    private func monitor() async {
        guard let active = engine else { return }
        while !Task.isCancelled && engine === active {
            let after = revision
            do {
                let result = try await active.client.watch(after: after)
                guard engine === active, !Task.isCancelled else { return }
                // A watch timeout is not a user action. Never toggle busy,
                // replace navigation or reload the list for an unchanged revision.
                let location = editLocation
                let path = directory
                let mount = mountPath
                func current() -> Bool {
                    !busy && !Task.isCancelled && engine === active && location == editLocation &&
                        mount == mountPath && after == revision
                }
                if current() {
                    guard result.revision >= after else { throw DriveError.server("ESTALE") }
                    if mount == nil, earlierMount {
                        let open = try await helpers.earlierMount()
                        guard current() else { continue }
                        earlierMount = open
                    }
                    if mount != nil {
                        let healthy = try await helpers.mountHealth()
                        guard current() else { continue }
                        if !healthy {
                            await noteUnhealthy()
                            guard current() else { continue }
                        }
                        let snapshot = developerMount && healthy ? await helpers.driveCache() : nil
                        guard current() else { continue }
                        let report = try await saveReport(snapshot, helperRunning: healthy)
                        guard current() else { continue }
                        if driveCache != snapshot { driveCache = snapshot }
                        if bridgeStatus != report.state { bridgeStatus = report.state }
                        if pendingBridgeID != report.id { pendingBridgeID = report.id }
                        // One activity label through a burst. A watch timeout
                        // with an unchanged head clears it. Faults take priority.
                        let activeWrite = report.state == "sending" ||
                            (report.state == "idle" && result.revision > after)
                        if recentWrite != activeWrite { recentWrite = activeWrite }
                    }
                    if journal == nil {
                        journal = try await active.status()
                        guard current() else { continue }
                    }
                    if remote.map(result.looksLike) != true { remote = result }
                    if result.revision != after {
                        let page: DirectoryPage
                        var target = path
                        do { page = try await active.client.list(path) }
                        catch DriveError.server("ENOENT") {
                            guard current() else { continue }
                            target = "/"
                            page = try await active.client.list(target)
                        }
                        guard current(), page.revision >= result.revision else { continue }
                        if target != path { directory = target }
                        if files != page.entries || !zip(files, page.entries).allSatisfy({ $0.path.utf8.elementsEqual($1.path.utf8) }) {
                            files = page.entries
                        }
                        revision = page.revision
                    }
                }
                judge.answered()
                if after != result.revision || busy {
                    try await Task.sleep(for: .milliseconds(900))
                }
            } catch {
                guard !Task.isCancelled, engine === active else { return }
                let offline = judge.isOffline(after: error)
                if !busy {
                    if offline { remote = nil }
                    if error as? DriveError == .server("HTTP_401") {
                        self.error = DriveError.server("EAUTH").errorDescription
                        return
                    }
                    // The mount and its journal are local, so check them while the server is away.
                    if let mount = mountPath {
                        let healthy = (try? await helpers.mountHealth()) ?? false
                        let report = try? await journalReport(helperRunning: healthy)
                        guard !Task.isCancelled, engine === active else { return }
                        if !busy, mount == mountPath {
                            if !healthy {
                                remote = nil // the check after an eject needs the server
                                await noteUnhealthy()
                            }
                            if let report { (bridgeStatus, pendingBridgeID) = (report.state, report.id) }
                        }
                    }
                }
                try? await Task.sleep(for: .seconds(offline ? 3 : 1))
            }
        }
    }

    func recheckStorage() async throws {
        guard demo || nativeRemote, let engine, developerMount else { throw HelperError.invalid }
        let checked = try await engine.client.recheckStorage(minimum: max(revision, journal?.confirmedRevision ?? 0))
        try await refresh()
        notice = "Server verified revision \(checked). A failed write may already be visible. Check pending writes and close files before remounting."
    }

    func retryBridge(confirmedID: String? = nil) async throws {
        guard let client = engine?.client, let device = client.identity, bridgeStatus == "pending" else {
            throw DriveError.pending
        }
        if (demo || nativeRemote) && (developerMount || (mountPath == nil && !mountUnverified)) {
            guard let confirmedID, confirmedID == pendingBridgeID else { throw DriveError.pending }
            try await helpers.retryDemo(client, minimum: max(revision, journal?.confirmedRevision ?? 0), id: confirmedID, leafPEM: leafPEM)
        } else if mountPath == nil && !mountUnverified {
            bridgeStatus = try await helpers.retryUnmountedBridge(endpoint: client.endpoint, device: device, leafPEM: leafPEM)
        } else {
            bridgeStatus = try await helpers.retryBridge()
        }
        try await refresh()
    }

    /// Sends what waits on this Mac. A failure changes nothing and can be retried.
    func finishSyncing() async throws {
        guard localFirstUnsynced, !hasMount else { throw HelperError.busy }
        let last = try await helpers.recoverLocalFirst()
        localFirstUnsynced = !last.synced
        localSync = last.synced ? nil : last
        guard last.synced else { throw last.state == "syncing" ? HelperError.partly : HelperError.unsent }
        try await refresh()
        notice = "All saved changes are on the server."
    }

    /// Only after a person confirmed it. Programs that still wait get an error.
    func stopWaiting() async throws {
        guard localFirstMount, hasMount else { throw HelperError.identity }
        try await helpers.abandonLocalFirst()
        try await toggleMount(closedFiles: true)
    }

    func disconnect() async throws {
        guard mountPath == nil, !mountUnverified else { throw HelperError.busy }
        guard !localFirstUnsynced else { throw HelperError.unsynced }
        // A test drive's access is revoked here, which its open mount still needs.
        if demo, try await helpers.earlierMount() { throw HelperError.previous }
        if let engine {
            let stored = try await helpers.bridgeState()
            guard try await engine.pending().isEmpty, stored == "idle" || (stored == "conflict" && demo) else {
                throw HelperError.pending
            }
        }
        try await helpers.disconnect()
        try cache?.close()
        cache = nil
        engine = nil
        remote = nil
        journal = nil
        files = []
        pending = []
        preview = nil
        checkout = nil
        bridgeStatus = "idle"
        recentWrite = false
        directory = "/"
        backPaths.removeAll()
        forwardPaths.removeAll()
        previewName = ""
        pauseReconnect = true
        endpoint = ""
        mountProblem = nil
        approvedPin = nil
        expectedWorkspace = nil
        leafPEM = nil
        reconnect = false
        earlierMount = false
        demo = false
    }

    /// The saved entry of the connected drive.
    var connectedEntry: SavedStorage? {
        guard !demo, let client = engine?.client, let workspace = client.identity?.workspace else { return nil }
        return SavedStorage(name: driveName, endpoint: client.endpoint, leafSHA256: client.leafSHA256, workspace: workspace)
    }
    func forgetBlocked(_ entry: SavedStorage) -> String? {
        if busy { return "Wait for the current operation to finish." }
        guard engine != nil else { return nil }
        guard connectedEntry?.id == entry.id else { return "Disconnect the current volume first." }
        if hasMount { return "Unmount the drive first." }
        if earlierMount { return HelperError.previous.rawValue }
        if localFirstUnsynced || bridgeStatus != "idle" || !pending.isEmpty || journal?.dirtyBlockCount ?? 0 > 0 { return HelperError.unfinished.rawValue }
        return blockedReason(for: .disconnect)
    }
    /// Forgets the connection on this Mac. With a reviewed removal, the server
    /// must confirm first. Until then this Mac keeps everything.
    func forget(_ entry: SavedStorage, removing reviewed: ServerRemoval? = nil) async throws {
        guard forgetBlocked(entry) == nil else { throw HelperError.pending }
        busy = true
        defer { busy = false }
        stopReconnecting()
        if let engine {
            guard try await !helpers.earlierMount() else { throw HelperError.previous }
            guard try await engine.pending().isEmpty, try await engine.status().dirtyBlockCount == 0,
                  try await helpers.bridgeState() == "idle" else { throw HelperError.unfinished }
        }
        if let reviewed {
            guard let client = engine?.client, reviewed.workspace == entry.workspace else { throw DriveError.workspaceMismatch }
            var answer: ServerRemoval?
            do { answer = try await client.remove(reviewed) }
            catch DriveError.server("ESTALE") { throw HelperError.removalChanged }
            catch DriveError.unavailable { answer = try? await client.removal() } // done, but the answer got lost?
            guard let answer, answer.removed, answer.workspace == entry.workspace else { throw HelperError.removalUnconfirmed }
        }
        if engine != nil { try await disconnect() }
        try await helpers.forgetStorage(entry)
        await loadStorage()
    }

    func checkRenewal() async throws { try await helpers.checkRenewal() }
    func checkBridge(_ item: DriveEntry) async throws {
        guard let engine, let device = engine.client.identity, let preview else { throw HelperError.invalid }
        try await helpers.checkBridge(endpoint: endpoint, device: device, item: item, bytes: Data(preview.utf8))
    }

    func toggleMount(retry: Bool = false, developer: Bool = false, writable: Bool = false, localFirst: Bool = false, closedFiles: Bool = false, offline: Bool = false) async throws {
        guard let engine, let device = engine.client.identity else { throw DriveError.unavailable }
        guard try await engine.pending().isEmpty else { throw DriveError.pending }
        if mountPath != nil || mountUnverified {
            if developerMount && !closedFiles {
                confirmDeveloperUnmount = true
                return
            }
            do {
                let retained = developerMount && bridgeStatus == "conflict" ? pendingBridgeID : nil
                if localFirstMount {
                    let last = try await helpers.unmountLocalFirst()
                    notice = last?.synced == true ? nil : "Unmounted. Some changes may be saved on this Mac only. Choose Finish Syncing."
                    localFirstMount = false
                    localFirstUnsynced = last?.synced != true
                    localSync = localFirstUnsynced ? last : nil
                } else { try await helpers.unmount(client: engine.client, minimumRevision: max(revision, journal?.confirmedRevision ?? 0), retained: retained, offline: offline) }
                if retained != nil { notice = "Detached with a retained conflict. This workspace remains blocked for writes." }
            } catch {
                // The check before a detach changes nothing. Any later failure does.
                if error as? DriveError != .unavailable { mountUnverified = true }
                if developerMount && !localFirstMount && !offline, (try? await engine.client.status()) == nil {
                    confirmOfflineUnmount = true
                }
                throw error
            }
            developerWritable = false
            driveCache = nil
            recentWrite = false
            developerMount = false
            mountPath = nil
            mountUnverified = false
            bridgeStatus = try await helpers.bridgeState()
            if offline {
                remote = nil
                notice = "Unmounted without checking the server. Reconnect to confirm your last changes."
                return
            }
        } else {
            guard localFirst || !localFirstUnsynced else { throw HelperError.unsynced }
            earlierMount = try await helpers.earlierMount()
            guard localFirst || !earlierMount else { throw HelperError.previous }
            let native = developer || nativeRemote
            let writeEnabled = nativeRemote || writable
            mountProblem = nil
            do {
                guard checkout == nil else { throw HelperError.busy }
                if nativeRemote {
                    guard let leafPEM, !retry, !developer else { throw HelperError.mountTrust }
                    mountPath = try await helpers.mountDeveloper(endpoint: engine.client.endpoint, device: device,
                        writable: true, leafPEM: leafPEM, driveName: driveName)
                } else if localFirst {
                    guard demo, developer, writable, !retry else { throw HelperError.invalid }
                    mountPath = try await helpers.mountLocalFirst(endpoint: engine.client.endpoint, device: device)
                    localFirstMount = true
                    localFirstUnsynced = false
                    watchLocalSync()
                } else if developer {
                    guard demo, !retry else { throw HelperError.invalid }
                    mountPath = try await helpers.mountDeveloper(endpoint: engine.client.endpoint, device: device, writable: writable)
                } else {
                    mountPath = try await helpers.mount(endpoint: engine.client.endpoint, device: device, leafPEM: leafPEM, retry: retry)
                }
                developerMount = native
                developerWritable = native && writeEnabled
            }
            catch HelperError.identity {
                guard await helpers.hasMount else { // refused before anything was mounted
                    mountProblem = HelperError.identity.errorDescription
                    throw HelperError.identity
                }
                localFirstMount = localFirst
                if localFirst { watchLocalSync() }
                developerMount = native
                developerWritable = native && writeEnabled
                mountUnverified = true
                throw HelperError.identity
            }
            catch {
                mountProblem = Self.message(error)
                bridgeStatus = (try? await helpers.bridgeState()) ?? "unavailable"
                throw error
            }
        }
        try await refresh()
    }

    func requireIndependentWriter() async throws {
        guard mountPath == nil, !mountUnverified else { throw DriveError.busy }
        guard !localFirstUnsynced else { throw HelperError.unsynced }
        earlierMount = try await helpers.earlierMount()
        guard !earlierMount else { throw HelperError.previous }
        bridgeStatus = try await helpers.bridgeState()
        guard bridgeStatus == "idle" else { throw DriveError.pending }
        if demo {
            guard let engine else { throw DriveError.unavailable }
            try await engine.client.stable(revision: revision)
        }
    }

    func sample() async throws {
        try await requireIndependentWriter()
        guard let engine else { return }
        let name = "/Sample-" + UUID().uuidString.prefix(6)
        try await engine.apply([
            .init("mkdir", name),
            .init("create", name + "/README.md", data: Data("# Volumi\n\nSynthetic workspace.\n".utf8)),
            .init("mkdir", name + "/app"),
            .init("create", name + "/app/page.jsx", data: Data("export default function Home() { return <main>Volumi</main> }\n".utf8)),
            .init("create", name + "/app/layout.jsx", data: Data("export default function Layout({children}) { return <html><body>{children}</body></html> }\n".utf8)),
            .init("create", name + "/package.json", data: Data(#"{"name":"volumi-sample","private":true,"scripts":{"dev":"next dev --hostname 127.0.0.1","build":"next build"},"dependencies":{"next":"16","react":"19","react-dom":"19"}}"#.utf8)),
            .init("mkdir", name + "/src"),
            .init("create", name + "/src/index.js", data: Data("console.log('Volumi')\n".utf8))
        ], at: revision)
        try await navigate(name)
    }

    func checkOutFolder() async throws {
        try await requireIndependentWriter()
        guard let engine, checkout == nil, mountPath == nil, !mountUnverified else { throw DriveError.busy }
        let parent = try await helpers.stateDirectory()
        checkout = try await SyntheticCheckout.create(engine: engine, parent: parent, remotePath: directory)
        notice = "Local copy ready. Publish in-place edits and explicitly named new files or folders."
    }

    func publish(adding paths: [String] = []) async throws {
        try await requireIndependentWriter()
        guard let checkout else { return }
        if let receipt = try await checkout.publishChanges(adding: paths) {
            self.checkout = nil
            notice = "Published revision \(receipt.revision). Your local copy is still on disk."
            try await refresh()
        } else {
            notice = "No tracked file contents changed."
        }
    }

    struct EditLocation: Equatable {
        let engine: ObjectIdentifier?
        let path: Data
        let revision: UInt64
    }
    var editLocation: EditLocation {
        EditLocation(engine: engine.map(ObjectIdentifier.init), path: Data(directory.utf8), revision: revision)
    }

    func edit(_ kind: String, name: String, contents: String) async throws {
        if kind == "mkdir", let root = mountPath {
            guard canCreateFolder else { throw HelperError.busy }
            let target = directory
            do {
                try await helpers.createMountedFolder(root: root, directory: target, name: name)
                try await refresh()
                let path = (target == "/" ? "" : target) + "/" + name
                guard files.contains(where: { $0.kind == "dir" && $0.path.utf8.elementsEqual(path.utf8) })
                else { throw HelperError.identity }
            } catch {
                let failure = error
                do { try await refresh() } catch { remote = nil }
                throw failure
            }
            return
        }
        try await requireIndependentWriter()
        guard let engine, !name.isEmpty, name != ".", name != "..", !name.contains("/"),
              !name.utf8.contains(0), name.utf8.count <= 255 else { throw DriveError.server("EINVAL") }
        let path = directory == "/" ? "/" + name : directory + "/" + name
        let payload = kind == "create" ? Data(contents.utf8) : nil
        try await engine.apply([.init(kind, path, data: payload)], at: revision)
        try await refresh()
    }

    func change(_ item: DriveEntry, kind: String, name: String = "") async throws {
        try await requireIndependentWriter()
        guard let engine, mountPath == nil, !mountUnverified, checkout == nil,
              files.contains(where: { $0.path.utf8.elementsEqual(item.path.utf8) && $0.inode == item.inode && $0.version == item.version })
        else { throw DriveError.server("ESTALE") }
        let op: DriveOperation
        switch kind {
        case "rename", "link", "symlink":
            guard !name.isEmpty, name != ".", name != "..", !name.contains("/"),
                  !name.utf8.contains(0), name.utf8.count <= 255 else { throw DriveError.server("EINVAL") }
            let target = directory == "/" ? "/" + name : directory + "/" + name
            guard !files.contains(where: { $0.path.utf8.elementsEqual(target.utf8) }) else { throw DriveError.server("EEXIST") }
            if kind == "symlink" {
                op = .init(kind, target, target: (item.path as NSString).lastPathComponent)
            } else {
                op = .init(kind, item.path, to: target)
            }
        case "chmod":
            op = .init("chmod", item.path, mode: item.mode ^ 0o100)
        default: throw DriveError.server("EINVAL")
        }
        try await engine.apply([op], at: revision)
        try await refresh()
    }

    func inspect(_ item: DriveEntry) async throws {
        guard let engine else { return }
        guard files.contains(where: { $0.path.utf8.elementsEqual(item.path.utf8) && $0.inode == item.inode && $0.version == item.version }) else { throw DriveError.server("ESTALE") }
        if item.kind == "dir" { try await navigate(item.path); return }
        previewName = (item.path as NSString).lastPathComponent
        if let target = item.target, item.kind == "symlink" { preview = target; return }
        let data = try await engine.read(item, offset: 0, length: 16384, offline: remote == nil)
        preview = String(data: data, encoding: .utf8) ?? "Binary file · \(data.count) bytes read"
        journal = try await engine.status()
    }
}

@main
enum VolumiMain {
    @MainActor static func main() async {
        if CommandLine.arguments.contains("--check-installed") {
            let model = DriveModel()
            do {
                try await model.checkInstalled()
                print("PASS installed app")
            } catch {
                print("FAIL installed app", error)
                do {
                    if model.mountPath != nil || model.mountUnverified { try await model.toggleMount(closedFiles: true) }
                    if model.engine != nil { try await model.disconnect() }
                } catch { print("Inspect remaining mount", error) }
                exit(1)
            }
            return
        }
        if !AppChannel.development && Bundle.main.bundleURL.deletingLastPathComponent().lastPathComponent == "Applications" &&
            CommandLine.arguments.contains(where: { $0.hasPrefix("--check-") || $0 == "--capture-ui" }) { exit(64) }
        if CommandLine.arguments.contains("--capture-ui") {
            do { try await InterfaceCapture.run() }
            catch { print("Capture failed",error); exit(1) }
            return
        }
        if CommandLine.arguments.contains("--check-developer") {
            let model = DriveModel()
            do {
                try await model.checkDeveloperDemo()
                print("PASS developer model mount, sync, readback, read-only remount, disconnect")
            } catch {
                print("FAIL developer model: \(error)")
                do {
                    if model.mountPath != nil || model.mountUnverified {
                        try await model.toggleMount(closedFiles: true)
                    }
                    if model.engine != nil { try await model.disconnect() }
                } catch { print("Cleanup requires inspection: \(error)") }
                exit(1)
            }
            return
        }
        if CommandLine.arguments.contains("--check-demo") {
            let model = DriveModel()
            do {
                try await model.checkRenewal()
                try await model.helpers.checkForget()
                print("PASS forget one saved drive, keep unfinished changes, add again")
                if CommandLine.arguments.contains("--forget-only") {
                    try await model.checkForgetServer()
                    print("PASS remove from the server, retry, restore, forget only on this Mac")
                    return
                }
                try await model.connect(demo: true)
                guard model.state == "Connected", model.files.isEmpty else { throw HelperError.invalid }
                try await model.sample()
                guard let item = model.files.first(where: { $0.path.hasSuffix("/README.md") }),
                      model.files.count == 4, model.journal?.confirmedRevision == 1 else { throw HelperError.invalid }
                try await model.inspect(item)
                guard model.preview == "# Volumi\n\nSynthetic workspace.\n",
                      model.journal?.cleanBytes == 31 else { throw HelperError.invalid }
                try await model.checkBridge(item)
                try await model.checkOutFolder()
                guard let checkout = model.checkout,
                      try Data(contentsOf: checkout.root.appendingPathComponent("README.md")) == Data(model.preview!.utf8)
                else { throw HelperError.invalid }
                try await model.publish()
                guard model.checkout != nil else { throw HelperError.invalid }
                model.checkout = nil
                try await model.edit("create", name: "notes.txt", contents: "Hello")
                try await model.edit("mkdir", name: "tests", contents: "")
                guard model.files.count == 6, model.remote?.revision == 3 else { throw HelperError.invalid }
                guard let note = model.files.first(where: { $0.path.hasSuffix("/notes.txt") }) else { throw HelperError.invalid }
                try await model.change(note, kind: "rename", name: "renamed.txt")
                guard let moved = model.files.first(where: { $0.path.hasSuffix("/renamed.txt") }),
                      moved.inode == note.inode else { throw HelperError.invalid }
                try await model.change(moved, kind: "link", name: "linked.txt")
                guard let linked = model.files.first(where: { $0.path.hasSuffix("/linked.txt") }),
                      linked.inode == moved.inode, linked.links == 2 else { throw HelperError.invalid }
                try await model.change(linked, kind: "symlink", name: "shortcut")
                try await model.change(linked, kind: "chmod")
                guard model.files.contains(where: { $0.target == "linked.txt" }),
                      model.files.contains(where: { $0.inode == linked.inode && $0.mode == linked.mode ^ 0o100 }),
                      model.remote?.revision == 7 else { throw HelperError.invalid }
                let workspace = model.engine?.client.identity?.workspace
                let folder = model.directory
                try await model.disconnect()
                await model.loadDemos()
                guard let saved = model.demos.first(where: { $0.workspace == workspace }) else { throw HelperError.invalid }
                try await model.connect(demo: true, resuming: saved)
                try await model.refresh(folder)
                guard model.remote?.revision == 7, model.journal?.confirmedRevision == 7,
                      let reopened = model.files.first(where: { $0.path == linked.path }) else { throw HelperError.invalid }
                try await model.inspect(reopened)
                guard model.preview == "Hello" else { throw HelperError.invalid }
                try await model.checkTrash()
                try await model.disconnect()
                guard model.state == "Disconnected" else { throw HelperError.invalid }
                print("PASS certificate renewal rules, bundled demo, pairing, project, preview, cache, WebDAV read, journal, checkout, file and folder creation, rename, links, mode, resume, disconnect")
            } catch {
                try? await model.disconnect()
                print("FAIL demo: \(error)")
                exit(1)
            }
            return
        }
        VolumiApp.main()
    }
}

struct VolumiApp: App {
    @NSApplicationDelegateAdaptor(Lifecycle.self) var delegate
    @State private var model = DriveModel()
    @Environment(\.openWindow) private var openWindow
    var body: some Scene {
        Window(AppChannel.title, id: "drive") {
            Group {
                if !CommandLine.arguments.contains("--check-menu") {
                    Dashboard(model: model).volumiAppearance()
                } else { Color.clear }
            }.onAppear {
                Lifecycle.drive = model
                Lifecycle.showWindow = { Lifecycle.reveal(openWindow) }
            }
        }
        .defaultSize(width: 960, height: 650)
        .commands {
            CommandMenu("Drive") {
                DriveCommands(model: model)
            }
            CommandGroup(after: .toolbar) {
                Button("as Icons") { BrowserPreferences.shared.iconView = true }.keyboardShortcut("1")
                Button("as List") { BrowserPreferences.shared.iconView = false }.keyboardShortcut("2")
                Divider()
                Toggle("Show Hidden Files", isOn: Binding(
                    get: { BrowserPreferences.shared.showHidden },
                    set: { BrowserPreferences.shared.showHidden = $0 }
                )).keyboardShortcut(".", modifiers: [.command, .shift])
            }
            CommandGroup(replacing: .appInfo) {
                Button("About " + AppChannel.title) {
                    NSApp.orderFrontStandardAboutPanel(options: [
                        .applicationName: AppChannel.title,
                        .credits: NSAttributedString(string: AppChannel.development ? "Development build" :
                            "Keep a separate backup of important files.")
                    ])
                }
            }
            CommandGroup(replacing: .newItem) {
                AddStorageMenu(model: model).keyboardShortcut("n")
                NewFolderMenu(model: model).keyboardShortcut("n", modifiers: [.command, .shift])
            }
        }
        MenuBarExtra {
            DriveMenu(model: model).volumiAppearance()
        } label: {
            // The menu bar draws only the first image of a label, so the warning is part of it.
            Image(nsImage: model.needsAttention ? DriveMark.menuAlert : DriveMark.menuIcon).renderingMode(.template)
                .accessibilityLabel(model.needsAttention ? "Volumi needs attention" : "Volumi")
        }
        .menuBarExtraStyle(.window)
        Settings {
            StorageSettings(model: model).clickTarget("settings")
        }
    }
}

private struct NewFolderMenu: View {
    let model: DriveModel
    @Environment(\.openWindow) private var openWindow
    var body: some View {
        Button("New Folder") {
            openWindow(id: "drive")
            model.folderRequest = UUID()
        }
            .disabled(model.busy || !model.canCreateFolder)
    }
}

struct AddStorageMenu: View {
    let model: DriveModel
    @Environment(\.openWindow) private var openWindow
    var body: some View {
        Button("Add Storage") {
            model.addRequest = UUID()
            Lifecycle.reveal(openWindow)
        }.disabled(model.busy || model.engine != nil)
    }
}

extension DriveModel {
    func checkedDocument(_ path: String) async throws -> URL {
        guard let root = mountPath, ready else { throw HelperError.identity }
        return try await helpers.documentURL(root: root, relative: path)
    }
    func openDocument(_ row: BrowserRow, using application: URL? = nil, reveal: Bool = false) async throws {
        guard let root = mountPath, ready, row.entry.kind == "file",
              files.contains(where: { $0.path.utf8.elementsEqual(row.entry.path.utf8) &&
                $0.inode == row.entry.inode && $0.version == row.entry.version }) else {
            throw DriveError.server("ESTALE")
        }
        let target = try await checkedDocument(row.entry.path)
        guard mountPath == root, ready else { throw HelperError.identity }
        let workspace = NSWorkspace.shared
        let type = row.type
        // Avoid launching programs, scripts or unknown types from untrusted storage.
        let document = row.entry.mode & 0o111 == 0 && [UTType.text, .image, .pdf, .audio, .movie, .presentation, .spreadsheet]
            .contains { type.conforms(to: $0) } && !type.conforms(to: .script) &&
            !type.conforms(to: .executable) && !type.conforms(to: .application)
        if reveal || !document {
            workspace.activateFileViewerSelecting([target])
        } else if let application {
            guard workspace.urlsForApplications(toOpen: type).contains(application),
                  application.isFileURL, !application.path.hasPrefix(root + "/") else { throw HelperError.invalid }
            _ = try await workspace.open([target], withApplicationAt: application, configuration: .init())
        } else if let handler = workspace.urlForApplication(toOpen: type),
                  handler.isFileURL, !handler.path.hasPrefix(root + "/") {
            _ = try await workspace.open([target], withApplicationAt: handler, configuration: .init())
        } else {
            workspace.activateFileViewerSelecting([target])
        }
    }
}

enum DriveAction: String {
    case mount, finder, unmount, disconnect

    var symbol: String {
        switch self {
        case .mount: "externaldrive.badge.plus"
        case .finder: "folder"
        case .unmount: "eject"
        case .disconnect: "power"
        }
    }
}

extension DriveModel {
    var hasMount: Bool { mountPath != nil || mountUnverified }

    func blockedReason(for action: DriveAction) -> String? {
        if engine == nil { return "Connect a drive first." }
        if busy { return "Wait for the current operation to finish." }
        if action == .finder {
            return hasMount && !mountUnverified ? nil : "Confirm the drive is mounted first."
        }
        if checkout != nil { return "Finish editing the open file first." }
        if !pending.isEmpty { return "Review pending changes in Volumi first." }
        if action == .unmount { return hasMount ? nil : "The drive is not mounted." }
        if hasMount { return "Unmount the drive first." }
        if earlierMount && (action == .mount || demo) { return HelperError.previous.rawValue }
        if localFirstUnsynced && action == .disconnect { return HelperError.unsynced.rawValue }
        if bridgeStatus != "idle" && !(action == .disconnect && demo && bridgeStatus == "conflict") {
            return "Review outstanding changes in Volumi first."
        }
        if action == .mount && remote == nil { return "Refresh the connection first." }
        return nil
    }
}

struct DriveActionButton: View {
    let model: DriveModel
    let action: DriveAction
    @Environment(\.openWindow) private var openWindow
    /// The next question appears in the window, also when asked from the menu bar.
    private func show() { Lifecycle.reveal(openWindow) }
    private var title: String {
        switch action {
        case .mount: model.mountProblem == nil ? "Mount Drive…" : "Retry Mount…"
        case .finder: "Open in Finder"
        case .unmount: "Unmount"
        case .disconnect: "Disconnect"
        }
    }

    var body: some View {
        let reason = model.blockedReason(for: action)
        Button(title, systemImage: action.symbol) {
            guard model.blockedReason(for: action) == nil else { return }
            switch action {
            case .mount:
                show()
                model.finderRequest = UUID()
            case .finder:
                Lifecycle.closeMenu()
                model.perform { try await model.openInFinder() }
            case .unmount:
                if model.developerMount { show() }
                model.perform { try await model.toggleMount() }
            case .disconnect: model.perform { try await model.disconnect() }
            }
        }
        .clickTarget(action.rawValue)
        .disabled(reason != nil)
        .accessibilityLabel(title)
        .accessibilityHint(reason ?? "")
        .help(reason.map { title + " · " + $0 } ?? title)
    }
}

/// For changes that are saved on this Mac but not on the server.
struct LocalFirstActions: View {
    let model: DriveModel
    var menu = false
    @Environment(\.openWindow) private var openWindow
    var body: some View {
        if model.localFirstUnsynced && !model.hasMount {
            Button("Finish Syncing", systemImage: "arrow.up.circle") { model.perform { try await model.finishSyncing() } }
                .clickTarget(menu ? "menuFinishSyncing" : "finishSyncing").disabled(model.busy)
                .help("Send the changes saved on this Mac to the server. You can repeat this.")
        } else if model.localFirstMount && model.localSync?.needsAttention != false {
            Button("Stop Waiting…", systemImage: "xmark.circle") {
                if menu { Lifecycle.reveal(openWindow) }
                model.confirmStopWaiting = true
            }
            .clickTarget(menu ? "menuStopWaiting" : "stopWaiting").disabled(model.busy)
            .help("Unmount although the server has not confirmed everything. Saved changes stay on this Mac.")
        }
    }
}

private struct DriveCommands: View {
    let model: DriveModel
    var body: some View {
        if model.hasMount {
            DriveActionButton(model: model, action: .finder).keyboardShortcut("o", modifiers: [.command, .shift])
            DriveActionButton(model: model, action: .unmount).keyboardShortcut("e")
        } else {
            DriveActionButton(model: model, action: .mount).keyboardShortcut("m", modifiers: [.command, .shift])
            DriveActionButton(model: model, action: .disconnect).keyboardShortcut("d", modifiers: [.command, .shift])
        }
    }
}
