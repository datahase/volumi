import AppKit
import SwiftUI

/// Development-only snapshots of the live dashboard. AppKit draws our own
/// content view, so no pixels from the desktop or other windows are read.
@MainActor
enum InterfaceCapture {
  static func liveMenu() async throws {
    let base = Bundle.main.bundleURL.deletingLastPathComponent().resolvingSymlinksInPath()
    guard base.lastPathComponent == ".local-build" else { throw HelperError.invalid }
    func findButton(_ view: NSView) -> NSStatusBarButton? {
      if let b = view as? NSStatusBarButton { return b }
      for child in view.subviews { if let b = findButton(child) { return b } }
      return nil
    }
    for window in NSApp.windows {
      guard window.isVisible, let content = window.contentView, let button = findButton(content),
            button.bounds.width >= 15, button.bounds.height > 0,
            let bitmap = button.bitmapImageRepForCachingDisplay(in: button.bounds) else { continue }
      button.cacheDisplay(in: button.bounds, to: bitmap)
      try verifyMark(bitmap, light: nil)
      guard let png = bitmap.representation(using: .png, properties: [:]) else { throw HelperError.invalid }
      let path = base.appendingPathComponent("live-menu-" + UUID().uuidString + ".png")
      try png.write(to: path, options: .withoutOverwriting)
      print("SwiftUI menu button", path.path, button.bounds.size, window.isVisible)
      guard let model = Lifecycle.drive, let quiet = button.image?.size.width,
            button.accessibilityTitle() == "Volumi" else { print("Menu label"); throw HelperError.invalid }
      model.error = "Synthetic"
      try await Task.sleep(for: .milliseconds(400))
      guard let alert = button.image, alert.isTemplate, alert.size.width > quiet + 10,
            button.accessibilityTitle() == "Volumi needs attention" else { print("Menu warning"); throw HelperError.invalid }
      guard let warned = button.bitmapImageRepForCachingDisplay(in: button.bounds) else { throw HelperError.invalid }
      button.cacheDisplay(in: button.bounds, to: warned)
      try verifyMark(warned, light: nil)
      try warned.representation(using: .png, properties: [:])?
        .write(to: path.deletingPathExtension().appendingPathExtension("warning.png"), options: .withoutOverwriting)
      model.error = nil
      try await Task.sleep(for: .milliseconds(400))
      guard button.image?.size.width == quiet else { print("Menu warning stays"); throw HelperError.invalid }
      print("PASS menu bar warning drawn, spoken and removed")
      let open = Lifecycle.showWindow
      defer { Lifecycle.showWindow = open }
      var shown = 0
      Lifecycle.showWindow = { shown += 1 }
      guard open != nil, button.cell?.accessibilityPerformPress() == true, shown == 1 else { print("Assistive press", shown); throw HelperError.invalid }
      print("PASS assistive press opens the window")
      return
    }
    throw HelperError.invalid
  }

  // Check actual ink bounds, template contrast and padding. Ignore partially
  // covered pixels so antialiasing does not choose the apparent foreground.
  private static func verifyMark(_ bitmap: NSBitmapImageRep, light: Bool?) throws {
    let scale = CGFloat(bitmap.pixelsWide) / bitmap.size.width
    var ink = 0, left = bitmap.pixelsWide, right = 0, top = bitmap.pixelsHigh, bottom = 0
    var brightness: CGFloat = 0
    for y in 0..<bitmap.pixelsHigh {
      for x in 0..<bitmap.pixelsWide {
        guard let pixel = bitmap.colorAt(x: x, y: y)?.usingColorSpace(.sRGB),
              pixel.alphaComponent >= 0.75 else { continue }
        ink += 1
        left = min(left, x)
        right = max(right, x)
        top = min(top, y)
        bottom = max(bottom, y)
        brightness += pixel.brightnessComponent
      }
    }
    guard CGFloat(ink) > 80 * scale * scale, left > 0, top > 0,
          right < bitmap.pixelsWide - 1, bottom < bitmap.pixelsHigh - 1,
          CGFloat(right-left+1) >= 18 * scale,
          CGFloat(bottom-top+1) >= 11 * scale else { throw HelperError.invalid }
    if let light {
      let mean = brightness / CGFloat(ink)
      guard light ? mean < 0.3 : mean > 0.7 else { throw HelperError.invalid }
    }
  }

