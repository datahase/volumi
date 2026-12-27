import SwiftUI

/// The same commands as in packaging/public/README.md and on volumi.dev.
enum ServerSetup {
    static let commands: [(id: String, title: String, command: String)] = [
        (id: "copyTap", title: "Add Volumi to Homebrew", command: "brew tap datahase/volumi https://github.com/datahase/volumi"),
        (id: "copyInstall", title: "Install the server", command: "brew install datahase/volumi/volumi"),
        (id: "copySetup", title: "Create your drive", command: "volumi setup"),
    ]
    static let guide = URL(string: "https://github.com/datahase/volumi/blob/main/docs/GUIDE.md")!
    static let newCode = URL(string: "https://github.com/datahase/volumi/blob/main/docs/GUIDE.md#commands")!
    static let tailscale = URL(string: "https://tailscale.com/download")!
    static let homebrew = URL(string: "https://brew.sh/")!
}

/// One step at a time. Commands are copied on request and never run by the app.
struct SetupHelp: View {
    enum Step: Int, CaseIterable {
        case ready, install, create, pair, open
        var label: String { ["Connect", "Install", "Create", "Pair", "Open"][rawValue] }
        var title: String {
            ["Connect both computers.", "Install the server.", "Create your drive.", "Pair this Mac.", "Open it in Finder."][rawValue]
        }
        var text: String {
            switch self {
            case .ready: "Install Tailscale on this Mac and on your Linux computer, and sign in to the same network. The Linux computer also needs Homebrew."
            case .install: "Open a terminal on the Linux computer. Copy the commands and run them one after the other, without sudo."
            case .create: "Run this on the Linux computer. Answer the questions, choose 1 to start the server, then type CREATE. Keep the terminal open."
            case .pair: "In Add Storage, click Check next to your Linux computer and choose your drive. If the fingerprint matches the one in the terminal, enter the six-character code. If it differs, stop."
            case .open: "Choose Mount Drive. Your storage appears in Finder and works with your apps. The server stops after two hours. The full guide shows how to keep it running."
            }
        }
    }
    @Environment(\.dismiss) private var dismiss
    @Environment(\.colorScheme) private var scheme
    @Environment(\.colorSchemeContrast) private var contrast
    @State var step = Step.ready
    @State private var copied: String?
    @State private var failed = false
    private var theme: DriveTheme { DriveTheme(scheme, contrast) }

    private func move(_ by: Int) {
        guard let next = Step(rawValue: step.rawValue + by) else { return }
        (step, failed) = (next, false)
        AccessibilityNotification.Announcement("Step \(next.rawValue + 1) of \(Step.allCases.count). " + next.title).post()
    }

    private var tabs: some View {
        HStack(spacing: 4) {
            ForEach(Step.allCases, id: \.self) { item in
                Button { move(item.rawValue - step.rawValue) } label: {
                    HStack(spacing: 7) {
                        Text(String(item.rawValue + 1)).font(.caption.bold()).frame(width: 20, height: 20)
                            .foregroundStyle(item == step ? DriveTheme.paper : .primary)
                            .background(item == step ? DriveTheme.leaf : Color.primary.opacity(0.1), in: Circle())
                        Text(item.label).fontWeight(.medium)
                    }.frame(maxWidth: .infinity, minHeight: 34).contentShape(Rectangle())
                        .background(item == step ? Color(nsColor: .controlBackgroundColor) : .clear, in: RoundedRectangle(cornerRadius: 7))
                }.buttonStyle(.plain).accessibilityLabel("Step \(item.rawValue + 1): " + item.label)
                    .accessibilityAddTraits(item == step ? .isSelected : []).clickTarget("step\(item.rawValue + 1)")
            }
        }.padding(4).background(theme.informationSurface, in: RoundedRectangle(cornerRadius: 10))
    }

    private func copy(_ id: String, _ text: String) {
        NSPasteboard.general.clearContents()
        let done = NSPasteboard.general.setString(text, forType: .string)
        (copied, failed) = (done ? id : nil, !done)
        AccessibilityNotification.Announcement(done ? "Copied" : "Could not copy").post()
    }

    private func window(_ title: String, _ symbol: String, dark: Bool = false, @ViewBuilder content: () -> some View) -> some View {
        VStack(alignment: .leading, spacing: 0) {
            Label(title, systemImage: symbol).font(.callout.weight(.semibold)).padding(.horizontal, 12).frame(height: 32)
                .frame(maxWidth: .infinity, alignment: .leading).background(dark ? Color.white.opacity(0.08) : Color.black.opacity(0.06))
            content().padding(12).frame(maxWidth: .infinity, alignment: .leading)
        }.foregroundStyle(dark ? DriveTheme.paper : DriveTheme.ink)
            .background(dark ? DriveTheme.ink : DriveTheme.paper).clipShape(RoundedRectangle(cornerRadius: 9))
            .shadow(color: .black.opacity(0.25), radius: 10, y: 5)
    }

