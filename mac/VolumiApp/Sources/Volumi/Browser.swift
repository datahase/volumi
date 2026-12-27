import AppKit
import SwiftUI
import UniformTypeIdentifiers
import VolumiCore

struct BrowserRow: Identifiable {
    let entry: DriveEntry
    let name: String
    let kind: String
    let type: UTType
    @MainActor @ViewBuilder var icon: some View {
        let image = NSWorkspace.shared.icon(for: type)
        if image.isValid {
            Image(nsImage: image).resizable().scaledToFit()
        } else {
            Image(systemName: entry.kind == "dir" ? "folder" : entry.kind == "symlink" ? "link" : "doc")
        }
    }
    var id: Data { Data(entry.path.utf8) }
    var size: UInt64 { entry.size ?? 0 }
    var modified: Int64 { entry.modifiedNs ?? 0 }

    init(_ item: DriveEntry) {
        entry = item
        name = (item.path as NSString).lastPathComponent
        switch item.kind {
        case "dir": type = .folder; kind = "Folder"
        case "symlink": type = .symbolicLink; kind = "Symbolic link"
        default:
            let ext = (name as NSString).pathExtension
            type = ext.isEmpty ? .data : UTType(filenameExtension: ext) ?? .data
            kind = type.localizedDescription ?? (ext.isEmpty ? "File" : ext.uppercased() + " file")
        }
    }

    // Directory pages expose names, not BSD hidden flags. Filter the leaf
    // only, so a visible child of a dot folder remains reachable.
    static func listing(_ entries: [DriveEntry], query: String, order: [KeyPathComparator<Self>],
                        showHidden: Bool = false) -> [Self] {
        entries.lazy.filter { entry in
            let name = (entry.path as NSString).lastPathComponent
            return (showHidden || name.utf8.first != 0x2e) &&
                (query.isEmpty || name.localizedStandardContains(query))
        }.map(Self.init).sorted(using: order)
    }
}

struct FileBrowser: View {
    let model: DriveModel
    let begin: (String, DriveEntry?) -> Void
    @State private var query = ""
    @FocusState private var searching: Bool
    @FocusState private var gridFocused: Bool
    @Bindable private var preferences = BrowserPreferences.shared
    @Environment(\.layoutDirection) private var layoutDirection
    @State private var selection: Set<Data> = []
    @State private var showTrash = false
    @State private var sort = [KeyPathComparator(\BrowserRow.name, comparator: .localizedStandard)]
    @State private var rows: [BrowserRow] = []
    private var canEdit: Bool {
        model.ready && model.checkout == nil && model.mountPath == nil && !model.mountUnverified
    }
    private func reload() {
        rows = BrowserRow.listing(model.files, query: query, order: sort, showHidden: BrowserPreferences.shared.showHidden)
        selection.formIntersection(rows.map(\.id))
    }
    private func go(_ path: String) {
        model.perform { try await model.navigate(path) }
    }
    @State private var trashRequest: TrashRequest?
    private var trashHelp: String {
        if model.mountPath != nil || model.mountUnverified { return "Unmount this drive to use Trash in Volumi." }
        if selected.count > TrashRequest.most { return "Choose up to \(TrashRequest.most) items at a time." }
        return canEdit ? "Move to Trash" : "Finish pending work and reconnect to use Trash."
    }
    private func canTrash(_ rows: [BrowserRow]) -> Bool {
        canEdit && !model.busy && (1...TrashRequest.most).contains(rows.count) && rows.allSatisfy { TrashRequest.allows($0.entry.path) }
    }
    private func confirmTrash(_ rows: [BrowserRow]) {
        guard canTrash(rows) else { return }
        trashRequest = TrashRequest(items: rows.map(\.entry), location: model.editLocation)
    }
    @State private var mountRequest: BrowserRow?
    private func inspect(_ row: BrowserRow, using application: URL? = nil) {
        if row.entry.kind == "dir" {
            model.perform { try await model.inspect(row.entry) }
        } else if row.entry.kind == "symlink" {
            // Following an untrusted link could leave the drive.
            model.notice = "“\(row.name)” is a link to “\(row.entry.target ?? "an unknown location")”. Open the original item instead."
        } else if model.mountPath == nil {
            mountRequest = row
        } else {
            model.perform { try await model.openDocument(row, using: application) }
        }
    }
    private var selected: [BrowserRow] { rows.filter { selection.contains($0.id) } }
    private var paths: [String] {
        var result = ["/"]
        for part in model.directory.split(separator: "/") {
            result.append((result.last! as NSString).appendingPathComponent(String(part)))
        }
        return result
    }

