import SwiftUI

// A non-interactive marker gives the smoke test actual layout coordinates.
// Mouse events are sent only to this process. No desktop or AX access.
private struct ClickMarker: NSViewRepresentable {
    let name: String
    final class Marker: NSView {
        override func hitTest(_ point: NSPoint) -> NSView? { nil }
    }
    func makeNSView(context: Context) -> Marker {
        let view = Marker()
        view.identifier = .init(name)
        return view
    }
    func updateNSView(_ nsView: Marker, context: Context) { nsView.identifier = .init(name) }
}

extension View {
    @ViewBuilder func clickTarget(_ name: String) -> some View {
        if ClickCheck.enabled || CommandLine.arguments.contains("--offscreen-only") { background(ClickMarker(name: name).allowsHitTesting(false)) }
        else { self }
    }
}

@MainActor enum ClickCheck {
    static let review = CommandLine.arguments.contains("--check-interaction")
    static let tailnet = CommandLine.arguments.contains("--check-tailnet")
    static let enabled = tailnet || review || CommandLine.arguments.contains("--check-add-storage")
    static func find(_ name: String, in view: NSView) -> NSView? {
        if view.identifier?.rawValue == name && view is ClickMarker.Marker { return view }
        for child in view.subviews {
            if let marker = find(name, in: child) { return marker }
        }
        return nil
    }
    static func click(_ name: String, in window: NSWindow, fraction: CGFloat = 0.5) async throws {
        guard window.isVisible, let content = window.contentView?.superview,
              let marker = find(name, in: content), !marker.isHiddenOrHasHiddenAncestor else {
            print("Missing target", name)
            throw HelperError.invalid
        }
        let frame = marker.convert(marker.bounds, to: nil)
        let point = NSPoint(x: frame.minX + frame.width * fraction, y: frame.midY)
        guard let hit = content.hitTest(content.convert(point, from: nil)) else { throw HelperError.invalid }
        print("Click", name, frame, "hit", type(of: hit), "key", window.isKeyWindow)
        func mouse(_ type: NSEvent.EventType) throws -> NSEvent {
            guard let event = NSEvent.mouseEvent(with: type, location: point, modifierFlags: [],
                timestamp: ProcessInfo.processInfo.systemUptime, windowNumber: window.windowNumber,
                context: nil, eventNumber: 1, clickCount: 1, pressure: 1) else { throw HelperError.invalid }
            return event
        }
        let down = try mouse(.leftMouseDown)
        NSApp.postEvent(try mouse(.leftMouseUp), atStart: true)
        if let button = hit as? NSButton {
            print("Button enabled", button.isEnabled, "window match", button.window === window)
            guard button.isEnabled || name == "connect", button.window === window else {throw HelperError.invalid}
        }
        // Dispatch into the exact owned window. NSApplication can route a
        // click to the former modal panel while a different app is active.
        window.sendEvent(down)
        try await Task.sleep(for: .milliseconds(650))
    }
    private static func enter(_ text: String, in name: String, sheet: NSWindow) throws {
        guard let view = sheet.contentView, let field = find(name, in: view),
              let editor = sheet.firstResponder as? NSTextView,
              editor.convert(editor.bounds, to: nil).intersects(field.convert(field.bounds, to: nil))
        else { print("Missing focus",name); throw HelperError.invalid }
        editor.insertText(text, replacementRange: NSRange(location: 0, length: editor.string.utf16.count))
    }

