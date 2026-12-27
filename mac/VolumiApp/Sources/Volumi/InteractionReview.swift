import AppKit

/// Exercise the real window without event taps, desktop capture, AX permissions,
/// stored endpoints or a mounted filesystem. ClickCheck sends only local events.
@MainActor
enum InteractionReview {
    private struct Failure: Error { let check: String }
    private static func require(_ ok: Bool, _ name: String) throws {
        guard ok else { throw Failure(check: name) }
        print("PASS", name)
    }

    static func capture(_ window: NSWindow, _ name: String, in output: URL) throws {
        // A Settings toolbar is a sibling of its SwiftUI content. Capturing
        // the content alone leaves a blank titlebar above the form.
        let settings = name.contains("settings-") || name.hasPrefix("appearance-")
        guard let view = settings ? window.contentView?.superview : window.contentView, window.isVisible,
              view.window === window,
              let image = view.bitmapImageRepForCachingDisplay(in: view.bounds) else {
            throw Failure(check: name)
        }
        view.effectiveAppearance.performAsCurrentDrawingAppearance {
            view.cacheDisplay(in: view.bounds, to: image)
        }
        guard let png = image.representation(using: .png, properties: [:]) else { throw HelperError.invalid }
        try png.write(to: output.appendingPathComponent(name + ".png"), options: .withoutOverwriting)
        print("Captured", name, view.bounds.size)
    }

    private static func focused(_ name: String, in window: NSWindow) -> Bool {
        guard let editor = window.firstResponder as? NSTextView,
              let root = window.contentView, let target = ClickCheck.find(name, in: root) else {
            if let responder = window.firstResponder { print("Focus unavailable", name, type(of: responder)) }
            return false
        }
        let fieldBounds = target.convert(target.bounds, to: nil)
        let editorBounds = editor.convert(editor.bounds, to: nil)
        print("Focus", name, fieldBounds, "editor", editorBounds, "key", window.isKeyWindow)
        return fieldBounds.intersects(editorBounds)
    }

    private static func waitUntil(_ name: String, _ check: () -> Bool) async throws {
        for _ in 0..<100 {
            if check() { return }
            try await Task.sleep(for: .milliseconds(100))
        }
        throw Failure(check: name)
    }

    // Observe this process's actual menu while its nested tracking loop runs.
    @MainActor private final class MenuProbe: NSObject {
        var titles: [String] = []
        var requested: String?
        var dispatched = false
        @objc func opened(_ note: Notification) {
            guard let menu = note.object as? NSMenu else { return }
            perform(#selector(close(_:)), with: menu, afterDelay: 0.16, inModes: [.eventTracking, .default])
        }
        @objc func close(_ menu: NSMenu) {
            titles = menu.items.map(\.title)
            menu.cancelTracking()
            if let requested, let index = menu.items.firstIndex(where: {
                ($0.title == requested || (requested == "New Folder" && $0.title == "New Folder…")) && $0.isEnabled
            }) {
                menu.performActionForItem(at: index)
                dispatched = true
            }
        }
    }

    private static func rowAction(in window: NSWindow, command: String, empty: Bool = false) async throws {
        func table(_ view: NSView) -> NSTableView? {
            if view.isHiddenOrHasHiddenAncestor { return nil }
            if let t = view as? NSTableView, t.numberOfRows == (empty ? 0 : 1) && t.numberOfColumns == 4 { return t }
            for child in view.subviews { if let t = table(child) { return t } }
            return nil
        }
        guard let root = window.contentView?.superview, let t = table(root), window.attachedSheet == nil else {
            throw Failure(check: empty ? "empty browser table" : "single browser row")
        }
        let rect = empty ? NSRect(x: t.visibleRect.minX, y: max(6, t.visibleRect.midY), width: 100, height: 22)
                         : t.frameOfCell(atColumn: 0, row: 0)
        let point = t.convert(NSPoint(x: rect.minX + 48, y: rect.midY), to: nil)
        guard t.visibleRect.intersects(rect), let hit = root.hitTest(root.convert(point, from: nil)) else {
            throw Failure(check: "table cell hit test")
        }
        print("Table row", rect, "window", point, "hit", String(describing: type(of: hit)).prefix(24), "selected", t.selectedRow)
        func send(_ right: Bool, count: Int) throws {
            func event(_ type: NSEvent.EventType) throws -> NSEvent {
                guard let event = NSEvent.mouseEvent(with: type, location: point, modifierFlags: [],
                    timestamp: ProcessInfo.processInfo.systemUptime, windowNumber: window.windowNumber,
                    context: nil, eventNumber: 1, clickCount: count, pressure: 1) else { throw HelperError.invalid }
                return event
            }
            let down = try event(right ? .rightMouseDown : .leftMouseDown)
            NSApp.postEvent(try event(right ? .rightMouseUp : .leftMouseUp), atStart: true)
            NSApp.sendEvent(down)
        }
        if command == "Open" && CommandLine.arguments.contains("--require-double-click") {
            try send(false, count: 1)
            try await Task.sleep(for: .milliseconds(120))
            try require(t.selectedRow == 0, "single-click selected row")
            try send(false, count: 2)
            try await Task.sleep(for: .milliseconds(750))
            try require(t.numberOfRows == 0, "double click navigated into empty folder")
            return
        }
        let probe = MenuProbe()
        defer { NotificationCenter.default.removeObserver(probe) }
        probe.requested = command
        NotificationCenter.default.addObserver(probe, selector: #selector(MenuProbe.opened(_:)),
                                               name: NSMenu.didBeginTrackingNotification, object: nil)
        try send(true, count: 1)
        try await Task.sleep(for: .milliseconds(750))
        print("Context menu", probe.titles)
        try require(probe.dispatched && !probe.titles.contains(where: { $0.hasPrefix("New Text File") }),
                    (empty ? "blank area " : "row ") + command + " menu action")
    }

