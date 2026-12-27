import SwiftUI
import VolumiCore

enum WindowAppearance: String, CaseIterable {
    case system = "Automatic", light = "Light", dark = "Dark"

    var scheme: ColorScheme? {
        switch self {
        case .system: nil
        case .light: .light
        case .dark: .dark
        }
    }
}

/// The interaction runner changes the same bindings without writing the owner's defaults.
@MainActor @Observable final class BrowserPreferences {
    static let shared = BrowserPreferences()
    private let defaults: UserDefaults?
    var appearance: WindowAppearance {
        didSet { defaults?.set(appearance.rawValue, forKey: "windowAppearance") }
    }
    var iconView: Bool {
        didSet { defaults?.set(iconView, forKey: "browserIconView") }
    }
    var showHidden: Bool {
        didSet { defaults?.set(showHidden, forKey: "showHiddenFiles") }
    }
    var compactRows: Bool {
        didSet { defaults?.set(compactRows, forKey: "compactRows") }
    }
    var solidSidebar: Bool {
        didSet { defaults?.set(solidSidebar, forKey: "solidSidebar") }
    }

    private init() {
        let store: UserDefaults? = ClickCheck.enabled || CommandLine.arguments.contains("--offscreen-only") ? nil : .standard
        defaults = store
        appearance = WindowAppearance(rawValue: store?.string(forKey: "windowAppearance") ?? "") ?? .system
        iconView = store?.bool(forKey: "browserIconView") ?? false
        showHidden = store?.bool(forKey: "showHiddenFiles") ?? false
        compactRows = store?.bool(forKey: "compactRows") ?? false
        solidSidebar = store?.bool(forKey: "solidSidebar") ?? false
    }
}

extension View {
    func volumiAppearance() -> some View {
        preferredColorScheme(BrowserPreferences.shared.appearance.scheme)
    }
}

struct StorageSettings: View {
    @Bindable var model: DriveModel
    @Bindable private var preferences = BrowserPreferences.shared
    @Environment(\.openWindow) private var openWindow
    @Environment(\.colorScheme) private var scheme
    @Environment(\.colorSchemeContrast) private var contrast
    @Environment(\.accessibilityReduceTransparency) private var reduceTransparency
    @State private var diskFree: UInt64?
    @State private var diskChecked: Date?
    @State private var showingReport = false
    private static let budgetKey = "newPreviewCacheMiB"
    private static let reserve: UInt64 = 10 << 30

    init(model: DriveModel) { self.model = model }

    static var previewBudget: Int {
        let saved = UserDefaults.standard.integer(forKey: budgetKey)
        return (64...5120).contains(saved) && saved.isMultiple(of: 64) ? saved : 512
    }

    private var theme: DriveTheme { DriveTheme(scheme, contrast) }
    private var accent: Color { contrast == .increased ? .primary : scheme == .dark ? theme.detail : DriveTheme.rustInk }
    private var version: String {
        let info = Bundle.main.infoDictionary
        let version = info?["CFBundleShortVersionString"] as? String ?? "Unknown"
        let build = info?["CFBundleVersion"] as? String ?? "Unknown"
        return "\(version) (\(build))" + (AppChannel.codeHash.map { " · " + $0.prefix(12) } ?? "")
    }
    private var mount: String {
        if model.mountUnverified { return "Needs inspection" }
        if model.mountPath == nil && model.mountProblem != nil { return "Mount failed · Retry in Volumi" }
        if model.mountPath == nil { return model.engine == nil ? "Not mounted" : "Not mounted · Browse in Volumi" }
        if !model.developerMount { return "Mounted for file transfers" }
        if model.nativeRemote { return model.developerWritable ? "Mounted · Read and write" : "Mounted · Read only" }
        return model.developerWritable ? "Experimental writes" : "Read only"
    }
    private var server: String {
        if model.demo { return "This Mac" }
        return URL(string: model.endpoint)?.host ?? "Unavailable"
    }
    private var transport: String {
        if model.engine == nil { return "Disconnected" }
        switch URL(string: model.endpoint)?.scheme {
        case "https": return "HTTPS"
        case "http": return "Local HTTP"
        default: return "Unknown"
        }
    }

