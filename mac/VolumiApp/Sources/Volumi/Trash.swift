import Foundation
import SwiftUI
import VolumiCore

struct TrashRequest {
    /// One transaction holds 64 steps. Two make the folder and its note.
    static let most = 62
    let items: [DriveEntry]
    let location: DriveModel.EditLocation
    let container = "/.volumi-trash-" + UUID().uuidString

    var name: String {
        items.count == 1 ? "“\(Self.leaf(items[0]))”" : "\(items.count) items"
    }
    /// All items come from one folder, so their names differ.
    func destination(_ item: DriveEntry) -> String { container + "/" + Self.leaf(item) }
    var parent: String { ((items.first?.path ?? "/") as NSString).deletingLastPathComponent }
    /// Where each item came from, as the server's own Trash records it.
    func note() throws -> Data {
        struct Note: Encodable { let at: Int64; let items: [String: String] }
        return try JSONEncoder().encode(Note(at: Int64(Date().timeIntervalSince1970 * 1e9),
            items: Dictionary(uniqueKeysWithValues: items.map { (Self.leaf($0), $0.path) })))
    }

    static func leaf(_ item: DriveEntry) -> String { (item.path as NSString).lastPathComponent }
    static func allows(_ path: String) -> Bool {
        path != "/" && !path.hasPrefix("/.volumi-trash-")
    }
}

struct TrashUndo {
    let request: TrashRequest
    let parentInode: UInt64
    let receipt: DriveReceipt
}

private enum TrashFailure: LocalizedError {
    case mounted, changed, occupied, noFolder, overlap, oldServer
    var errorDescription: String? {
        switch self {
        case .mounted: "Unmount this drive before moving or restoring items in Volumi."
        case .changed: "The item or its folder changed. Refresh the drive and check the original and Trash folders."
        case .occupied: "An item already has this name. Rename it in the original folder, then try again."
        case .noFolder: "The original folder no longer exists. Create it again, or drag the item out of the Trash folder in Finder."
        case .overlap: "Some of these items belong in the same place. Put them back one at a time."
        case .oldServer: "This server is too old to list the Trash. Choose View > Show Hidden Files and open the .volumi-trash folders at the top of the drive."
        }
    }
}

extension DriveModel {
    private func trashWriter(_ location: EditLocation) async throws -> VolumiSyncEngine {
        guard mountPath == nil, !mountUnverified else { throw TrashFailure.mounted }
        guard let engine, ready, checkout == nil, editLocation == location else { throw TrashFailure.changed }
        try await requireIndependentWriter()
        guard try await engine.client.status().revision == location.revision,
              editLocation == location, ready, mountPath == nil, checkout == nil else { throw TrashFailure.changed }
        return engine
    }

    // A single server transaction creates a fresh private container and moves
    // every subtree. mkdir fails on collision. No recursive unlink or purge.
    func moveToTrash(_ request: TrashRequest) async throws {
        guard (1...TrashRequest.most).contains(request.items.count), request.parent.utf8.elementsEqual(directory.utf8),
              request.items.allSatisfy({ item in TrashRequest.allows(item.path) &&
                  files.contains { $0.path.utf8.elementsEqual(item.path.utf8) && $0 == item } })
        else { throw TrashFailure.changed }
        let engine = try await trashWriter(request.location)
        let parent = try await engine.client.stat(request.parent)
        guard parent.kind == "dir", parent.path.utf8.elementsEqual(request.parent.utf8),
              try await engine.client.status().revision == request.location.revision,
              editLocation == request.location, ready, mountPath == nil, checkout == nil
        else { throw TrashFailure.changed }
        let receipt = try await engine.apply([
            .init("mkdir", request.container, mode: 0o700),
            .init("setxattr", request.container, key: "dev.volumi.trash", data: try request.note())
        ] + request.items.map { .init("rename", $0.path, to: request.destination($0)) }, at: request.location.revision)
        guard self.engine === engine else { throw TrashFailure.changed }
        trashHistory.append(.init(request: request, parentInode: parent.inode, receipt: receipt))
        try await refresh()
    }