    private enum FolderAction { case button, shortcut, blankMenu, rowMenu, rename }

    private static func edit(_ window: NSWindow, via action: FolderAction, name: String? = nil) async throws {
        switch action {
        case .button:
            try await ClickCheck.click("new", in: window)
        case .shortcut:
            NSApp.activate()
            window.makeKeyAndOrderFront(nil)
            try await Task.sleep(for: .milliseconds(350))
            print("Key window",window.isKeyWindow, Lifecycle.drive?.ready == true, Lifecycle.drive?.busy == true)
            guard let event = NSEvent.keyEvent(with: .keyDown, location: .zero, modifierFlags: [.command, .shift],
                timestamp: ProcessInfo.processInfo.systemUptime, windowNumber: window.windowNumber, context: nil,
                characters: "N", charactersIgnoringModifiers: "N", isARepeat: false, keyCode: 45) else {
                throw Failure(check: "Cmd+Shift+N event")
            }
            // Dispatch only in this process, even if the user has another app in front.
            for menu in NSApp.mainMenu?.items ?? [] {
                menu.submenu?.update()
                for item in menu.submenu?.items ?? [] where item.title == "New Folder" {
                    print("Shortcut", item.keyEquivalent, item.keyEquivalentModifierMask.rawValue, item.isEnabled)
                }
            }
            NSApp.sendEvent(event)
            try await Task.sleep(for: .milliseconds(650))
        case .blankMenu, .rowMenu:
            try await rowAction(in: window, command: "New Folder", empty: action == .blankMenu)
        case .rename:
            try await rowAction(in: window, command: "Rename…")
        }
        guard let sheet = window.attachedSheet, let root = sheet.contentView,
              ClickCheck.find("editContents", in: root) == nil else { throw Failure(check: "folder sheet via \(action)") }
        try require(focused("editName", in: sheet), "folder name focus via \(action)")
        guard let editor = sheet.firstResponder as? NSTextView else { throw Failure(check: "folder editor") }
        let initial = action == .rename ? "Draft" : "New Folder"
        try require(editor.string == initial, "folder name via \(action)")
        if action != .rename {
            try require(editor.selectedRange() == NSRange(location: 0, length: initial.utf16.count),
                        "default folder name selected via \(action)")
        } else { editor.selectAll(nil) }
        guard let name else {
            try await ClickCheck.click("editCancel", in: sheet)
            try require(window.attachedSheet == nil, "cancelled New Folder")
            return
        }
        editor.insertText(name, replacementRange: editor.selectedRange())
        try await Task.sleep(for: .milliseconds(240))
        try require(editor.string == name, "typed folder name via \(action)")
        try await ClickCheck.click("editSave", in: sheet)
        try require(window.attachedSheet == nil, "submitted " + name)
    }

    private static func files(_ window: NSWindow, _ model: DriveModel, _ output: URL) async throws {
        guard let client = model.engine?.client else { throw HelperError.invalid }
        func verify(_ paths: [String], _ revision: UInt64) async throws {
            try await waitUntil("save") { !model.busy }
            let page = try await client.list(model.directory)
            try require(model.ready && model.mountPath == nil && model.error == nil &&
                        model.revision == revision && model.journal?.confirmedRevision == revision &&
                        model.files.map(\.path).sorted() == paths && page.revision == revision &&
                        page.entries.map(\.path).sorted() == paths && page.entries.allSatisfy { $0.kind == "dir" },
                        "server directories " + paths.joined(separator: ", "))
        }
        try await edit(window, via: .button, name: "Review")
        try await verify(["/Review"], 1)
        try capture(window, "created-folder", in: output)
        try await rowAction(in: window, command: "Open")
        try require(model.directory == "/Review" && model.files.isEmpty, "opened folder")
        try await edit(window, via: .shortcut, name: "Draft")
        try await verify(["/Review/Draft"], 2)
        let inode = try await client.stat("/Review/Draft").inode
        try await edit(window, via: .rename, name: "Final")
        try await verify(["/Review/Final"], 3)
        let renamed = try await client.stat("/Review/Final")
        try require(inode == renamed.inode && model.files.first?.inode == inode, "rename retained server inode")
        try await rowAction(in: window, command: "Open")
        try require(model.directory == "/Review/Final" && model.files.isEmpty, "opened renamed folder")
        try await edit(window, via: .blankMenu, name: "Inside")
        try await verify(["/Review/Final/Inside"], 4)
        try await edit(window, via: .rowMenu, name: "Sibling")
        try await verify(["/Review/Final/Inside", "/Review/Final/Sibling"], 5)
        try capture(window, "folder", in: output)
        try await ClickCheck.click("rootBreadcrumb", in: window)
        try await verify(["/Review"], 5)
        try require(model.directory == "/" && model.backPaths.last == "/Review/Final", "root breadcrumb")
    }