  static func run() async throws {
    let bundle = Bundle.main.bundleURL
    let build = bundle.deletingLastPathComponent().resolvingSymlinksInPath()
    guard getuid() != 0, getuid() == geteuid(),
      bundle.lastPathComponent.hasPrefix("Volumi-Development-"),
      build.lastPathComponent == ".local-build",
      FileManager.default.fileExists(
        atPath: build.deletingLastPathComponent()
          .appendingPathComponent("mac/VolumiApp/Package.swift").path)
    else {
      throw HelperError.location
    }
    let output = build.appendingPathComponent("ui-" + UUID().uuidString, isDirectory: true)
    guard mkdir(output.path, 0o700) == 0 else { throw HelperError.location }
    print("Dashboard captures: " + output.path)

    let application = NSApplication.shared
    let offline = CommandLine.arguments.contains("--offscreen-only")
    if offline {
      guard application.setActivationPolicy(.prohibited) else { throw HelperError.location }
    }
    application.finishLaunching()
    guard DriveMark.original?.isValid == true, DriveMark.template?.isValid == true,
          DriveMark.resource("macOS-1024")?.isValid == true else { throw HelperError.invalid }
    try verifyTheme()
    if !offline { try await checkMenuIcon(output) }
    let profiles = LocalHelpers()
    let local = SavedStorage(name: "Test connection", endpoint: "http://127.0.0.1:9443")
    try await profiles.saveStorage(local)
    let saved = try await profiles.storages()
    guard saved.count == 1, saved.first?.endpoint == local.endpoint,
      saved.first?.name == local.name
    else { throw HelperError.invalid }
    let model = DriveModel()
    if offline && CommandLine.arguments.contains("--menu-only") {
      try await menuReview(model, output: output)
      return
    }
    try await snapshots(model, state: "empty", output: output)
    try await snapshots(model, state: "pairing", output: output)
    do {
      try await model.connect(demo: true)
      guard model.demo, model.files.isEmpty, model.remote?.revision == 0,
        model.mountPath == nil
      else { throw HelperError.identity }
      try await model.sample()
      guard model.files.count == 4, model.remote?.revision == 1 else { throw HelperError.invalid }
      guard let readme = model.files.first(where: { $0.path.hasSuffix("README.md") }) else {
        throw HelperError.invalid
      }
      try await model.inspect(readme)
      guard model.journal?.cleanBytes == 31 else { throw HelperError.invalid }
      model.preview = nil
      let path = model.directory
      let order = [KeyPathComparator(\BrowserRow.name, comparator: .localizedStandard)]
      let rows = BrowserRow.listing(model.files, query: "", order: order)
      guard rows.map(\.name) == ["app", "package.json", "README.md", "src"],
        BrowserRow.listing(model.files, query: "READme", order: order).map(\.name) == ["README.md"],
        rows.first?.type == .folder, let app = rows.first?.entry else { throw HelperError.invalid }
      let pinned = model.editLocation
      try await model.inspect(app)
      guard pinned != model.editLocation else { throw HelperError.invalid }
      guard model.directory == path + "/app", Set(model.files.map { ($0.path as NSString).lastPathComponent }) == ["layout.jsx", "page.jsx"] else { throw HelperError.invalid }
      try await model.travel(back: true)
      guard model.directory == path, model.files.count == 4 else { throw HelperError.invalid }
      try await model.travel(back: false)
      guard model.directory == path + "/app", model.files.count == 2 else { throw HelperError.invalid }
      try await model.navigate("/")
      guard model.forwardPaths.isEmpty, model.files.count == 1 else { throw HelperError.invalid }
      try await model.navigate(path)
      guard model.directory == path, model.files.count == 4 else { throw HelperError.invalid }
      print("PASS folder open, history, root, name sort, local search and folder type")
      if offline {
        // Keep the local server and its session. Render the installed
        // presentation without changing the development bundle identity.
        let original = model.demo
        model.demo = false
        model.driveName = "Home storage"
        defer { model.demo = original }
        for action in [DriveAction.mount, .finder, .unmount, .disconnect] {
          guard NSImage(systemSymbolName: action.symbol, accessibilityDescription: nil) != nil,
                (model.blockedReason(for: action) == nil) == (action == .mount || action == .disconnect)
          else { throw HelperError.invalid }
        }
        model.mountUnverified = true
        let blocked = [DriveAction.mount, .finder, .disconnect].allSatisfy { model.blockedReason(for: $0) != nil }
        let canRetryDetach = model.blockedReason(for: .unmount) == nil
        model.mountUnverified = false
        guard blocked && canRetryDetach else { throw HelperError.invalid }
        print("PASS drive symbols, connected actions and uncertain mount interlocks")
        let preferences = BrowserPreferences.shared
        let previous = preferences.iconView
        defer { preferences.iconView = previous }
        for icons in [false, true] {
          preferences.iconView = icons
          for layout in ["short", "normal", "tall", "wide"] {
            try await snapshots(model, state: layout, output: output)
          }
        }
        model.mountUnverified = true
        do {
          defer { model.mountUnverified = false }
          try await snapshots(model, state: "uncertain", output: output)
        }
        guard model.transferSummary == "No pending changes at last check." else { throw HelperError.invalid }
        for (status, prefix) in [("pending", "Save unconfirmed."), ("conflict", "Changes conflict."), ("unavailable", "Sync status unknown.")] {
          model.bridgeStatus = status
          guard model.transferSummary.hasPrefix(prefix), !model.ready,
                model.blockedReason(for: .mount) != nil, model.blockedReason(for: .disconnect) != nil else { throw HelperError.invalid }
        }
        model.bridgeStatus = "idle"
        print("PASS healthy status and simulated pending, conflict and unavailable states")
      }
      try await snapshots(model, state: "connected", output: output)
      try await snapshots(model, state: "accessible", output: output)
      let names = ["caf\u{e9}.txt", "cafe\u{301}.txt"]
      for (i, name) in names.enumerated() {
        try await model.edit("create", name: name, contents: "file-\(i)")
      }
      let matches = BrowserRow.listing(model.files, query: "caf", order: order)
      guard pinned != model.editLocation, matches.count == 2, Set(matches.map(\.id)).count == 2
      else { throw HelperError.invalid }
      for (i, name) in names.enumerated() {
        guard let row = matches.first(where: { $0.name.utf8.elementsEqual(name.utf8) }) else { throw HelperError.invalid }
        try await model.inspect(row.entry)
        guard model.preview == "file-\(i)" else { throw HelperError.invalid }
        model.preview = nil
      }
      print("PASS edit location changes and distinct UTF-8 selection and preview")
      try await model.edit("mkdir", name: ".folder", contents: "")
      try await model.edit("create", name: ".hidden.txt", contents: "synthetic")
      try await model.edit("create", name: "visible.hidden.txt", contents: "synthetic")
      let listed = model.files
      let hidden: Set<String> = [".folder", ".hidden.txt"]
      let all = Set(listed.map { ($0.path as NSString).lastPathComponent })
      let visible = BrowserRow.listing(listed, query: "", order: order)
      guard hidden.isSubset(of: all), visible.count == listed.count - 2,
            Set(visible.map(\.name)) == all.subtracting(hidden),
            BrowserRow.listing(listed, query: "HIDDEN", order: order).map(\.name) == ["visible.hidden.txt"],
            BrowserRow.listing(listed, query: ".folder", order: order).isEmpty,
            Set(BrowserRow.listing(listed, query: "hidden", order: order, showHidden: true).map(\.name))
              == [".hidden.txt", "visible.hidden.txt"],
            BrowserRow.listing(listed, query: "", order: order, showHidden: true).count == listed.count,
            let folder = BrowserRow.listing(listed, query: ".folder", order: order, showHidden: true).first,
            folder.entry.kind == "dir", model.files == listed else { throw HelperError.invalid }
      try await model.inspect(folder.entry)
      try await model.edit("mkdir", name: "Visible", contents: "")
      guard BrowserRow.listing(model.files, query: "", order: order).map(\.name) == ["Visible"]
      else { throw HelperError.invalid }
      print("PASS leading-dot names, folder search, opt-in visibility and visible children")
    } catch {
      if model.engine != nil { try await model.disconnect() }
      throw error
    }
    try await model.disconnect()
    guard model.engine == nil, model.mountPath == nil else { throw HelperError.busy }
    print("PASS dashboard, local pairing, sample, disconnect")
  }

