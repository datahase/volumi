import SwiftUI
import VolumiCore
import UniformTypeIdentifiers

struct Dashboard: View {
  @Bindable var model: DriveModel
  @Environment(\.colorScheme) private var scheme
  @Environment(\.colorSchemeContrast) private var systemContrast
  private var theme: DriveTheme { DriveTheme(scheme, contrast) }
  @Environment(\.accessibilityReduceTransparency) private var reduceTransparency
  @State private var copyFeedback: UUID?
  private var canCopy: Bool {
    model.ready && model.mountPath != nil && !model.ejected && !model.busy
  }

  private func copyFolder(command: Bool) {
    guard canCopy, let root = model.mountPath else { return }
    let folder = model.directory
    let engine = model.engine
    model.perform {
      let path = try await model.helpers.folderPath(root: root, directory: folder)
      guard model.ready, !model.ejected, model.engine === engine,
            model.mountPath?.utf8.elementsEqual(root.utf8) == true,
            model.directory.utf8.elementsEqual(folder.utf8) else { throw HelperError.notMounted }
      let board = NSPasteboard.general
      board.clearContents()
      guard board.setString(command ? MountedFolder.command(path) : path, forType: .string) else {
        model.error = "Could not copy to the clipboard."
        return
      }
      let token = UUID()
      copyFeedback = token
      Task { @MainActor in
        try? await Task.sleep(for: .seconds(1.6))
        if copyFeedback == token { copyFeedback = nil }
      }
    }
  }

  @State private var retryID: String?
  @State private var mountConfirmation = false
  @State private var developerConfirmation = false
  @State private var conflict: String?
  struct EditRequest: Identifiable {
    let id = UUID()
    let location: DriveModel.EditLocation
    let kind: String
    let target: DriveEntry?
    let initialName: String
    var title: String {
      switch kind {
      case "rename": return "Rename"
      case "link": return "Create Hard Link"
      case "symlink": return "Create Symbolic Link"
      default: return "New Folder"
      }
    }
  }
  @State private var editRequest: EditRequest?

  @State private var confirmPublish = false
  @State private var additions = ""
  @State private var changeTarget: DriveEntry?

  private var retryButton: some View {
    Button("Review pending write…") { retryID = model.pendingBridgeID }
      .disabled(model.pendingBridgeID == nil)
      .confirmationDialog(
        "Retry the pending write?",
        isPresented: Binding(
          get: { retryID != nil }, set: { if !$0 { retryID = nil } }
        ), presenting: retryID
      ) { id in
        Button("Retry request " + String(id.prefix(8))) {
          model.perform { try await model.retryBridge(confirmedID: id) }
        }
      } message: { _ in
        Text(
          "Stop writers first. If no receipt is found, Volumi will resubmit this exact request. A previous error may have left changes on the server."
        )
      }
  }

  var capturePairing = false
  // Offscreen preview only. System accessibility values are read-only.
  var captureAccessible = false
  var captureInstalled = false
  private var contrast: ColorSchemeContrast { captureAccessible ? .increased : systemContrast }

  var body: some View {
    if capturePairing { pairing } else { dashboard }
  }