    /// Server rename can replace files and empty folders. Require explicit
    /// absence and pin the whole check to the same revision as the mutation.
    private func putBack(_ moves: [(from: String, to: String)], _ engine: VolumiSyncEngine, _ location: EditLocation) async throws {
        for (i, move) in moves.enumerated() {
            guard TrashRequest.allows(move.to) else { throw TrashFailure.changed }
            for other in moves[..<i] where move.to == other.to || move.to.hasPrefix(other.to + "/") || other.to.hasPrefix(move.to + "/") {
                throw TrashFailure.overlap
            }
            do {
                guard try await engine.client.stat((move.to as NSString).deletingLastPathComponent).kind == "dir"
                else { throw TrashFailure.noFolder }
            } catch DriveError.server("ENOENT"), DriveError.server("ENOTDIR") { throw TrashFailure.noFolder }
            do {
                _ = try await engine.client.stat(move.to)
                throw TrashFailure.occupied
            } catch DriveError.server("ENOENT") {}
        }
        guard try await engine.client.status().revision == location.revision,
              editLocation == location, ready, mountPath == nil, checkout == nil
        else { throw TrashFailure.changed }
        try await engine.apply(moves.map { .init("rename", $0.from, to: $0.to) }, at: location.revision)
        guard self.engine === engine else { throw TrashFailure.changed }
    }

    func trashed() async throws -> TrashPage {
        guard let engine else { throw TrashFailure.changed }
        do { return try await engine.client.trash() }
        catch DriveError.server(let code) where ["ENOENT", "EINVAL", "HTTP_404", "HTTP_405"].contains(code) { throw TrashFailure.oldServer }
    }

    /// Items without a note, from before there was one, go to the open folder.
    func putBack(_ items: [TrashPage.Item]) async throws {
        guard (1...TrashRequest.most).contains(items.count) else { throw TrashFailure.changed }
        let location = editLocation
        let engine = try await trashWriter(location)
        try await putBack(items.map { ($0.path, $0.origin ?? (directory as NSString)
            .appendingPathComponent(($0.path as NSString).lastPathComponent)) }, engine, location)
        // Their folders are empty now, so an earlier Undo has nothing to undo.
        let folders = Set(items.map { ($0.path as NSString).deletingLastPathComponent })
        trashHistory.removeAll { folders.contains($0.request.container) }
        try await refresh()
    }

    func undoTrash(_ undo: TrashUndo) async throws {
        let request = undo.request
        let location = editLocation
        guard trashHistory.last?.receipt.id == undo.receipt.id,
              request.location.engine == location.engine, location.revision >= undo.receipt.revision
        else { throw TrashFailure.changed }
        let engine = try await trashWriter(location)
        let parent = try await engine.client.stat(request.parent)
        let container = try await engine.client.stat(request.container)
        // Rename preserves the content version. The new container's version
        // is the revision of its creation and changes if its children change.
        guard parent.path.utf8.elementsEqual(request.parent.utf8), parent.kind == "dir",
              parent.inode == undo.parentInode,
              container.path.utf8.elementsEqual(request.container.utf8), container.kind == "dir",
              container.version == undo.receipt.revision else { throw TrashFailure.changed }
        for item in request.items {
            let stored = try await engine.client.stat(request.destination(item))
            guard stored.path.utf8.elementsEqual(request.destination(item).utf8),
                  stored.inode == item.inode, stored.kind == item.kind,
                  stored.version == item.version else { throw TrashFailure.changed }
        }
        try await putBack(request.items.map { (request.destination($0), $0.path) }, engine, location)
        trashHistory.removeLast()
        try await refresh(request.parent)
    }
}

