import Foundation
import VolumiCore

struct CheckFailed: Error {
    let step: String
}

func require(_ result: Bool, _ step: String) throws {
    if !result { throw CheckFailed(step: step) }
}

func signal(_ message: String) {
    FileHandle.standardOutput.write(Data((message + "\n").utf8))
}

@main
struct Check {
    static func main() async {
        do { try await run() }
        catch {
            FileHandle.standardError.write(Data("Integration failed: \(error)\n".utf8))
            exit(1)
        }
    }

    static func run() async throws {
        guard CommandLine.arguments.count == 3, let code = readLine() else {
            throw CheckFailed(step: "endpoint, cache path and pairing code required")
        }
        let endpoint = CommandLine.arguments[1]
        let path = CommandLine.arguments[2]
        let anonymous = try VolumiRemoteClient(endpoint: endpoint)
        let device = try await anonymous.pair(code: code)
        do {
            _ = try await anonymous.pair(code: code)
            throw CheckFailed(step: "reused pairing code accepted")
        } catch DriveError.server("HTTP_401") {}
        let client = try VolumiRemoteClient(endpoint: endpoint, identity: device)
        let journal = try LocalCacheJournal.create(at: path, config: .init(
            workspaceID: device.workspace, endpoint: endpoint, cacheBudgetBytes: 8 << 20,
            minimumFreeDiskFloorBytes: 10 << 30))
        let engine = try VolumiSyncEngine(client: client, journal: journal)
        let root = try await client.list()
        try require(root.entries.isEmpty && root.revision == 0, "fresh workspace")
        let original = Data("hello, Volumi".utf8)
        try require(try await client.watch(after: 0, timeoutMs: 30).revision == 0, "watch timeout")
        async let watched = client.watch(after: 0)
        let created = try await engine.apply([
            .init("mkdir", "/project"), .init("create", "/project/a+b", data: original),
            .init("link", "/project/a+b", to: "/project/hard"),
            .init("symlink", "/project/soft", target: "hard"),
            .init("chmod", "/project/hard", mode: 0o755),
            .init("utimes", "/project/hard", modifiedNs: -12345),
            .init("setxattr", "/project/hard", key: "user.test", data: Data([1, 2]))
        ], at: 0)
        let change = try await watched
        try require(change.revision == 1, "revision notification")
        try require(created.revision == 1, "initial revision")
        try require(try await client.receipt(created.id) == created, "receipt lookup")
        let file = try await client.stat("/project/a+b")
        let hard = try await client.stat("/project/hard")
        let list = try await client.list("/project")
        try require(file.modifiedNs == -12345 && list.entries.contains(where: { $0.modifiedNs == -12345 }), "signed timestamps")
        let soft = try await client.stat("/project/soft")
        try require(file.inode == hard.inode && hard.links == 2 && hard.mode == 0o755, "hard link and mode")
        try require(soft.target == "hard" && file.xattrs?["user.test"] == Data([1, 2]), "link and xattr")
        let range = try await engine.read(file, offset: 7, length: 6)
        try require(range == Data("Volumi".utf8), "exact range")
        let next = try await engine.apply([
            .init("rename", "/project/hard", to: "/project/renamed"),
            .init("write", "/project/renamed", data: Data([0x78]), offset: 16),
            .init("unlink", "/project/a+b")
        ], at: created.revision)
        let updated = try await client.stat("/project/renamed")
        let exact = original + Data([0, 0, 0, 0x78])
        try require(try await engine.read(updated, offset: 0, length: 64) == exact, "sparse write and EOF")
        try require(updated.links == 1 && updated.inode == file.inode, "unlink identity")
        do {
            _ = try await engine.apply([.init("mkdir", "/stale")], at: 0)
            throw CheckFailed(step: "stale revision accepted")
        } catch DriveError.server("ESTALE") {}
        let conflicts = try await engine.pending()
        try require(conflicts.count == 1 && conflicts[0].state == .conflict, "conflict retained")
        try await engine.keepServerVersion(id: conflicts[0].mutationID)
        signal("STOP")
        guard readLine() == "offline" else { throw CheckFailed(step: "offline handshake") }
        try require(try await engine.read(updated, offset: 0, length: 64, offline: true) == exact, "offline hit")
        do {
            _ = try await engine.read(updated, offset: 1, length: 4, offline: true)
            throw CheckFailed(step: "offline miss returned bytes")
        } catch CacheJournalError.offlineRangeMissing {}
        do {
            _ = try await engine.apply([.init("create", "/pending", data: Data([5, 6]))], at: next.revision)
            throw CheckFailed(step: "offline write acknowledged")
        } catch DriveError.unavailable {}
        let pending = try await engine.pending()
        try require(pending.count == 1 && pending[0].state == .submittedUncertain, "offline journal")
        try journal.close()
        signal("RESTART")
        guard readLine() == "online" else { throw CheckFailed(step: "restart handshake") }
        let restored = try LocalCacheJournal.open(at: path, minimumFreeDiskFloorBytes: 10 << 30)
        defer { try? restored.close() }
        let resumed = try VolumiSyncEngine(client: client, journal: restored)
        try require(try await client.status().revision == next.revision, "server revision after restart")
        try await resumed.recover()
        try await resumed.recover()
        let recovered = try await client.receipt(pending[0].mutationID)
        try require(recovered.revision == 3 && recovered.digest == pending[0].payloadSHA256, "exact replay receipt")
        try require(try await client.status().revision == 3, "no duplicate commit")
        try require(try await client.read(updated, offset: 0, length: 64) == exact, "reloaded server bytes")
        let committed = try await client.stat("/pending")
        try require(try await resumed.read(committed, offset: 0, length: 2) == Data([5, 6]), "pending bytes")
        let status = try await resumed.status()
        try require(status.uncertainCount == 0 && status.confirmedRevision == 3, "journal confirmation")
        try await checkLostReply(resumed, restored, client, endpoint, device)
        try await checkCheckout(resumed, client, path)
        // Simulate an earlier uncertain write whose receipt is currently missing.
        let rejectedID = UUID().uuidString
        let rejected = Data("""
        {"id":"\(rejectedID)","expectedRevision":9,"ops":[{"kind":"write","path":"/left","data":"AQ=="}]}
        """.utf8)
        try restored.stageMutation(mutationID: rejectedID, expectedRevision: 9, payload: rejected)
        try restored.markSubmittedUncertain(mutationID: rejectedID)
        do {
            try await resumed.recover()
            throw CheckFailed(step: "replay rejection missing")
        } catch DriveError.server(let code) where ["EACCES", "EPERM"].contains(code) {}
        let stillPending = try await resumed.pending()
        try require(stillPending.count == 1 && stillPending[0].state == .submittedUncertain,
                    "rejected replay removed uncertain original")
        try require(stillPending[0].mutationID == rejectedID && stillPending[0].payloadSHA256 == LocalCacheJournal.sha256Hex(rejected), "uncertain body changed")
        do {
            _ = try await resumed.apply([.init("mkdir", "/fenced")], at: 9)
            throw CheckFailed(step: "uncertain replay allowed further mutation")
        } catch DriveError.pending {}
        try require(try await client.status().revision == 9, "ambiguous replay advanced revision")
        signal("REVOKE " + device.device)
        guard readLine() == "revoked" else { throw CheckFailed(step: "revoke handshake") }
        do {
            _ = try await client.status()
            throw CheckFailed(step: "revoked device accepted")
        } catch DriveError.server("HTTP_401") {}
        signal("PASS pairing, revision watch, hierarchy, links, xattr, sparse bytes, ranges, conflict, offline, restart, replay, lost reply, stale inode, permission rejection, APFS checkout, publication, identity rejection, Git, kqueue, explicit additions, signed timestamps, rejected replay fence, revoke")
    }