    var body: some View {
        TabView {
            Tab("General", systemImage: "gearshape") { general.clickTarget("settingsGeneral") }
            Tab("Storage", systemImage: "internaldrive") { storage.clickTarget("settingsStorage") }
            Tab("Network", systemImage: "network") { network.clickTarget("settingsNetwork") }
            Tab("Appearance", systemImage: "circle.lefthalf.filled") { appearanceSettings.clickTarget("settingsAppearance") }
            if AppChannel.development {
                Tab("Advanced", systemImage: "slider.horizontal.3") { advanced.clickTarget("settingsAdvanced") }
            }
        }
        .formStyle(.grouped)
        .frame(width: 650, height: 536)
        .volumiAppearance()
    }

    private func label(_ title: String, _ symbol: String) -> some View {
        Label {
            Text(title)
        } icon: {
            Image(systemName: symbol).foregroundStyle(accent).frame(width: 19)
        }
    }

    private var general: some View {
        Form {
            Section {
                HStack(spacing: 14) {
                    Image(nsImage: NSApp.applicationIconImage).resizable().frame(width: 58, height: 58)
                        .accessibilityHidden(true)
                    VStack(alignment: .leading, spacing: 4) {
                        Text("Volumi").font(.title2.bold())
                        Text(AppChannel.development ? "Version \(version) · DEV" : "Version \(version)").foregroundStyle(.secondary)
                    }
                    Spacer()
                    Button("Show Volumi") { openWindow(id: "drive") }
                }
                LabeledContent {
                    Text(model.state)
                } label: {
                    label(model.engine == nil ? "Connection" : model.title, "externaldrive")
                }
                if model.engine != nil {
                    LabeledContent("Finder access", value: mount)
                    LabeledContent("Sync", value: model.transferSummary).fixedSize(horizontal: false, vertical: true)
                }
            }
            Section {
                Toggle(isOn: $model.remember) { label("Save new logins in Keychain", "key") }
                    .disabled(model.busy)
            } header: {
                Text("Pairing")
            } footer: {
                Text("This choice lasts until you quit. Turning it off keeps existing logins.")
            }
            Section("Keyboard shortcuts") {
                if model.engine == nil {
                    LabeledContent("Add storage", value: "⌘N")
                    LabeledContent("Open Settings", value: "⌘,")
                } else {
                    LabeledContent("Search the current folder", value: "⌘F")
                    LabeledContent("New Folder", value: "⇧⌘N")
                }
            }
        }
    }

    private func bytes(_ amount: UInt64) -> String {
        if amount == 0 { return "0 bytes" }
        if amount < 1024 { return "\(amount) bytes" }
        let gib = amount >= 1 << 30
        let mib = amount >= 1 << 20
        let value = Double(amount) / Double(1 << (gib ? 30 : mib ? 20 : 10))
        return value.formatted(.number.precision(.fractionLength(0...2))) + (gib ? " GiB" : mib ? " MiB" : " KiB")
    }

    private func usage(_ label: String, _ used: UInt64, _ limit: UInt64) -> some View {
        VStack(alignment: .leading, spacing: 7) {
            LabeledContent(label, value: bytes(used) + " of " + bytes(limit)).monospacedDigit()
            if limit > 0 {
                ProgressView(value: Double(min(used, limit)), total: Double(limit))
                    .tint(accent).accessibilityHidden(true)
            }
        }
    }

    private func measureDisk() {
        // Match LocalHelpers without creating folders or opening a journal.
        let base = AppChannel.development ? Bundle.main.bundleURL.deletingLastPathComponent()
            : URL(fileURLWithPath: NSHomeDirectory(), isDirectory: true)
                .appendingPathComponent("Library/Application Support", isDirectory: true)
        var info = statfs()
        diskFree = nil
        if statfs(base.path, &info) == 0 {
            let result = UInt64(info.f_bavail).multipliedReportingOverflow(by: UInt64(info.f_bsize))
            if !result.overflow { diskFree = result.partialValue }
        }
        diskChecked = Date()
    }