extension DriveModel {
    // Called only by the bundled, disposable --check-demo integration run.
    func checkTrash() async throws {
        guard CommandLine.arguments.contains("--check-demo"), demo, ready, mountPath == nil,
              checkout == nil, let engine, trashHistory.isEmpty else { throw HelperError.invalid }
        let previous = directory
        let base = "/trash-check-" + UUID().uuidString
        let source = base + "/project"
        let payload = Data([0, 255, 1, 0])
        let client = engine.client
        try await engine.apply([
            .init("mkdir", base, mode: 0o700),
            .init("mkdir", source, mode: 0o750),
            .init("create", source + "/.hidden", data: payload, mode: 0o640)
        ], at: revision)
        try await refresh(base)
        guard let folder = files.first(where: { $0.path == source }) else { throw HelperError.invalid }
        let expected = try await client.stat(source + "/.hidden")
        func verify(_ path: String) async throws {
            let stored = try await client.stat(path)
            let child = try await client.stat(path + "/.hidden")
            guard stored.inode == folder.inode, stored.mode == 0o750, child.inode == expected.inode,
                  child.mode == 0o640, child.size == UInt64(payload.count),
                  try await client.read(child, offset: 0, length: payload.count + 1) == payload
            else { throw HelperError.identity }
        }

        let request = TrashRequest(items: [folder], location: editLocation)
        try await moveToTrash(request)
        guard let undo = trashHistory.last, revision == request.location.revision + 1,
              files.isEmpty, try await client.stat(request.container).mode == 0o700
        else { throw HelperError.identity }
        try await verify(request.destination(folder))

        // A plain rename would overwrite this new empty directory.
        try await engine.apply([.init("mkdir", source)], at: revision)
        try await refresh()
        let collision = try await client.stat(source)
        do { try await undoTrash(undo); throw HelperError.identity } catch TrashFailure.occupied {}
        guard try await client.stat(source).inode == collision.inode, collision.inode != folder.inode,
              try await client.status().revision == revision, try await engine.pending().isEmpty
        else { throw HelperError.identity }
        try await verify(request.destination(folder))

        let alternate = base + "-alternate"
        try await engine.apply([
            .init("rename", source, to: base + "/collision"),
            .init("rename", base, to: alternate),
            .init("mkdir", base)
        ], at: revision)
        try await refresh()
        do { try await undoTrash(undo); throw HelperError.identity } catch TrashFailure.changed {}
        guard files.isEmpty, try await client.status().revision == revision, try await engine.pending().isEmpty
        else { throw HelperError.identity }
        try await engine.apply([
            .init("rename", base, to: base + "-replacement"),
            .init("rename", alternate, to: base)
        ], at: revision)
        try await refresh()
        try await undoTrash(undo)
        try await verify(source)
        do { try await moveToTrash(request); throw HelperError.identity } catch TrashFailure.changed {}
        do { try await undoTrash(undo); throw HelperError.identity } catch TrashFailure.changed {}
        guard trashHistory.isEmpty, try await client.list(request.container).entries.isEmpty,
              try await client.status().revision == revision, try await engine.pending().isEmpty
        else { throw HelperError.identity }
        try await checkBulkTrash(base + "/bulk")
        try await refresh(previous)
    }

    private func checkBulkTrash(_ base: String) async throws {
        guard let engine else { throw HelperError.invalid }
        let client = engine.client
        func names() -> Set<String> { Set(files.map(TrashRequest.leaf)) }
        try await engine.apply([.init("mkdir", base), .init("mkdir", base + "/project"),
                                .init("create", base + "/one", data: Data("1".utf8), mode: 0o600),
                                .init("create", base + "/two", data: Data("2".utf8), mode: 0o600)], at: revision)
        try await refresh(base)
        let all = files, before = revision
        guard names() == ["project", "one", "two"] else { throw HelperError.invalid }
        // Three items, one change, and one Undo.
        try await moveToTrash(.init(items: all, location: editLocation))
        guard files.isEmpty, revision == before + 1, let undo = trashHistory.last else { throw HelperError.identity }
        try await undoTrash(undo)
        guard files.map(\.inode).sorted() == all.map(\.inode).sorted(), revision == before + 2 else { throw HelperError.identity }
        // Without Undo, from the list the server keeps.
        try await moveToTrash(.init(items: files, location: editLocation))
        trashHistory.removeAll()
        var listed = try await trashed().items.filter { $0.origin?.hasPrefix(base + "/") == true }
        guard Set(listed.compactMap(\.origin)) == Set(all.map(\.path)), listed.allSatisfy({ ($0.trashedNs ?? 0) > 0 })
        else { throw HelperError.identity }
        // One occupied name keeps all of them where they are.
        try await engine.apply([.init("create", base + "/two", data: Data("new".utf8))], at: revision)
        try await refresh()
        do { try await putBack(listed); throw HelperError.identity } catch TrashFailure.occupied {}
        guard try await client.stat(base + "/two").size == 3, names() == ["two"] else { throw HelperError.identity }
        try await putBack(listed.filter { $0.origin != base + "/two" })
        guard names() == ["project", "one", "two"] else { throw HelperError.identity }
        // A folder and an item from inside it: the same place twice.
        try await moveToTrash(.init(items: files.filter { $0.path == base + "/one" }, location: editLocation))
        try await engine.apply([.init("mkdir", base + "/one")], at: revision)
        try await engine.apply([.init("create", base + "/one/inner", data: Data("i".utf8))], at: revision + 1)
        try await refresh(base + "/one")
        try await moveToTrash(.init(items: files, location: editLocation))
        try await refresh(base)
        try await moveToTrash(.init(items: files.filter { $0.path == base + "/one" }, location: editLocation))
        listed = try await trashed().items.filter { $0.origin?.hasPrefix(base + "/one") == true }
        do { try await putBack(listed); throw HelperError.identity } catch TrashFailure.overlap {}
        do { try await putBack(listed.filter { $0.origin == base + "/one/inner" }); throw HelperError.identity } catch TrashFailure.noFolder {}
        guard listed.count == 3, try await engine.pending().isEmpty else { throw HelperError.identity }
        print("PASS bulk Trash, Undo, list, put back, occupied, overlapping and missing folders")
    }
}