  // The status item exists only in this capture process. Capture just its
  // AppKit button, never any other items, screen pixels or menu contents.
  private static func checkMenuIcon(_ output: URL) async throws {
    guard let url = Bundle.main.url(forResource: "Volumi-Portal-Mono", withExtension: "svg"),
          NSImage(contentsOf: url)?.isValid == true,
          DriveMark.menuIcon.isTemplate else { throw HelperError.invalid }
    let bar = NSStatusBar.system
    let item = bar.statusItem(withLength: NSStatusItem.variableLength)
    defer { bar.removeStatusItem(item) }
    guard let button = item.button else { throw HelperError.invalid }
    button.image = DriveMark.menuIcon
    try await Task.sleep(for: .milliseconds(500))
    guard item.isVisible, button.window != nil, button.bounds.width >= 21 else { throw HelperError.invalid }
    for (name, appearance) in [("system", nil), ("light", NSAppearance(named: .aqua)),
                               ("dark", NSAppearance(named: .darkAqua))] {
      button.appearance = appearance
      button.display()
      guard let bitmap = button.bitmapImageRepForCachingDisplay(in: button.bounds) else { throw HelperError.invalid }
      button.cacheDisplay(in: button.bounds, to: bitmap)
      guard let png = bitmap.representation(using: .png, properties: [:]) else { throw HelperError.invalid }
      try png.write(to: output.appendingPathComponent("menu-" + name + ".png"), options: .withoutOverwriting)
      guard appearance != nil else { continue }
      for scale in [1, 2] {
        guard let target = NSBitmapImageRep(bitmapDataPlanes: nil,
          pixelsWide: Int(button.bounds.width) * scale, pixelsHigh: Int(button.bounds.height) * scale,
          bitsPerSample: 8, samplesPerPixel: 4, hasAlpha: true, isPlanar: false,
          colorSpaceName: .deviceRGB, bytesPerRow: 0, bitsPerPixel: 0) else { throw HelperError.invalid }
        target.size = button.bounds.size
        button.cacheDisplay(in: button.bounds, to: target)
        try verifyMark(target, light: name == "light")
        guard let data = target.representation(using: .png, properties: [:]) else { throw HelperError.invalid }
        try data.write(to: output.appendingPathComponent("menu-\(name)-\(scale)x.png"), options: .withoutOverwriting)
      }
    }
    print("PASS live AppKit status button", button.bounds.size)
  }