    private func terminal(_ ids: [String], after: [String] = []) -> some View {
        window("Your Linux computer", "server.rack", dark: true) {
            VStack(alignment: .leading, spacing: 12) {
                ForEach(ServerSetup.commands.filter { ids.contains($0.id) }, id: \.id) { item in
                    HStack(alignment: .top, spacing: 10) {
                        Text(item.command).font(.system(.callout, design: .monospaced)).textSelection(.enabled)
                            .fixedSize(horizontal: false, vertical: true).frame(maxWidth: .infinity, alignment: .leading)
                        Button { copy(item.id, item.command) } label: {
                            Label(copied == item.id ? "Copied" : "Copy", systemImage: copied == item.id ? "checkmark" : "doc.on.doc")
                                .font(.callout.weight(.semibold)).frame(width: 78, height: 26)
                                .foregroundStyle(DriveTheme.ink).background(DriveTheme.paper, in: RoundedRectangle(cornerRadius: 6))
                                .contentShape(Rectangle())
                        }.buttonStyle(.plain).clickTarget(item.id)
                            .accessibilityLabel((copied == item.id ? "Copied: " : "Copy: ") + item.title)
                    }
                }
                ForEach(after, id: \.self) { Text($0).font(.system(.callout, design: .monospaced)).opacity(0.75) }
                if failed { Text("Could not copy. Select the command instead.").font(.callout) }
            }
        }
    }

    private func computer(_ name: String, _ symbol: String) -> some View {
        VStack(spacing: 8) {
            Image(systemName: symbol).font(.system(size: 34)).frame(height: 44)
            Text(name).font(.callout.weight(.semibold))
        }.frame(width: 118, height: 104).foregroundStyle(DriveTheme.ink).background(DriveTheme.paper, in: RoundedRectangle(cornerRadius: 9))
    }

    private var print: some View {
        LazyVGrid(columns: Array(repeating: GridItem(.flexible(), spacing: 3), count: 8), spacing: 3) {
            ForEach(0..<16, id: \.self) { index in
                RoundedRectangle(cornerRadius: 2).frame(height: 10)
                    .foregroundStyle([DriveTheme.leaf, DriveTheme.leaf.opacity(0.5), DriveTheme.accent][[0, 1, 2, 1, 1, 0, 1, 1, 2, 1, 0, 2, 1, 1, 2, 0][index]])
            }
        }
    }

    @ViewBuilder private var scene: some View {
        switch step {
        case .ready:
            HStack(spacing: 8) {
                computer("This Mac", "laptopcomputer")
                VStack(spacing: 6) {
                    Text("Tailscale").font(.callout.weight(.semibold))
                    Image(systemName: "arrow.left.and.right").font(.title2)
                }.foregroundStyle(DriveTheme.paper).fixedSize()
                computer("Linux", "server.rack")
            }.accessibilityHidden(true)
        case .install: terminal(["copyTap", "copyInstall"])
        case .create: terminal(["copySetup"], after: ["1  Mac that can connect", "2  Drive name", "3  New storage folder", "4  Storage limit"])
        case .pair:
            VStack(spacing: 12) {
                HStack(alignment: .top, spacing: 10) {
                    window("Linux", "server.rack") { VStack(alignment: .leading, spacing: 6) { Text("Fingerprint").font(.caption); print } }
                    window("This Mac", "laptopcomputer") {
                        VStack(alignment: .leading, spacing: 6) {
                            Text("Fingerprint").font(.caption)
                            print
                            Text("Pairing code").font(.caption)
                            HStack(spacing: 4) {
                                ForEach(0..<6, id: \.self) { _ in
                                    RoundedRectangle(cornerRadius: 3).stroke(DriveTheme.leaf.opacity(0.5)).frame(height: 20)
                                        .overlay(Circle().fill(DriveTheme.leaf).frame(width: 5))
                                }
                            }
                        }
                    }
                }
                Label("Fingerprints match", systemImage: "checkmark").font(.callout.weight(.semibold))
                    .padding(.horizontal, 12).padding(.vertical, 6).foregroundStyle(DriveTheme.ink).background(DriveTheme.paper, in: Capsule())
            }.accessibilityHidden(true)
        case .open:
            window("Finder", "macwindow") {
                HStack(spacing: 18) {
                    VStack(alignment: .leading, spacing: 8) {
                        Text("Locations").font(.caption)
                        Label("My Drive", systemImage: "externaldrive").font(.callout.weight(.semibold)).padding(6)
                            .background(DriveTheme.leaf.opacity(0.18), in: RoundedRectangle(cornerRadius: 6))
                    }
                    ForEach(["Projects", "Photos"], id: \.self) { name in
                        VStack(spacing: 5) {
                            Image(systemName: "folder.fill").font(.system(size: 32)).foregroundStyle(DriveTheme.leaf.opacity(0.65))
                            Text(name).font(.callout)
                        }
                    }
                }.frame(maxWidth: .infinity, minHeight: 90)
            }.accessibilityHidden(true)
        }
    }