  private var dashboard: some View {
    VStack(spacing: 0) {
      if let error = model.otherError {
        HStack {
          Label(error, systemImage: "exclamationmark.triangle")
          Spacer()
          Button("Dismiss") { model.error = nil }
        }.padding().background(DriveTheme.warningSurface)
      }
      if let notice = model.notice {
        Text(notice).frame(maxWidth: .infinity, alignment: .leading).padding().background(
          theme.informationSurface)
      }
      if model.busy { ProgressView().progressViewStyle(.linear) }
      workspace
    }
    .frame(minWidth: 820, minHeight: 530)
    .onChange(of: model.finderRequest, initial: true) { _, value in
      if value != nil {
        model.finderRequest = nil
        guard model.mountPath == nil, model.blockedReason(for: .mount) == nil else { return }
        if AppChannel.development && model.demo { developerConfirmation = true }
        else { mountConfirmation = true }
      }
    }
    .onChange(of: model.folderRequest, initial: true) { _, value in
      guard value != nil else { return }
      model.folderRequest = nil
      if !adding, !testing, !setup { begin("mkdir") }
    }
    .onChange(of: model.addRequest, initial: true) { _, requested in
      if requested != nil {
        if ClickCheck.enabled { print("Drive received pairing request",model.busy,testing,adding) }
        model.addRequest = nil
        if model.engine == nil && !model.busy && !testing && !adding { prepare() }
      }
    }
    .sheet(isPresented: $adding, onDismiss: { pairCode = "" }) { pairing }
    .sheet(isPresented: $testing) { tests }
    .sheet(item: $forgetting) { ForgetVolume(model: model, entry: $0) }
    .onChange(of: adding || testing || setup || forgetting != nil, initial: true) { _, open in
      if open { model.stopReconnecting() } else { model.startReconnecting() }
    }
    .disabled(model.busy)
    .toolbar {
      ToolbarItemGroup(placement: .primaryAction) {
        if model.busy { ProgressView().controlSize(.small) }
        if model.engine != nil {
          Button("Refresh", systemImage: "arrow.clockwise") {
            model.perform { try await model.refresh() }
          }.keyboardShortcut("r").help("Refresh").clickTarget("refresh").disabled(model.busy)
          DriveActionButton(model: model, action: model.hasMount ? .finder : .mount)
            .labelStyle(.iconOnly)
          DriveActionButton(model: model, action: model.hasMount ? .unmount : .disconnect)
            .labelStyle(.iconOnly)
        }
        SettingsLink { Label("Settings", systemImage: "gearshape") }
          .labelStyle(.iconOnly).help("Settings").clickTarget("toolbarSettings")
      }
    }
    .confirmationDialog("How should this test drive open?", isPresented: $developerConfirmation) {
      Button("Mount read-only") { model.perform { try await model.toggleMount(developer: true) } }
      Button("Enable experimental writes and mount", role: .destructive) {
        model.perform { try await model.toggleMount(developer: true, writable: true) }
      }
      if model.localFirstOffered {
        Button("Save on this Mac first (experimental)", role: .destructive) {
          model.perform { try await model.toggleMount(developer: true, writable: true, localFirst: true) }
        }
      }
    } message: {
      Text(
        "Other users on this Mac may see the drive. Use only disposable files. Changes may be lost, and programs cannot run directly from the drive."
      )
    }
    .confirmationDialog(
      "Have you finished all writes and closed all files?",
      isPresented: $model.confirmDeveloperUnmount
    ) {
      Button("Files closed, unmount normally") {
        model.perform { try await model.toggleMount(closedFiles: true) }
      }
    } message: {
      Text(
        model.bridgeStatus == "conflict"
          ? "Stop tools first. Unmount will preserve the conflict and keep writes blocked."
          : "Stop tools using the drive first. Wait for saves to finish before unmounting."
      )
    }
    .confirmationDialog("Unmount without the server?", isPresented: $model.confirmOfflineUnmount) {
      Button("Unmount anyway", role: .destructive) {
        model.perform { try await model.toggleMount(closedFiles: true, offline: true) }
      }
    } message: {
      Text(
        "The server cannot be reached, so Volumi cannot check your last changes. Anything still being saved may be lost. Close all files first, or wait for the connection to return."
      )
    }
    .confirmationDialog("Unmount without waiting for the server?", isPresented: $model.confirmStopWaiting) {
      Button("Stop waiting and unmount", role: .destructive) {
        model.perform { try await model.stopWaiting() }
      }
    } message: {
      Text(
        "Programs that are still saving get an error, and their unfinished files may be incomplete. Changes already saved stay on this Mac and nothing is deleted. Choose Finish Syncing when the server is back."
      )
    }
    .confirmationDialog(model.nativeRemote ? "Mount this writable drive in Finder?" : "Mount for file transfers?", isPresented: $mountConfirmation, titleVisibility: .visible) {
      if !model.demo && !model.nativeRemote && model.bridgeStatus == "pending" {
        Button("Retry the pending request and mount") {
          model.perform { try await model.toggleMount(retry: true) }
        }
      }
      Button("Mount Drive") {
        model.perform {
          try await model.toggleMount()
          try await model.openInFinder()
        }
      }
    } message: {
      Text(
        model.nativeRemote ? "This drive supports files, folders, links and permissions. Other local users may see it. Direct execution is blocked. Close files before unmounting." :
        "Keep your originals elsewhere. This connection cannot preserve links or executable permissions. Other apps on this Mac may see the connection address. Close files before unmounting."
      )
    }
    .confirmationDialog(
      "Keep the server version?",
      isPresented: Binding(
        get: { conflict != nil }, set: { if !$0 { conflict = nil } }
      ), presenting: conflict
    ) { id in
      Button("Keep server version") {
        model.perform {
          try await model.engine?.keepServerVersion(id: id)
          try await model.refresh()
        }
      }
    } message: { _ in
      Text("Volumi will retain the local request in the journal and stop retrying it.")
    }
    .sheet(isPresented: $confirmPublish) {
      VStack(alignment: .leading, spacing: 14) {
        Text("Publish local edits").font(.title2.bold())
        Text(
          "Close editors first. Replaced or missing files stop publication. Existing metadata changes are excluded."
        )
        Text("New files and folders (optional)").font(.headline)
        Text(
          "One relative path per line. Include each new parent folder. Contents of folders are never added automatically."
        )
        TextEditor(text: $additions).font(.body.monospaced()).frame(height: 116)
        HStack {
          Spacer()
          Button("Cancel") { confirmPublish = false }.keyboardShortcut(.cancelAction)
          Button("Publish") {
            let paths = additions.split(separator: "\n").map(String.init)
            confirmPublish = false
            model.perform { try await model.publish(adding: paths) }
          }.buttonStyle(PortalAction())
        }
      }.padding(20).frame(width: 450)
    }
    .sheet(item: $editRequest) { request in
      NameSheet(model: model, request: request, name: request.initialName)
    }
  }

  struct NameSheet: View {
    let model: DriveModel
    let request: EditRequest
    @State var name: String
    @FocusState private var editingName: Bool
    @Environment(\.dismiss) private var dismiss
    var body: some View {
      VStack(alignment: .leading, spacing: 16) {
        Label(request.title, systemImage: request.kind == "mkdir" ? "folder.badge.plus" : "pencil")
          .font(.title2.bold())
        TextField("Name", text: $name).focused($editingName).accessibilityLabel("Name").clickTarget("editName")
          .onAppear { editingName = true }
        if request.location != model.editLocation {
          Text("This folder changed. Cancel and reopen the action to review the latest files.")
        }
        HStack {
          Spacer()
          Button("Cancel") { dismiss() }.keyboardShortcut(.cancelAction).clickTarget("editCancel")
          Button(request.target == nil ? "Create" : request.title) {
            guard !model.busy, request.location == model.editLocation else { return }
            dismiss()
            model.perform { [name] in
              guard request.location == model.editLocation else { throw DriveError.server("ESTALE") }
              if let target = request.target {
                try await model.change(target, kind: request.kind, name: name)
              } else {
                guard request.kind == "mkdir" else { throw HelperError.invalid }
                try await model.edit("mkdir", name: name, contents: "")
              }
            }
          }.keyboardShortcut(.defaultAction).clickTarget("editSave")
            .disabled(name.isEmpty || name == "." || name == ".." || name.contains("/") ||
              name.utf8.count > 255 || model.busy || !model.ready || request.location != model.editLocation)
        }
      }.padding(20).frame(width: 440)
    }
  }