    private var storage: some View {
        Form {
            if model.engine != nil {
                Section("Server storage") {
                    if let remote = model.remote {
                        usage("Drive quota used", remote.used, remote.quota)
                        HStack(spacing: 24) {
                            LabeledContent("Free for new files", value: bytes(remote.free))
                                .help("New files leave some room, so that open files can be saved and deleting always works.")
                            LabeledContent("Disk available", value: remote.serverAvailableBytes.map(bytes) ?? "Unknown")
                                .help("Free space on the server disk is shared. Your drive quota still applies.")
                        }.monospacedDigit()
                        if let advice = remote.spaceAdvice {
                            Label(advice, systemImage: "exclamationmark.triangle")
                        }
                    } else {
                        LabeledContent("Drive usage and disk space", value: "Offline")
                    }
                }
            }
            Section("This Mac") {
                HStack {
                    label("Free disk space", "internaldrive")
                    if let diskChecked {
                        Text("Checked \(diskChecked.formatted(date: .omitted, time: .standard))")
                            .font(.callout).foregroundStyle(.secondary)
                    }
                    Spacer()
                    Text(diskFree.map(bytes) ?? "Unavailable").monospacedDigit()
                    Button("Check free space", systemImage: "arrow.clockwise") { measureDisk() }
                        .labelStyle(.iconOnly).help("Check free space on this Mac").clickTarget("settingsDisk")
                }
                if let diskFree, diskFree <= Self.reserve {
                    Label("At or below the 10 GiB reserve. New cache writes may be refused.", systemImage: "exclamationmark.triangle")
                }
                if let journal = model.journal {
                    usage("Browser disk cache", journal.cleanBytes + journal.dirtyBytes, journal.cacheBudgetBytes)
                    LabeledContent("Clean browser data", value: bytes(journal.cleanBytes))
                    if journal.dirtyBytes > 0 {
                        LabeledContent("Cached changes awaiting sync", value: bytes(journal.dirtyBytes))
                    }
                    if model.developerMount {
                        if let cache = model.driveCache, !model.mountUnverified {
                            usage("Clean drive data in memory", cache.used, cache.limit)
                            LabeledContent("Trim target", value: bytes(cache.trim))
                            LabeledContent("Cache hits / evictions", value: "\(cache.hits) / \(cache.evictions)")
                            LabeledContent("Pending request on disk", value: cache.state == "unknown" ? "Unavailable" : bytes(cache.requestBytes))
                            Text("The request includes metadata. Saved data in memory can be evicted. Pending writes stay separate.")
                                .font(.callout).foregroundStyle(.secondary)
                        } else { LabeledContent("Read cache in memory", value: "Unavailable") }
                    }
                }
            }
            Section {
                HStack {
                    label("Browser cache limit", "tray.full")
                    // Snap to the same 64 MiB increment as the stepper without
                    // drawing eighty individual tick marks on a narrow track.
                    Slider(value: Binding(get: { Double(model.budget) }, set: {
                        model.budget = min(80, max(1, Int(($0 / 64).rounded()))) * 64
                    }), in: 64...5120) { Text("Cache limit") }
                        .labelsHidden().tint(accent).accessibilityValue(bytes(UInt64(model.budget) << 20))
                    Text(bytes(UInt64(model.budget) << 20)).monospacedDigit().fixedSize().frame(minWidth: 84, alignment: .trailing)
                    Stepper("Cache limit", value: $model.budget, in: 64...5120, step: 64)
                        .labelsHidden().accessibilityValue(bytes(UInt64(model.budget) << 20))
                    Button("Reset to 512 MiB") { model.budget = 512 }.disabled(model.budget == 512)
                        .clickTarget("settingsResetBudget")
                }
            } header: {
                Text("New drives")
            } footer: {
                Text("The browser disk cache reserves 10 GiB of free space. The mounted read cache has its own memory limit. Existing drive limits stay unchanged.")
            }
            .disabled(model.busy)
            .onChange(of: model.budget) { _, value in
                if !ClickCheck.enabled { UserDefaults.standard.set(value, forKey: Self.budgetKey) }
            }
        }
        .onAppear { measureDisk() }
    }