  /// Test resolved foreground tokens against opaque system backgrounds.
  /// This does not assess composited materials or native interaction states.
  private static func verifyTheme() throws {
    func luminance(_ color: NSColor) throws -> Double {
      guard let rgb = color.usingColorSpace(.sRGB), rgb.alphaComponent == 1 else {
        throw HelperError.invalid
      }
      func linear(_ channel: CGFloat) -> Double {
        let v = Double(channel)
        return v <= 0.04045 ? v / 12.92 : pow((v + 0.055) / 1.055, 2.4)
      }
      return 0.2126 * linear(rgb.redComponent) + 0.7152 * linear(rgb.greenComponent)
        + 0.0722 * linear(rgb.blueComponent)
    }
    for name in [NSAppearance.Name.aqua, .darkAqua, .accessibilityHighContrastAqua,
                 .accessibilityHighContrastDarkAqua] {
      guard let appearance = NSAppearance(named: name) else { throw HelperError.invalid }
      let dark = name == .darkAqua || name == .accessibilityHighContrastDarkAqua
      let increased = name == .accessibilityHighContrastAqua || name == .accessibilityHighContrastDarkAqua
      let theme = DriveTheme(dark ? .dark : .light, increased ? .increased : .standard)
      var passed = false
      appearance.performAsCurrentDrawingAppearance {
        do {
          for background in [NSColor.windowBackgroundColor, .textBackgroundColor] {
            let base = try luminance(background)
            for (role, token, minimum) in [("olive", theme.symbol, 4.5),
                                           ("rust", theme.detail, 3.0)] {
              let ink = try luminance(NSColor(token))
              let ratio = (max(base, ink) + 0.05) / (min(base, ink) + 0.05)
              print("Contrast", name.rawValue, role, String(format: "%.2f", ratio))
              guard ratio >= minimum else { return }
            }
          }
          passed = true
        } catch { return }
      }
      guard passed else { throw HelperError.invalid }
    }
  }

  private static func snapshots(_ model: DriveModel, state: String, output: URL) async throws {
    let size = switch state {
    case "short": NSSize(width: 820, height: 530)
    case "tall": NSSize(width: 820, height: 860)
    case "wide": NSSize(width: 1240, height: 530)
    case "pairing": NSSize(width: 620, height: 580)
    default: NSSize(width: 960, height: 650)
    }
    let bounds = NSRect(origin: .zero, size: size)
    for scheme in [ColorScheme.light, .dark] {
      let dark = scheme == .dark
      let chrome = CommandLine.arguments.contains("--offscreen-only") && ["short", "normal", "wide", "tall", "uncertain"].contains(state)
      let window = NSWindow(
        contentRect: bounds, styleMask: chrome ? [.titled, .resizable, .closable] : [.borderless],
        backing: .buffered, defer: false)
      window.isReleasedWhenClosed = false
      window.isRestorable = false
      window.ignoresMouseEvents = true
      let accessible = state == "accessible"
      window.appearance = NSAppearance(named: accessible
        ? (dark ? .accessibilityHighContrastDarkAqua : .accessibilityHighContrastAqua)
        : (dark ? .darkAqua : .aqua))
      let content = Dashboard(model: model, capturePairing: state == "pairing", captureAccessible: accessible, captureInstalled: ["short","normal","tall","wide","uncertain"].contains(state))
      let root = content.frame(width: size.width, height: size.height)
          .background(Color(nsColor: .windowBackgroundColor))
          .environment(\.colorScheme, scheme)
      if chrome {
        window.toolbarStyle = .unified
        window.contentViewController = NSHostingController(rootView: root)
      } else {
        window.contentView = NSHostingView(rootView: root)
      }
      window.setContentSize(size)
      guard let host = window.contentView else { throw HelperError.invalid }
      window.setFrameOrigin(NSPoint(x: -32000, y: -32000))
      if !CommandLine.arguments.contains("--offscreen-only") { window.orderBack(nil) }
      defer {
        window.orderOut(nil)
        window.contentView = nil
        window.close()
      }
      // Allow SwiftUI tasks and native table layout to settle before drawing.
      try await Task.sleep(for: .milliseconds(650))
      host.layoutSubtreeIfNeeded()
      window.display()
      let canvas = chrome ? (host.superview ?? host) : host
      if chrome {
        guard !window.isVisible, !window.isKeyWindow, let toolbar = window.toolbar else { throw HelperError.invalid }
        let targets = model.hasMount ? ["refresh", "finder", "unmount"] : ["refresh", "mount", "disconnect"]
        var frames: [NSRect] = []
        for name in targets + ["browserView", "new", "search", "toolbarSettings"] {
          guard let marker = ClickCheck.find(name, in: canvas), !marker.isHiddenOrHasHiddenAncestor else {
            print("Missing offscreen target", name, toolbar.items.map(\.label))
            throw HelperError.invalid
          }
          let frame = marker.convert(marker.bounds, to: canvas)
          let center = NSPoint(x: frame.midX, y: frame.midY)
          guard frame.width >= 12, frame.height >= 12, canvas.bounds.contains(frame),
                !frames.contains(where: { $0.intersects(frame) }),
                let hit = canvas.hitTest(canvas.convert(center, to: canvas.superview)) else {
            print("Invalid target frame", name, frame, canvas.bounds)
            throw HelperError.invalid
          }
          frames.append(frame)
          print("Offscreen target", name, frame, type(of: hit))
        }
        print("PASS offscreen geometry", state, dark, BrowserPreferences.shared.iconView, canvas.bounds.size)
      }
      guard let bitmap = canvas.bitmapImageRepForCachingDisplay(in: canvas.bounds) else {
        throw HelperError.invalid
      }
      canvas.cacheDisplay(in: canvas.bounds, to: bitmap)
      guard let png = bitmap.representation(using: .png, properties: [:]) else {
        throw HelperError.invalid
      }
      let file = state + (BrowserPreferences.shared.iconView ? "-icons" : "") + (dark ? "-dark.png" : "-light.png")
      try png.write(to: output.appendingPathComponent(file), options: .withoutOverwriting)
    }
  }
}