  @FocusState private var addressFocused: Bool
  @State private var adding = false
  @State private var testing = false
  @State private var forgetting: SavedStorage?
  @State private var advanced = false
  @State private var testingExpanded = false
  @State private var draftName = "My Drive"
  @State private var address = ""
  @State private var pairCode = ""
  @State private var savedKey = false
  @State private var setup = false
  @State private var nearby = NearbyServers()
  @State private var selected: Nearby?
  @State private var trusted: SavedStorage?
  @State private var confirmed = false
  @State private var autoReconnect = false
  private var chosen: Nearby? { selected?.id == address ? selected : nil }
  private var savedTrust: SavedStorage? { trusted?.endpoint == address ? trusted : nil }
  private var changed: Bool {
    guard let prior = savedTrust?.leafSHA256, let chosen else { return false }
    return prior != chosen.identity.leafSHA256 || savedTrust?.workspace != chosen.identity.workspace
  }
  /// Same drive and address with another certificate, as after a renewal.
  private var renewed: Bool { changed && savedTrust?.leafSHA256 != nil && savedTrust?.workspace == chosen?.identity.workspace }
  private var needsApproval: Bool { chosen != nil && (savedTrust?.leafSHA256 == nil || changed) }

  /// Its name becomes the volume name in Finder.
  private var mountable: Bool { chosen != nil || savedTrust?.leafSHA256 != nil }
  private var shortCode: Bool { chosen?.identity.shortPairing == true && !savedKey }
  private var submissionCode: String? {
    if savedKey { return "" }
    return PairingCode.submission(pairCode, short: shortCode)
  }
  private var canConnect: Bool {
    let endpoint = address.trimmingCharacters(in: .whitespacesAndNewlines)
    guard !model.busy, !changed || renewed, !needsApproval || confirmed,
          !draftName.trimmingCharacters(in: .whitespacesAndNewlines).isEmpty, draftName.count <= 60,
          validAddress, !mountable || LocalHelpers.validVolumeName(draftName), submissionCode != nil else { return false }
    if shortCode {
      guard let chosen, chosen.id == endpoint, chosen.identity.pairingAvailable,
            !chosen.identity.leafSHA256.isEmpty, confirmed || savedTrust?.leafSHA256 == chosen.identity.leafSHA256
      else { return false }
    }
    return !endpoint.hasSuffix(":47831") || chosen != nil || savedTrust?.leafSHA256 != nil
  }

  private var connection: some View {
    VStack(spacing: 0) {
      Spacer()
      DriveMark(size: 94)
      Text(model.welcome ? "Welcome to Volumi" : "Open a volume").font(.largeTitle.bold()).padding(.top, 20)
      Text(model.welcome ? "Keep files on your Linux server and open them here or in Finder." : "Choose a saved connection or add private storage.")
        .font(.title3).foregroundStyle(.secondary).padding(.top, 7)
      Button { prepare() } label: {
        Label("Add Storage", systemImage: "plus").frame(minWidth: 132)
      }.controlSize(.regular).buttonStyle(PortalAction()).clickTarget("empty").padding(.top, 22)
      if model.welcome {
        HStack(spacing: 20) {
          Button("Setup Guide") { setup = true }.clickTarget("setup")
          Button("Permissions") { permissions = true }.clickTarget("permissions")
            .sheet(isPresented: $permissions) { PermissionHelp() }
          Button("Set Up Later") { model.perform { try await model.skipIntro() } }.clickTarget("later")
        }.buttonStyle(.link).padding(.top, 16)
      }
      if model.welcome {
        Text("Keep a separate backup of important files.")
          .font(.callout).foregroundStyle(.secondary).padding(.top, 14)
      }
      Spacer()

    }.frame(maxWidth: .infinity, maxHeight: .infinity)
      .background(scheme == .dark ? DriveTheme.ink : DriveTheme.paper)
      .sheet(isPresented: $setup) { SetupHelp() }
      .task { await model.loadStorage() }
  }

  private func prepare(_ entry: SavedStorage? = nil) {
    manualEntry = entry != nil
    nearby = NearbyServers()
    draftName = entry?.name ?? "My Drive"
    address = entry?.endpoint ?? ""
    pairCode = ""
    trusted = entry
    selected = nil
    confirmed = false
    autoReconnect = entry?.reconnect == true
    savedKey = entry != nil && (model.remember || autoReconnect)
    adding = true
  }

  private var validAddress: Bool {
    (try? VolumiRemoteClient.validateEndpoint(
      address.trimmingCharacters(in: .whitespacesAndNewlines))) != nil
  }