    /// The visible table with this many rows, and ⌘A in it.
    private static func selectAll(_ count: Int, in window: NSWindow) async throws {
        func table(_ view: NSView) -> NSTableView? {
            if view.isHiddenOrHasHiddenAncestor { return nil }
            if let t = view as? NSTableView, t.numberOfRows == count, t.numberOfColumns == 4 { return t }
            return view.subviews.lazy.compactMap(table).first
        }
        guard let root = window.contentView, let t = table(root) else { throw Failure(check: "table with \(count) rows") }
        window.makeFirstResponder(t)
        t.selectAll(nil)
        try await Task.sleep(for: .milliseconds(400))
        try require(t.selectedRowIndexes.count == count, "selected all \(count) rows")
    }

    private static func press(_ title: String, in window: NSWindow) async throws {
        func button(_ view: NSView) -> NSButton? {
            if let b = view as? NSButton, b.title == title, !b.isHiddenOrHasHiddenAncestor { return b }
            return view.subviews.lazy.compactMap(button).first
        }
        guard let root = window.contentView, let b = button(root), b.isEnabled else { throw Failure(check: "button " + title) }
        b.performClick(nil)
        try await Task.sleep(for: .milliseconds(650))
    }

    private static func trash(_ window: NSWindow, _ model: DriveModel, _ output: URL) async throws {
        guard let client = model.engine?.client else { throw HelperError.invalid }
        try await model.navigate("/Review/Final")
        try await Task.sleep(for: .milliseconds(400))
        let before = model.files.map(\.inode).sorted(), start = model.revision
        try require(before.count == 2, "two items to trash")
        func server(_ inodes: [UInt64], _ changes: UInt64, _ name: String) async throws {
            try await waitUntil(name) { !model.busy && model.revision == start + changes }
            let page = try await client.list("/Review/Final")
            try require(model.error == nil && page.entries.map(\.inode).sorted() == inodes &&
                        model.files.map(\.inode).sorted() == inodes, name)
        }
        func toTrash() async throws {
            try await selectAll(2, in: window)
            try await ClickCheck.click("trash", in: window)
            guard let alert = window.attachedSheet else { throw Failure(check: "Trash confirmation") }
            try await press("Move to Trash", in: alert)
        }
        try await selectAll(2, in: window)
        try await ClickCheck.click("trash", in: window)
        guard let alert = window.attachedSheet else { throw Failure(check: "Trash confirmation") }
        try capture(alert, "trash-confirm", in: output)
        try await press("Cancel", in: alert)
        try await server(before, 0, "cancelled Trash changes nothing")
        try await toTrash()
        try await server([], 1, "two items in one Trash change")
        try await ClickCheck.click("undoTrash", in: window)
        try await server(before, 2, "Undo returns both items")
        try await toTrash()
        try await server([], 3, "trashed again")
        try await ClickCheck.click("showTrash", in: window)
        guard let list = window.attachedSheet else { throw Failure(check: "Trash window") }
        try await Task.sleep(for: .milliseconds(700))
        try await selectAll(2, in: list)
        try capture(list, "trash-list", in: output)
        try await ClickCheck.click("putBack", in: list)
        try await server(before, 4, "Put Back returns both items")
        try await ClickCheck.click("trashDone", in: list)
        try require(window.attachedSheet == nil && model.trashHistory.isEmpty, "Trash window closed")
    }

    private static func browser(_ window: NSWindow, _ model: DriveModel, _ size: String, output: URL) async throws {
        try capture(window, "browser-" + size, in: output)
        try await ClickCheck.click("search", in: window)
        try require(focused("search", in: window), size + " search field focused")
        try await edit(window, via: .button)
        try require(model.files.isEmpty && model.mountPath == nil && !model.busy && model.revision == 0 &&
                    model.ready && model.error == nil && window.attachedSheet == nil, size + " unchanged connected drive")
    }