extension InterfaceCapture {
  /// The watch changes nothing on screen while all is well or one answer is
  /// lost. An outage still warns, and the warning clears by itself.
  @MainActor private static func quietReview(_ model: DriveModel) async throws {
    @MainActor final class Screen {
      var changes = 0
      func track(_ model: DriveModel) {
        withObservationTracking {
          _ = (model.remote, model.files, model.journal, model.driveCache, model.bridgeStatus)
          _ = (model.needsAttention, model.transferSummary, model.state, model.subtitle, model.busy, model.notice)
        } onChange: { Task { @MainActor in self.changes += 1; self.track(model) } }
      }
    }
    let screen = Screen()
    screen.track(model)
    try await Task.sleep(for: .seconds(7)) // two watch rounds
    guard screen.changes == 0, !model.needsAttention else { print("Idle changes", screen.changes); throw HelperError.invalid }
    print("PASS idle watch changes nothing")
    do {
      // A request gives up after 5 s and is at most 3 s old here. The next
      // one starts 1 s later, so exactly one answer is lost after 6.5 s.
      try await model.helpers.pauseDemoServer(true)
      try await Task.sleep(for: .milliseconds(6500))
      guard screen.changes == 0, !model.needsAttention else { print("One lost answer", screen.changes, model.state); throw HelperError.invalid }
      print("PASS one lost answer stays quiet")
      for _ in 0..<80 where !model.needsAttention { try await Task.sleep(for: .milliseconds(100)) }
      guard model.needsAttention, model.state == "Offline" else { throw HelperError.invalid }
      print("PASS an outage warns")
      try await model.helpers.pauseDemoServer(false)
    } catch { try? await model.helpers.pauseDemoServer(false); throw error }
    for _ in 0..<100 where model.needsAttention { try await Task.sleep(for: .milliseconds(100)) }
    guard !model.needsAttention, model.state == "Connected" else { throw HelperError.invalid }
    print("PASS the warning clears by itself")
  }

  /// What a hidden view says and offers, as an assistive tool reads it.
  @MainActor private static func spoken(_ view: some View, press: String? = nil) async throws -> [(role: NSAccessibility.Role, text: String)] {
    let host = NSHostingView(rootView: view)
    let window = NSWindow(contentRect: NSRect(x: -32000, y: -32000, width: 960, height: 650), styleMask: .borderless, backing: .buffered, defer: false)
    window.isReleasedWhenClosed = false
    window.isRestorable = false
    window.contentView = host
    defer { window.contentView = nil; window.close() }
    NSApp.accessibilitySetValue(true, forAttribute: .init(rawValue: "AXEnhancedUserInterface"))
    try await Task.sleep(for: .milliseconds(300))
    host.layoutSubtreeIfNeeded()
    guard !window.isVisible else { throw HelperError.invalid }
    var found: [(role: NSAccessibility.Role, text: String)] = []
    var pressed = press == nil
    func walk(_ element: AnyObject) {
      // SwiftUI's elements answer the methods without declaring the protocol.
      let read = NSSelectorFromString("accessibilityValue")
      let value = element.responds(to: read) ? element.perform(read)?.takeUnretainedValue() : nil
      let texts = [element.accessibilityLabel?() ?? nil, element.accessibilityTitle?() ?? nil,
                   value as? String ?? (value as? NSAttributedString)?.string].compactMap { $0 }.filter { !$0.isEmpty }
      if let role = element.accessibilityRole?() ?? nil {
        for text in Set(texts) { found.append((role, text)) }
        if role == .button, !pressed, texts.contains(press!) { pressed = element.accessibilityPerformPress?() ?? false }
      }
      for child in (element.accessibilityChildren?() ?? nil) ?? [] { walk(child as AnyObject) }
    }
    walk(host)
    guard pressed else { print("Not pressed", press ?? "", found); throw HelperError.invalid }
    try await Task.sleep(for: .milliseconds(100))
    return found
  }