  @State private var pairHelp = false
  @State private var permissions = false
  @State private var manualEntry = false
  private var showFields: Bool {
    manualEntry || chosen != nil || (!nearby.scanning && nearby.failedHost == nil && nearby.hosts.isEmpty && nearby.results.isEmpty)
  }
  private func checkHost(_ host: Discovery.Host) {
    address = host.id
    pairCode = ""
    confirmed = false
    selected = nil
    savedKey = false
    autoReconnect = false
    Task { [nearby] in await nearby.discover(saved: [], manual: host.id, checking: host) }
  }
  private func chooseServer(_ item: Nearby) {
    address = item.id
    trusted = model.saved.first { $0.endpoint == address && $0.workspace == item.identity.workspace } ?? model.saved.first { $0.endpoint == address }
    selected = item
    if ClickCheck.tailnet { model.reviewIdentity = item.identity }
    pairCode = ""
    confirmed = false
    savedKey = !changed && savedTrust?.reconnect == true
    autoReconnect = savedKey
    // Keep the server's advertised name unchanged above the fingerprint.
    // Only the initial editable local volume label omits the pilot suffix.
    let name = item.identity.name
    let suggested = name.hasSuffix(" Trial") ? String(name.dropLast(6)) : name
    draftName = trusted?.name ?? String(suggested.prefix(60))
  }
  private var availableHosts: [Discovery.Host] {
    nearby.hosts.filter { host in
      host.id != nearby.failedHost?.id && !nearby.results.contains { $0.id == host.id }
    }
  }
  private func peerLine(_ name: String, detail: String, server: Bool, selected: Bool = false) -> some View {
    HStack(spacing: 12) {
      Image(systemName: server ? "server.rack" : "desktopcomputer")
        .font(.system(size: 21, weight: .medium)).foregroundStyle(theme.symbol)
        .frame(width: 40, height: 40).background(theme.informationSurface, in: RoundedRectangle(cornerRadius: 10))
        .accessibilityHidden(true)
      VStack(alignment: .leading, spacing: 3) {
        Text(name).font(.headline).lineLimit(1).truncationMode(.middle)
        Text(detail).font(.callout).foregroundStyle(.secondary).lineLimit(1)
      }
      Spacer()
      if selected {
        Label("Selected", systemImage: "checkmark.circle.fill").foregroundStyle(theme.symbol)
      } else {
        HStack(spacing: 5) {
          Text(server ? "Choose" : "Check").fontWeight(.semibold)
            .foregroundStyle(theme.symbol)
          Image(systemName: "chevron.right").font(.caption.bold()).foregroundStyle(theme.detail)
        }
      }
    }.padding(.horizontal,12).frame(height: 60).contentShape(Rectangle())
  }
  private var deviceList: some View {
    VStack(alignment: .leading, spacing: 0) {
      ForEach(nearby.results.filter { chosen == nil || chosen?.id == $0.id }) { item in
        Divider()
        Button { chooseServer(item) } label: {
          peerLine(item.identity.name, detail: "Volumi Server · " + (nearby.hosts.first { $0.id == item.id }?.name ?? "Private network"),
                   server: true, selected: chosen != nil)
        }.buttonStyle(.plain).clickTarget("peer").disabled(chosen != nil)
      }
      if chosen == nil && !nearby.scanning && !manualEntry {
        ForEach(availableHosts) { host in
          Divider()
          Button { checkHost(host) } label: {
            peerLine(host.name, detail: availableHosts.count == 1 ? "Linux computer · Online" :
                "Linux · " + (URL(string: host.id)?.host ?? ""), server: false)
          }.buttonStyle(.plain).clickTarget("linuxPeer").accessibilityHint("Check this computer for Volumi Server")
        }
      }
    }
  }
  private func connectionHelp(_ host: Discovery.Host) -> some View {
    VStack(alignment: .leading, spacing: 8) {
      Label(host.name, systemImage: "exclamationmark.triangle")
        .font(.headline).accessibilityAddTraits(.isHeader)
      Text(host.id).font(.callout.monospaced()).textSelection(.enabled)
      Text("Check that Volumi Server is running on port 47831 and allows this Mac. If it isn’t installed, set it up first.")
        .font(.callout).foregroundStyle(.secondary).fixedSize(horizontal: false, vertical: true)
      HStack(spacing: 12) {
        Button("Check Again") { checkHost(host) }.clickTarget("checkAgain")
        Button("Open Setup Guide") { pairHelp = true }
          .buttonStyle(PortalAction()).clickTarget("serverSetup")
      }
    }
    .padding(12).frame(maxWidth: .infinity, alignment: .leading)
    .background(DriveTheme.warningSurface)
  }