    private static func settings(_ window: NSWindow, model: DriveModel, output: URL) async throws {
        let connected = model.engine != nil
        guard let app = NSApp.mainMenu?.items.first?.submenu,
              let index = app.items.firstIndex(where: { $0.keyEquivalent == "," && $0.keyEquivalentModifierMask.contains(.command) })
        else { throw Failure(check: "Settings command") }
        app.update()
        try require(app.items[index].isEnabled, "Settings menu command enabled")
        app.performActionForItem(at: index)
        try await Task.sleep(for: .milliseconds(750))
        guard let settings = NSApp.windows.first(where: {
            $0 !== window && $0.isVisible && $0.contentView.map { ClickCheck.find("settings", in: $0) != nil } == true
        }) else { throw Failure(check: "Settings window") }
        defer { if settings.isVisible { settings.performClose(nil) } }
        guard let root = settings.contentView else { throw HelperError.invalid }
        print("Settings toolbar", settings.toolbar?.visibleItems?.map(\.label) ?? [])
        let initial = settings.toolbar?.selectedItemIdentifier
        defer {
            if let initial, let item = settings.toolbar?.visibleItems?.first(where: { $0.itemIdentifier == initial }),
               settings.toolbar?.selectedItemIdentifier != initial, let action = item.action {
                NSApp.sendAction(action, to: item.target, from: item)
            }
        }
        for tab in ["General", "Storage", "Appearance", "Advanced", "Network"] {
            guard let item = settings.toolbar?.visibleItems?.first(where: { $0.label == tab }),
                  let action = item.action, item.isEnabled,
                  NSApp.sendAction(action, to: item.target, from: item) else {
                throw Failure(check: "Settings toolbar action " + tab)
            }
            try await Task.sleep(for: .milliseconds(550))
            try require(ClickCheck.find("settings" + tab, in: root)?.isHiddenOrHasHiddenAncestor == false,
                        "Settings " + tab)
            try capture(settings, (connected ? "connected-settings-" : "settings-") + tab, in: output)
            if tab == "Storage" || tab == "Advanced" {
                let control = tab == "Storage" ? "settingsResetBudget" : "settingsSummary"
                guard let marker = ClickCheck.find(control, in: root) else { throw Failure(check: control) }
                try require(!marker.bounds.isEmpty && marker.visibleRect.contains(marker.bounds.insetBy(dx: 1, dy: 1)),
                            tab + " bottom action visible")
            }
            if !connected && tab == "Advanced" {
                try await ClickCheck.click("settingsSummary", in: settings)
                guard let report = settings.attachedSheet else { throw Failure(check: "support summary") }
                try capture(report, "support-summary", in: output)
                try await ClickCheck.click("summaryDone", in: report)
                try require(settings.attachedSheet == nil, "support summary closed")
            }
            if !connected && tab == "Appearance" {
                let prefs = BrowserPreferences.shared
                let previous = prefs.appearance
                defer { prefs.appearance = previous }
                for style in [WindowAppearance.light, .dark, .system] {
                    try await ClickCheck.click("appearance" + style.rawValue, in: settings)
                    try require(prefs.appearance == style, "appearance " + style.rawValue)
                    if let requested = style.scheme {
                        let resolved = settings.effectiveAppearance.bestMatch(from: [.aqua, .darkAqua])
                        try require(resolved == (requested == .light ? .aqua : .darkAqua), "Settings window " + style.rawValue)
                        try capture(settings, "appearance-" + style.rawValue, in: output)
                    }
                }
            }
        }
        if connected {
            try await ClickCheck.click("settingsRefresh", in: settings)
            try await waitUntil("Settings refresh") { !model.busy }
            try require(model.ready && model.error == nil && model.revision == 5 &&
                        model.journal?.confirmedRevision == 5, "refreshed active test drive")
        } else {
            try require(!model.busy && settings.attachedSheet == nil, "Settings ready for pairing")
            try await ClickCheck.click("settingsAdd", in: settings)
            try await waitUntil("Settings Add Storage sheet") { window.attachedSheet != nil }
            guard let sheet = window.attachedSheet else { throw Failure(check: "Settings Add Storage") }
            try await ClickCheck.click("cancel", in: sheet)
            try require(window.attachedSheet == nil, "Settings Add Storage and cancel")
        }
        if let initial, let item = settings.toolbar?.visibleItems?.first(where: { $0.itemIdentifier == initial }),
           let action = item.action {
            NSApp.sendAction(action, to: item.target, from: item)
            try await Task.sleep(for: .milliseconds(450))
            try require(settings.toolbar?.selectedItemIdentifier == initial, "initial Settings tab restored")
        }
        settings.performClose(nil)
        try await Task.sleep(for: .milliseconds(500))
        try require(!settings.isVisible, "Settings opens and closes")
    }

    private static func answer(_ title: String, in window: NSWindow) async throws {
        try await waitUntil("question with " + title) { window.attachedSheet != nil }
        try await Task.sleep(for: .milliseconds(400))
        guard let alert = window.attachedSheet else { throw Failure(check: title) }
        try await press(title, in: alert)
    }
    private static func settled(_ name: String, _ model: DriveModel, seconds: Int = 150) async throws {
        try await Task.sleep(for: .milliseconds(200))
        for _ in 0..<(seconds * 10) where model.busy { try await Task.sleep(for: .milliseconds(100)) }
        try require(!model.busy, name)
    }
    /// The size makes the content, so the second run can check it.
    private static func content(_ n: Int) -> Data {
        var x = UInt64(n) &* 0x9E37_79B9_7F4A_7C15 | 1
        var words = [UInt64]()
        for _ in 0..<(n / 8) { x ^= x << 13; x ^= x >> 7; x ^= x << 17; words.append(x) }
        return words.withUnsafeBytes { Data($0) }
    }
    /// Never touch a mount on the main thread. Returns errno, or 0 once fsync said yes.
    private static func save(_ data: Data, _ path: String) -> Task<Int32, Never> {
        Task.detached {
            let fd = open(path, O_CREAT | O_EXCL | O_WRONLY, 0o600)
            guard fd >= 0 else { return errno }
            var at = 0, failed: Int32 = 0
            while at < data.count && failed == 0 {
                let n = data.withUnsafeBytes { write(fd, $0.baseAddress! + at, min(1 << 20, data.count - at)) }
                if n > 0 { at += n } else { failed = errno }
            }
            if fsync(fd) != 0 && failed == 0 { failed = errno }
            if close(fd) != 0 && failed == 0 { failed = errno }
            return failed
        }
    }
    private static let kept = 320_000, big = 40 << 20

