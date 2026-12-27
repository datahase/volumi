import SwiftUI
import VolumiCore

/// One session per app. The menu never creates its own filesystem client.
struct DriveMenu: View {
    let model: DriveModel
    @Environment(\.openWindow) private var openWindow
    @Environment(\.colorScheme) private var scheme
    @Environment(\.colorSchemeContrast) private var contrast
    private var theme: DriveTheme { DriveTheme(scheme, contrast) }
    private var attention: Bool { model.needsAttention }
    private var status: String {
        if model.busy { return "Working…" }
        if attention { return "Needs attention" }
        if model.engine == nil { return "Disconnected" }
        return model.hasMount ? "Mounted" : "Connected"
    }

    private func meter(_ label: String, _ used: UInt64, _ total: UInt64, _ tint: Color) -> some View {
        let format = { (n: UInt64) in ByteCountFormatter.string(fromByteCount: Int64(clamping: n), countStyle: .file) }
        let amount = total > 0 ? format(used) + " of " + format(total) : "Limit unavailable"
        return VStack(spacing: 4) {
            HStack {
                Text(label).font(.callout.weight(.medium))
                Spacer(minLength: 6)
                Text(amount).font(.callout).monospacedDigit().foregroundStyle(.secondary)
            }
            if total > 0 {
                ProgressView(value: Double(min(used, total)), total: Double(total))
                    .progressViewStyle(.linear).tint(tint)
            }
        }.accessibilityElement(children: .ignore).accessibilityLabel(label).accessibilityValue(amount)
    }

    private var content: some View {
        VStack(alignment: .leading, spacing: 13) {
            HStack(spacing: 9) {
                DriveMark(size: 28).accessibilityHidden(true)
                Text(AppChannel.title).font(.title3.weight(.semibold))
                Spacer()
                if model.busy { ProgressView().controlSize(.small) }
                else {
                    Image(systemName: attention ? "exclamationmark.triangle.fill" :
                            model.engine == nil ? "circle" : "checkmark.circle.fill")
                        .foregroundStyle(attention ? DriveTheme.caution :
                                            model.engine == nil ? Color.secondary : DriveTheme.connected)
                        .accessibilityHidden(true)
                }
                Text(status).font(.callout.weight(.medium))
            }
            if model.engine != nil {
                VStack(alignment: .leading, spacing: 12) {
                    HStack(spacing: 9) {
                        Image(systemName: "externaldrive.fill").font(.title2).foregroundStyle(theme.symbol)
                        VStack(alignment: .leading, spacing: 2) {
                            Text(model.title).font(.headline).lineLimit(1).truncationMode(.middle).help(model.title)
                            Text(model.hasMount ? model.subtitle : "Not mounted in Finder")
                                .font(.callout).foregroundStyle(.secondary)
                        }
                        Spacer(minLength: 2)
                        Button("Refresh", systemImage: "arrow.clockwise") { model.perform { try await model.refresh() } }
                            .labelStyle(.iconOnly).buttonStyle(.borderless).disabled(model.busy)
                            .help("Refresh drive").clickTarget("menuRefresh")
                    }
                    if let drive = model.remote {
                        meter("Drive storage", drive.used, drive.quota, theme.symbol)
                        Text(drive.free.formatted(.byteCount(style: .file)) + " free for new files").foregroundStyle(.secondary)
                        if let advice = drive.spaceAdvice {
                            Label(advice, systemImage: "exclamationmark.triangle").fixedSize(horizontal: false, vertical: true)
                        }
                        if drive.nearChangeLimit {
                            Label("\(drive.changesLeft.formatted()) changes left on this drive", systemImage: "exclamationmark.triangle")
                        }
                    } else { Text("Drive storage unavailable").foregroundStyle(.secondary) }
                    if model.developerMount {
                        if model.localFirstMount {
                            EmptyView()
                        } else if let cache = model.driveCache, !model.mountUnverified {
                            meter("Drive cache in memory", cache.used, cache.limit, theme.detail)
                        } else { Text("Drive cache unavailable") }
                    } else if let cache = model.journal, cache.cleanBytes + cache.dirtyBytes > 0 || AppChannel.development {
                        meter("Browser cache", cache.cleanBytes + cache.dirtyBytes, cache.cacheBudgetBytes, theme.detail)
                    } else if model.journal == nil { Text("Mac cache unavailable").foregroundStyle(.secondary) }
                }.padding(13).background(theme.informationSurface, in: RoundedRectangle(cornerRadius: 12))
                Text(model.error ?? model.mountProblem ?? model.transferSummary)
                    .font(.callout).foregroundStyle(attention ? Color.primary : Color.secondary)
                    .fixedSize(horizontal: false, vertical: true).textSelection(.enabled)
                LocalFirstActions(model: model, menu: true)
                HStack {
                    DriveActionButton(model: model, action: model.hasMount ? .finder : .mount)
                        .buttonStyle(PortalAction())
                    Spacer(minLength: 4)
                    DriveActionButton(model: model, action: model.hasMount ? .unmount : .disconnect)
                }
            } else {
                Text(model.error ?? "Connect a drive to browse its files in Volumi and Finder.")
                    .foregroundStyle(.secondary).fixedSize(horizontal: false, vertical: true)
                AddStorageMenu(model: model).buttonStyle(PortalAction()).clickTarget("menuAdd")
            }
        }
    }

    var body: some View {
        VStack(spacing: 12) {
            ViewThatFits(in: .vertical) {
                content.fixedSize(horizontal: false, vertical: true)
                ScrollView { content.padding(.trailing, 6) }
            }
            Divider()
            HStack(spacing: 14) {
                Button("Show Volumi", systemImage: "macwindow") {
                    Lifecycle.reveal(openWindow)
                }.clickTarget("menuShow")
                Spacer()
                SettingsLink { Label("Settings", systemImage: "gearshape") }
                    .labelStyle(.iconOnly).help("Settings").clickTarget("menuSettings")
                Button("Quit Volumi", systemImage: "power") { NSApp.terminate(nil) }
                    .labelStyle(.iconOnly).help(model.quitBlock ?? "Quit Volumi")
                    .accessibilityHint(model.quitBlock ?? "").clickTarget("menuQuit")
            }.buttonStyle(.borderless).foregroundStyle(theme.symbol)
        }
        .padding(16).frame(width: 352)
        .frame(maxHeight: min(540, (NSScreen.main?.visibleFrame.height ?? 680) - 80))
        .fixedSize(horizontal: true, vertical: true)
    }
}