    private static func pair(_ model: DriveModel, in window: NSWindow) async throws {
        guard !model.remember, model.engine == nil,
              let menu = NSApp.mainMenu?.items.compactMap({ $0.submenu }).first(where: { $0.indexOfItem(withTitle: "Add Storage") >= 0 })
        else { print("Missing menu"); throw HelperError.invalid }
        menu.update()
        let index = menu.indexOfItem(withTitle: "Add Storage")
        guard menu.items[index].isEnabled else { throw HelperError.invalid }
        menu.performActionForItem(at: index)
        try await Task.sleep(for: .milliseconds(700))
        guard let sheet = window.attachedSheet else { print("Menu did not open sheet"); throw HelperError.invalid }
        print("PASS menu opens pairing")
        try await click("connect", in: sheet)
        guard window.attachedSheet === sheet, !model.busy, model.engine == nil else { throw HelperError.invalid }
        print("PASS empty form does not submit")
        let server = LocalHelpers()
        print("Synthetic backing root", try await server.stateDirectory().path)
        let (endpoint, code) = try await server.launchDemo(resuming: nil)
        do {
            guard endpoint.hasPrefix("http://127.0.0.1:"), !code.isEmpty else { throw HelperError.invalid }
            try enter(endpoint, in: "address", sheet: sheet)
            try await click("code", in: sheet)
            try enter(code, in: "code", sheet: sheet)
            try await Task.sleep(for: .milliseconds(250))
            try await click("connect", in: sheet)
            for _ in 0..<100 where model.busy { try await Task.sleep(for: .milliseconds(100)) }
            guard window.attachedSheet == nil, !model.busy, model.ready, !model.demo,
                  model.endpoint == endpoint, model.engine != nil, model.mountPath == nil, model.files.isEmpty,
                  model.revision == 0, model.error == nil, let device = model.engine?.client.identity
            else { print("Synthetic connection failed",model.state); throw HelperError.invalid }
            try await server.rememberDemoDevice(device)
            print("PASS address focus, code focus and real local pairing")
            try await click("disconnect", in: window)
            guard model.engine == nil, !model.busy, model.error == nil, model.saved.first?.endpoint == endpoint
            else { throw HelperError.invalid }
            try await click("saved", in: window)
            guard let savedSheet = window.attachedSheet else { throw HelperError.invalid }
            try await click("cancel", in: savedSheet)
            guard window.attachedSheet == nil else { throw HelperError.invalid }
            print("PASS disconnect, saved connection and cancel")
        } catch {
            if model.engine != nil && !model.busy { try? await model.disconnect() }
            try await server.disconnect()
            throw error
        }
        try await server.disconnect()
    }