  private var privateServers: some View {
    VStack(alignment: .leading, spacing: 10) {
      VStack(spacing: 0) {
        HStack(spacing: 12) {
          Image(systemName: "point.3.connected.trianglepath.dotted").font(.title2)
            .foregroundStyle(theme.symbol).frame(width: 40).accessibilityHidden(true)
          VStack(alignment: .leading, spacing: 3) {
            HStack(spacing: 6) {
              Text("Tailscale").font(.headline)
              if nearby.connected {
                Label("Connected", systemImage: "checkmark.circle.fill").font(.caption.weight(.medium))
                  .foregroundStyle(.primary, .green).accessibilityLabel("Tailscale connected")
              }
            }
            Text(chosen == nil ? nearby.message : "Check the fingerprint before you pair.")
              .font(.callout).foregroundStyle(.secondary).fixedSize(horizontal: false, vertical: true)
          }
          Spacer()
          if nearby.scanning { ProgressView().controlSize(.small) }
          else if chosen != nil {
            Button("Change") { selected = nil; confirmed = false; address = ""; pairCode = ""; manualEntry = false; savedKey = false }
          } else {
            Button { Task { await nearby.discover(saved: model.saved.map(\.endpoint)) } } label: {
              Image(systemName: "arrow.clockwise")
            }.help("Look for servers again").accessibilityLabel("Look for servers again")
          }
        }.padding(12).background(theme.informationSurface)
        if let failed = nearby.failedHost, !manualEntry && chosen == nil {
          Divider()
          connectionHelp(failed)
        }
        if chosen == nil && nearby.results.count + (manualEntry ? 0 : availableHosts.count) > 3 {
          ScrollView { deviceList }.frame(height: 192)
        } else { deviceList }
      }.background(.background, in: RoundedRectangle(cornerRadius: 13))
        .clipShape(RoundedRectangle(cornerRadius: 13))
        .overlay(RoundedRectangle(cornerRadius: 13).stroke(.separator, lineWidth: 1))
      if !showFields {
        Button("Enter an address manually") { manualEntry = true; address = ""; addressFocused = true }
          .buttonStyle(.link)
      }
      if let chosen {
        if needsApproval {
          Text(renewed ? "This drive has a new certificate. Continue only if you renewed it. Compare this fingerprint with the one on the server, then enter a new pairing code." :
            changed ? "Server identity changed. Reconnection is blocked to protect saved changes." : "Compare this fingerprint with the one on the server.")
            .font(.callout).fixedSize(horizontal: false, vertical: true)
          Text(chosen.identity.leafSHA256).font(.system(size:11,design:.monospaced)).textSelection(.enabled)
          if changed, let old = savedTrust, old.workspace != chosen.identity.workspace,
             !model.saved.contains(where: { $0.workspace == chosen.identity.workspace }) {
            Text("This is a different drive at the same address. Your previous connection and files will stay separate.")
            Button("Pair as a Separate Drive") {
              trusted = nil
              confirmed = false
              savedKey = false
              model.remember = false
              pairCode = ""
              draftName = String(chosen.identity.name.prefix(60))
            }
          }
          if !changed || renewed { Toggle("The fingerprints match",isOn:$confirmed).clickTarget("trust") }
        }
        if !chosen.identity.pairingAvailable && !savedKey {
          Text("Create a new pairing code on the server.").foregroundStyle(.secondary)
        }
      }
    }
    .onChange(of: nearby.results.map(\.id)) {
      // A saved drive opens without a choice. Its server tells which code it takes.
      guard selected == nil, manualEntry, let trusted, trusted.leafSHA256 != nil,
            let item = nearby.results.first(where: { $0.id == trusted.endpoint }) else { return }
      selected = item
      if changed { (savedKey, autoReconnect, confirmed) = (false, false, false) }
    }
    .task {
      if !ClickCheck.enabled || ClickCheck.tailnet { await nearby.discover(saved:model.saved.map(\.endpoint)); model.reviewFailure = nearby.failureStage }
    }
  }
  private var pairing: some View {
    VStack(alignment: .leading, spacing: 16) {
      Label {
        Text("Add Storage")
      } icon: {
        Image(systemName: "externaldrive.badge.plus").foregroundStyle(theme.symbol, theme.detail)
      }.font(.title.bold())
      HStack {
        Text("Choose a server to connect this Mac.").foregroundStyle(.secondary)
        Spacer()
        Button("Setup Guide") { pairHelp = true }.buttonStyle(.link).clickTarget("guide")
      }.sheet(isPresented: $pairHelp) { SetupHelp() }
      privateServers
      if showFields {
      Grid(alignment: .leading, horizontalSpacing: 16, verticalSpacing: 14) {
        if chosen == nil {
        GridRow {
          Text("Server address")
          TextField("https://192.168.1.10:9443", text: $address).accessibilityLabel(
            "Server address").focused($addressFocused).clickTarget("address")
        }
        }
        if !savedKey {
          GridRow {
            Text("Pairing code")
            if shortCode {
              ShortPairingField(code: $pairCode).id(chosen?.identity.leafSHA256)
            } else {
              SecureField("One-time code", text: $pairCode).accessibilityLabel("Pairing code").clickTarget("code")
            }
          }
        }
        GridRow {
          Text("Drive name")
          TextField("My Drive", text: $draftName).accessibilityLabel("Drive name")
        }
      }.textFieldStyle(.roundedBorder).controlSize(.large)
      .onChange(of: address) { _, value in
        if selected?.id != value { selected = nil; confirmed = false; pairCode = "" }
        if trusted?.endpoint != value { savedKey = false; autoReconnect = false }
      }
      .onChange(of: savedKey) { _, _ in pairCode = "" }
      if address.hasSuffix(":47831") && validAddress && chosen == nil && savedTrust?.leafSHA256 == nil {
        Button("Find This Server") { Task { await nearby.discover(saved: [], manual: address) } }
          .disabled(nearby.scanning)
      }
      if !address.isEmpty && !validAddress {
        Label(
          "Use your server's private IP address and port with HTTPS.", systemImage: "info.circle"
        ).font(.callout).foregroundStyle(.secondary)
      }
      if mountable && !LocalHelpers.validVolumeName(draftName) {
        Text("Use 1–60 letters, numbers, spaces, dots, underscores or hyphens. Avoid a leading dot or outer spaces.").foregroundStyle(.primary)
      }
      if savedTrust != nil && !changed { Toggle("Use a saved Keychain login", isOn: $savedKey) }
      if !savedKey { Toggle("Save this login in Keychain", isOn: $model.remember) }
      if (chosen != nil || savedTrust?.leafSHA256 != nil) && (model.remember || savedKey) {
        Toggle("Reconnect when available", isOn: $autoReconnect)
          .disabled(model.saved.contains { $0.reconnect == true && $0.id != address + "#" + (chosen?.identity.workspace ?? savedTrust?.workspace ?? "") })
      }
      if AppChannel.development {
        DisclosureGroup("Cache options") {
          Stepper("Browser cache · \(model.budget) MiB",value:$model.budget,in:64...5120,step:64)
        }
      }
      }
      Text("After pairing, choose Mount Drive to open files in Finder.").font(
        .callout
      ).foregroundStyle(.secondary)
      HStack {
        Spacer()
        Button("Cancel") {
          pairCode = ""
          adding = false
        }.keyboardShortcut(.cancelAction).clickTarget("cancel")
        if showFields {
        Button("Connect") {
          guard canConnect, let submissionCode else { return }
          model.approvedPin = chosen?.identity.leafSHA256 ?? savedTrust?.leafSHA256
          model.expectedWorkspace = chosen?.identity.workspace ?? savedTrust?.workspace
          model.certificateRenewed = renewed && confirmed
          if savedKey { model.remember = true }
          model.reconnect = autoReconnect && model.remember
          model.driveName = draftName
          model.endpoint = address.trimmingCharacters(in: .whitespacesAndNewlines)
          model.code = submissionCode
          pairCode = ""
          adding = false
          model.perform {
            do { try await model.connect(demo: false) }
            catch DriveError.unavailable where Discovery.mayNeedLocalNetwork(model.endpoint) { throw HelperError.localNetwork }
          }
        }.keyboardShortcut(shortCode ? nil : KeyboardShortcut.defaultAction).clickTarget("connect")
          .disabled(!canConnect)
        }
      }
    }.padding(24).frame(width: 562)
      .background(scheme == .dark ? DriveTheme.ink : DriveTheme.paper)
      .tint(contrast == .increased ? .primary : scheme == .dark ? theme.detail : DriveTheme.rustInk)
      .defaultFocus($addressFocused, true)
  }