    private var network: some View {
        Form {
            Section("Connection") {
                HStack {
                    label(model.state, model.needsAttention ? "exclamationmark.triangle" : "network")
                    Spacer()
                    if model.engine != nil {
                        Button("Refresh Status") { model.perform { try await model.refresh() } }
                            .disabled(model.busy).clickTarget("settingsRefresh")
                    }
                }
                if model.engine != nil {
                    LabeledContent("Drive") { Text(model.title).lineLimit(1).truncationMode(.middle).help(model.title) }
                    LabeledContent("Server", value: server).textSelection(.enabled)
                    LabeledContent("Finder access", value: mount)
                    if let problem = model.shownMountProblem {
                        Label(problem, systemImage: "exclamationmark.triangle")
                            .fixedSize(horizontal: false, vertical: true)
                    } else if model.mountPath == nil && !model.mountUnverified {
                        Text("In Volumi, choose Mount Drive to access this drive in Finder.")
                            .font(.callout).foregroundStyle(.secondary)
                    } else if model.mountPath != nil && !model.mountUnverified {
                        Button("Open in Finder") { model.perform { try await model.openInFinder() } }
                            .disabled(model.busy)
                    }
                    LabeledContent("Sync", value: model.transferSummary).fixedSize(horizontal: false, vertical: true)
                } else {
                    LabeledContent("Saved connections", value: String(model.saved.count))
                    if !model.saved.isEmpty {
                        Button("Show Saved Connections") { openWindow(id: "drive") }
                    }
                }
                if let error = model.otherError {
                    Label(error, systemImage: "exclamationmark.triangle")
                        .fixedSize(horizontal: false, vertical: true)
                }
            }
            Section("Pairing") {
                LabeledContent("Login for new connections", value: model.remember ? "Save in Keychain" : "Ask each time")
                if model.engine == nil {
                    HStack {
                        label("Choose a private server", "lock.shield")
                        Spacer()
                        Button {
                            if ClickCheck.enabled { print("Settings requested pairing") }
                            openWindow(id: "drive")
                            model.addRequest = UUID()
                        } label: {
                            Text("Add Storage").fontWeight(.medium).padding(.horizontal, 12)
                                .frame(height: 26).background(.quaternary, in: RoundedRectangle(cornerRadius: 7))
                                .contentShape(Rectangle())
                        }.buttonStyle(.plain).clickTarget("settingsAdd").disabled(model.busy)
                    }
                    label("Enter a one-time pairing code or use a saved login.", "key")
                    label("After connecting, choose whether to mount in Finder.", "finder")
                } else {
                    LabeledContent("Current session", value: AppChannel.development && model.demo ? "Local test drive" : "Paired device")
                    Text("Disconnect the current drive in Volumi before connecting another.")
                        .font(.callout).foregroundStyle(.secondary)
                }
            }
        }
    }

    private func appearanceOption(_ style: WindowAppearance) -> some View {
        // The Automatic preview must follow macOS even while this window
        // has a local Light/Dark override.
        let systemDark = NSApp.effectiveAppearance.bestMatch(from: [.aqua, .darkAqua]) == .darkAqua
        let dark = style.scheme.map { $0 == .dark } ?? systemDark
        let selected = preferences.appearance == style
        return Button { preferences.appearance = style } label: {
            VStack(spacing: 8) {
                HStack(spacing: 0) {
                    VStack(alignment: .leading, spacing: 6) {
                        DriveMark(size: 22, increasedContrast: true).environment(\.colorScheme, .dark)
                        Image(systemName: "externaldrive").foregroundStyle(DriveTheme.paper)
                    }.frame(width: 43, height: 74)
                        .background(dark ? DriveTheme.ink : DriveTheme.nightLeaf)
                    VStack(alignment: .leading, spacing: preferences.compactRows ? 4 : 9) {
                        ForEach(["folder.fill", "doc.fill"], id: \.self) { icon in
                            HStack {
                                Image(systemName: icon).foregroundStyle(dark ? DriveTheme.paper : DriveTheme.leaf)
                                Capsule().fill(DriveTheme.accent).frame(width: 43, height: 4)
                            }
                        }
                    }.frame(maxWidth: .infinity, maxHeight: .infinity)
                        .background(dark ? Color(nsColor: .darkGray) : DriveTheme.paper)
                }
                .frame(height: 74).clipShape(RoundedRectangle(cornerRadius: 8))
                .overlay(RoundedRectangle(cornerRadius: 8).strokeBorder(selected ? accent : Color.secondary.opacity(0.4), lineWidth: selected ? 3 : 1))
                HStack(spacing: 5) {
                    Image(systemName: selected ? "checkmark.circle.fill" : "circle")
                        .foregroundStyle(selected ? accent : .secondary)
                    Text(style.rawValue)
                }
            }.contentShape(Rectangle())
        }
        .buttonStyle(.plain).accessibilityLabel(style.rawValue)
        .accessibilityAddTraits(selected ? .isSelected : [])
        .clickTarget("appearance" + style.rawValue)
    }