    static func run() async {
        do {
            let bundle = Bundle.main.bundleURL
            guard getuid() != 0, geteuid() == getuid(), bundle.lastPathComponent.hasPrefix("Volumi-Development-"),
                  bundle.deletingLastPathComponent().resolvingSymlinksInPath().lastPathComponent == ".local-build" else { throw HelperError.location }
            try await Task.sleep(for: .seconds(1))
            guard let window = NSApp.windows.first(where: { $0.isVisible && $0.title == AppChannel.title }),
                  let model = Lifecycle.drive, model.engine == nil, model.saved.isEmpty else { throw HelperError.invalid }
            if tailnet {
                struct Inputs: Decodable {let pin,code,workspace:String}
                guard let raw=readLine(), raw.utf8.count<4096,
                      let check=try? JSONDecoder().decode(Inputs.self,from:Data(raw.utf8)),
                      !model.remember,model.welcome else {exit(21)}
                try await click("empty", in:window)
                guard let sheet=window.attachedSheet,let content=sheet.contentView else {exit(22)}
                let home = URL(fileURLWithPath: NSHomeDirectory(), isDirectory: true)
                guard home.lastPathComponent.hasPrefix("r76-pair-"), home.deletingLastPathComponent().path == bundle.deletingLastPathComponent().path else { exit(29) }
                for _ in 0..<70 where find("linuxPeer", in: content) == nil { try await Task.sleep(for: .milliseconds(100)) }
                guard find("linuxPeer", in: content) != nil, find("peer", in: content) == nil else { exit(30) }
                try await Task.sleep(for: .milliseconds(550))
                try InteractionReview.capture(sheet, "computer", in: home)
                try await click("linuxPeer", in: sheet)
                for _ in 0..<150 where find("peer",in:content)==nil {try await Task.sleep(for:.milliseconds(100))}
                guard find("peer",in:content) != nil else {exit(model.reviewFailure)}
                try await Task.sleep(for: .milliseconds(550))
                try InteractionReview.capture(sheet, "discovery", in: home)
                try await click("peer", in:sheet)
                guard model.reviewIdentity?.leafSHA256==check.pin,
                      model.reviewIdentity?.workspace==check.workspace,
                      model.reviewIdentity?.pairingAvailable==true else {exit(24)}
                try await click("code",in:sheet)
                if model.reviewIdentity?.shortPairing == true {
                    guard let canonical = PairingCode.submission(check.code, short: true) else { exit(32) }
                    let pasted = canonical.prefix(3).lowercased() + " " + canonical.suffix(3).lowercased()
                    try enter(pasted, in: "code", sheet: sheet)
                    try await Task.sleep(for: .milliseconds(180))
                    guard let editor = sheet.firstResponder as? NSTextView else { exit(33) }
                    editor.deleteBackward(nil)
                    try await Task.sleep(for: .milliseconds(180))
                    guard window.attachedSheet === sheet, !model.busy, model.engine == nil,
                          editor.string.utf16.count == 5 else { exit(34) }
                    editor.insertText(String(canonical.suffix(1)), replacementRange: NSRange(location: 5, length: 0))
                    try await Task.sleep(for: .milliseconds(180))
                    guard window.attachedSheet === sheet, !model.busy, model.engine == nil else { exit(35) }
                } else {
                    try enter(check.code,in:"code",sheet:sheet)
                }
                try await click("connect",in:sheet)
                guard window.attachedSheet===sheet,!model.busy,model.engine==nil else {exit(25)}
                try await click("trust",in:sheet,fraction:0.04)
                if model.reviewIdentity?.shortPairing == true {
                    guard let canonical = PairingCode.submission(check.code, short: true) else { exit(36) }
                    try await click("code", in: sheet)
                    try enter(String(canonical.prefix(5)), in: "code", sheet: sheet)
                    try await Task.sleep(for: .milliseconds(180))
                    try await click("connect", in: sheet)
                    guard window.attachedSheet === sheet, !model.busy, model.engine == nil else { exit(37) }
                    try await click("code", in: sheet)
                    try enter(canonical, in: "code", sheet: sheet)
                    try await Task.sleep(for: .milliseconds(350))
                    guard window.attachedSheet === sheet, !model.busy, model.engine == nil else { exit(38) }
                }
                try await click("connect",in:sheet)
                for _ in 0..<200 where model.busy {try await Task.sleep(for:.milliseconds(100))}
                guard let device=model.engine?.client.identity, device.workspace==check.workspace,
                     model.engine?.client.leafSHA256==check.pin,model.ready,!model.remember,
                     model.mountPath==nil,model.files.isEmpty else {exit(26)}
                try await model.refresh()
                try await click("disconnect",in:window)
                guard model.engine==nil,model.saved.first?.leafSHA256==check.pin,!model.welcome else {exit(27)}
                do { try await model.verifyReturningProfile(device:device,pin:check.pin) } catch { exit(28) }
                exit(0)
            }
            if review {
                let output = bundle.deletingLastPathComponent().appendingPathComponent("interactions-" + UUID().uuidString)
                guard mkdir(output.path, 0o700) == 0 else { throw HelperError.location }
                print("Review output", output.path)
                try await InteractionReview.run(output: output)
                exit(0)
            }
            guard model.welcome else { throw HelperError.invalid }
            try await click("setup",in:window)
            guard let help=window.attachedSheet else { throw HelperError.invalid }
            try await click("setupDone",in:help)
            try await click("later",in:window)
            await model.loadStorage()
            guard !model.welcome,model.saved.isEmpty else {throw HelperError.invalid}
            print("PASS fresh welcome, setup guide, skip and profile reload")
            var failed = false
            for source in ["sidebar","empty","toolbar","sidebar"] {
                try await click(source, in: window, fraction: source == "sidebar" ? 0.90 : 0.5)
                guard let sheet = window.attachedSheet else {
                    print("FAIL no attached sheet", source)
                    failed = true
                    continue
                }
                if let r = sheet.firstResponder { print("Pairing responder",type(of: r)) }
                try await click("cancel", in: sheet)
                guard window.attachedSheet == nil else { throw HelperError.busy }
                print("PASS",source,"and cancel")
            }
            try await click("advanced", in: window)
            try await click("testing", in: window)
            guard let tests = window.attachedSheet else { throw HelperError.invalid }
            try await click("testCancel", in: tests)
            guard window.attachedSheet == nil else { throw HelperError.invalid }
            print("PASS advanced test drives and cancel")
            guard !failed else {throw HelperError.invalid}
            try await pair(model, in: window)
            exit(0)
        } catch { print("FAIL click check",error); exit(1) }
    }
}