    private var navigation: some View {
        HStack(spacing: 10) {
            ControlGroup {
                Button("Back", systemImage: "chevron.left") {
                    model.perform { try await model.travel(back: true) }
                }.disabled(model.backPaths.isEmpty).keyboardShortcut("[").help("Back")
                Button("Forward", systemImage: "chevron.right") {
                    model.perform { try await model.travel(back: false) }
                }.disabled(model.forwardPaths.isEmpty).keyboardShortcut("]").help("Forward")
            }.labelStyle(.iconOnly).fixedSize()
            ViewThatFits(in: .horizontal) {
                HStack(spacing: 6) {
                    ForEach(paths, id: \.self) { path in
                        if path != "/" {
                            Image(systemName: "chevron.right").font(.caption2).foregroundStyle(.secondary)
                                .accessibilityHidden(true)
                        }
                        Button(path == "/" ? model.title : (path as NSString).lastPathComponent) { go(path) }
                            .lineLimit(1).fixedSize().buttonStyle(.plain)
                            .fontWeight(path == model.directory ? .semibold : .regular)
                            .clickTarget(path == "/" ? "rootBreadcrumb" : "childBreadcrumb")
                            .help(path).accessibilityHint("Browse this folder")
                    }
                }.fixedSize()
                HStack(spacing: 4) {
                    if paths.count > 1 {
                        Button { go("/") } label: { Image(systemName: "externaldrive") }
                            .buttonStyle(.plain).clickTarget("rootBreadcrumb")
                            .accessibilityLabel(model.title).help(model.title)
                    }
                    Menu {
                        ForEach(paths.reversed(), id: \.self) { path in
                            Button(path == "/" ? model.title : (path as NSString).lastPathComponent) { go(path) }
                        }
                    } label: {
                        Text(model.directory == "/" ? model.title : (model.directory as NSString).lastPathComponent)
                            .lineLimit(1).truncationMode(.middle)
                    }.menuStyle(.borderlessButton).help(model.directory)
                }
            }.frame(maxWidth: .infinity, alignment: .leading)
                Picker("View as", selection: $preferences.iconView) {
                    Label("List", systemImage: "list.bullet").tag(false).help("List")
                    Label("Icons", systemImage: "square.grid.2x2").tag(true).help("Icons")
                }
                .pickerStyle(.segmented).labelsHidden().labelStyle(.iconOnly)
                .controlSize(.small).frame(width: 70).clickTarget("browserView")
                .onChange(of: preferences.iconView) {
                    if preferences.iconView { gridFocused = true }
                }
            Button("New Folder", systemImage: "folder.badge.plus") { begin("mkdir", nil) }
                .fixedSize().clickTarget("new").disabled(!model.canCreateFolder)
            if model.demo && AppChannel.development {
                Menu("Tools", systemImage: "wrench.and.screwdriver") {
                    Button("Create Sample Project") { model.perform { try await model.sample() } }
                }.labelStyle(.iconOnly).fixedSize().help("Tools").disabled(!canEdit)
            }
            HStack(spacing: 5) {
                Button("Find in folder", systemImage: "magnifyingglass") { searching = true }
                    .labelStyle(.iconOnly).buttonStyle(.plain).foregroundStyle(.secondary)
                    .keyboardShortcut("f").help("Find in this folder")
                TextField("Search folder", text: $query).textFieldStyle(.plain)
                    .focused($searching).clickTarget("search")
                    .onExitCommand { query = ""; searching = false }
                    .accessibilityLabel("Search this folder by name")
                if !query.isEmpty {
                    Button("Clear", systemImage: "xmark.circle.fill") { query = "" }
                        .labelStyle(.iconOnly).buttonStyle(.plain)
                }
            }.padding(.horizontal, 8).padding(.vertical, 5)
                .background(.quaternary, in: RoundedRectangle(cornerRadius: 7))
                .frame(minWidth: 105, idealWidth: 142, maxWidth: 180)
        }.padding(.horizontal, 14).padding(.vertical, 10)
    }