    private var appearanceSettings: some View {
        Form {
            Section {
                HStack(spacing: 16) {
                    ForEach(WindowAppearance.allCases, id: \.self) { appearanceOption($0) }
                }.padding(.vertical, 6)
            } header: {
                Text("Window appearance")
            } footer: {
                Text("Automatic follows your Mac. Light and Dark apply only to Volumi.")
            }
            Section {
                Toggle(isOn: $preferences.showHidden) { label("Show hidden files", "eye") }
                    .help("Include files and folders whose names begin with a period in Volumi and search results.")
                    .accessibilityHint("Includes names beginning with a period in folders and search results.")
                    .clickTarget("settingsShowHidden")
                Toggle(isOn: $preferences.compactRows) { label("Compact file rows", "list.bullet") }
                Toggle(isOn: $preferences.solidSidebar) { label("Solid sidebar", "sidebar.left") }
                    .disabled(reduceTransparency || contrast == .increased)
            } header: {
                Text("File browser")
            } footer: {
                Text(reduceTransparency || contrast == .increased
                     ? "Your Mac’s accessibility settings keep the sidebar solid."
                     : "Compact rows use smaller icons. A solid sidebar removes the translucent background.")
            }
        }
    }

    private var report: String {
        var lines = ["Volumi \(version)", ProcessInfo.processInfo.operatingSystemVersionString,
                     "Status: \(model.state)", "Transport: \(transport)", "Finder: \(mount)",
                     "New cache limit: \(model.budget) MiB"]
        if let journal = model.journal {
            lines += ["Revision: \(journal.confirmedRevision)", "Committed: \(journal.committedCount)",
                      "Staged: \(journal.stagedCount)", "Uncertain: \(journal.uncertainCount)",
                      "Conflicts: \(journal.conflictCount)", "Rejected: \(journal.rejectedCount)",
                      "Pending bytes: \(journal.dirtyBytes)", "Mount journal: \(model.bridgeStatus)"]
        }
        return lines.joined(separator: "\n")
    }

    private var advanced: some View {
        Form {
            Section("Diagnostics") {
                LabeledContent("Volumi version", value: version)
                LabeledContent("macOS", value: ProcessInfo.processInfo.operatingSystemVersionString)
                LabeledContent("Finder", value: model.mountUnverified ? "Needs inspection" :
                    model.mountPath == nil ? "Not mounted" : model.developerMount ? "NFS" : "WebDAV")
                if model.engine != nil {
                    HStack(spacing: 28) {
                        LabeledContent("Connection", value: transport)
                        LabeledContent("Mount journal", value: model.bridgeStatus.capitalized)
                    }
                }
            }
            if let journal = model.journal {
                Section("Save history") {
                    HStack(spacing: 28) {
                        LabeledContent("Confirmed revision", value: String(journal.confirmedRevision))
                        LabeledContent("Committed changes", value: String(journal.committedCount))
                    }
                    HStack(spacing: 28) {
                        LabeledContent("Staged changes", value: String(journal.stagedCount))
                        LabeledContent("Awaiting confirmation", value: String(journal.uncertainCount))
                    }
                    HStack(spacing: 28) {
                        LabeledContent("Conflicts", value: String(journal.conflictCount))
                        LabeledContent("Rejected changes", value: String(journal.rejectedCount))
                    }
                }.monospacedDigit()
            }
            Section {
                HStack {
                    label("Support summary", "doc.text.magnifyingglass")
                    Spacer()
                    Button("View Summary") { showingReport = true }.clickTarget("settingsSummary")
                }
            } header: {
                Text("Support")
            } footer: {
                Text("No files, addresses or logins are included. Nothing is sent.")
            }
        }
        .sheet(isPresented: $showingReport) {
            VStack(alignment: .leading, spacing: 16) {
                Text("Support summary").font(.title2.bold())
                Text(report).font(.body.monospaced()).textSelection(.enabled)
                HStack {
                    Spacer()
                    Button("Done") { showingReport = false }.keyboardShortcut(.defaultAction).clickTarget("summaryDone")
                }
            }.padding(24).frame(minWidth: 380).background(Color(nsColor: .windowBackgroundColor))
        }
    }
}