  /// The defects of the signed session, without a mount, a click or a visible window.
  @MainActor private static func warningReview(_ model: DriveModel, output: URL) async throws {
    var failures = 0
    func check(_ passed: Bool, _ name: String) {
      print(passed ? "PASS" : "FAIL", name)
      if !passed { failures += 1; print("Read", read) }
    }
    var read: [String] = []
    func has(_ says: [String], _ text: String) -> Bool { says.contains { $0.contains(text) } }
    func screen() async throws -> [String] {
      read = try await spoken(Dashboard(model: model, captureInstalled: true)).map { $0.role.rawValue + ":" + $0.text }
      return read.map { String($0.split(separator: ":", maxSplits: 1)[1]) }
    }
    let recheck = "Recheck storage", warning = "Checking storage cannot undo a failed write."
    model.stopMonitoring()
    model.demo = false
    defer {
      model.mountPath = nil; model.developerMount = false; model.developerWritable = false
      model.bridgeStatus = "idle"; model.mountProblem = nil; model.error = nil; model.demo = true
      model.startMonitoring()
    }
    model.mountPath = "/synthetic-display-only"
    model.developerMount = true
    model.developerWritable = true
    // Many saves in a row, one fault, and a save that recovers.
    for state in ["idle", "sending", "sending", "idle", "sending", "pending", "sending", "conflict", "unavailable", "idle"] {
      model.bridgeStatus = state
      let says = try await screen(), fault = !["idle", "sending"].contains(state)
      check(has(says, recheck) == fault && has(says, warning) == fault && has(says, "Needs attention") == fault, "storage warning in state " + state)
    }

    model.mountPath = nil
    model.developerMount = false
    let problem = "Synthetic mount problem."
    func count(_ says: [String]) -> Int { says.filter { $0.contains(problem) }.count }
    model.mountProblem = problem
    model.error = problem
    var says = try await screen()
    check(count(says) == 1 && has(says, "Mount failed. " + problem), "one message for a failed mount")
    model.error = "Synthetic other error."
    says = try await screen()
    check(count(says) == 1 && has(says, "Synthetic other error."), "another error is still shown")
    model.error = nil // the first Dismiss in the signed app
    says = try await screen()
    let menu = try await spoken(DriveMenu(model: model)).map(\.text)
    check(model.needsAttention && has(says, "Needs attention") && has(menu, "Needs attention"), "icon, sidebar and menu agree on a failed mount")
    model.error = problem
    _ = try await spoken(Dashboard(model: model, captureInstalled: true), press: "Dismiss")
    says = try await screen()
    let after = try await spoken(DriveMenu(model: model)).map(\.text)
    check(model.error == nil && !model.needsAttention && count(says) == 0 && !has(says, "Needs attention") && !has(after, "Needs attention"), "Dismiss clears a failed mount everywhere")

    let request = Dashboard.EditRequest(location: model.editLocation, kind: "mkdir", target: nil, initialName: "New Folder")
    let field = try await spoken(Dashboard.NameSheet(model: model, request: request, name: request.initialName)).filter { $0.role == .textField }.map(\.text)
    check(field.contains("Name"), "the name field has a spoken name")

    // First run: what macOS may ask, without a claim about what it answered.
    let notes = try await spoken(PermissionHelp()).map(\.text)
    let guide = try await spoken(SetupHelp()).map(\.text)
    check(["no Full Disk Access, no Accessibility access and no administrator password", "Privacy & Security > Local Network",
           "Volumi can't see this setting", "only if you turn on Save this login in Keychain", "usually don't need this", "Done"].allSatisfy { has(notes, $0) }
          , "permission guidance is complete and spoken")
    check(guide.filter { $0.hasPrefix("Step ") }.count == 5 && ["Setup Guide", "Close", "Next", "Connect both computers."].allSatisfy { has(guide, $0) }, "the Setup Guide speaks its steps")
    for step in [SetupHelp.Step.install, .create] {
      let says = try await spoken(SetupHelp(step: step)).map(\.text)
      for item in ServerSetup.commands where (item.id == "copySetup") == (step == .create) {
        check(says.contains(item.command) && says.contains("Copy: " + item.title), "copyable command " + item.command)
        let board = NSPasteboard.general, kept = board.string(forType: .string)
        defer { board.clearContents(); if let kept { board.setString(kept, forType: .string) } }
        _ = try await spoken(SetupHelp(step: step), press: "Copy: " + item.title)
        check(board.string(forType: .string) == item.command, "exact text copied for " + item.title)
      }
    }
    let kind = SavedStorage(name: "Home storage", endpoint: "https://100.64.0.9:47831", leafSHA256: String(repeating: "a", count: 64), workspace: String(repeating: "b", count: 32))
    let forget = try await spoken(ForgetVolume(model: DriveModel(), entry: kind))
    check(["Files remain on the server", "Also remove this volume from the server", "Connect to this volume first", "Cancel", "Forget Volume"].allSatisfy { has(forget.map(\.text), $0) }
          && !has(forget.map(\.text), "Type the volume name"), "forgetting starts with this Mac only")
    let idle = DriveModel()
    try await idle.helpers.saveStorage(kind)
    let list = try await spoken(Dashboard(model: idle, captureInstalled: true)).map(\.text)
    check(has(list, "Forget Home storage…") && list.filter { $0 == "Add Storage" }.count == 2 && !has(list, "Show Setup Kit"), "saved row, forget action and two Add Storage buttons")
    do {
      var chosen = 0
      let host = NSHostingView(rootView: SidebarAction(title: "Row", symbol: "", menu: ("Forget Volume…", { chosen += 1 })) {})
      host.frame.size = NSSize(width: 200, height: 30)
      host.layoutSubtreeIfNeeded()
      func row(_ view: NSView) -> NSButton? { view as? SidebarAction.Row ?? view.subviews.lazy.compactMap(row).first }
      let menu = row(host)?.menu
      check(menu?.items.map(\.title) == ["Forget Volume…"], "right-click menu of a saved row")
      menu?.performActionForItem(at: 0)
      check(chosen == 1, "right-click menu opens the confirmation once")
    }
    @MainActor func picture(_ name: String, _ view: some View, dark: Bool, accessible: Bool = false) async throws {
      let host = NSHostingView(rootView: view.background(Color(nsColor: .windowBackgroundColor)).environment(\.colorScheme, dark ? .dark : .light))
      host.appearance = NSAppearance(named: dark ? .darkAqua : .aqua)
      host.frame.size = host.fittingSize
      let window = NSWindow(contentRect: host.frame, styleMask: .borderless, backing: .buffered, defer: false)
      window.isReleasedWhenClosed = false
      window.contentView = host
      defer { window.contentView = nil; window.close() }
      try await Task.sleep(for: .milliseconds(250))
      guard let bitmap = host.bitmapImageRepForCachingDisplay(in: host.bounds) else { throw HelperError.invalid }
      host.cacheDisplay(in: host.bounds, to: bitmap)
      try bitmap.representation(using: .png, properties: [:])?
        .write(to: output.appendingPathComponent(name + (dark ? "-dark.png" : "-light.png")), options: .withoutOverwriting)
      print("Picture", name, dark, host.frame.size)
    }
    for dark in [false, true] {
      for step in SetupHelp.Step.allCases { try await picture("guide-\(step.rawValue + 1)", SetupHelp(step: step), dark: dark) }
      try await picture("forget", ForgetVolume(model: DriveModel(), entry: kind), dark: dark)
      if let entry = model.connectedEntry { try await picture("forget-server", ForgetVolume(model: model, entry: entry, alsoRemove: true), dark: dark) }
      try await picture("saved-narrow", Dashboard(model: idle, captureInstalled: true).frame(width: 820, height: 530), dark: dark)
    }
    check(Bundle.main.object(forInfoDictionaryKey: "NSLocalNetworkUsageDescription") as? String != nil
          && HelperError.localNetwork.rawValue.contains("Local Network")
          && Discovery.mayNeedLocalNetwork("https://192.168.1.10:9443") && !Discovery.mayNeedLocalNetwork("https://100.64.0.2:47831"),
          "local network text, only for an address outside Tailscale")
    for dark in [false, true] {
      let host = NSHostingView(rootView: PermissionHelp().background(Color(nsColor: .windowBackgroundColor)).environment(\.colorScheme, dark ? .dark : .light))
      host.appearance = NSAppearance(named: dark ? .darkAqua : .aqua)
      host.frame.size = host.fittingSize
      let window = NSWindow(contentRect: host.frame, styleMask: .borderless, backing: .buffered, defer: false)
      window.isReleasedWhenClosed = false
      window.contentView = host
      defer { window.contentView = nil; window.close() }
      try await Task.sleep(for: .milliseconds(200))
      guard let bitmap = host.bitmapImageRepForCachingDisplay(in: host.bounds) else { throw HelperError.invalid }
      host.cacheDisplay(in: host.bounds, to: bitmap)
      try bitmap.representation(using: .png, properties: [:])?
        .write(to: output.appendingPathComponent(dark ? "permissions-dark.png" : "permissions-light.png"), options: .withoutOverwriting)
    }

    let close = Lifecycle.closeMenu
    defer { Lifecycle.closeMenu = close }
    var closed = 0
    Lifecycle.closeMenu = { closed += 1 }
    _ = try await spoken(DriveMenu(model: model), press: "Show Volumi")
    check(closed == 1, "Show Volumi closes the menu")
    let item = NSStatusBar.system.statusItem(withLength: 0)
    defer { NSStatusBar.system.removeStatusItem(item) }
    check(Lifecycle.menuItem === item, "the menu bar item is found")
    guard failures == 0 else { print("Defects", failures); throw HelperError.invalid }
  }