    /// First run: save on this Mac while the server is silent, give up, fail to
    /// send, then end like a crash. All clicks go to the real controls.
    private static func retained(_ window: NSWindow, _ model: DriveModel, _ output: URL) async throws {
        try await model.connect(demo: true)
        try await Task.sleep(for: .milliseconds(500))
        try await ClickCheck.click("mount", in: window)
        try await answer("Save on this Mac first (experimental)", in: window)
        try await settled("mount", model)
        guard model.localFirstMount, model.error == nil, let path = model.mountPath else { throw Failure(check: "mount \(model.error ?? "")") }
        try require(await save(content(kept + 8), path + "/before").value == 0, "saved while connected")
        for _ in 0..<200 where model.localSync?.synced != true { try await Task.sleep(for: .milliseconds(100)) }
        try require(model.localSync?.synced == true && !model.needsAttention, "shown as synced")
        try capture(window, "recovery-1-synced", in: output)
        try await model.helpers.pauseDemoServer(true)
        for n in 0..<4 { try require(await save(content(kept + 16 * (n + 1)), path + "/kept\(n)").value == 0, "saved on this Mac \(n)") }
        for _ in 0..<600 where model.localSync?.state != "offline" { try await Task.sleep(for: .milliseconds(100)) }
        try require(model.needsAttention && model.transferSummary.contains("on this Mac only"), "offline: " + model.transferSummary)
        try capture(window, "recovery-2-offline", in: output)
        try await shot()
        // More than the journal holds, so the last programs have to wait.
        let programs = (0..<5).map { save(content(big + 8 * $0), path + "/big\($0)") }
        try await Task.sleep(for: .seconds(25))
        try await ClickCheck.click("stopWaiting", in: window)
        try await waitUntil("stop waiting question") { window.attachedSheet != nil }
        try await Task.sleep(for: .milliseconds(400))
        try await shot()
        if let alert = window.attachedSheet { try await press("Cancel", in: alert) }
        try require(model.localFirstMount && !model.busy, "Cancel keeps the drive mounted")
        try await ClickCheck.click("stopWaiting", in: window)
        try await answer("Stop waiting and unmount", in: window)
        try await settled("stop waiting", model)
        var told = [Int32]()
        for p in programs { told.append(await p.value) }
        print("Programs were told", told, model.error ?? "", model.notice ?? "")
        if model.hasMount { // a program was still closing its file
            try await ClickCheck.click("unmount", in: window)
            try await answer("Files closed, unmount normally", in: window)
            try await settled("unmount again", model)
        }
        try require(told.contains { $0 != 0 } && !model.hasMount && model.localFirstUnsynced, "unmounted, changes kept: " + model.transferSummary)
        try capture(window, "recovery-4-kept", in: output)
        try require(!model.ready && !model.canCreateFolder && model.quitBlock != nil &&
                    model.blockedReason(for: .disconnect) != nil, "other writers and disconnect are blocked")
        do { try await model.toggleMount(developer: true, writable: true); throw Failure(check: "a second writer mounted") }
        catch HelperError.unsynced { print("PASS second writer refused") }
        try await ClickCheck.click("finishSyncing", in: window)
        try await settled("send without a server", model)
        try require(model.localFirstUnsynced && model.error == HelperError.unsent.rawValue, "failed send keeps everything")
        try capture(window, "recovery-5-failed", in: output)
        try await shot()
        try JSONEncoder().encode(told).write(to: output.appendingPathComponent("told.json"), options: .withoutOverwriting)
        try await model.helpers.pauseDemoServer(false)
        print("Ends without sending, like a crash")
    }

    /// Second run on the same state folder.
    private static func restored(_ window: NSWindow, _ model: DriveModel, _ output: URL, told: [Int32]) async throws {
        await model.loadDemos()
        guard model.demos.count == 1 else { throw Failure(check: "one saved test drive") }
        try await model.connect(demo: true, resuming: model.demos[0])
        try await Task.sleep(for: .milliseconds(500))
        try require(model.localFirstUnsynced && model.needsAttention && !model.canCreateFolder, "reopened: " + model.transferSummary)
        try capture(window, "recovery-6-reopened", in: output)
        for n in 1...5 where model.localFirstUnsynced {
            if n == 1 { // the same action in the menu bar
                guard let panel = try await toggle(true) else { throw HelperError.invalid }
                try await shot()
                try await ClickCheck.click("menuFinishSyncing", in: panel)
            } else { try await ClickCheck.click("finishSyncing", in: window) }
            try await settled("send \(n)", model)
            print("Send", n, model.transferSummary, model.error ?? "")
        }
        try require(!model.localFirstUnsynced && model.error == nil && model.ready && !model.needsAttention, "everything on the server")
        try capture(window, "recovery-7-synced", in: output)
        guard let client = model.engine?.client else { throw HelperError.invalid }
        let entries = try await client.list("/").entries
        func exact(_ name: String, _ want: Data) async throws {
            guard let e = entries.first(where: { $0.path == "/" + name }), e.size == UInt64(want.count) else { throw Failure(check: name + " size") }
            for at in stride(from: 0, to: want.count, by: 1 << 20) {
                let n = min(1 << 20, want.count - at)
                guard try await client.read(e, offset: UInt64(at), length: n) == want.subdata(in: at..<at + n) else { throw Failure(check: name + " bytes") }
            }
            print("PASS exact", name, want.count)
        }
        try await exact("before", content(kept + 8))
        for n in 0..<4 { try await exact("kept\(n)", content(kept + 16 * (n + 1))) }
        for (n, code) in told.enumerated() where code == 0 { try await exact("big\(n)", content(big + 8 * n)) }
        try await ClickCheck.click("disconnect", in: window)
        try await settled("disconnect", model)
        try require(model.engine == nil && model.error == nil, "drive handed back and disconnected")
        await model.loadDemos()
        try await model.connect(demo: true, resuming: model.demos[0])
        try require(!model.localFirstUnsynced && model.ready, "clean after reopening")
        try await model.disconnect()
    }