  private var tests: some View {
    VStack(alignment: .leading, spacing: 15) {
      Text("Test Drives").font(.title.bold())
      Text(
        "Each test drive has its own storage on this Mac. Disconnecting keeps its files for later. Never use personal files."
      ).foregroundStyle(.secondary)
      if !model.demos.isEmpty {
        Text("Reconnect").font(.headline)
        ScrollView {
          ForEach(model.demos) { ref in
            HStack {
              Label(ref.label, systemImage: "externaldrive")
              Spacer()
              Button("Connect") {
                testing = false
                model.perform { try await model.connect(demo: true, resuming: ref) }
              }.accessibilityLabel("Reconnect " + ref.label)
            }.padding(.vertical, 4)
          }
        }.frame(maxHeight: 190)
      }
      if let error = model.error { Text(error).foregroundStyle(.primary) }
      HStack {
        Spacer()
        Button("Cancel") { testing = false }.keyboardShortcut(.cancelAction).clickTarget("testCancel")
        Button("Create Test Drive") {
          testing = false
          model.perform { try await model.connect(demo: true) }
        }.buttonStyle(PortalAction()).clickTarget("createDemo")
      }
    }.padding(26).frame(width: 480).task { await model.loadDemos() }
  }

  private func bytes(_ value: UInt64) -> String {
    if value == 0 { return "0 bytes" }
    return ByteCountFormatter.string(fromByteCount: Int64(clamping: value), countStyle: .file)
  }

  private var mountLocked: Bool {
    !model.pending.isEmpty || model.checkout != nil || model.busy
  }

  private func sidebarAction(_ title: String, _ icon: String, action: @escaping () -> Void) -> some View {
    SidebarAction(title: title, symbol: icon, action: action)
      .frame(maxWidth: .infinity, minHeight: 30, alignment: .leading)
  }

  private var sidebar: some View {
    VStack(alignment: .leading, spacing: 14) {
      HStack(spacing: 10) {
        DriveMark(size: 38, increasedContrast: true)
        Text("Volumi").font(.title2.weight(.semibold)).fixedSize()
        Spacer(minLength: 2)
        if AppChannel.development && !captureInstalled {
          Text("DEV").font(.caption.bold()).padding(.horizontal, 6).padding(.vertical, 3)
            .foregroundStyle(.white).background(DriveTheme.rustInk, in: Capsule())
            .accessibilityLabel("Development build")
        }
      }.padding(.bottom, 8)
      Text("Volumes").font(.subheadline.bold()).foregroundStyle(.secondary)
      if model.engine == nil {
        if model.saved.isEmpty {
          Label("No saved volumes", systemImage: "externaldrive").foregroundStyle(.secondary)
        }
        if !model.saved.isEmpty {
          ScrollView {
            VStack(spacing: 2) {
              ForEach(model.saved) { entry in
                HStack(spacing: 4) {
                  SidebarAction(title: entry.name, symbol: "externaldrive",
                                menu: ("Forget Volume…", { forgetting = entry })) { prepare(entry) }
                    .frame(maxWidth: .infinity, minHeight: 30, alignment: .leading)
                    .help("Reconnect to " + entry.endpoint).clickTarget("saved")
                  ForgetButton(name: entry.name) { forgetting = entry }
                }
              }
            }
          }.frame(height: min(3, CGFloat(model.saved.count)) * 32)
        }
        sidebarAction("Add Storage", "plus") { prepare() }.clickTarget("sidebar")
        if AppChannel.development && !captureInstalled {
          Divider()
          sidebarAction("Advanced", testingExpanded ? "chevron.down" : "chevron.right") {
            testingExpanded.toggle()
          }.clickTarget("advanced").accessibilityValue(testingExpanded ? "Expanded" : "Collapsed")
          if testingExpanded {
            sidebarAction("Test Drives", "desktopcomputer") { testing = true }.clickTarget("testing")
            Text("Review previous test drives here. Save status is checked after connecting.")
              .font(.callout).fixedSize(horizontal: false, vertical: true)
          }
        }
      } else {
        Button { model.perform { try await model.navigate("/") } } label: {
          HStack(spacing: 9) {
            Image(systemName: model.demo ? "internaldrive" : "externaldrive").foregroundStyle(DriveTheme.paper)
            VStack(alignment: .leading, spacing: 3) {
              Text(model.title).font(.headline).lineLimit(1).truncationMode(.middle).help(model.title).accessibilityLabel(model.title)
              Text(model.state).font(.callout)
            }
            Spacer()
            Image(systemName: model.needsAttention ? "exclamationmark.triangle.fill" : "checkmark.circle.fill")
              .foregroundStyle(model.needsAttention ? DriveTheme.caution : DriveTheme.connected)
              .accessibilityLabel("Needs attention").accessibilityHidden(!model.needsAttention)
          }.padding(.horizontal, 12).padding(.vertical, 10)
            .background(contrast == .increased ? Color.black : DriveTheme.leaf, in: RoundedRectangle(cornerRadius: 10))
            .overlay(RoundedRectangle(cornerRadius: 10).stroke(.white.opacity(0.24)))
            .overlay(alignment: .leading) {
              Capsule().fill(DriveTheme.accent).frame(width: 4, height: 24)
            }
        }.buttonStyle(.plain).help("Go to the top of this volume")
          .contextMenu { if let entry = model.connectedEntry { Button("Forget Volume…") { forgetting = entry } } }
        if let entry = model.connectedEntry {
          HStack {
            Spacer()
            ForgetButton(name: entry.name, labeled: true) { forgetting = entry }
          }.padding(.top, -8)
        }
        Text(model.transferSummary).font(.callout).lineLimit(3).help(model.transferSummary).foregroundStyle(DriveTheme.paper.opacity(0.86))
        if model.remote == nil {
          Button("Reconnect") { model.perform { try await model.refresh() } }
        }
        transferStatus
      }
    }.frame(maxWidth: .infinity, alignment: .leading).padding(16)
  }

