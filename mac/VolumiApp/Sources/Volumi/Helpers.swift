import Foundation
import Security
import VolumiCore

enum HelperError: String, LocalizedError {
    case pairing = "This code is invalid, expired or already used. Request a new code in the server terminal. Six-character codes last two minutes."
    case rate = "Too many pairing attempts. Wait one minute, then use a fresh code."
    case notMounted = "Mount the drive before opening it in Finder."
    case finder = "Finder could not open the mounted drive. Check the mount and try Open in Finder again."
    case nfs = "The drive could not be mounted. Check the connection and try again."
    case driveName = "Use up to 60 letters, numbers, spaces, dots, underscores or hyphens. Avoid a leading dot or spaces at either end."
    case mountTrust = "Cannot verify this drive's saved connection. Check the server fingerprint and reconnect before mounting."
    case invalid = "The local helper returned an unexpected result."
    case timeout = "The local helper timed out."
    case failed = "The local helper failed. Check the workspace and retry."
    case pending = "Some changes still need attention. Review the pending save before disconnecting."
    case busy = "The drive is busy. Close open files and try again."
    case identity = "The mount identity could not be verified. Inspect it before continuing."
    case previous = "A drive is still mounted from an earlier session. Close its files and eject it in Finder. Then wait two minutes and refresh."
    case unsynced = "Some changes are on this Mac only. Choose Finish Syncing first."
    case unsent = "The server did not confirm your changes. They are still saved on this Mac. Check the connection and try again."
    case partly = "Some changes reached the server. The rest are still saved on this Mac. Choose Finish Syncing again."
    case renewal = "This connection has unfinished changes for the old certificate. Restore the previous certificate on the server and finish them first."
    case unfinished = "This volume has changes that are not on the server yet. Connect to it and finish them first."
    case removalUnconfirmed = "The server did not confirm the removal. This Mac keeps the connection. Check the server, then try again."
    case removalChanged = "The volume changed while you were reviewing it. Check the details and try again."
    case keychain = "Volumi could not access the saved device in Keychain."
    case localNetwork = "No answer from this address. Check the server and the address. If macOS asked about your local network, or you did not allow it, turn on Volumi in System Settings > Privacy & Security > Local Network and connect again."
    case location = "Volumi couldn't verify its private storage folder. Use the installed app or the original development bundle."
    var errorDescription: String? { rawValue }
}

enum AppChannel {
    static let development = Bundle.main.bundleIdentifier == "dev.volumi.local.development"
    static let title = development ? "Volumi DEV" : "Volumi"
    /// Same value as CDHash in codesign -dvvv. Builds share a version number.
    static let codeHash: String? = {
        var code: SecStaticCode?
        var info: CFDictionary?
        guard SecStaticCodeCreateWithPath(Bundle.main.bundleURL as CFURL, [], &code) == errSecSuccess, let code,
              SecCodeCopySigningInformation(code, [], &info) == errSecSuccess,
              let hash = (info as? [CFString: Any])?[kSecCodeInfoUnique] as? Data else { return nil }
        return hash.map { String(format: "%02x", $0) }.joined()
    }()
}

enum DeviceStore {
    private static func query(_ endpoint: String) -> [String: Any] {
        [kSecClass as String: kSecClassGenericPassword,
         kSecAttrService as String: AppChannel.development ? "dev.volumi.local.development.pairing" : "dev.volumi.local.installed.pairing",
         kSecAttrAccount as String: endpoint]
    }

    static func save(_ device: PairedDevice, endpoint: String) throws {
        let data = try JSONEncoder().encode(device)
        var attributes = query(endpoint)
        attributes[kSecValueData as String] = data
        attributes[kSecAttrAccessible as String] = kSecAttrAccessibleWhenUnlockedThisDeviceOnly
        let status = SecItemAdd(attributes as CFDictionary, nil)
        if status == errSecDuplicateItem {
            guard SecItemUpdate(query(endpoint) as CFDictionary, [kSecValueData as String: data] as CFDictionary)
                    == errSecSuccess else { throw HelperError.keychain }
        } else if status != errSecSuccess {
            throw HelperError.keychain
        }
    }

    static func load(endpoint: String) throws -> PairedDevice {
        var attributes = query(endpoint)
        attributes[kSecReturnData as String] = true
        var value: CFTypeRef?
        guard SecItemCopyMatching(attributes as CFDictionary, &value) == errSecSuccess,
              let data = value as? Data else { throw HelperError.keychain }
        return try JSONDecoder().decode(PairedDevice.self, from: data)
    }

    static func delete(endpoint: String) throws {
        let status = SecItemDelete(query(endpoint) as CFDictionary)
        guard status == errSecSuccess || status == errSecItemNotFound else { throw HelperError.keychain }
    }
}

private final class LocalConnection: NSObject, URLSessionTaskDelegate {
    func urlSession(_ session: URLSession, task: URLSessionTask,
                    willPerformHTTPRedirection response: HTTPURLResponse,
                    newRequest request: URLRequest,
                    completionHandler: @escaping @Sendable (URLRequest?) -> Void) {
        completionHandler(nil)
    }

    static func session() -> URLSession {
        let config = URLSessionConfiguration.ephemeral
        config.connectionProxyDictionary = [:]
        config.httpCookieStorage = nil
        config.urlCredentialStorage = nil
        config.urlCache = nil
        config.timeoutIntervalForResource = 12
        return URLSession(configuration: config, delegate: LocalConnection(), delegateQueue: nil)
    }
}

struct DemoReference: Codable, Identifiable, Sendable {
    let id: UUID
    let endpoint, workspace: String
    let created: Date
    var name: String { "demo-" + id.uuidString }
    var label: String { created.formatted(date: .abbreviated, time: .shortened) + " · " + id.uuidString.prefix(6) }
}