    /// A strict mount, the real Finder, and every control of the mounted window.
    private static func finder(_ window: NSWindow, _ model: DriveModel, _ output: URL) async throws {
        func windows() -> Set<Int> {
            let all = CGWindowListCopyWindowInfo([.optionAll, .excludeDesktopElements], kCGNullWindowID) as? [[String: Any]] ?? []
            return Set(all.filter { $0[kCGWindowOwnerName as String] as? String == "Finder" && $0[kCGWindowLayer as String] as? Int == 0 &&
                ($0[kCGWindowAlpha as String] as? Double ?? 0) > 0 && $0[kCGWindowIsOnscreen as String] as? Bool == true }
                .compactMap { $0[kCGWindowNumber as String] as? Int })
        }
        try await model.connect(demo: true)
        try await Task.sleep(for: .milliseconds(500))
        try await ClickCheck.click("mount", in: window)
        try await answer("Enable experimental writes and mount", in: window)
        try await settled("mount", model)
        guard let path = model.mountPath, model.developerWritable, model.error == nil else { throw Failure(check: "mount \(model.error ?? "")") }
        try require(await save(content(kept), path + "/finder-file").value == 0, "strict save")
        try await model.refresh()
        try require(await Task.detached { (try? Data(contentsOf: URL(fileURLWithPath: path + "/finder-file"))) }.value == content(kept), "read back")
        for _ in 0..<50 where model.driveCache == nil { try await Task.sleep(for: .milliseconds(100)) }
        if let cache = model.driveCache { print("Cache meter", cache.used, "of", cache.limit) }
        try require((model.driveCache?.used ?? 0) > 0, "cache meter has a value")
        try capture(window, "finder-mounted", in: output)
        let before = windows()
        try await ClickCheck.click("finder", in: window)
        for _ in 0..<80 where windows().subtracting(before).isEmpty { try await Task.sleep(for: .milliseconds(100)) }
        let opened = windows().subtracting(before)
        print("Finder windows before", before.count, "new", opened.count)
        let shown = !opened.isEmpty
        try await Task.sleep(for: .seconds(2))
        try await ClickCheck.click("unmount", in: window)
        try await answer("Files closed, unmount normally", in: window)
        try await settled("unmount", model)
        try require(!model.hasMount && model.error == nil, "unmounted while Finder showed it")
        try await Task.sleep(for: .seconds(2))
        print("Finder windows left", windows().intersection(opened).count)
        try await ClickCheck.click("disconnect", in: window)
        try await settled("disconnect", model)
        try require(shown, "Open in Finder opened a real Finder window")
    }

    private static func all<T: NSView>(_ type: T.Type, _ view: NSView) -> [T] {
        (view as? T).map { [$0] } ?? view.subviews.flatMap { all(type, $0) }
    }
    private static func item() -> NSStatusBarButton? {
        NSApp.windows.lazy.compactMap { $0.contentView }.compactMap { all(NSStatusBarButton.self, $0).first }.first
    }
    private static func menu() -> NSWindow? {
        NSApp.windows.first { $0.isVisible && $0.contentView.map { ClickCheck.find("menuShow", in: $0) != nil } == true }
    }
    private static func toggle(_ open: Bool) async throws -> NSWindow? {
        // macOS draws the item in another process, so only a system press is
        // real. The script that started this check does it.
        guard item() != nil else { throw Failure(check: "menu bar item") }
        print("PRESS menu bar item"); fflush(nil)
        for _ in 0..<80 where (menu() != nil) != open { try await Task.sleep(for: .milliseconds(100)) }
        try await Task.sleep(for: .milliseconds(400))
        try require((menu() != nil) == open, open ? "menu opens" : "menu closes")
        return menu()
    }
    /// Real pixels. The offscreen captures leave out materials.
    private static func shot() async throws {
        print("SHOT"); fflush(nil)
        try await Task.sleep(for: .seconds(1.5))
    }