    static func checkLostReply(_ resumed: VolumiSyncEngine, _ restored: LocalCacheJournal,
                               _ client: VolumiRemoteClient, _ endpoint: String, _ device: PairedDevice) async throws {
        // Simulate loss between successful delivery and recording the response locally.
        let id = UUID().uuidString
        let payload = Data("""
        {"id":"\(id)","expectedRevision":3,"ops":[{"kind":"create","path":"/left","data":"YQ=="},{"kind":"create","path":"/right","data":"Yg=="}]}
        """.utf8)
        try restored.stageMutation(mutationID: id, expectedRevision: 3, payload: payload)
        try restored.markSubmittedUncertain(mutationID: id)
        var post = URLRequest(url: URL(string: endpoint + "/v1/mutations")!)
        post.httpMethod = "POST"
        post.setValue("Bearer " + device.token, forHTTPHeaderField: "Authorization")
        post.setValue(device.workspace, forHTTPHeaderField: "X-Volumi-Workspace")
        post.setValue("application/json", forHTTPHeaderField: "Content-Type")
        post.httpBody = payload
        let (_, response) = try await URLSession(configuration: .ephemeral).data(for: post)
        try require((response as? HTTPURLResponse)?.statusCode == 200, "lost reply fixture")
        try await resumed.recover()
        try require(try await resumed.status().confirmedRevision == 4, "receipt recovery")
        let old = try await client.stat("/left")
        try require(try await resumed.read(old, offset: 0, length: 1) == Data("a".utf8), "cache original identity")
        try await resumed.apply([.init("rename", "/right", to: "/left")], at: 4)
        do {
            _ = try await resumed.read(old, offset: 0, length: 1)
            throw CheckFailed(step: "old inode was served from cache")
        } catch DriveError.server("ESTALE") {}
        do {
            _ = try await client.read(old, offset: 0, length: 1)
            throw CheckFailed(step: "old inode was served by server")
        } catch DriveError.server("ESTALE") {}
        let current = try await client.stat("/left")
        try require(current.inode != old.inode && current.version == old.version, "same-version replacement")
        try require(try await resumed.read(current, offset: 0, length: 1) == Data("b".utf8), "cache replaced identity")
        try await resumed.apply([.init("chmod", "/left", mode: 0o400)], at: 5)
        do {
            _ = try await resumed.apply([.init("write", "/left", data: Data([9]))], at: 6)
            throw CheckFailed(step: "read-only update accepted")
        } catch DriveError.server(let code) where ["EPERM", "EACCES"].contains(code) {}
        try require(try await resumed.pending().isEmpty, "definite rejection left request pending")
        try require(try await client.status().revision == 6, "rejected mutation advanced revision")
    }