/// Owns only the children it starts. No ExtensionKit or registration calls.
actor LocalHelpers {
    // Calls here wait for child processes, so they get their own thread
    // instead of blocking the shared pool.
    private let queue = DispatchSerialQueue(label: "dev.volumi.local.helpers")
    nonisolated var unownedExecutor: UnownedSerialExecutor { queue.asUnownedSerialExecutor() }
    var hasMount: Bool { mounted != nil }
    private var server: Process?
    private var demoDirectory: URL?
    private var activeDemoDevice: String?
    private var bridge: Process?
    private var control: String?
    private var nfsControl: FileHandle?
    private var nfsOutput: Pipe?
    private struct RemoteMount {
        let endpoint, workspace, device, pin, leaf: String
    }
    private var remoteMount: RemoteMount?
    struct DriveCache: Decodable, Sendable, Equatable {
        let used, limit, trim, hits, evictions, requestBytes: UInt64
        let state: String
        let id: String?
        var report: BridgeReport? {
            guard ["idle", "sending", "pending", "conflict"].contains(state) else { return nil }
            return BridgeReport(state: state, id: id)
        }
    }

    // A timeout disables sampling until remount. Never pair a delayed
    // response with another request, or let diagnostics gate a detach.
    func driveCache() -> DriveCache? {
        guard mounted?.nfs == true, bridge?.isRunning == true, let nfsControl, let nfsOutput else { return nil }
        do {
            try nfsControl.write(contentsOf: Data("drive-stats\n".utf8))
            let snapshot: DriveCache = try response(nfsOutput, timeoutMS: 500)
            guard snapshot.limit > 0, snapshot.used <= snapshot.limit, snapshot.trim <= snapshot.limit else { throw HelperError.invalid }
            return snapshot
        } catch {
            self.nfsOutput = nil
            return nil
        }
    }
    private var localFirst: LocalFirstHelper? { didSet { gaveUp = false } }
    private var gaveUp = false
    /// The device that owns this session's local-first drive on the server.
    private var localFirstOwner: (endpoint: String, device: PairedDevice)?
    private func localFirstJournal(_ workspace: String) throws -> String {
        try stateDirectory().appendingPathComponent("localfirst-" + LocalCacheJournal.sha256Hex(Data(workspace.utf8))).path
    }
    /// The device that owns the drive, kept beside a test drive's own data until
    /// the drive is handed back. Without it a crash would strand saved changes.
    private func ownerFile(_ workspace: String) throws -> URL {
        URL(fileURLWithPath: try localFirstJournal(workspace) + ".device")
    }
    func ownedDevice(_ workspace: String) throws -> PairedDevice? {
        let file = try ownerFile(workspace)
        let fd = open(file.path, O_RDONLY | O_NOFOLLOW_ANY | O_NONBLOCK | O_CLOEXEC)
        guard fd >= 0 else {
            guard errno == ENOENT else { throw HelperError.location }
            return nil
        }
        let handle = FileHandle(fileDescriptor: fd, closeOnDealloc: true)
        var info = stat()
        guard fstat(fd, &info) == 0, info.st_uid == getuid(), info.st_nlink == 1, info.st_mode & 0o7777 == 0o600,
              info.st_mode & S_IFMT == S_IFREG, info.st_size < 1024 else { throw HelperError.invalid }
        let device = try JSONDecoder().decode(PairedDevice.self, from: handle.read(upToCount: 1024) ?? Data())
        guard device.workspace == workspace else { throw HelperError.identity }
        return device
    }
    private func keepOwner(_ device: PairedDevice) throws {
        guard try ownedDevice(device.workspace) == nil else { return }
        let file = try ownerFile(device.workspace)
        let fd = open(file.path, O_CREAT | O_EXCL | O_WRONLY | O_NOFOLLOW_ANY | O_CLOEXEC, 0o600)
        guard fd >= 0 else { throw HelperError.location }
        let handle = FileHandle(fileDescriptor: fd, closeOnDealloc: true)
        try handle.write(contentsOf: JSONEncoder().encode(device))
        try handle.synchronize()
    }
    /// An earlier session never handed this drive back.
    func reclaim(endpoint: String, device: PairedDevice) { localFirstOwner = (endpoint, device) }

    /// For the click check. A stopped server looks like a sleeping computer.
    func pauseDemoServer(_ paused: Bool) throws {
        guard isolatedName != nil, let server, server.isRunning,
              kill(server.processIdentifier, paused ? SIGSTOP : SIGCONT) == 0 else { throw HelperError.invalid }
    }

    /// Repeatable. Only a verified server receipt for everything counts as synced.
    func recoverLocalFirst() throws -> LocalSyncStatus {
        guard let owned = localFirstOwner, mounted == nil, bridge == nil, remoteMount == nil,
              try !earlierMount() else { throw HelperError.busy }
        do {
            return try LocalFirstHelper.recover(executable: helper("volumi-nfs"), endpoint: owned.endpoint,
                workspace: owned.device.workspace, journal: try localFirstJournal(owned.device.workspace), token: owned.device.token)
        } catch { throw HelperError.unsent }
    }
    func abandonLocalFirst() throws {
        guard let localFirst else { throw HelperError.identity }
        do { try localFirst.abandon() } catch { throw HelperError.busy }
        gaveUp = true
    }

    /// A released journal, or one of an earlier device, can never own the drive again.
    var localFirstOffered: Bool {
        guard LocalFirstHelper.allowed(development: AppChannel.development, disposable: demoDirectory != nil),
              ProcessInfo.processInfo.environment["VOLUMI_TEST_JOURNAL"] == "1",
              let workspace = bridgeJournal?.workspace, let journal = try? localFirstJournal(workspace) else { return false }
        return localFirstOwner != nil || !FileManager.default.fileExists(atPath: journal)
    }
    func localSync() -> LocalSyncStatus? { localFirst?.status() }

    /// Opt-in for a disposable test drive. A save means saved on this Mac.
    func mountLocalFirst(endpoint: String, device: PairedDevice) throws -> String {
        guard localFirstOffered, mounted == nil, bridge == nil, remoteMount == nil,
              try bridgeState() == "idle" else { throw HelperError.busy }
        try verifyDemo(endpoint: endpoint, device: device)
        let journal = try localFirstJournal(device.workspace)
        func launch(resuming: Bool) throws -> LocalFirstHelper {
            try LocalFirstHelper(executable: helper("volumi-nfs"), endpoint: endpoint, workspace: device.workspace,
                                 journal: journal, token: device.token, resuming: resuming)
        }
        let child: LocalFirstHelper
        do {
            child = try launch(resuming: false)
            do { try keepOwner(device) } catch { child.process.terminate(); throw error }
        }
        catch {
            // Present only while an earlier mount was never closed.
            guard FileManager.default.fileExists(atPath: journal + "/mount-identity") else {
                throw FileManager.default.fileExists(atPath: journal + "/unsaved-identity") ? HelperError.unsynced : HelperError.nfs
            }
            guard let old = try? launch(resuming: true) else { throw HelperError.previous }
            let (process, output) = try start(URL(fileURLWithPath: "/sbin/mount"), ["-t", "nfs"])
            try wait(process)
            let table = String(decoding: output.fileHandleForReading.readDataToEndOfFile(), as: UTF8.self)
            guard let path = LocalFirstHelper.mountPoint(of: old.export.source, in: table) else {
                old.process.terminate() // it leaves once the kernel is silent
                throw HelperError.previous
            }
            (localFirst, bridge, mounted) = (old, old.process, (old.export.source, path, true))
            return path
        }
        localFirstOwner = (endpoint, device)
        let root: URL
        do { root = try newMountDirectory(name: nil) } catch { child.process.terminate(); throw error }
        let port = child.export.port
        let options = "vers=3,tcp,port=\(port),mountport=\(port),locallocks,nobrowse,nosuid,nodev,noexec,retrycnt=0,hard,intr,dumbtimer,retrans=4,timeo=60,rsize=65536,wsize=65536,rw"
        (localFirst, bridge, mounted) = (child, child.process, (child.export.source, root.path, true))
        do {
            let (process, _) = try start(URL(fileURLWithPath: "/sbin/mount_nfs"), ["-o", options, child.export.source, root.path])
            try wait(process)
        } catch {
            let attached: Bool
            do { attached = try source(at: root.path) != nil } catch { attached = true }
            guard !attached else { throw HelperError.identity }
            child.process.terminate() // waits by itself for a late mount
            (localFirst, bridge, mounted) = (nil, nil, nil)
            throw HelperError.nfs
        }
        guard try mountHealth() else { throw HelperError.identity }
        return root.path
    }

    /// Returns what is known after the detach. Unsynced changes stay in the
    /// journal and continue with the next mount of this drive.
    func unmountLocalFirst() throws -> LocalSyncStatus? {
        guard let mounted, let localFirst else { throw HelperError.identity }
        if let current = try source(at: mounted.path) {
            guard current == mounted.source else { throw HelperError.identity }
            // After "stop waiting" programs need a moment to hear of the error.
            for left in (0..<(gaveUp ? 10 : 1)).reversed() {
                let (process, _) = try start(URL(fileURLWithPath: "/sbin/umount"), [mounted.path])
                do { try wait(process, seconds: 60); break }
                catch { if left == 0 { throw HelperError.busy } }
                Thread.sleep(forTimeInterval: 2)
            }
            guard try source(at: mounted.path) == nil else { throw HelperError.busy }
        }
        let last = localFirst.status(timeout: 2)
        do { try localFirst.finish() } catch { throw HelperError.busy }
        (self.localFirst, bridge, self.mounted) = (nil, nil, nil)
        return last
    }
    private var detachRevision: UInt64 = 0
    private var mounted: (source: String, path: String, nfs: Bool)?
    private var bridgeJournal: (path: String, workspace: String)?
    private let bundle = Bundle.main.bundleURL

    private func helper(_ name: String) -> URL {
        bundle.appendingPathComponent("Contents/Helpers/" + name)
    }

    private let isolatedName = CommandLine.arguments.contains(where: { ["--check-tailnet","--check-interaction","--check-add-storage","--capture-ui","--check-demo","--check-developer"].contains($0) }) ? "ui-check-" + (UUID(uuidString: ProcessInfo.processInfo.environment["VOLUMI_REVIEW_STATE"] ?? "") ?? UUID()).uuidString : nil

    private var verifiedPackage = false
    private func verifyPackage() throws {
        if verifiedPackage { return }
        var code: SecStaticCode?
        var requirement: SecRequirement?
        let rule = #"anchor apple generic and certificate leaf[subject.OU] = "4G2J8UB7WG" and identifier "dev.volumi.local""#
        guard SecRequirementCreateWithString(rule as CFString, [], &requirement) == errSecSuccess,
              let requirement,
              SecStaticCodeCreateWithPath(bundle as CFURL, [], &code) == errSecSuccess,
              let code, SecStaticCodeCheckValidity(code, SecCSFlags(rawValue: kSecCSCheckAllArchitectures | kSecCSCheckNestedCode | kSecCSStrictValidate), requirement) == errSecSuccess
        else { throw HelperError.identity }
        verifiedPackage = true
    }

    func stateDirectory() throws -> URL {
        let output = bundle.deletingLastPathComponent().resolvingSymlinksInPath()
        let development = output.lastPathComponent == ".local-build" &&
            FileManager.default.fileExists(atPath: output.deletingLastPathComponent()
                .appendingPathComponent("mac/VolumiApp/Package.swift").path)
        let installed = output.lastPathComponent == "Applications" && bundle.lastPathComponent == "Volumi.app"
        let state: URL
        if installed {
            let home = URL(fileURLWithPath: NSHomeDirectory(), isDirectory: true)
            guard output.path == "/Applications" || output.path == home.appendingPathComponent("Applications").path,
                  bundle.path == bundle.resolvingSymlinksInPath().path,
                  isolatedName == nil else { throw HelperError.location }
            try verifyPackage()
            let base = home.appendingPathComponent("Library/Application Support", isDirectory: true)
            var parent = stat()
            guard base.resolvingSymlinksInPath().path == base.path,
                  lstat(base.path, &parent) == 0, parent.st_uid == getuid(),
                  parent.st_mode & S_IFMT == S_IFDIR, parent.st_mode & 0o022 == 0 else { throw HelperError.location }
            state = base.appendingPathComponent("dev.volumi.local", isDirectory: true)
        } else {
            guard development else { throw HelperError.location }
            state = output.appendingPathComponent(isolatedName ?? "sessions")
        }
        if mkdir(state.path, 0o700) != 0 && errno != EEXIST { throw HelperError.failed }
        var info = stat()
        guard lstat(state.path, &info) == 0, info.st_uid == getuid(),
              info.st_mode & S_IFMT == S_IFDIR, info.st_mode & 0o777 == 0o700 else { throw HelperError.location }
        return state
    }

    /// renewed: the person compared and accepted a new certificate for this workspace.
    func cache(endpoint: String, device: PairedDevice, budget: Int, renewed: Bool = false) throws -> LocalCacheJournal {
        let root = try cacheDirectory(device.workspace)
        if FileManager.default.fileExists(atPath: root.path) {
            let journal = try LocalCacheJournal.open(at: root.path, minimumFreeDiskFloorBytes: 10 << 30)
            if renewed { try journal.rebind(to: endpoint) }
            return journal
        }
        return try LocalCacheJournal.create(at: root.path, config: .init(
            workspaceID: device.workspace, endpoint: endpoint, cacheBudgetBytes: UInt64(budget) << 20,
            minimumFreeDiskFloorBytes: 10 << 30))
    }

    private func cacheDirectory(_ workspace: String) throws -> URL {
        try stateDirectory().appendingPathComponent("cache-" + LocalCacheJournal.sha256Hex(Data(workspace.utf8)))
    }

    /// Checked before a single-use pairing code is spent.
    func requireRenewable(_ workspace: String) throws {
        guard try selectBridgeJournal(for: workspace) == "idle" else { throw HelperError.renewal }
        let root = try cacheDirectory(workspace)
        guard FileManager.default.fileExists(atPath: root.path) else { return }
        let journal = try LocalCacheJournal.open(at: root.path, minimumFreeDiskFloorBytes: 10 << 30)
        defer { try? journal.close() }
        guard try journal.unresolvedMutations().isEmpty, try journal.status().dirtyBlockCount == 0 else { throw HelperError.renewal }
    }

    private func start(_ executable: URL, _ args: [String], input: String? = nil, keepInput: Bool = false) throws -> (Process, Pipe) {
        let child = Process()
        child.executableURL = executable
        child.arguments = args
        let output = Pipe()
        let pipe = Pipe()
        child.standardInput = pipe
        child.standardOutput = output
        child.standardError = FileHandle.nullDevice
        if keepInput {
            guard nfsControl == nil,
                  fcntl(pipe.fileHandleForWriting.fileDescriptor, F_SETNOSIGPIPE, 1) == 0 else { throw HelperError.failed }
        }
        try child.run()
        do {
            if let input { try pipe.fileHandleForWriting.write(contentsOf: Data((input + "\n").utf8)) }
            if keepInput { nfsControl = pipe.fileHandleForWriting }
            else { try pipe.fileHandleForWriting.close() }
        } catch {
            if child.isRunning { child.terminate() }
            throw error
        }
        return (child, output)
    }

    private func response<T: Decodable>(_ output: Pipe, timeoutMS: Int32 = 10_000) throws -> T {
        let file = output.fileHandleForReading
        var ready = pollfd(fd: file.fileDescriptor, events: Int16(POLLIN), revents: 0)
        guard poll(&ready, 1, timeoutMS) == 1 else { throw HelperError.timeout }
        let bytes = file.availableData
        guard let value = try? JSONDecoder().decode(T.self, from: bytes) else { throw HelperError.invalid }
        return value
    }

    private func wait(_ process: Process, seconds: TimeInterval = 15) throws {
        let deadline = ProcessInfo.processInfo.systemUptime + seconds
        while process.isRunning {
            if ProcessInfo.processInfo.systemUptime > deadline {
                process.terminate()
                throw HelperError.timeout
            }
            Thread.sleep(forTimeInterval: 0.025)
        }
        guard process.terminationStatus == 0 else { throw HelperError.failed }
    }

    private func demoReference(_ url: URL) throws -> DemoReference {
        let fd = open(url.path, O_RDONLY | O_NOFOLLOW_ANY | O_NONBLOCK | O_CLOEXEC)
        guard fd >= 0 else { throw HelperError.location }
        let handle = FileHandle(fileDescriptor: fd, closeOnDealloc: true)
        defer { try? handle.close() }
        var info = stat()
        guard fstat(fd, &info) == 0, info.st_uid == getuid(), info.st_nlink == 1,
              info.st_mode & S_IFMT == S_IFREG, info.st_size > 0, info.st_size < 1024 else { throw HelperError.invalid }
        let ref = try JSONDecoder().decode(DemoReference.self, from: handle.read(upToCount: 1024) ?? Data())
        guard ref.name + ".json" == url.lastPathComponent, ref.endpoint.hasPrefix("http://127.0.0.1:"),
              ref.workspace.range(of: "^[a-f0-9]{32}$", options: .regularExpression) != nil
        else { throw HelperError.invalid }
        try VolumiRemoteClient.validateEndpoint( ref.endpoint)
        return ref
    }

    func demos() throws -> [DemoReference] {
        let state = try stateDirectory()
        return try FileManager.default.contentsOfDirectory(at: state, includingPropertiesForKeys: nil)
            .filter { $0.lastPathComponent.hasPrefix("demo-") && $0.pathExtension == "json" }
            .map { try demoReference($0) }.sorted { $0.created > $1.created }
    }

    func launchDemo(resuming saved: DemoReference?) throws -> (String, String) {
        struct Pair: Decodable { let code: String }
        struct Address: Decodable { let endpoint, workspace: String }
        guard server == nil else { throw HelperError.busy }
        let id = saved?.id ?? UUID()
        let directory = try stateDirectory().appendingPathComponent("demo-" + id.uuidString)
        let manifest = directory.appendingPathExtension("json")
        var address = "127.0.0.1:0"
        let args = ["--data-dir", directory.path]
        let binary = helper("volumi-server")
        if let saved {
            let ref = try demoReference(manifest)
            guard ref.endpoint == saved.endpoint, ref.workspace == saved.workspace else { throw HelperError.identity }
            address = String(ref.endpoint.dropFirst("http://".count))
        } else {
            // Only opt a fresh disposable workspace into the new format.
            // A saved reference always reopens its own on-disk version.
            let journal = ProcessInfo.processInfo.environment["VOLUMI_TEST_JOURNAL"] == "1"
            let (initialize, _) = try start(binary, ["init"] + args + (journal ? ["--test-journal"] : []))
            try wait(initialize)
        }
        let (child, output) = try start(binary, ["serve", "--listen", address, "--parent-pid", String(getpid())] + args)
        do {
            let live: Address = try response(output, timeoutMS: 45_000)
            if let saved {
                guard live.endpoint == saved.endpoint && live.workspace == saved.workspace else { throw HelperError.identity }
            } else {
                let ref = DemoReference(id: id, endpoint: live.endpoint, workspace: live.workspace, created: Date())
                try JSONEncoder().encode(ref).write(to: manifest, options: .withoutOverwriting)
            }
            let (pair, code) = try start(binary, ["pair", "create"] + args)
            try wait(pair)
            let result: Pair = try response(code)
            demoDirectory = directory
            server = child
            return (live.endpoint, result.code)
        } catch {
            if child.isRunning { child.terminate() }
            throw error
        }
    }

    /// A removed drive cannot revoke its device. Restoring it clears all devices.
    func forgetDemoDevice() { activeDemoDevice = nil }
    /// Runs the bundled server's restore on one test drive, after its server stopped.
    func restoreDemo(_ reference: DemoReference) throws {
        let folder = try stateDirectory().appendingPathComponent("demo-" + reference.id.uuidString)
        let (process, _) = try start(helper("volumi-server"), ["restore", "--data-dir", folder.path])
        try wait(process)
    }

    func rememberDemoDevice(_ device: PairedDevice) throws {
        guard let directory = demoDirectory, server?.isRunning == true,
              device.device.range(of: "^[a-f0-9]{32}$", options: .regularExpression) != nil,
              try demoReference(directory.appendingPathExtension("json")).workspace == device.workspace
        else { throw HelperError.invalid }
        activeDemoDevice = device.device
    }

    func disconnect() throws {
        guard mounted == nil else { throw HelperError.busy }
        if let owned = localFirstOwner {
            // This device's token is the only one that can hand the drive back.
            let (release, _) = try start(helper("volumi-nfs"), [
                "--local-first", "--recover-only", "--release", "--server", owned.endpoint, "--workspace", owned.device.workspace,
                "--journal", try localFirstJournal(owned.device.workspace), "--parent-pid", String(getpid())
            ], input: owned.device.token)
            do { try wait(release, seconds: 45) } catch { throw HelperError.unsynced }
            try FileManager.default.removeItem(at: ownerFile(owned.device.workspace))
            localFirstOwner = nil
        }
        if let directory = demoDirectory, let device = activeDemoDevice {
            let (revoke, _) = try start(helper("volumi-server"),
                ["pair", "revoke", device, "--data-dir", directory.path])
            try wait(revoke)
            activeDemoDevice = nil
        }
        if let server, server.isRunning {
            server.terminate()
            try wait(server)
        }
        server = nil
        demoDirectory = nil
    }

    private func source(at path: String) throws -> String? {
        let (process, output) = try start(URL(fileURLWithPath: "/sbin/mount"), ["-t", mounted?.nfs == true ? "nfs" : "webdav"])
        try wait(process)
        let text = String(decoding: output.fileHandleForReading.readDataToEndOfFile(), as: UTF8.self)
        var matches = [String]()
        for line in text.split(separator: "\n") {
            if let range = line.range(of: " on " + path + " (") {
                matches.append(String(line[..<range.lowerBound]))
            }
        }
        guard matches.count <= 1 else { throw HelperError.identity }
        return matches.first
    }

    // Check the actual mount, including every path component. Never open
    // aliases, symlinks, executables or files in a nested mount as documents.
    func documentURL(root: String, relative: String) throws -> URL {
        let components = relative.dropFirst().split(separator: "/", omittingEmptySubsequences: false)
        guard mounted?.path == root, relative.hasPrefix("/"), !relative.utf8.contains(0),
              components.allSatisfy({ !$0.isEmpty && $0 != "." && $0 != ".." }),
              try mountHealth() else { throw HelperError.identity }
        let path = root + relative
        let fd = open(path, O_RDONLY | O_NONBLOCK | O_NOFOLLOW_ANY | O_CLOEXEC)
        guard fd >= 0 else { throw HelperError.identity }
        defer { close(fd) }
        var base = stat(), file = stat()
        let url = URL(fileURLWithPath: path, isDirectory: false)
        if CommandLine.arguments.contains("--check-installed") {
            guard lstat(root, &base) == 0, fstat(fd, &file) == 0 else { throw HelperError.invalid }
            print("Document check", String(file.st_mode, radix: 8), base.st_dev == file.st_dev,
                  try url.resourceValues(forKeys: [.isAliasFileKey]).isAliasFile as Any)
        }
        guard lstat(root, &base) == 0, fstat(fd, &file) == 0,
              base.st_dev == file.st_dev, file.st_mode & S_IFMT == S_IFREG,
              // macOS WebDAV fabricates 0700 even for a 0600 document.
              // For that transport check the remote mode in openDocument
              // and pass the URL only to an explicit document handler.
              (mounted?.nfs == false || file.st_mode & 0o111 == 0),
              try url.resourceValues(forKeys: [.isAliasFileKey]).isAliasFile == false,
              try mountHealth() else { throw HelperError.identity }
        return url
    }

    func folderPath(root: String, directory: String) throws -> String {
        guard let mounted, mounted.path.utf8.elementsEqual(root.utf8), try mountHealth(),
              let path = MountedFolder.path(root: root, directory: directory, source: mounted.source),
              try mountHealth() else { throw HelperError.notMounted }
        return path
    }

    func mountHealth() throws -> Bool {
        guard let mounted else { return false }
        guard let current = try source(at: mounted.path) else { return false }
        guard current.utf8.elementsEqual(mounted.source.utf8) else { throw HelperError.identity }
        return bridge?.isRunning == true
    }

    /// The system no longer lists our mount, for example after an eject in Finder.
    func detached() -> Bool {
        guard let mounted, let current = try? source(at: mounted.path) as String?? else { return false }
        return current == nil
    }

    // Use the mounted writer's path and journal, never a second API writer.
    // A failure after mkdirat can mean the folder already exists remotely.
    // Leave it in place for the caller to reconcile by listing the server.
    func createMountedFolder(root: String, directory: String, name: String) throws {
        guard let mounted, mounted.nfs, let remoteMount,
              mounted.path.utf8.elementsEqual(root.utf8),
              remoteMount.workspace == bridgeJournal?.workspace, nfsControl != nil,
              try mountHealth() else { throw HelperError.identity }
        guard try bridgeState() == "idle" else { throw HelperError.pending }

        func validLeaf(_ value: String) -> Bool {
            (1...255).contains(value.utf8.count) && value != "." && value != ".." &&
                !value.utf8.contains(0) && !value.utf8.contains(47)
        }
        guard validLeaf(name), directory.utf8.first == 47,
              directory.utf8.count <= 4096 else { throw DriveError.server("EINVAL") }
        // Split on the actual separator byte, including next to combining marks.
        let parts = directory.utf8.count == 1 ? [] :
            directory.utf8.dropFirst().split(separator: 47, omittingEmptySubsequences: false)
                .map { String(decoding: $0, as: UTF8.self) }
        guard parts.allSatisfy(validLeaf) else { throw DriveError.server("EINVAL") }

        func systemFailure() -> NSError { NSError(domain: NSPOSIXErrorDomain, code: Int(errno)) }
        let flags = O_RDONLY | O_DIRECTORY | O_NOFOLLOW_ANY | O_NONBLOCK | O_CLOEXEC
        var fd = open(root, flags)
        guard fd >= 0 else { throw systemFailure() }
        defer { close(fd) }
        var volume = statfs(), base = stat()
        guard fstatfs(fd, &volume) == 0, fstat(fd, &base) == 0 else { throw systemFailure() }
        let sourceMatches = withUnsafeBytes(of: volume.f_mntfromname) {
            $0.prefix(while: { $0 != 0 }).elementsEqual(mounted.source.utf8)
        }
        guard sourceMatches, volume.f_flags & UInt32(MNT_RDONLY) == 0 else { throw HelperError.identity }
        for part in parts {
            let child = openat(fd, part, flags)
            guard child >= 0 else { throw systemFailure() }
            close(fd)
            fd = child
            var info = stat()
            guard fstat(fd, &info) == 0 else { throw systemFailure() }
            guard info.st_dev == base.st_dev else { throw HelperError.identity }
        }
        guard try mountHealth() else { throw HelperError.identity }
        guard try bridgeState() == "idle" else { throw HelperError.pending }
        // mkdirat is exclusive. No existence precheck, replacement or retry.
        guard mkdirat(fd, name, 0o700) == 0 else { throw systemFailure() }
        var created = stat()
        guard fstatat(fd, name, &created, AT_SYMLINK_NOFOLLOW) == 0 else { throw systemFailure() }
        guard created.st_dev == base.st_dev, created.st_mode & S_IFMT == S_IFDIR,
              try mountHealth() else { throw HelperError.identity }
        guard try bridgeState() == "idle" else { throw HelperError.pending }
    }

    func selectBridgeJournal(for workspace: String) throws -> String {
        guard mounted == nil, bridge == nil else { throw HelperError.busy }
        let key = LocalCacheJournal.sha256Hex(Data(workspace.utf8))
        let path = try stateDirectory().appendingPathComponent("bridge-" + key).path
        bridgeJournal = (path, workspace)
        return try bridgeState()
    }

    func bridgeState() throws -> String { try bridgeReport().state }

    struct BridgeReport: Decodable {
        let state: String
        let id: String?
    }

    func bridgeReport() throws -> BridgeReport {
        guard let bridgeJournal else { throw HelperError.invalid }
        var info = stat()
        if lstat(bridgeJournal.path, &info) != 0 {
            guard errno == ENOENT, mounted == nil || localFirst != nil else { throw HelperError.location }
            return BridgeReport(state: "idle", id: nil)
        }
        let (child, output) = try start(helper("volumi-bridge"), [
            "--status", "--journal", bridgeJournal.path, "--workspace", bridgeJournal.workspace
        ])
        try wait(child)
        let status: BridgeReport = try response(output)
        guard ["idle", "pending", "conflict"].contains(status.state) else { throw HelperError.invalid }
        return status
    }

    private func launchBridge(endpoint: String, device: PairedDevice, leafPEM: String? = nil, retry: Bool = false) throws -> String {
        guard mounted == nil, bridge == nil else { throw HelperError.busy }
        let key = LocalCacheJournal.sha256Hex(Data(device.workspace.utf8))
        let journal = try stateDirectory().appendingPathComponent("bridge-" + key).path
        bridgeJournal = (journal, device.workspace)
        var arguments = ["--server", endpoint, "--workspace", device.workspace,
                         "--journal", journal, "--listen", "127.0.0.1:0", "--parent-pid", String(getpid())]
        if retry { arguments.append("--retry-pending") }
        var input = device.token
        if let leafPEM {
            guard !leafPEM.isEmpty, leafPEM.utf8.count <= 6144,
                  device.token.utf8.count == 64, device.token.allSatisfy({ $0.isASCII && $0.isHexDigit })
            else { throw HelperError.invalid }
            arguments.append("--test-tailnet-tls")
            input = Data(leafPEM.utf8).base64EncodedString() + "\n" + device.token
        }
        let (child, output) = try start(helper("volumi-bridge"), arguments, input: input)
        do {
            let result: [String: String] = try response(output)
            guard let url = result["url"], let key = result["control"], !key.isEmpty,
                  url.range(of: #"^http://127\.0\.0\.1:[0-9]+/[0-9a-f]{64}/$"#,
                            options: .regularExpression) != nil else { throw HelperError.invalid }
            control = key
            bridge = child
            return url
        } catch {
            if child.isRunning { child.terminate() }
            throw error
        }
    }

    func checkBridge(endpoint: String, device: PairedDevice, item: DriveEntry, bytes: Data) async throws {
        let source = try launchBridge(endpoint: endpoint, device: device)
        defer {
            if let bridge, bridge.isRunning { bridge.terminate() }
            bridge = nil
        }
        guard try await command("reconcile", source: source) == "idle",
              try await command("prepare-unmount", source: source) == "idle",
              try await command("resume", source: source) == "idle" else { throw HelperError.invalid }
        guard let base = URL(string: source) else { throw HelperError.invalid }
        let target = base.appendingPathComponent(String(item.path.dropFirst()))
        let session = LocalConnection.session()
        defer { session.invalidateAndCancel() }
        let (data, response) = try await session.data(from: target)
        guard (response as? HTTPURLResponse)?.statusCode == 200, data == bytes,
              try bridgeState() == "idle" else { throw HelperError.invalid }
    }

    private func verifyDemo(endpoint: String, device: PairedDevice) throws {
        guard let directory = demoDirectory, activeDemoDevice == device.device,
              server?.isRunning == true else { throw HelperError.identity }
        let reference = try demoReference(directory.appendingPathExtension("json"))
        guard reference.workspace == device.workspace, reference.endpoint == endpoint else { throw HelperError.identity }
    }

    // Require the saved, explicitly trusted identity as well as the public
    // certificate captured from the pinned discovery connection. The Go
    // helper rechecks the IP SAN, expiration and exact leaf at handshake.
    private func privateMount(endpoint: String, device: PairedDevice, leaf: String, name: String?) throws -> RemoteMount {
        try VolumiRemoteClient.validateEndpoint(endpoint)
        guard server == nil, demoDirectory == nil, activeDemoDevice == nil,
              endpoint.hasPrefix("https://100."), endpoint.hasSuffix(":47831"),
              leaf.utf8.count <= 6144,
              let saved = try storages().first(where: { $0.endpoint == endpoint && $0.workspace == device.workspace }),
              saved.workspace == device.workspace, let pin = saved.leafSHA256,
              name == nil || saved.name == name else { throw HelperError.mountTrust }
        try verifyPackage()
        let begin = "-----BEGIN CERTIFICATE-----\n", end = "\n-----END CERTIFICATE-----\n"
        guard leaf.hasPrefix(begin), leaf.hasSuffix(end), leaf.count > begin.count + end.count,
              let der = Data(base64Encoded: leaf.dropFirst(begin.count).dropLast(end.count)
                .replacingOccurrences(of: "\n", with: "")),
              der.count <= 4096, SecCertificateCreateWithData(nil, der as CFData) != nil,
              LocalCacheJournal.sha256Hex(der) == pin,
              leaf == begin + der.base64EncodedString(options: [.lineLength64Characters, .endLineWithLineFeed]) + end
        else { throw HelperError.mountTrust }
        return RemoteMount(endpoint: endpoint, workspace: device.workspace, device: device.device, pin: pin, leaf: leaf)
    }

    private func nfsInput(_ device: PairedDevice, remote: RemoteMount?, arguments: inout [String]) throws -> String {
        guard device.token.utf8.count == 64, device.token.utf8.allSatisfy({ (48...57).contains($0) || (97...102).contains($0) })
        else { throw HelperError.invalid }
        guard let remote else { return device.token }
        arguments.append("--test-tailnet-tls")
        return Data(remote.leaf.utf8).base64EncodedString() + "\n" + device.token
    }

    nonisolated static func validVolumeName(_ name: String) -> Bool {
        (1...60).contains(name.unicodeScalars.count) &&
            !name.hasPrefix(".") && !name.hasPrefix(" ") && !name.hasSuffix(" ") &&
            name.range(of: #"\A[\p{L}\p{N}\p{M} ._-]+\z"#, options: .regularExpression) != nil
    }

    private func newMountDirectory(name: String?) throws -> URL {
        if let name, !Self.validVolumeName(name) { throw HelperError.driveName }
        let parent = try stateDirectory().appendingPathComponent("nfs-" + UUID().uuidString)
        guard mkdir(parent.path, 0o700) == 0 else { throw HelperError.location }
        guard let name else { return parent }
        let fd = open(parent.path, O_RDONLY | O_DIRECTORY | O_NOFOLLOW_ANY | O_CLOEXEC)
        guard fd >= 0 else { throw HelperError.location }
        defer { close(fd) }
        var info = stat()
        let root = parent.appendingPathComponent(name, isDirectory: true)
        guard root.deletingLastPathComponent().path == parent.path, root.lastPathComponent == name,
              fstat(fd, &info) == 0, info.st_uid == getuid(), info.st_mode & 0o777 == 0o700,
              mkdirat(fd, name, 0o700) == 0, lstat(root.path, &info) == 0,
              info.st_uid == getuid(), info.st_mode & S_IFMT == S_IFDIR, info.st_mode & 0o777 == 0o700,
              root.resolvingSymlinksInPath().path == root.path else { throw HelperError.location }
        return root
    }

    func mountDeveloper(endpoint: String, device: PairedDevice, writable: Bool = false,
                        leafPEM: String? = nil, driveName: String? = nil) throws -> String {
        struct Export: Decodable { let source: String; let port: UInt16 }
        guard mounted == nil, bridge == nil, remoteMount == nil,
              let journal = bridgeJournal, journal.workspace == device.workspace,
              try bridgeState() == "idle" else { throw HelperError.busy }
        let remote: RemoteMount?
        if let leafPEM, let driveName {
            remote = try privateMount(endpoint: endpoint, device: device, leaf: leafPEM, name: driveName)
        } else {
            guard leafPEM == nil, driveName == nil else { throw HelperError.mountTrust }
            try verifyDemo(endpoint: endpoint, device: device)
            remote = nil
        }
        let root = try newMountDirectory(name: driveName)
        var arguments = [
            "--server", endpoint, "--workspace", device.workspace, "--journal", journal.path,
            "--parent-pid", String(getpid()), "--control"
        ] + (writable ? [] : ["--read-only"])
        if let driveName { arguments += ["--volume-name", driveName] }
        let input = try nfsInput(device, remote: remote, arguments: &arguments)
        let (child, output) = try start(helper("volumi-nfs"), arguments, input: input, keepInput: true)
        do {
            let export: Export = try response(output, timeoutMS: 35_000)
            let suffix = driveName.map { "/" + $0 } ?? ""
            guard export.source.utf8.count == 75 + suffix.utf8.count,
                  export.source.range(of: #"\A127\.0\.0\.1:/[0-9a-f]{64}"#, options: .regularExpression) != nil,
                  export.source.utf8.dropFirst(75).elementsEqual(suffix.utf8),
                  export.port > 1023, child.isRunning, try bridgeState() == "idle" else { throw HelperError.invalid }
            // Keep the read-only profile unchanged. Give queued compiler writes
            // a fixed retry interval without making the mount hard.
            // macOS queues 128 writes. Small ones keep the queue at 2 MiB, so a slow
            // link does not bring the last one near the time limit.
            let profile = writable ? "dumbtimer,retrans=4,timeo=60,rsize=65536,wsize=16384,rw" : "retrans=2,timeo=10,ro"
            let visibility = remote == nil ? "nobrowse," : ""
            let options = "vers=3,tcp,port=\(export.port),mountport=\(export.port),locallocks,\(visibility)nosuid,nodev,noexec,retrycnt=0,soft," + profile
            let (process, _) = try start(URL(fileURLWithPath: "/sbin/mount_nfs"),
                                         ["-o", options, export.source, root.path])
            bridge = child
            control = nil
            nfsOutput = output
            remoteMount = remote
            mounted = (export.source, root.path, true)
            do { try wait(process) }
            catch HelperError.failed {
                if try source(at: root.path) == nil {
                    mounted = nil
                    bridge = nil
                    throw HelperError.nfs
                }
                throw HelperError.identity
            }
            guard try mountHealth() else { throw HelperError.identity }
            return root.path
        } catch {
            // Retain ownership on an uncertain mount result, including timeout.
            if mounted != nil { throw HelperError.identity }
            remoteMount = nil
            nfsOutput = nil
            nfsControl = nil
            if child.isRunning { child.terminate() }
            if try earlierMount() { throw HelperError.previous }
            throw error
        }
    }

    // A helper outlives an app that died under a mount, and keeps the journal.
    func earlierMount() throws -> Bool {
        guard mounted == nil else { return false }
        let (process, output) = try start(URL(fileURLWithPath: "/sbin/mount"), ["-t", "nfs"])
        try wait(process)
        let table = String(decoding: output.fileHandleForReading.readDataToEndOfFile(), as: UTF8.self)
        return table.contains(" on " + (try stateDirectory()).path + "/nfs-")
    }

    func mount(endpoint: String, device: PairedDevice, leafPEM: String? = nil, retry: Bool = false) throws -> String {
        let root = try stateDirectory().appendingPathComponent("mount-" + UUID().uuidString)
        guard mkdir(root.path, 0o700) == 0 else { throw HelperError.location }
        let url = try launchBridge(endpoint: endpoint, device: device, leafPEM: leafPEM, retry: retry)
        do {
            let (process, _) = try start(URL(fileURLWithPath: "/sbin/mount_webdav"),
                                         ["-S", "-v", "Volumi", url, root.path])
            mounted = (url, root.path, false)
            try wait(process)
            guard try mountHealth() else { throw HelperError.identity }
            return root.path
        } catch {
            // A timed-out mount can still leave an attachment. Retain ownership.
            if mounted != nil { throw HelperError.identity }
            if let bridge, bridge.isRunning { bridge.terminate() }
            bridge = nil
            throw error
        }
    }

    private func command(_ action: String, source: String) async throws -> String {
        struct Report: Decodable { let state: String }
        guard let url = URL(string: source), let control, bridge?.isRunning == true else { throw HelperError.identity }
        let session = LocalConnection.session()
        defer { session.invalidateAndCancel() }
        var request = URLRequest(url: url)
        request.httpMethod = "POST"
        request.setValue(action, forHTTPHeaderField: "X-Volumi-Action")
        request.setValue(control, forHTTPHeaderField: "X-Volumi-Control")
        let (data, response) = try await session.data(for: request)
        guard let http = response as? HTTPURLResponse,
              http.statusCode == 200 || (http.statusCode == 409 && action != "prepare-unmount"),
              let report = try? JSONDecoder().decode(Report.self, from: data),
              ["idle", "pending", "conflict"].contains(report.state) else { throw HelperError.busy }
        return report.state
    }

    func retryUnmountedBridge(endpoint: String, device: PairedDevice, leafPEM: String? = nil) throws -> String {
        _ = try launchBridge(endpoint: endpoint, device: device, leafPEM: leafPEM, retry: true)
        defer {
            if let bridge, bridge.isRunning { bridge.terminate() }
            bridge = nil
            control = nil
        }
        return try bridgeState()
    }

    private func nfsSession(_ client: VolumiRemoteClient, leafPEM: String? = nil) throws -> (PairedDevice, RemoteMount?) {
        guard let device = client.identity, device.workspace == bridgeJournal?.workspace else { throw HelperError.identity }
        if let remoteMount {
            guard client.endpoint == remoteMount.endpoint, client.leafSHA256 == remoteMount.pin,
                  device.device == remoteMount.device, device.workspace == remoteMount.workspace,
                  leafPEM == nil || leafPEM == remoteMount.leaf else { throw HelperError.identity }
            return (device, remoteMount)
        }
        if let leafPEM, mounted == nil {
            let remote = try privateMount(endpoint: client.endpoint, device: device, leaf: leafPEM, name: nil)
            guard client.leafSHA256 == remote.pin else { throw HelperError.identity }
            return (device, remote)
        }
        guard client.leafSHA256 == nil, leafPEM == nil else { throw HelperError.identity }
        try verifyDemo(endpoint: client.endpoint, device: device)
        return (device, nil)
    }

    // The owned process and its private input pipe are retained until an
    // independent mount inventory proves that the exact path is detached.
    private func recoverDetached(_ client: VolumiRemoteClient, minimum: UInt64, retryID: String? = nil,
                                 retained: String? = nil, leafPEM: String? = nil) throws {
        let (device, remote) = try nfsSession(client, leafPEM: leafPEM)
        guard let journal = bridgeJournal else { throw HelperError.identity }
        if let mounted {
            guard mounted.nfs, try source(at: mounted.path) == nil else { throw HelperError.identity }
        } else if bridge != nil { throw HelperError.busy }
        if let bridge, bridge.isRunning {
            bridge.terminate()
            try wait(bridge)
        }
        nfsOutput = nil
        nfsControl = nil
        bridge = nil
        var args = ["--recover-only", "--server", client.endpoint, "--workspace", device.workspace,
                    "--journal", journal.path, "--parent-pid", String(getpid())]
        if let retained { args += ["--inspect-conflict", retained] }
        if let retryID { args += ["--retry-pending", retryID] }
        let input = try nfsInput(device, remote: remote, arguments: &args)
        let (child, output) = try start(helper("volumi-nfs"), args, input: input)
        try wait(child, seconds: 45)
        struct Evidence: Decodable { let revision: UInt64; let stable: Bool; let retained: String? }
        let result: Evidence = try response(output)
        guard result.stable, result.revision >= max(minimum, detachRevision),
              result.retained == retained, try matchesJournal(retained) else { throw DriveError.pending }
        if let mounted {
            guard try source(at: mounted.path) == nil else { throw HelperError.identity }
            detachRevision = result.revision
        }
    }

    func retryDemo(_ client: VolumiRemoteClient, minimum: UInt64, id: String, leafPEM: String? = nil) async throws {
        _ = try nfsSession(client, leafPEM: leafPEM)
        let report = try bridgeReport()
        guard report.state == "pending", report.id == id, id.utf8.count == 32,
              id.range(of: "^[0-9a-f]{32}$", options: .regularExpression) != nil else { throw DriveError.pending }
        if let mounted, try source(at: mounted.path) != nil {
            guard mounted.nfs, try mountHealth(), let nfsControl else { throw HelperError.identity }
            try nfsControl.write(contentsOf: Data(("retry-pending " + id + "\n").utf8))
            for _ in 0..<12 {
                try await Task.sleep(for: .milliseconds(250))
                let state = try bridgeReport()
                if state.state == "idle" { return }
                guard state.id == id else { throw DriveError.pending }
            }
            throw DriveError.pending
        }
        try recoverDetached(client, minimum: minimum, retryID: id, leafPEM: leafPEM)
    }

    func retryBridge() async throws -> String {
        guard let mounted, !mounted.nfs, try mountHealth() else { throw HelperError.identity }
        return try await command("retry-pending", source: mounted.source)
    }

    private func matchesJournal(_ retained: String?) throws -> Bool {
        let report = try bridgeReport()
        if let retained { return report.state == "conflict" && report.id == retained && retained.count == 32 }
        return report.state == "idle"
    }

    private func stableNFS(_ client: VolumiRemoteClient, minimum: UInt64, retained: String?) async throws -> UInt64 {
        _ = try nfsSession(client)
        guard bridge?.isRunning == true, try matchesJournal(retained) else { throw DriveError.pending }
        let revision = try await client.status().revision
        guard revision >= max(minimum, detachRevision) else { throw DriveError.server("ESTALE") }
        detachRevision = revision
        try await client.stable(revision: revision)
        guard try matchesJournal(retained) else { throw DriveError.pending }
        return revision
    }

    /// offline: the person accepted a detach without the server's check. The
    /// journal is kept and is verified before this drive can mount again.
    func unmount(client: VolumiRemoteClient, minimumRevision: UInt64, retained: String? = nil, offline: Bool = false) async throws {
        guard let mounted, mounted.nfs || !offline else { throw HelperError.identity }
        var verified = minimumRevision
        if let current = try source(at: mounted.path) {
            guard current.utf8.elementsEqual(mounted.source.utf8) else { throw HelperError.identity }
            do {
                if offline {
                } else if mounted.nfs {
                    // This snapshot cannot establish client writeback or stable storage.
                    verified = try await stableNFS(client, minimum: minimumRevision, retained: retained)
                } else {
                    _ = try await command("prepare-unmount", source: current)
                }
                guard try source(at: mounted.path)?.utf8.elementsEqual(current.utf8) == true else { throw HelperError.identity }
                let (process, _) = try start(URL(fileURLWithPath: "/sbin/umount"), [mounted.path])
                try wait(process, seconds: offline ? 60 : 15)
                guard try source(at: mounted.path) == nil else { throw HelperError.busy }
            } catch {
                if !mounted.nfs { _ = try? await command("resume", source: current) }
                throw error
            }
        }
        if offline {
            nfsOutput = nil
            nfsControl = nil
        } else if mounted.nfs {
            // Even after OS detach, retain ownership and the write fence until verified.
            try recoverDetached(client, minimum: verified, retained: retained)
            guard try source(at: mounted.path) == nil else { throw HelperError.identity }
        }
        if let bridge, bridge.isRunning {
            bridge.terminate()
            // Its journal stays locked until it exits.
            if offline { try? wait(bridge, seconds: 10) }
        }
        bridge = nil
        control = nil
        self.mounted = nil
        remoteMount = nil
        detachRevision = 0
    }
}

struct SavedStorage: Codable, Identifiable, Sendable {
    let name, endpoint: String
    var leafSHA256: String?
    var workspace: String?
    var reconnect: Bool?
    var id: String { endpoint + "#" + (workspace ?? "") }
    /// The Keychain account, the same as VolumiRemoteClient.cacheEndpoint.
    var login: String { endpoint + (leafSHA256.map { "#leaf-sha256=" + $0 } ?? "") }
}

extension LocalHelpers {
    func skippedWelcome() throws -> Bool {
        let url = try stateDirectory().appendingPathComponent("welcome-seen")
        return FileManager.default.fileExists(atPath: url.path)
    }
    func skipWelcome() throws {
        let url = try stateDirectory().appendingPathComponent("welcome-seen")
        if try !skippedWelcome() { try Data().write(to: url, options: .withoutOverwriting) }
    }

    private func profile(_ address:String) throws -> URL {
        let hash = LocalCacheJournal.sha256Hex(Data(address.utf8))
        return try stateDirectory().appendingPathComponent("storage-" + hash + ".json")
    }

    func saveStorage(_ entry:SavedStorage, renewed: Bool = false) throws {
        try VolumiRemoteClient.validateEndpoint(entry.endpoint)
        // A new workspace may reuse a private address. Never replace a
        // different workspace or update an existing certificate by address.
        let existing = try storages().filter { $0.endpoint == entry.endpoint }
        let legacy = try profile(entry.endpoint)
        let separate = try profile(entry.id)
        let url: URL
        if let prior = existing.first(where: { $0.id == entry.id }) {
            guard prior.leafSHA256 == entry.leafSHA256 || (renewed && entry.leafSHA256 != nil) else { throw HelperError.mountTrust }
            url = FileManager.default.fileExists(atPath: separate.path) ? separate : legacy
        } else {
            guard existing.isEmpty || (entry.workspace != nil && entry.leafSHA256 != nil) else { throw HelperError.mountTrust }
            url = separate
        }
        let bytes = try JSONEncoder().encode(entry)
        guard bytes.count <= 2048 else { throw HelperError.invalid }
        try bytes.write(to:url,options:.atomic)
        // The login for a replaced certificate is never used again.
        if let prior = existing.first(where: { $0.id == entry.id }), prior.login != entry.login,
           !existing.contains(where: { $0.id != entry.id && $0.login == prior.login }) { try DeviceStore.delete(endpoint: prior.login) }
    }

    /// Removes the address, name and login on this Mac. Cached files and journals stay,
    /// so nothing that was saved here is lost and pairing again reuses them.
    func forgetStorage(_ entry: SavedStorage) throws {
        guard mounted == nil, try !earlierMount() else { throw HelperError.previous }
        if let workspace = entry.workspace {
            guard try ownedDevice(workspace) == nil else { throw HelperError.unfinished }
            do { try requireRenewable(workspace) } catch HelperError.renewal { throw HelperError.unfinished }
        }
        let all = try storages()
        // Also without a profile, because its login can be saved when the profile was not.
        if let current = all.first(where: { $0.id == entry.id }), current.leafSHA256 != entry.leafSHA256 { throw HelperError.mountTrust }
        if !all.contains(where: { $0.id != entry.id && $0.login == entry.login }) { try DeviceStore.delete(endpoint: entry.login) }
        // The older file name can belong to another drive at the same address.
        for url in try Set([profile(entry.id), profile(entry.endpoint)]) where FileManager.default.fileExists(atPath: url.path) {
            if try JSONDecoder().decode(SavedStorage.self, from: Data(contentsOf: url)).id == entry.id {
                try FileManager.default.removeItem(at: url)
            }
        }
    }

    func storages() throws -> [SavedStorage] {
        let entries = try FileManager.default.contentsOfDirectory(at:stateDirectory(),includingPropertiesForKeys:nil)
        return try entries.filter { $0.lastPathComponent.hasPrefix("storage-") && $0.pathExtension == "json" }.map { url in
            let fd = open(url.path,O_RDONLY | O_NOFOLLOW_ANY | O_NONBLOCK | O_CLOEXEC)
            guard fd >= 0 else { throw HelperError.location }
            let handle=FileHandle(fileDescriptor:fd,closeOnDealloc:true)
            defer {try? handle.close()}
            var info=stat()
            guard fstat(fd,&info)==0, info.st_uid==getuid(), info.st_nlink==1,
                  info.st_mode & S_IFMT == S_IFREG, info.st_size <= 2048 else {throw HelperError.location}
            let item=try JSONDecoder().decode(SavedStorage.self,from:handle.read(upToCount:2048) ?? Data())
            try VolumiRemoteClient.validateEndpoint(item.endpoint)
            guard try [profile(item.endpoint), profile(item.id)].contains(url), (1...60).contains(item.name.count) else {throw HelperError.invalid}
            return item
        }.sorted{$0.name.localizedStandardCompare($1.name) == .orderedAscending}
    }
}
