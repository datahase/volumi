import SwiftUI
import VolumiCore

/// Always visible, stronger under the pointer or with keyboard focus.
struct ForgetButton: View {
    let name: String
    var labeled = false
    let action: () -> Void
    @State private var hovering = false
    @FocusState private var focused: Bool
    var body: some View {
        Button(action: action) {
            Group {
                if labeled { Label("Forget Volume…", systemImage: "minus.circle").font(.callout) }
                else { Image(systemName: "minus.circle").frame(width: 26, height: 26) }
            }.contentShape(Rectangle())
        }
        .buttonStyle(.plain).foregroundStyle(DriveTheme.paper).opacity(hovering || focused ? 1 : 0.72)
        .focused($focused).onHover { hovering = $0 }
        .help("Forget Volume").accessibilityLabel("Forget " + name + "…").clickTarget("forget")
    }
}

struct ForgetVolume: View {
    let model: DriveModel
    let entry: SavedStorage
    @Environment(\.dismiss) private var dismiss
    @State var alsoRemove = false
    @State private var typed = ""
    @State private var server: ServerRemoval?
    @State private var unavailable: String? = "Connect to this volume first to use this option."
    @State private var problem: String?
    @State private var working = false

    /// Without a server name the person types the name shown in Volumi.
    private var serverName: String { server.map { $0.name.isEmpty ? entry.name : $0.name } ?? entry.name }
    static func allowed(blocked: String?, removing: Bool, server: ServerRemoval?, typed: String, name: String) -> Bool {
        blocked == nil && (!removing || (server.map { !$0.held } == true && typed == name))
    }
    private var ready: Bool {
        !working && Self.allowed(blocked: model.forgetBlocked(entry), removing: alsoRemove, server: server, typed: typed, name: serverName)
    }

    private func review() async {
        (server, typed) = (nil, "")
        guard let client = model.engine?.client, model.connectedEntry?.id == entry.id else { return }
        unavailable = "Checking the server…"
        do {
            let found = try await client.removal()
            guard found.workspace == entry.workspace else { throw DriveError.workspaceMismatch }
            server = found
            unavailable = found.held ? "A Mac still has this volume mounted. Unmount it there first." : nil
        } catch DriveError.server("HTTP_404"), DriveError.server("ENOENT"), DriveError.server("EINVAL") {
            unavailable = "This server does not support it yet. Update Volumi on the server first."
        } catch { unavailable = (error as? LocalizedError)?.errorDescription ?? "The server could not be checked." }
        if unavailable != nil { alsoRemove = false }
    }

    var body: some View {
        VStack(alignment: .leading, spacing: 14) {
            Text("Forget “" + entry.name + "”?").font(.title2.bold()).lineLimit(2).accessibilityAddTraits(.isHeader)
            Text("This removes the connection and its saved login from this Mac. Files remain on the server, and you can pair again later.")
            if let blocked = model.forgetBlocked(entry), !working {
                Label(blocked, systemImage: "exclamationmark.triangle").clickTarget("forgetBlocked")
            }
            Divider()
            VStack(alignment: .leading, spacing: 5) {
                Toggle("Also remove this volume from the server", isOn: $alsoRemove)
                    .disabled(unavailable != nil || working).clickTarget("forgetServer")
                if let unavailable { Text(unavailable).font(.callout).foregroundStyle(.secondary).padding(.leading, 20) }
            }
            if alsoRemove, server != nil {
                VStack(alignment: .leading, spacing: 10) {
                    Grid(alignment: .leading, horizontalSpacing: 12, verticalSpacing: 4) {
                        GridRow { Text("Server").foregroundStyle(.secondary); Text(entry.endpoint).textSelection(.enabled) }
                        GridRow { Text("Volume").foregroundStyle(.secondary); Text(serverName).fontWeight(.semibold).textSelection(.enabled) }
                    }
                    Text("The server stops offering this volume and all its files to every Mac. It does not delete them: they stay in the storage folder on the server. To bring the volume back, run volumi restore there. Unmount it on any other Mac first.")
                    Text("Type " + serverName + " to confirm.")
                    TextField("Volume name", text: $typed).textFieldStyle(.roundedBorder)
                        .accessibilityLabel("Type the volume name to confirm").clickTarget("forgetName")
                }.padding(12).background(DriveTheme.warningSurface, in: RoundedRectangle(cornerRadius: 10))
            }
            if let problem { Label(problem, systemImage: "exclamationmark.triangle").clickTarget("forgetProblem") }
            HStack {
                if working { ProgressView().controlSize(.small) }
                Spacer()
                Button("Cancel") { dismiss() }.keyboardShortcut(.cancelAction).disabled(working).clickTarget("forgetCancel")
                Button(alsoRemove ? "Remove from Server and Forget" : "Forget Volume", role: .destructive) {
                    guard ready else { return }
                    let reviewed = alsoRemove ? server : nil
                    (working, problem) = (true, nil)
                    Task {
                        defer { working = false }
                        do {
                            try await model.forget(entry, removing: reviewed)
                            dismiss()
                        } catch {
                            problem = (error as? LocalizedError)?.errorDescription ?? "The volume could not be forgotten. Nothing was removed."
                            await review()
                        }
                    }
                }.disabled(!ready).clickTarget("forgetConfirm")
            }
        }
        .fixedSize(horizontal: false, vertical: true)
        .padding(22).frame(width: 470).interactiveDismissDisabled(working)
        .task { await review() }
    }
}