    var body: some View {
        VStack(spacing: 16) {
            HStack {
                Text("Setup Guide").font(.headline).accessibilityAddTraits(.isHeader)
                Spacer()
                Button { dismiss() } label: { Image(systemName: "xmark").frame(width: 26, height: 26).contentShape(Rectangle()) }
                    .buttonStyle(.plain).keyboardShortcut(.cancelAction).help("Close").accessibilityLabel("Close").clickTarget("setupClose")
            }
            tabs
            HStack(spacing: 22) {
                VStack(alignment: .leading, spacing: 10) {
                    Text(step.title).font(.title2.bold()).accessibilityAddTraits(.isHeader)
                    Text(step.text).foregroundStyle(.secondary)
                    if step == .ready {
                        Link("Get Tailscale", destination: ServerSetup.tailscale)
                        Link("Get Homebrew for Linux", destination: ServerSetup.homebrew)
                    }
                    if step == .pair { Link("Code expired? Get a new one", destination: ServerSetup.newCode) }
                }.fixedSize(horizontal: false, vertical: true).frame(width: 248, alignment: .leading)
                scene.padding(18).frame(maxWidth: .infinity, maxHeight: .infinity)
                    .background(contrast == .increased ? AnyShapeStyle(Color.black) :
                        AnyShapeStyle(LinearGradient(colors: [DriveTheme.leaf, DriveTheme.nightLeaf], startPoint: .topLeading, endPoint: .bottomTrailing)),
                        in: RoundedRectangle(cornerRadius: 12))
            }.frame(height: 262)
            HStack(spacing: 12) {
                Link("Full guide", destination: ServerSetup.guide).clickTarget("fullGuide")
                Spacer()
                if step != .ready { Button("Back") { move(-1) }.clickTarget("setupBack") }
                if step == .open {
                    Button("Done") { dismiss() }.buttonStyle(PortalAction()).keyboardShortcut(.defaultAction).clickTarget("setupDone")
                } else {
                    Button("Next") { move(1) }.buttonStyle(PortalAction()).keyboardShortcut(.defaultAction).clickTarget("setupNext")
                }
            }
        }.padding(20).frame(width: 740)
            .background(scheme == .dark ? DriveTheme.ink : DriveTheme.paper)
            .tint(contrast == .increased ? .primary : scheme == .dark ? theme.detail : DriveTheme.rustInk)
    }
}

/// What macOS may ask. Volumi cannot read these settings, so it shows no status.
struct PermissionNotes: View {
    private func note(_ symbol: String, _ title: String, _ text: String) -> some View {
        HStack(alignment: .top, spacing: 12) {
            Image(systemName: symbol).font(.title3).frame(width: 26).accessibilityHidden(true)
            VStack(alignment: .leading, spacing: 4) {
                Text(title).font(.headline).accessibilityAddTraits(.isHeader)
                Text(text).fixedSize(horizontal: false, vertical: true)
            }
        }.frame(maxWidth: .infinity, alignment: .leading)
    }
    var body: some View {
        VStack(alignment: .leading, spacing: 16) {
            note("point.3.connected.trianglepath.dotted", "Tailscale",
                 "Connect this Mac and your server to the same Tailscale network first. If macOS asks to allow a VPN, that request comes from Tailscale.")
            note("checkmark.shield", "Not needed",
                 "Pairing a drive and opening it in Finder need no Full Disk Access, no Accessibility access and no administrator password. Don't grant them for Volumi.")
            note("network", "Local network, only if macOS asks",
                 "Tailscale connections usually don't need this. With a server address on your own network, macOS may ask. Choose Allow, then connect again. If you chose Don't Allow, open System Settings > Privacy & Security > Local Network and turn on Volumi. Volumi can't see this setting.")
            note("key", "Keychain, optional",
                 "Volumi saves a login only if you turn on Save this login in Keychain while adding storage.")
        }
    }
}

struct PermissionHelp: View {
    @Environment(\.dismiss) private var dismiss
    var body: some View {
        VStack(alignment: .leading, spacing: 16) {
            Text("Permissions").font(.title2.bold()).accessibilityAddTraits(.isHeader)
            PermissionNotes()
            HStack {
                Spacer()
                Button("Done") { dismiss() }.keyboardShortcut(.defaultAction).clickTarget("permissionsDone")
            }
        }.padding(22).frame(width: 500)
    }
}