/// What the server's Trash holds, newest first. Nothing here deletes.
struct TrashView: View {
    let model: DriveModel
    @Environment(\.dismiss) private var dismiss
    @State private var page: TrashPage?
    @State private var problem: String?
    @State private var selection: Set<String> = []
    private var canEdit: Bool {
        model.ready && !model.busy && model.checkout == nil && model.mountPath == nil && !model.mountUnverified
    }

    private func load() async {
        do { (page, problem) = (try await model.trashed(), nil) } catch { problem = error.localizedDescription }
        selection.formIntersection(page?.items.map(\.path) ?? [])
    }

    var body: some View {
        VStack(alignment: .leading, spacing: 12) {
            Text("Trash").font(.title3.bold())
            Table(page?.items ?? [], selection: $selection) {
                TableColumn("Name") { item in
                    Label((item.path as NSString).lastPathComponent, systemImage: item.kind == "dir" ? "folder" : "doc").lineLimit(1)
                }
                TableColumn("Original folder") { item in
                    Text(item.origin.map { ($0 as NSString).deletingLastPathComponent } ?? "Unknown").lineLimit(1).truncationMode(.middle)
                        .help(item.origin ?? "Goes to the folder that is open now")
                }
                TableColumn("Moved to Trash") { item in
                    if let at = item.trashedNs, at > 0 {
                        Text(Date(timeIntervalSince1970: Double(at) / 1e9), format: .dateTime.month(.abbreviated).day().hour().minute())
                    } else { Text("–") }
                }
                TableColumn("Size") { item in
                    Text(ByteCountFormatter.string(fromByteCount: item.bytes, countStyle: .file)).monospacedDigit()
                }
            }
            .clickTarget("trashList")
            .overlay {
                if let problem { ContentUnavailableView("Trash unavailable", systemImage: "trash.slash", description: Text(problem)) }
                else if page?.items.isEmpty == true { ContentUnavailableView("Trash is empty", systemImage: "trash") }
                else if page == nil { ProgressView() }
            }
            Text(page?.more == true ? "Only the newest 1,000 items are shown. Items in the Trash still use drive space."
                 : "Items in the Trash still use drive space.").font(.callout).foregroundStyle(.secondary)
            HStack {
                Spacer()
                Button("Done") { dismiss() }.keyboardShortcut(.cancelAction).clickTarget("trashDone")
                Button("Put Back") {
                    let items = (page?.items ?? []).filter { selection.contains($0.path) }
                    model.perform {
                        do { try await model.putBack(items) } catch { await load(); throw error }
                        await load()
                    }
                }
                .keyboardShortcut(.defaultAction).clickTarget("putBack")
                .disabled(!canEdit || !(1...TrashRequest.most).contains(selection.count))
                .help(model.mountPath != nil ? "Unmount this drive to put items back." :
                      selection.count > TrashRequest.most ? "Choose up to \(TrashRequest.most) items at a time." : "Move to the original folder")
            }
        }
        .padding(18).frame(width: 640, height: 380)
        .task { await load() }
    }
}