    @ViewBuilder private func actions(_ row: BrowserRow) -> some View {
        Button("Open") { inspect(row) }
        if row.entry.kind == "file", row.entry.mode & 0o111 == 0, model.mountPath != nil {
            Menu("Open With") {
                ForEach(NSWorkspace.shared.urlsForApplications(toOpen: row.type), id: \.self) { url in
                    Button(url.deletingPathExtension().lastPathComponent) { inspect(row, using: url) }
                }
                Divider()
                Button("Show in Finder") {
                    model.perform { try await model.openDocument(row, reveal: true) }
                }
            }
        }
        if canEdit {
            Button("Rename…") { begin("rename", row.entry) }
            if AppChannel.development {
                Menu("Advanced") {
                    Button("Create Symbolic Link…") { begin("symlink", row.entry) }
                    if row.entry.kind == "file" {
                        Button("Create Hard Link…") { begin("link", row.entry) }
                        Button(row.entry.mode & 0o100 == 0 ? "Allow Owner Execution" : "Remove Owner Execution") {
                            model.perform { try await model.change(row.entry, kind: "chmod") }
                        }
                    }
                }
            }
        }
        if TrashRequest.allows(row.entry.path) {
            Divider()
            trashButton([row])
        }
    }

    private func trashButton(_ rows: [BrowserRow]) -> some View {
        Button(!canEdit ? trashHelp : rows.count == 1 ? "Move to Trash…" : "Move \(rows.count) Items to Trash…", systemImage: "trash") {
            confirmTrash(rows)
        }.disabled(!canTrash(rows))
    }

    /// A right-click outside the selection acts on the clicked item only.
    @ViewBuilder private func menu(_ picked: [BrowserRow]) -> some View {
        if picked.count > 1 { trashButton(picked) } else if let row = picked.first { actions(row) }
        if model.canCreateFolder { Button("New Folder") { begin("mkdir", nil) } }
    }

    private var table: some View {
        Table(rows, selection: $selection, sortOrder: $sort) {
            TableColumn("Name", value: \.name) { row in
                HStack(spacing: 8) {
                    let size: CGFloat = BrowserPreferences.shared.compactRows ? 16 : 21
                    row.icon.frame(width: size, height: size).accessibilityHidden(true)
                    Text(row.name).lineLimit(1).truncationMode(.middle).help(row.name)
                }.padding(.vertical, BrowserPreferences.shared.compactRows ? 1 : 3)
            }.width(min: 130, ideal: 175)
            TableColumn("Date Modified", value: \.modified) { row in
                if row.modified > 0 {
                    Text(Date(timeIntervalSince1970: Double(row.modified) / 1e9),
                         format: .dateTime.month(.abbreviated).day().year().hour().minute())
                        .lineLimit(1)
                } else { Text("–") }
            }.width(min: 119, ideal: 144)
            TableColumn("Size", value: \.size) { row in
                Text(row.entry.kind == "file" ? ByteCountFormatter.string(fromByteCount: Int64(clamping: row.size), countStyle: .file) : "–")
                    .monospacedDigit()
            }.width(min: 64, ideal: 72)
            TableColumn("Kind", value: \.kind) { row in
                Text(row.kind).lineLimit(1).help(row.kind)
            }.width(min: 70, ideal: 88)
        }
        .contextMenu(forSelectionType: Data.self) { ids in
            menu(rows.filter { ids.contains($0.id) })
        } primaryAction: { ids in
            if ids.count == 1, let row = rows.first(where: { ids.contains($0.id) }) { inspect(row) }
        }
        .onKeyPress(.return, action: openSelection)
    }