    /// Drag the real divider, use the real menu bar item, and quit from it.
    private static func shell(_ window: NSWindow, _ model: DriveModel, _ output: URL) async throws {
        let personal = NSHomeDirectory() + "/Library/Application Support/dev.volumi.local"
        func changed(_ path: String) -> Date? { (try? FileManager.default.attributesOfItem(atPath: path))?[.modificationDate] as? Date }
        let untouched = changed(personal), state = try await model.helpers.stateDirectory().path
        try require(AppChannel.development && Bundle.main.bundleIdentifier == "dev.volumi.local.development" &&
                    state.contains("/.local-build/ui-check-") && !state.hasPrefix(personal), "DEV identity and state folder")
        try await model.connect(demo: true)
        try await Task.sleep(for: .milliseconds(600))
        guard let content = window.contentView?.superview, let split = all(NSSplitView.self, content).first(where: { $0.isVertical }),
              let side = split.arrangedSubviews.first ?? split.subviews.first else { throw Failure(check: "split view") }
        func drag(_ by: CGFloat) async throws {
            let edge = side.convert(NSPoint(x: side.bounds.maxX - 2, y: side.bounds.midY), to: nil)
            func event(_ type: NSEvent.EventType, _ x: CGFloat) throws -> NSEvent {
                guard let e = NSEvent.mouseEvent(with: type, location: NSPoint(x: x, y: edge.y), modifierFlags: [],
                    timestamp: ProcessInfo.processInfo.systemUptime, windowNumber: window.windowNumber, context: nil,
                    eventNumber: 1, clickCount: 1, pressure: 1) else { throw HelperError.invalid }
                return e
            }
            for step in 1...8 { NSApp.postEvent(try event(.leftMouseDragged, edge.x + by * CGFloat(step) / 8), atStart: false) }
            NSApp.postEvent(try event(.leftMouseUp, edge.x + by), atStart: false)
            window.sendEvent(try event(.leftMouseDown, edge.x))
            try await Task.sleep(for: .milliseconds(700))
        }
        print("Sidebar collapsed at launch", split.isSubviewCollapsed(side), "toolbar", window.toolbar?.items.map(\.itemIdentifier.rawValue) ?? [],
              "menu", NSApp.mainMenu?.items.flatMap { $0.submenu?.items ?? [] }.map(\.title).filter { $0.contains("idebar") } ?? [])
        split.setPosition(240, ofDividerAt: 0) // an earlier run may have left it hidden
        try await Task.sleep(for: .milliseconds(400))
        let start = side.frame.width
        try await drag(40)
        let wide = side.frame.width
        try await drag(400)
        let widest = side.frame.width
        try await drag(-widest + 225)
        let narrow = side.frame.width
        print("Sidebar widths", start, wide, widest, narrow, "window", window.frame.width)
        try require(wide > start + 20 && widest <= 361 && widest >= wide && narrow >= 219 && narrow < start, "sidebar drags and stops at its limits")
        try capture(window, "sidebar-narrow", in: output)
        window.setContentSize(NSSize(width: 820, height: 530))
        try await Task.sleep(for: .milliseconds(500))
        print("Smallest window", window.frame.size, "sidebar", side.frame.width)
        try require(side.frame.width >= 219 && window.frame.width - side.frame.width >= 480, "both columns stay usable in the smallest window")
        window.setContentSize(NSSize(width: 960, height: 650))
        try await Task.sleep(for: .milliseconds(400))
        try await drag(-600)
        print("Dragged to the edge, hidden", split.isSubviewCollapsed(side), "menu", NSApp.mainMenu?.items.flatMap { $0.submenu?.items ?? [] }.map(\.title).filter { $0.contains("idebar") } ?? [])
        try capture(window, "sidebar-hidden", in: output)
        // The toolbar button, by a real click. It is the first control right of the window buttons.
        guard let frame = window.standardWindowButton(.zoomButton).map({ $0.convert($0.bounds, to: nil) }) else { throw HelperError.invalid }
        let at = NSPoint(x: frame.maxX + 32, y: frame.midY)
        for type in [NSEvent.EventType.leftMouseUp, .leftMouseDown] {
            guard let e = NSEvent.mouseEvent(with: type, location: at, modifierFlags: [], timestamp: ProcessInfo.processInfo.systemUptime,
                windowNumber: window.windowNumber, context: nil, eventNumber: 3, clickCount: 1, pressure: 1) else { throw HelperError.invalid }
            if type == .leftMouseUp { NSApp.postEvent(e, atStart: true) } else { window.sendEvent(e) }
        }
        try await Task.sleep(for: .milliseconds(900))
        print("Toolbar click at", at, content.hitTest(content.convert(at, from: nil)).map { String(describing: type(of: $0)) } ?? "nil", "hidden", split.isSubviewCollapsed(side), side.frame.width)
        try require(!split.isSubviewCollapsed(side), "the toolbar button brings a hidden sidebar back")

        guard var panel = try await toggle(true) else { throw HelperError.invalid }
        try capture(panel, "menu-connected", in: output)
        try await shot()
        try await ClickCheck.click("menuRefresh", in: panel)
        try await waitUntil("menu refresh") { !model.busy }
        try require(model.ready && model.error == nil, "menu refresh")
        if menu() != nil { _ = try await toggle(false) }
        window.performClose(nil)
        try await Task.sleep(for: .milliseconds(600))
        try require(!window.isVisible && model.ready, "closing the window keeps the drive connected")
        panel = try await toggle(true)!
        try await ClickCheck.click("menuShow", in: panel)
        try await waitUntil("window returns") { NSApp.windows.contains { $0.isVisible && $0.title == AppChannel.title } }
        print("PASS Show Volumi reopens the window")
        if menu() == nil { panel = try await toggle(true)! } else { panel = menu()! }
        try await ClickCheck.click("menuSettings", in: panel)
        try await waitUntil("settings") { NSApp.windows.contains { $0.isVisible && $0.contentView.map { ClickCheck.find("settings", in: $0) != nil } == true } }
        print("PASS Settings opens from the menu")
        if menu() == nil { panel = try await toggle(true)! } else { panel = menu()! }
        try await ClickCheck.click("disconnect", in: panel)
        try await settled("disconnect from the menu", model)
        try require(model.engine == nil && model.error == nil && changed(personal) == untouched, "disconnected, personal state folder unchanged")
        if menu() == nil { panel = try await toggle(true)! } else { panel = menu()! }
        print("Quit from the menu, the process must end by itself")
        fflush(nil)
        try await ClickCheck.click("menuQuit", in: panel)
        try await Task.sleep(for: .seconds(5))
        throw Failure(check: "Quit did not end the app")
    }