    static func checkCheckout(_ resumed: VolumiSyncEngine, _ client: VolumiRemoteClient, _ path: String) async throws {
        let parent = URL(fileURLWithPath: path).deletingLastPathComponent()
        let source = Data("console.log('check')\n".utf8)
        try await resumed.apply([
            .init("mkdir", "/fixture"), .init("mkdir", "/fixture/src"),
            .init("create", "/fixture/src/index.js", data: source, mode: 0o755),
            .init("link", "/fixture/src/index.js", to: "/fixture/alias"),
            .init("symlink", "/fixture/link", target: "src/index.js"),
            .init("setxattr", "/fixture/alias", key: "user.test", data: Data([4, 5]))
        ], at: 6)
        let checkout = try await SyntheticCheckout.create(engine: resumed, parent: parent, remotePath: "/fixture")
        let local = checkout.root.appendingPathComponent("src/index.js")
        let alias = checkout.root.appendingPathComponent("alias")
        let symlink = checkout.root.appendingPathComponent("link")
        let info = try FileManager.default.attributesOfItem(atPath: local.path)
        let other = try FileManager.default.attributesOfItem(atPath: alias.path)
        try require(info[.systemFileNumber] as? UInt64 == other[.systemFileNumber] as? UInt64 &&
                    info[.referenceCount] as? Int == 2 && info[.posixPermissions] as? Int == 0o755,
                    "checkout mode and hard link")
        try require(try Data(contentsOf: symlink) == source, "checkout symlink")
        var attr = [UInt8](repeating: 0, count: 2)
        try require(getxattr(local.path, "user.test", &attr, 2, 0, 0) == 2 && attr == [4, 5], "checkout xattr")
        try require(try await checkout.publishChanges() == nil, "unchanged checkout")
        let fileHandle = try FileHandle(forWritingTo: alias)
        try fileHandle.write(contentsOf: Data("X".utf8))
        try fileHandle.close()
        try require(try await checkout.publishChanges()?.revision == 8, "explicit checkout publication")
        let edited = try await client.stat("/fixture/src/index.js")
        let editedBytes = try await client.read(edited, offset: 0, length: 100)
        try require(editedBytes == Data("X".utf8) + source.dropFirst(), "published exact bytes")
        let replacement = try await SyntheticCheckout.create(engine: resumed, parent: parent, remotePath: "/fixture")
        let aliasPath = replacement.root.appendingPathComponent("alias")
        try FileManager.default.moveItem(at: aliasPath, to: replacement.root.appendingPathComponent("retained"))
        try source.write(to: aliasPath, options: .withoutOverwriting)
        do {
            _ = try await replacement.publishChanges()
            throw CheckFailed(step: "replaced local inode accepted")
        } catch SyntheticCheckout.Failure.changedIdentity {}
        try require(try await client.status().revision == 8, "identity rejection changed revision")
        let addition = try await SyntheticCheckout.create(engine: resumed, parent: parent, remotePath: "/fixture")
        signal("EDIT " + addition.root.lastPathComponent)
        guard readLine() == "publish" else { throw CheckFailed(step: "edit handshake") }
        let receipt = try await addition.publishChanges(adding: ["docs/readme.txt", "docs"])
        try require(receipt?.revision == 9, "new files and tracked changes in one revision")
        let notes = try await client.stat("/fixture/docs/readme.txt")
        try require(try await client.read(notes, offset: 0, length: 64) == Data("new file\n".utf8), "new contents")
        let changed = try await client.stat("/fixture/alias")
        try require(try await client.read(changed, offset: 0, length: 64) == Data("git tested\n".utf8), "linked tracked change")
        do {
            _ = try await client.stat("/fixture/.git")
            throw CheckFailed(step: "unexpected Git upload")
        } catch DriveError.server("ENOENT") {}
    }
}