    private func openSelection() -> KeyPress.Result {
        guard !searching, !model.busy, selected.count == 1 else { return .ignored }
        inspect(selected[0])
        return .handled
    }

    private func moveSelection(_ direction: MoveCommandDirection, columns: Int) {
        guard !rows.isEmpty else { return }
        guard let index = rows.firstIndex(where: { selection.contains($0.id) }) else {
            selection = [rows[0].id]
            return
        }
        let destination: Int
        switch direction {
        case .up: destination = index - columns
        case .down:
            guard (index / columns + 1) * columns < rows.count else { return }
            destination = min(rows.count - 1, index + columns)
        case .left: destination = index + (layoutDirection == .rightToLeft ? 1 : -1)
        case .right: destination = index + (layoutDirection == .rightToLeft ? -1 : 1)
        default: return
        }
        if rows.indices.contains(destination) { selection = [rows[destination].id] }
    }

    private func tile(_ row: BrowserRow) -> some View {
        let active = selection.contains(row.id)
        return VStack(spacing: 6) {
            row.icon.frame(width: 62, height: 62).accessibilityHidden(true)
            Text(row.name).lineLimit(2, reservesSpace: true).truncationMode(.middle)
                .multilineTextAlignment(.center)
        }
        .padding(8).frame(maxWidth: .infinity)
        .background {
            if active {
                RoundedRectangle(cornerRadius: 9).fill(Color.accentColor.opacity(0.16))
                    .overlay(RoundedRectangle(cornerRadius: 9).strokeBorder(Color.accentColor, lineWidth: 1.5))
            }
        }
        .contentShape(Rectangle())
        .help(row.name)
        .onTapGesture(count: 2) { selection = [row.id]; gridFocused = true; inspect(row) }
        .onTapGesture {
            if NSEvent.modifierFlags.contains(.command) { selection.formSymmetricDifference([row.id]) } else { selection = [row.id] }
            gridFocused = true
        }
        .contextMenu { menu(active ? selected : [row]) }
        .accessibilityElement(children: .ignore)
        .accessibilityLabel(row.name)
        .accessibilityValue(row.kind)
        .accessibilityAddTraits(active ? [.isButton, .isSelected] : .isButton)
        .accessibilityAction { inspect(row) }
    }

    private var icons: some View {
        GeometryReader { bounds in
            // One column calculation drives layout and vertical key movement.
            let count = max(1, Int((bounds.size.width - 16) / 128))
            let columns = Array(repeating: GridItem(.flexible(minimum: 0), spacing: 8), count: count)
            ScrollViewReader { proxy in
                ScrollView {
                    LazyVGrid(columns: columns, spacing: 12) {
                        ForEach(rows) { row in tile(row).id(row.id) }
                    }
                    .padding(12)
                    .frame(minHeight: bounds.size.height, alignment: .top)
                    .background {
                        Color.clear.contentShape(Rectangle())
                            .onTapGesture { selection = []; gridFocused = true }
                            .contextMenu {
                                if model.canCreateFolder { Button("New Folder") { begin("mkdir", nil) } }
                            }
                    }
                }
                .focusable()
                .focused($gridFocused)
                .onMoveCommand { moveSelection($0, columns: count) }
                .onKeyPress(.return, action: openSelection)
                .onChange(of: selection, initial: true) {
                    if selection.count == 1, let only = selection.first { proxy.scrollTo(only) }
                }
                .onChange(of: Data(model.directory.utf8)) {
                    if let first = rows.first { proxy.scrollTo(first.id, anchor: .top) }
                }
            }
        }
    }

    private var contents: some View {
        Group {
            if preferences.iconView { icons } else { table }
        }
        .overlay {
            if rows.isEmpty && !model.busy {
                if model.remote == nil {
                    ContentUnavailableView("Drive unavailable", systemImage: "wifi.exclamationmark",
                        description: Text("Check your connection and choose Reconnect."))
                } else if !query.isEmpty {
                    ContentUnavailableView.search(text: query).allowsHitTesting(false)
                } else if !model.files.isEmpty && !BrowserPreferences.shared.showHidden {
                    ContentUnavailableView("No visible items", systemImage: "eye.slash",
                        description: Text("Choose Show Hidden Files in the View menu to see these items."))
                        .allowsHitTesting(false)
                } else {
                    ContentUnavailableView("Empty folder", systemImage: "folder",
                        description: Text(model.canCreateFolder ? "Choose New Folder or press Shift-Command-N." : "No items here."))
                        .allowsHitTesting(false)
                }
            }
        }
    }