    static func run(output: URL) async throws {
        let bundle = Bundle.main.bundleURL
        let build = bundle.deletingLastPathComponent().resolvingSymlinksInPath()
        guard getuid() != 0, getuid() == geteuid(), CommandLine.arguments.contains("--check-interaction"),
              bundle.lastPathComponent.hasPrefix("Volumi-Development-"), build.lastPathComponent == ".local-build",
              output.deletingLastPathComponent().resolvingSymlinksInPath().path == build.path,
              output.lastPathComponent.hasPrefix("interactions-"), output.resolvingSymlinksInPath().path == output.path,
              try FileManager.default.contentsOfDirectory(atPath: output.path).isEmpty else { throw HelperError.location }
        print("Interaction captures", output.path)
        try await Task.sleep(for: .seconds(1))
        guard let window = NSApp.windows.first(where: { $0.isVisible && $0.title == AppChannel.title }),
              let model = Lifecycle.drive, model.engine == nil, model.saved.isEmpty, model.error == nil,
              model.mountPath == nil, !model.remember else { throw Failure(check: "fresh window") }
        window.setContentSize(NSSize(width: 960, height: 650))
        try await Task.sleep(for: .milliseconds(500))
        if let step = ["--recovery-first", "--recovery-second", "--finder-only", "--shell-only"].first(where: CommandLine.arguments.contains) {
            do {
                switch step {
                case "--recovery-first": try await retained(window, model, output)
                case "--recovery-second":
                    guard let path = ProcessInfo.processInfo.environment["VOLUMI_REVIEW_TOLD"] else { throw HelperError.invalid }
                    try await restored(window, model, output, told: JSONDecoder().decode([Int32].self, from: Data(contentsOf: URL(fileURLWithPath: path))))
                case "--shell-only": try await shell(window, model, output)
                default: try await finder(window, model, output)
                }
            } catch {
                print("Stopped with mount", model.mountPath ?? "none", "error", model.error ?? "none")
                try? await model.helpers.pauseDemoServer(false)
                if model.hasMount { try? await model.toggleMount(closedFiles: true) }
                throw error
            }
            return
        }
        if CommandLine.arguments.contains("--folders-only") {
            try await model.connect(demo: true)
            try await Task.sleep(for: .milliseconds(500))
            do { try await files(window, model, output) }
            catch { try await model.disconnect(); throw error }
            try await model.disconnect()
            return
        }
        try capture(window, "welcome", in: output)
        try await ClickCheck.click("setup", in: window)
        guard let guide = window.attachedSheet else { throw Failure(check: "Setup Guide") }
        try capture(guide, "setup-guide", in: output)
        for step in 2...5 {
            try await ClickCheck.click("setupNext", in: guide)
            try capture(guide, "setup-guide-\(step)", in: output)
        }
        try await ClickCheck.click("step2", in: guide)
        try await ClickCheck.click("setupBack", in: guide)
        try await ClickCheck.click("setupClose", in: guide)
        try require(window.attachedSheet == nil && model.engine == nil && model.welcome, "Setup Guide steps and Close")
        var failures: [String] = []
        func record(_ passed: Bool, _ name: String) {
            print(passed ? "PASS" : "FAIL", name)
            if !passed { failures.append(name) }
        }
        for source in ["sidebar", "empty", "menu"] {
            if source == "menu" {
                guard let menu = NSApp.mainMenu?.items.compactMap(\.submenu).first(where: {
                    $0.items.contains { $0.keyEquivalent == "n" && $0.title == "Add Storage" }
                }) else {
                    record(false, "File menu Add Storage")
                    continue
                }
                menu.update()
                guard let index = menu.items.firstIndex(where: { $0.title == "Add Storage" && $0.isEnabled }) else {
                    record(false, "File menu Add Storage enabled")
                    continue
                }
                menu.performActionForItem(at: index)
                try await Task.sleep(for: .milliseconds(700))
            } else {
                try await ClickCheck.click(source, in: window)
            }
            guard let sheet = window.attachedSheet else {
                record(false, source + " pairing sheet")
                continue
            }
            try capture(sheet, source + "-pairing", in: output)
            record(focused("address", in: sheet), source + " initial server address focus")
            try await ClickCheck.click("code", in: sheet)
            record(focused("code", in: sheet), source + " pairing code focus")
            try await ClickCheck.click("address", in: sheet)
            record(focused("address", in: sheet), source + " return focus")
            try await ClickCheck.click("cancel", in: sheet)
            try require(window.attachedSheet == nil && model.engine == nil, source + " cancel")
        }
        do { try await settings(window, model: model, output: output) }
        catch { record(false, "Settings \(error)") }
        try await ClickCheck.click("advanced", in: window)
        try await ClickCheck.click("testing", in: window)
        guard let sheet = window.attachedSheet, model.demos.isEmpty, model.error == nil else {
            throw Failure(check: "isolated test drive sheet")
        }
        try capture(sheet, "test-drives", in: output)
        do {
            try await ClickCheck.click("createDemo", in: sheet)
            try await waitUntil("test drive connection") { !model.busy && (model.ready || model.error != nil) }
            try require(model.demo && model.ready && model.error == nil && model.mountPath == nil &&
                        model.files.isEmpty && model.revision == 0, "fresh connected test drive")
            try await browser(window, model, "normal", output: output)
            let original = window.frame.width
            window.setContentSize(NSSize(width: 820, height: 530))
            try await Task.sleep(for: .milliseconds(500))
            try require(window.frame.width < original, "window resized")
            try await browser(window, model, "compact", output: output)
            try await files(window, model, output)
            do { try await settings(window, model: model, output: output) }
            catch { record(false, "Connected Settings \(error)") }
            do { try await trash(window, model, output) }
            catch { record(false, "Trash \(error)") }
            try await ClickCheck.click("disconnect", in: window)
            try await waitUntil("disconnect") { !model.busy && model.engine == nil }
            try require(model.state == "Disconnected" && model.error == nil, "disconnected from test drive")
            try capture(window, "disconnected", in: output)
            if !failures.isEmpty { throw Failure(check: failures.joined(separator: ", ")) }
        } catch {
            if model.demo && model.engine != nil && model.mountPath == nil && !model.busy {
                try await model.disconnect()
            }
            throw error
        }
    }
}