  @ViewBuilder private var transferStatus: some View {
      if let record = model.pending.first {
        Text("Unsaved changes: " + bytes(model.pending.reduce(0) { $0 + UInt64($1.payloadLength) }))
        if record.state == .conflict {
          Button("Review conflict…") { conflict = record.mutationID }
        } else {
          Button("Retry transfer") {
            model.perform {
              try await model.engine?.recover()
              try await model.refresh()
            }
          }
        }
      }
      if model.bridgeStatus == "conflict" {
        Text("Conflicting changes were kept. New writes are blocked.").foregroundStyle(.primary)
      } else if model.bridgeStatus == "pending" {
        if (model.demo || model.nativeRemote) && (model.developerMount || model.mountPath == nil) {
          retryButton
        } else {
          Button("Retry save") { model.perform { try await model.retryBridge() } }
        }
      }
      if model.developerMount && (model.demo || model.saveNeedsReview) {
        Button("Recheck storage") { model.perform { try await model.recheckStorage() } }
        if model.saveNeedsReview {
          Text("Checking storage cannot undo a failed write.").font(.callout).foregroundStyle(.secondary)
        }
      }
      if let checkout = model.checkout {
        Button("Open local copy") { NSWorkspace.shared.open(checkout.root) }
        Button("Publish edits…") {
          additions = ""
          confirmPublish = true
        }
        Button("Detach local copy") {
          model.checkout = nil
          model.notice = "Local files retained at " + checkout.root.path
        }
      }
      if AppChannel.development && !captureInstalled {
      DisclosureGroup("Advanced", isExpanded: $advanced) {
        VStack(alignment: .leading, spacing: 10) {
          Button("Copy Diagnostics", systemImage: "doc.on.doc") {
            var lines = ["Server: " + model.endpoint, "State: " + model.state, "Journal: " + model.bridgeStatus]
            if let r = model.remote { lines.append("Revision: " + String(r.revision)) }
            NSPasteboard.general.clearContents()
            NSPasteboard.general.setString(lines.joined(separator: "\n"), forType: .string)
          }.help("Copies the server address, connection state, journal status and revision.")
          if let path = model.mountPath, !model.mountUnverified {
            Text(model.developerMount ? "NFS" : "WebDAV")
            Button("Copy path") {
              NSPasteboard.general.clearContents()
              NSPasteboard.general.setString(path, forType: .string)
            }
          } else if !model.mountUnverified && model.checkout == nil {
            Button("Check out folder") { model.perform { try await model.checkOutFolder() } }
              .disabled(!model.ready || model.files.isEmpty)
            if model.demo {
              Button("Mount with WebDAV…") { mountConfirmation = true }.disabled(
                mountLocked || !model.ready)
            }
          }
        }.font(.callout).padding(.top, 8)
      }
  }

  }

  private func meter(_ title: String, used: UInt64, limit: UInt64, color: Color) -> some View {
    VStack(alignment: .leading, spacing: 5) {
      Text(title).fontWeight(.semibold)
      if limit > 0 {
        ProgressView(value: Double(min(used,limit)), total: Double(limit))
          .tint(contrast == .increased ? .white : color)
          .accessibilityLabel(title).accessibilityValue(bytes(used) + " of " + bytes(limit))
        Text(bytes(used) + " of " + bytes(limit)).monospacedDigit().lineLimit(1).minimumScaleFactor(0.85)
      } else { Text("Limit unavailable") }
    }.frame(maxWidth: .infinity, alignment: .leading)
  }

  @ViewBuilder private func capacity(compact: Bool) -> some View {
    if model.engine != nil {
      VStack(alignment: .leading, spacing: compact ? 9 : 15) {
        if let storage = model.remote {
          meter("Drive storage", used: storage.used, limit: storage.quota, color: Color(nsColor: DriveTheme.rgb(DriveTheme.darkRust)))
          Text(bytes(storage.free) + " free for new files").monospacedDigit()
            .help("New files leave some room, so that open files can be saved and deleting always works.")
          if let advice = storage.spaceAdvice {
            Label(advice, systemImage: "exclamationmark.triangle")
              .fixedSize(horizontal: false, vertical: true)
          }
          if storage.nearChangeLimit {
            Label("\(storage.changesLeft.formatted()) changes left. \(storage.writableBytes == nil ? "This drive then becomes read-only." : "After that you can only delete.") Copy its files to a new drive.", systemImage: "exclamationmark.triangle")
              .fixedSize(horizontal: false, vertical: true)
          }
        } else { Text("Drive storage unavailable") }
        if model.developerMount {
          if model.localFirstMount {
            EmptyView() // it keeps whole files on this Mac, not a read cache
          } else if let cache = model.driveCache, !model.mountUnverified {
            meter("Drive cache in memory", used: cache.used, limit: cache.limit, color: DriveTheme.paper)
              .help("Clean file data in memory. Writes are tracked separately in Storage settings.")
          } else { Text("Drive cache unavailable") }
        } else if let j = model.journal, j.cleanBytes + j.dirtyBytes > 0 || AppChannel.development {
          meter("Browser cache", used: j.cleanBytes + j.dirtyBytes, limit: j.cacheBudgetBytes, color: DriveTheme.paper)
            .help("File data cached on this Mac. See Storage for the separate memory cache.")
        } else if model.journal == nil { Text("Mac cache unavailable") }
      }.font(.callout).foregroundStyle(DriveTheme.paper).padding(.horizontal, 16).padding(.vertical, compact ? 8 : 16)
    }
  }