    var body: some View {
        VStack(spacing: 0) {
            navigation
            Divider()
            contents
            Divider()
            HStack {
                Text("\(rows.count) " + (rows.count == 1 ? "item" : "items"))
                if selected.count > 1 { Text("(\(selected.count) selected)") }
                if selected.count == 1 {
                    Button("Open") { inspect(selected[0]) }
                        .keyboardShortcut("o").controlSize(.small)
                }
                if selected.contains(where: { TrashRequest.allows($0.entry.path) }) {
                    Button("Move to Trash", systemImage: "trash") { confirmTrash(selected) }
                        .keyboardShortcut(.delete, modifiers: .command)
                        .controlSize(.small).labelStyle(.iconOnly).help(trashHelp).clickTarget("trash")
                        .disabled(searching || !canTrash(selected))
                }
                Spacer()
                Button("Show Trash") { showTrash = true }
                    .controlSize(.small).clickTarget("showTrash").disabled(model.remote == nil)
                if let undo = model.trashHistory.last {
                    Button("Undo Move to Trash", systemImage: "arrow.uturn.backward") {
                        model.perform { try await model.undoTrash(undo) }
                    }
                    .keyboardShortcut("z").controlSize(.small).clickTarget("undoTrash")
                    .disabled(searching || !canEdit || model.busy)
                    .help(canEdit ? "Restore \(undo.request.name) to the original folder" : trashHelp)
                } else if let storage = model.remote {
                    Text(ByteCountFormatter.string(fromByteCount: Int64(clamping: storage.free), countStyle: .file) + " free for new files")
                }
            }.font(.callout).foregroundStyle(.secondary).padding(.horizontal, 16).frame(height: 34)
        }
        .confirmationDialog("Mount this drive to open the file?", isPresented: Binding(
            get: { mountRequest != nil }, set: { if !$0 { mountRequest = nil } }
        ), titleVisibility: .visible, presenting: mountRequest) { row in
            Button("Mount and Open") {
                model.perform {
                    guard model.mountPath == nil, model.ready else { throw HelperError.busy }
                    try await model.toggleMount()
                    try await model.openDocument(row)
                }
            }
            Button("Cancel", role: .cancel) {}
        } message: { row in
            if model.nativeRemote {
                Text("Mount this writable drive to open the document in its Mac app. Other users may see it. Direct execution is blocked. Keep separate copies and close files before unmounting.")
            } else { Text("Open “\(row.name)” from a file transfer mount. Links and executable permissions are unsupported. Other apps and users may see this drive. Use disposable files only and close files before disconnecting.") }
        }
        .sheet(isPresented: $showTrash) { TrashView(model: model) }
        .alert("Move \(trashRequest?.name ?? "") to Trash?", isPresented: Binding(
            get: { trashRequest != nil }, set: { if !$0 { trashRequest = nil } }
        ), presenting: trashRequest) { request in
            Button("Move to Trash", role: .destructive) {
                model.perform { try await model.moveToTrash(request) }
            }
            Button("Cancel", role: .cancel) {}
        } message: { request in
            let target = request.items.count > 1 ? "These items and everything in them" :
                request.items[0].kind == "dir" ? "This folder and all its contents" : "This item"
            Text("\(target) will still use drive space. Choose Show Trash to put things back later.")
        }
        .onAppear { reload() }
        .onChange(of: Data(model.directory.utf8)) { selection = []; query = ""; reload() }
        .onChange(of: model.files) { reload() }
        .onChange(of: model.files.map { Data($0.path.utf8) }) { reload() }
        .onChange(of: BrowserPreferences.shared.showHidden) { reload() }
        .onChange(of: query) { reload() }
        .onChange(of: sort) { reload() }
    }
}