  @MainActor private static func menuReview(_ model: DriveModel, output: URL) async throws {
    guard NSApp.activationPolicy() == .prohibited, AppChannel.development else { throw HelperError.invalid }
    func render(_ name: String) async throws {
      for dark in [false, true] {
        let host = NSHostingView(rootView: DriveMenu(model: model)
          .background(Color(nsColor: .windowBackgroundColor))
          .environment(\.colorScheme, dark ? .dark : .light))
        let size = host.fittingSize
        guard size.width == 352, size.height > 90, size.height <= 540 else { print("Menu size",size);throw HelperError.invalid }
        let window = NSWindow(contentRect: NSRect(origin: .zero, size: size), styleMask: .borderless, backing: .buffered, defer: false)
        window.isReleasedWhenClosed = false
        window.isRestorable = false
        window.ignoresMouseEvents = true
        window.appearance = NSAppearance(named: dark ? .darkAqua : .aqua)
        window.contentView = host
        window.setFrameOrigin(NSPoint(x: -32000, y: -32000))
        defer { window.contentView = nil; window.close() }
        try await Task.sleep(for: .milliseconds(160))
        host.layoutSubtreeIfNeeded()
        guard !window.isVisible, !window.isKeyWindow, let bitmap = host.bitmapImageRepForCachingDisplay(in: host.bounds) else { throw HelperError.invalid }
        host.cacheDisplay(in: host.bounds, to: bitmap)
        guard let png = bitmap.representation(using: .png, properties: [:]) else { throw HelperError.invalid }
        try png.write(to: output.appendingPathComponent(name + (dark ? "-dark.png" : "-light.png")), options: .withoutOverwriting)
        var targets = ["menuShow", "menuSettings", "menuQuit"]
        if model.engine == nil { targets.append("menuAdd") }
        else { targets += model.hasMount ? ["finder","unmount","menuRefresh"] : ["mount","disconnect","menuRefresh"] }
        for id in targets {
          guard let v = ClickCheck.find(id, in: host), !v.isHiddenOrHasHiddenAncestor else { print("Missing",id);throw HelperError.invalid }
          let rect = v.convert(v.bounds, to: host)
          guard host.bounds.contains(rect), rect.width > 8, rect.height > 8,
                let hit = host.hitTest(host.convert(NSPoint(x: rect.midX,y:rect.midY), to: host.superview))
          else { print("Bad geometry",id,rect);throw HelperError.invalid }
          if name == "connected" && !dark && id == "menuRefresh" {
            guard let button = hit as? NSButton, button.isEnabled else { throw HelperError.invalid }
            button.performClick(nil)
            guard model.busy else { throw HelperError.invalid }
            for _ in 0..<80 where model.busy { try await Task.sleep(for:.milliseconds(50)) }
            guard !model.busy, model.error == nil else { throw HelperError.invalid }
            print("PASS local refresh button action")
          }
        }
        // What VoiceOver sees. SwiftUI builds the tree only once an assistive tool asks.
        NSApp.accessibilitySetValue(true, forAttribute: .init(rawValue: "AXEnhancedUserInterface"))
        try await Task.sleep(for: .milliseconds(160))
        var buttons: [String] = []
        func walk(_ element: AnyObject) throws {
          let role = element.accessibilityRole?() ?? nil
          let label = [element.accessibilityLabel?() ?? nil, element.accessibilityTitle?() ?? nil]
            .compactMap { $0 }.first { !$0.isEmpty }
          if role == .button {
            guard let label else { print("Unnamed button", element); throw HelperError.invalid }
            buttons.append(label)
          }
          for child in (element.accessibilityChildren?() ?? nil) ?? [] { try walk(child as AnyObject) }
        }
        try walk(host)
        let wanted = ["Show Volumi", "Settings", "Quit Volumi"] + (model.engine == nil ? ["Add Storage"] : ["Refresh"])
        guard wanted.allSatisfy(buttons.contains), buttons.count >= targets.count else { print("Spoken buttons", buttons); throw HelperError.invalid }
        if !dark { print("PASS spoken buttons", name, buttons) }
        print("PASS menu",name,dark,size,targets.count)
      }
    }
    let delegate = Lifecycle()
    Lifecycle.drive = model
    defer { Lifecycle.drive = nil }
    try await render("empty")
    try await model.connect(demo: true)
    do {
      guard let engine = model.engine else { throw HelperError.invalid }
      let window = NSWindow(contentRect: NSRect(x:-32000,y:-32000,width:960,height:650), styleMask: .titled,backing:.buffered,defer:false)
      window.isReleasedWhenClosed = false
      window.isRestorable = false
      window.contentView = NSHostingView(rootView: Dashboard(model: model))
      guard !window.isVisible else { throw HelperError.invalid }
      window.close()
      window.contentView = nil
      guard !delegate.applicationShouldTerminateAfterLastWindowClosed(NSApp) else { throw HelperError.invalid }
      try await engine.apply([.init("mkdir","/Background")], at:0)
      for _ in 0..<100 where model.revision == 0 { try await Task.sleep(for:.milliseconds(50)) }
      guard model.revision == 1, model.files.first?.path == "/Background" else { throw HelperError.invalid }
      print("PASS hidden browser closed, connection retained, background revision observed")
      model.demo = false
      model.driveName = "Home storage"
      if CommandLine.arguments.contains("--warnings-only") {
        try await warningReview(model, output: output)
        try await model.disconnect()
        return
      }
      try await render("connected")
      try await quietReview(model)
      // Display-only states. No path lookup, mounting or Finder calls.
      do {
        model.stopMonitoring() // the watch would check this mount, which does not exist
        defer {
          model.mountPath = nil; model.developerMount = false; model.developerWritable = false
          model.bridgeStatus = "idle"; model.driveCache = nil; model.demo = true
          model.startMonitoring()
        }
        model.mountPath = "/synthetic-display-only"
        model.developerMount = true
        model.developerWritable = true
        for state in ["idle","sending","pending","conflict"] {
          model.bridgeStatus = state
          model.driveCache = .init(used: 4194304,limit: 16<<20,trim: 12<<20,hits:2,evictions:0,requestBytes:state == "idle" ? 0 : 512,state:state,id:nil)
          guard model.needsAttention == ["pending","conflict"].contains(state),
                delegate.applicationShouldTerminate(NSApp) == .terminateCancel else { throw HelperError.invalid }
          try await render(state)
        }
      }
      print("PASS simulated mount quit gates, active save distinct from pending and conflict")
      try await warningReview(model, output: output)
      try await model.disconnect()
      guard delegate.applicationShouldTerminate(NSApp) == .terminateNow else { throw HelperError.invalid }
    } catch {
      if model.engine != nil { try await model.disconnect() }
      throw error
    }
    print("PASS clean disconnect and quit policy")
  }
}