  private var workspace: some View {
    GeometryReader { available in
      split(width: available.size.width)
    }
  }

  private func split(width: CGFloat) -> some View {
    NavigationSplitView {
      GeometryReader { column in
        let compact = column.size.height < 560 || column.size.width < 235
        VStack(spacing: 0) {
        ViewThatFits(in: .vertical) {
          sidebar.frame(width: column.size.width).fixedSize(horizontal: false, vertical: true)
          ScrollView { sidebar.frame(width: column.size.width) }
        }
        Spacer(minLength: 0)
        capacity(compact: compact).layoutPriority(1).padding(.bottom, compact ? 4 : 12)
        }
        .frame(width: column.size.width, height: column.size.height, alignment: .top)
      }
      .foregroundStyle(DriveTheme.paper)
      .tint(Color(nsColor: DriveTheme.rgb(DriveTheme.darkRust)))
      .environment(\.colorScheme, .dark)
      .background(SidebarDividerPreference().frame(width: 0, height: 0))
      .navigationSplitViewColumnWidth(min: 220, ideal: min(274, max(230, width * 0.25)),
                                       max: min(360, max(240, width - 570)))
      .background {
        if contrast == .increased { Color.black }
        else {
          let base = scheme == .dark ? DriveTheme.ink : DriveTheme.nightLeaf
          if reduceTransparency || BrowserPreferences.shared.solidSidebar { base }
          else {
            Rectangle().fill(DriveTheme.sidebar)
              .overlay(base.opacity(scheme == .dark ? 0.92 : 0.84)).allowsHitTesting(false)
          }
        }
      }
    } detail: {
      if model.engine == nil { connection } else {
        VStack(spacing: 0) {
          HStack {
            Image(nsImage: NSWorkspace.shared.icon(for: model.directory == "/" ? .volume : .folder))
              .resizable().frame(width: 24, height: 24).accessibilityHidden(true)
            VStack(alignment: .leading, spacing: 2) {
              Text(model.directory == "/" ? model.title : (model.directory as NSString).lastPathComponent)
                .font(.title3.weight(.semibold)).lineLimit(1).truncationMode(.middle).help(model.directory)
              Text(model.mountPath == nil && model.ready ? "Connected · Not mounted" : model.subtitle)
                .font(.callout).foregroundStyle(.secondary).lineLimit(2)
            }
            Spacer(minLength: 6)
            Button(copyFeedback == nil ? "Copy Path" : "Copied",
                   systemImage: copyFeedback == nil ? "doc.on.doc" : "checkmark") {
              copyFolder(command: false)
            }
            .controlSize(.small)
            .contextMenu {
              Button("Copy cd Command") { copyFolder(command: true) }
            }
            .disabled(!canCopy)
            .help(canCopy ? "Copy this folder's Finder path. Right-click for a cd command." : "Mount the drive and wait for it to be ready to copy a path.")
            .accessibilityHint(canCopy ? "Copies the current folder's absolute path" : "Requires a verified Finder mount")
            .onChange(of: model.directory) { copyFeedback = nil }
          }.padding(.horizontal, 16).padding(.vertical, 12)
            .background(scheme == .dark ? DriveTheme.ink : DriveTheme.paper)
          if let problem = model.shownMountProblem {
            HStack {
              Label("Mount failed. " + problem, systemImage: "exclamationmark.triangle")
              Spacer(minLength: 8)
              Button("Dismiss") {
                if model.otherError == nil { model.error = nil }
                model.mountProblem = nil
              }
            }.padding(10).frame(maxWidth: .infinity,alignment: .leading).background(DriveTheme.warningSurface)
          } else if (!model.ready || model.localFirstMount) && model.needsAttention {
            HStack { // here, because the sidebar can be hidden
              Label(model.transferSummary, systemImage: "exclamationmark.triangle")
              Spacer(minLength: 8)
              LocalFirstActions(model: model)
            }.padding(10).frame(maxWidth: .infinity,alignment: .leading).background(DriveTheme.warningSurface)
          }
          FileBrowser(model: model, begin: begin)
        }
      }
    }.navigationSplitViewStyle(.balanced)
  }

  private func begin(_ kind: String, _ item: DriveEntry? = nil) {
    guard editRequest == nil, model.ready, (kind == "mkdir" ? model.canCreateFolder : model.mountPath == nil), !model.busy else { return }
    var name = ""
    if kind == "mkdir" {
      let names = Set(model.files.map { ($0.path as NSString).lastPathComponent })
      name = "New Folder"
      var number = 2
      while names.contains(name) {
        name = "New Folder " + String(number)
        number += 1
      }
    } else {
      guard let item, ["rename", "link", "symlink"].contains(kind) else { return }
      name = kind == "rename" ? (item.path as NSString).lastPathComponent : ""
    }
    editRequest = EditRequest(location: model.editLocation, kind: kind, target: item, initialName: name)
  }
}
