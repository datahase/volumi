import SwiftUI

/// Copied on explicit user action. The app never executes the command.
/// Hashes pin the installer and RAW_SHA256SUMS in the kit that build-installed.sh bundles.
/// Update both pins and verify both ELF targets when changing the kit.
struct SetupHelp: View {
    @Environment(\.dismiss) private var dismiss
    @Environment(\.colorScheme) private var scheme
    @Environment(\.colorSchemeContrast) private var contrast
    @State private var copied: Bool?
    @State private var expanded = false

    static let command = #"""
    /bin/sh -eu -c '
    PATH=/usr/bin:/bin:/usr/sbin:/sbin
    export PATH
    umask 077
    unset CDPATH
    fail() { echo "$1" >&2; exit 1; }
    [ "$(uname -s)" = Linux ] && [ "$(id -u)" != 0 ] || fail "Use a regular Linux account."
    case "$(uname -m)" in
      x86_64|amd64) arch=amd64 ;;
      aarch64|arm64) arch=arm64 ;;
      *) fail "Volumi requires Linux x86-64 or ARM64." ;;
    esac
    for file in install-volumi-linux.sh RAW_SHA256SUMS "$arch/volumi-server"; do
      [ -f "$file" ] && [ ! -L "$file" ] || fail "Open the complete Linux setup kit folder first."
    done
    [ ! -L "$arch" ] || fail "Unexpected link in setup kit."
    echo "4f2f7985f59f2b607d36c6e0c1512f47967f6651ddf37713aac27081601c55e1  install-volumi-linux.sh
    0d879cf14dfbee862b6177855d2f707f0f652fb2fcebaa911db099ba1c2793bc  RAW_SHA256SUMS" | sha256sum -c -
    pin=$(while read -r hash file; do
      if [ "$file" = "$arch/volumi-server" ]; then echo "$hash"; fi
    done < RAW_SHA256SUMS)
    label="setup-$(date +%s)-$$"
    sh ./install-volumi-linux.sh "$label" "$pin" < "$arch/volumi-server"
    cd "$HOME/volumi-test-$label"
    echo "Keep this folder: $PWD"
    exec ./volumi-server setup
    '
    """#

    private var accent: Color {
        if contrast == .increased { return .primary }
        return scheme == .dark ? DriveTheme(scheme, contrast).detail : DriveTheme.rustInk
    }

    private func step<Content: View>(_ number: Int, _ title: String,
                                    @ViewBuilder content: () -> Content) -> some View {
        HStack(alignment: .top, spacing: 12) {
            Image(systemName: "\(number).circle.fill").font(.title2).foregroundStyle(accent)
                .accessibilityHidden(true)
            VStack(alignment: .leading, spacing: 7) {
                Text(title).font(.headline).accessibilityAddTraits(.isHeader)
                content()
            }
        }
        .frame(maxWidth: .infinity, alignment: .leading)
        .fixedSize(horizontal: false, vertical: true)
    }

    private func snippet(_ text: String) -> some View {
        Text(text).font(.system(.callout, design: .monospaced))
            .fixedSize(horizontal: false, vertical: true).textSelection(.enabled)
            .frame(maxWidth: .infinity, alignment: .leading).padding(10)
            .background(.quaternary, in: RoundedRectangle(cornerRadius: 8))
    }

    var body: some View {
        VStack(alignment: .leading, spacing: 14) {
            HStack(spacing: 12) {
                DriveMark(size: 40)
                VStack(alignment: .leading, spacing: 3) {
                    Text("Set up a private server").font(.title2.bold())
                    Text("Linux x86-64 or ARM64 · Private connection").foregroundStyle(.secondary)
                }
            }
            Divider()
            ScrollView {
                VStack(alignment: .leading, spacing: 18) {
                    step(1, "Transfer the Linux setup kit") {
                        Text("Use two devices already connected to your Tailscale network. Transfer the entire kit privately. On Linux, open a terminal in the kit folder as a regular user.")
                    }
                    step(2, "Paste one command on Linux") {
                        Text("The command verifies the kit and opens setup. Select this Mac, name your drive and choose a new folder. Confirm creation only after checking its location. For a first connection, run in the terminal and leave it open.")
                        Button {
                            let board = NSPasteboard.general
                            board.clearContents()
                            copied = board.setString(Self.command, forType: .string)
                        } label: {
                            Label(copied == true ? "Copied" : "Copy Setup Command",
                                  systemImage: copied == true ? "checkmark" : "doc.on.doc")
                        }.buttonStyle(PortalAction()).clickTarget("copySetup")
                        if copied == false { Text("Could not copy. Select the command below.").foregroundStyle(.secondary) }
                        DisclosureGroup("Review command", isExpanded: $expanded) {
                            snippet(Self.command)
                        }
                    }
                    step(3, "Verify the fingerprint and pair") {
                        Text("In Add Storage, click Check next to the Linux computer, then choose the server you named. Compare all 64 fingerprint characters with the Linux terminal. If they differ, stop. If they match, confirm and enter the six-character code within two minutes.")
                    }
                    DisclosureGroup("Permissions on this Mac") { PermissionNotes().padding(.top, 8) }
                    DisclosureGroup("Status, replacement codes and shutdown") {
                        VStack(alignment: .leading, spacing: 8) {
                            Text("In a second Linux terminal, open the folder printed after installation. Replace FOLDER with the absolute storage folder you chose, inside the quotes.")
                            snippet("./volumi-server status --data-dir \"FOLDER\"")
                            Text("If the code expired, generate a replacement. This invalidates the previous code.")
                            snippet("./volumi-server pair short --data-dir \"FOLDER\"")
                            Text("Disconnect in Volumi before stopping the server with Control-C. Foreground certificates expire after two hours and change on restart. To plan background access, run ./volumi-server service --help. It requires separate installation and starts at login only if enabled. Keep the folder if setup fails. Running setup again creates another drive.")
                        }.fixedSize(horizontal: false, vertical: true)
                    }
                }.padding(.trailing, 12).padding(.vertical, 4)
            }
            Divider()
            HStack {
                Text("No public port, background service or administrator access required.")
                    .font(.callout).foregroundStyle(.secondary)
                Spacer()
                Button("Done") { dismiss() }.keyboardShortcut(.defaultAction).clickTarget("setupDone")
            }
        }.padding(22).frame(width: 590, height: 570)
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
