import AppKit
import VolumiCore

extension DriveModel {
    /// Exercise the same model actions as the developer confirmation dialog.
    /// Never accept a caller-supplied workspace, endpoint, filename or mount path.
    @MainActor func checkDeveloperDemo() async throws {
        guard getuid() != 0, getuid() == geteuid(),
              Bundle.main.bundleURL.lastPathComponent.hasPrefix("Volumi-Development-") else {
            throw HelperError.location
        }
        try await connect(demo: true)
        guard files.isEmpty, remote?.revision == 0 else { throw HelperError.invalid }
        let payload = Data("Volumi native developer check\n".utf8)
        var cacheValid = true
        for writable in [true, false] {
            try await toggleMount(developer: true, writable: writable)
            guard state == "Mounted", developerMount, developerWritable == writable,
                  let mountPath else { throw HelperError.identity }
            print("Developer mount writable=\(writable) path=\(mountPath)")
            let path = mountPath + "/fixture.txt"
            if writable {
                let fd = open(path, O_CREAT | O_EXCL | O_WRONLY | O_NOFOLLOW_ANY, 0o600)
                guard fd >= 0 else { throw POSIXError(POSIXErrorCode(rawValue: errno) ?? .EIO) }
                let file = FileHandle(fileDescriptor: fd, closeOnDealloc: true)
                try file.write(contentsOf: payload)
                try file.synchronize()
                try file.close()
            }
            guard try Data(contentsOf: URL(fileURLWithPath: path)) == payload else { throw HelperError.invalid }
            try await refresh()
            if let cache = driveCache {
                print("Read cache bytes=\(cache.used) limit=\(cache.limit)")
                if cache.limit != 16 << 20 || cache.used > cache.limit ||
                    (!writable && cache.used < payload.count) { cacheValid = false }
            } else { cacheValid = false }
            guard let item = files.first(where: { $0.path == "/fixture.txt" }),
                  let engine, item.size == UInt64(payload.count),
                  try await engine.client.read(item, offset: 0, length: payload.count) == payload else {
                throw HelperError.invalid
            }
            let document = try await checkedDocument(item.path)
            guard document.path == path, try Data(contentsOf: document) == payload else { throw HelperError.invalid }
            for rejected in ["/../fixture.txt", "//fixture.txt", "/./fixture.txt"] {
                do { _ = try await checkedDocument(rejected); throw HelperError.invalid }
                catch HelperError.identity {}
            }
            print("PASS mounted document path and rejected traversal")
            try await recheckStorage()
            try await toggleMount(closedFiles: true)
            if driveCache != nil { cacheValid = false }
            guard self.mountPath == nil, state == "Connected" else { throw HelperError.identity }
            if writable {
                guard let workspace = engine.client.identity?.workspace else { throw HelperError.identity }
                try await disconnect()
                await loadDemos()
                guard let saved = demos.first(where: { $0.workspace == workspace }) else { throw HelperError.identity }
                try await connect(demo: true, resuming: saved)
                guard remote?.revision == item.version else { throw HelperError.invalid }
                print("Reconnected to same workspace after server restart")
            }
            print("Detached, exact server bytes=\(payload.count), revision=\(item.version)")
        }
        try await disconnect()
        guard cacheValid else { throw HelperError.invalid }
    }
}

extension DriveModel {
    // Available only in the staged, isolated replica of an Applications install.
    func checkInstalled() async throws {
        let home = URL(fileURLWithPath: NSHomeDirectory(), isDirectory: true)
        guard getuid() != 0, geteuid() == getuid(), home.lastPathComponent.hasPrefix("r77-home."),
              home.deletingLastPathComponent().lastPathComponent == ".local-build",
              Bundle.main.bundleURL.path == home.appendingPathComponent("Applications/Volumi.app").path,
              !FileManager.default.fileExists(atPath: home.appendingPathComponent("Library/Application Support/dev.volumi.local").path)
        else { throw HelperError.location }
        if CommandLine.arguments.contains("--private") { return try await checkPrivateMount() }
        let server = LocalHelpers()
        let (address, pairing) = try await server.launchDemo(resuming: nil)
        do {
        endpoint = address
        code = pairing
        driveName = "Storage"
        try await connect(demo: false)
        guard let client = engine?.client, let identity = client.identity,
              ready, files.isEmpty, !remember else { throw HelperError.invalid }
        try await server.rememberDemoDevice(identity)
        print("PASS installed normal pairing and cache")
        guard transferSummary == "No pending changes at last check." else { throw HelperError.invalid }
        for (state, prefix) in [("pending", "Save unconfirmed."), ("conflict", "Changes conflict."), ("unavailable", "Sync status unknown.")] {
            bridgeStatus = state
            guard transferSummary.hasPrefix(prefix) else { throw HelperError.invalid }
        }
        bridgeStatus = "idle"
        print("PASS transfer summary for clean and simulated bridge states")
        var payload = Data("Volumi installed save\n".utf8)
        for write in [true, false] {
            try await toggleMount()
            guard let mountPath, ready else { throw HelperError.identity }
            let path = mountPath + "/Document.txt"
            if write {
                let fd = open(path, O_CREAT | O_EXCL | O_WRONLY | O_NOFOLLOW_ANY, 0o600)
                guard fd >= 0 else { throw HelperError.invalid }
                let file = FileHandle(fileDescriptor: fd, closeOnDealloc: true)
                try file.write(contentsOf: payload)
                try file.synchronize()
                try file.close()
            }
            guard try Data(contentsOf: URL(fileURLWithPath: path)) == payload else { throw HelperError.invalid }
            try await refresh()
            guard let item = files.first(where: { $0.path == "/Document.txt" }),
                  item.size == UInt64(payload.count),
                  try await client.read(item, offset: 0, length: payload.count) == payload else { throw HelperError.invalid }
            print("PASS installed WebDAV mount (not the NFS mount of a private drive) and direct exact bytes", payload.count, revision, "server mode", String(item.mode, radix: 8))
            if write && CommandLine.arguments.contains("--finder-check") {
                try await openInFinder()
                print("FINDER", mountPath)
                fflush(nil)
                guard readLine() == "closed" else { throw HelperError.busy }
            }
            if write && CommandLine.arguments.contains("--editor") {
                let editor = URL(fileURLWithPath: "/System/Applications/TextEdit.app", isDirectory: true)
                guard NSWorkspace.shared.urlForApplication(toOpen: .plainText)?.path == editor.path,
                      item.mode & 0o111 == 0 else { throw HelperError.invalid }
                for pass in 1...2 {
                    guard let entry = files.first(where: { $0.path == "/Document.txt" }) else { throw HelperError.invalid }
                    try await openDocument(BrowserRow(entry), using: pass == 1 ? nil : editor)
                    print("EDIT", pass, path)
                    fflush(nil)
                    guard readLine() == "closed" else { throw HelperError.busy }
                    payload = Data("Volumi TextEdit save \(pass)\n".utf8)
                    try await refresh()
                    guard let saved = files.first(where: { $0.path == "/Document.txt" }),
                          saved.size == UInt64(payload.count),
                          try Data(contentsOf: URL(fileURLWithPath: path)) == payload,
                          try await client.read(saved, offset: 0, length: payload.count) == payload else { throw HelperError.invalid }
                    print("PASS TextEdit exact server readback", pass)
                }
            }
            guard try await checkedDocument(item.path).path == path else { throw HelperError.identity }
            try await toggleMount(closedFiles: true)
            guard self.mountPath == nil, bridgeStatus == "idle" else { throw HelperError.identity }
        }
        try await disconnect()
        } catch {
            if mountPath != nil || mountUnverified { try await toggleMount(closedFiles: true) }
            if engine != nil { try await disconnect() }
            try await server.disconnect()
            throw error
        }
        try await server.disconnect()
    }
}

extension DriveModel {
    /// The Mount button of a private drive: pinned TLS, pairing, the named NFS
    /// volume, an eject outside the app and a second mount. The script supplies
    /// a disposable server on stdin.
    private func checkPrivateMount() async throws {
        struct Fixture: Decodable { let endpoint, pin, workspace, code: String }
        guard let line = readLine() else { throw HelperError.invalid }
        let fixture = try JSONDecoder().decode(Fixture.self, from: Data(line.utf8))
        print("Discovery offers", try await Discovery.endpoints(saved: []).hosts.count, "Linux machines")
        (endpoint, code, driveName) = (fixture.endpoint, fixture.code, "Volumi Check")
        (approvedPin, expectedWorkspace) = (fixture.pin, fixture.workspace)
        try await connect(demo: false)
        guard let client = engine?.client, ready, nativeRemote, !remember else { throw HelperError.invalid }
        print("PASS pinned pairing, revision", revision)
        let kept = Data((0..<300_000).map { UInt8(truncatingIfNeeded: $0 &* 31 >> 3) })
        func stored(_ path: String) async throws -> Data? {
            try await refresh("/Folder")
            guard let item = files.first(where: { $0.path == path }) else { return nil }
            return try await client.read(item, offset: 0, length: Int(item.size ?? 0))
        }
        for first in [true, false] {
            try await toggleMount()
            guard let mountPath, ready, developerWritable else { throw HelperError.identity }
            var volume = statfs()
            guard statfs(mountPath, &volume) == 0, volume.f_flags & UInt32(MNT_DONTBROWSE) == 0 else { throw HelperError.identity }
            try await refresh("/")
            guard let remote else { throw HelperError.invalid }
            print("Mounted", URL(fileURLWithPath: mountPath).lastPathComponent, "free: app", remote.free, "volume", UInt64(volume.f_bavail) * UInt64(volume.f_bsize),
                  "unused quota", remote.quota - remote.used, "advice", remote.spaceAdvice ?? "none")
            let folder = URL(fileURLWithPath: mountPath + "/Folder", isDirectory: true)
            let file = folder.appendingPathComponent("Renamed.bin")
            if first {
                try FileManager.default.createDirectory(at: folder, withIntermediateDirectories: false)
                try Data("draft".utf8).write(to: folder.appendingPathComponent("Draft.bin"))
                try kept.write(to: folder.appendingPathComponent("Draft.bin"), options: .atomic) // as document apps save
                try FileManager.default.moveItem(at: folder.appendingPathComponent("Draft.bin"), to: file)
            }
            guard try Data(contentsOf: file) == kept, try FileManager.default.contentsOfDirectory(atPath: folder.path) == ["Renamed.bin"],
                  try await stored("/Folder/Renamed.bin") == kept else { throw HelperError.invalid }
            print("PASS save, replace, rename, list, open, exact server bytes", kept.count, "revision", revision)
            if first {
                if CommandLine.arguments.contains("--finder-check") {
                    try await openInFinder()
                    print("FINDER", mountPath)
                    fflush(nil)
                    guard readLine() == "closed" else { throw HelperError.busy }
                }
                // The call behind Eject in Finder.
                try await Task.detached { try NSWorkspace.shared.unmountAndEjectDevice(at: URL(fileURLWithPath: mountPath, isDirectory: true)) }.value
                for _ in 0..<100 where self.mountPath != nil {
                    try? await refresh()
                    try await Task.sleep(for: .milliseconds(200))
                }
                guard self.mountPath == nil, error == nil else { throw HelperError.identity }
                print("PASS eject outside the app:", notice ?? "")
            } else {
                try FileManager.default.removeItem(at: file)
                guard try await stored("/Folder/Renamed.bin") == nil else { throw HelperError.invalid }
                try await toggleMount(closedFiles: true)
                guard self.mountPath == nil, bridgeStatus == "idle" else { throw HelperError.identity }
                print("PASS delete and Unmount")
            }
        }
        try await disconnect()
    }
}

extension LocalHelpers {
    /// Synthetic profile only. A new certificate needs the person's consent and
    /// a connection without unfinished changes.
    func checkRenewal() throws {
        let device = try JSONDecoder().decode(PairedDevice.self, from: Data(#"{"workspace":"cccccccccccccccccccccccccccccccc","device":"fixture","token":"fixture"}"#.utf8))
        let address = "https://100.64.0.9:47831"
        func entry(_ pin: Character) -> SavedStorage {
            SavedStorage(name: "Renewal", endpoint: address, leafSHA256: String(repeating: pin, count: 64), workspace: device.workspace)
        }
        try saveStorage(entry("a"))
        try DeviceStore.save(device, endpoint: entry("a").login)
        do { try saveStorage(entry("b")); throw HelperError.invalid } catch HelperError.mountTrust {}
        var journal = try cache(endpoint: address + "#a", device: device, budget: 64)
        let change = UUID().uuidString
        _ = try journal.stageMutation(mutationID: change, expectedRevision: 0, payload: Data("{}".utf8))
        try journal.close()
        do { try requireRenewable(device.workspace); throw HelperError.invalid } catch HelperError.renewal {}
        journal = try cache(endpoint: address + "#a", device: device, budget: 64)
        _ = try journal.reconcileDefiniteNotCommitted(mutationID: change, errorCode: "EINVAL")
        try journal.close()
        try requireRenewable(device.workspace)
        journal = try cache(endpoint: address + "#b", device: device, budget: 64, renewed: true)
        guard try journal.status().endpoint == address + "#b" else { throw HelperError.invalid }
        try journal.close()
        try saveStorage(entry("b"), renewed: true)
        guard (try? DeviceStore.load(endpoint: entry("a").login)) == nil else { throw HelperError.invalid }
        guard try storages().filter({ $0.endpoint == address }).map(\.leafSHA256) == [entry("b").leafSHA256] else { throw HelperError.invalid }
        guard try !earlierMount(), !detached() else { throw HelperError.invalid }
    }
}

extension LocalHelpers {
    /// Synthetic profiles only.
    func checkForget() throws {
        func entry(_ mark: Character, _ pin: Character = "d") -> SavedStorage {
            SavedStorage(name: "Forget \(mark)", endpoint: "https://100.64.0.8:47831", leafSHA256: String(repeating: pin, count: 64), workspace: String(repeating: mark, count: 32))
        }
        let first = entry("1"), second = entry("2"), before = try storages().count
        try saveStorage(first)
        try saveStorage(second)
        let device = try JSONDecoder().decode(PairedDevice.self, from: Data("{\"workspace\":\"\(first.workspace!)\",\"device\":\"fixture\",\"token\":\"fixture\"}".utf8))
        var journal = try cache(endpoint: first.endpoint + "#a", device: device, budget: 64)
        let change = UUID().uuidString
        _ = try journal.stageMutation(mutationID: change, expectedRevision: 0, payload: Data("{}".utf8))
        try journal.close()
        do { try forgetStorage(first); throw HelperError.invalid } catch HelperError.unfinished {}
        guard try storages().count == before + 2 else { throw HelperError.invalid }
        journal = try cache(endpoint: first.endpoint + "#a", device: device, budget: 64)
        _ = try journal.reconcileDefiniteNotCommitted(mutationID: change, errorCode: "EINVAL")
        try journal.close()
        do { try forgetStorage(entry("1", "e")); throw HelperError.invalid } catch HelperError.mountTrust {}
        try DeviceStore.save(device, endpoint: first.login)
        try DeviceStore.save(device, endpoint: second.login)
        try forgetStorage(first) // the second one has the same login name
        guard try DeviceStore.load(endpoint: second.login).workspace == device.workspace else { throw HelperError.invalid }
        try forgetStorage(first) // already gone
        guard try storages().map(\.id).contains(second.id), try storages().count == before + 1 else { throw HelperError.invalid }
        // The cache and its journal stay, and the same drive can be added again.
        journal = try cache(endpoint: first.endpoint + "#a", device: device, budget: 64)
        guard try journal.status().endpoint == first.endpoint + "#a" else { throw HelperError.invalid }
        try journal.close()
        try saveStorage(first)
        try forgetStorage(first)
        try forgetStorage(second)
        guard (try? DeviceStore.load(endpoint: second.login)) == nil else { throw HelperError.invalid }
        try DeviceStore.save(device, endpoint: second.login) // a login without a profile
        try forgetStorage(second)
        guard (try? DeviceStore.load(endpoint: second.login)) == nil else { throw HelperError.invalid }
        guard try storages().count == before else { throw HelperError.invalid }
    }
}

extension DriveModel {
    /// A test drive shown as a real one: refuse, remove, keep on failure, restore, add again.
    func checkForgetServer() async throws {
        let allowed = { ForgetVolume.allowed(blocked: $0, removing: $1, server: $2, typed: $3, name: "Home") }
        func removal(held: Bool) throws -> ServerRemoval {
            try JSONDecoder().decode(ServerRemoval.self, from: Data("{\"workspace\":\"w\",\"name\":\"Home\",\"revision\":1,\"held\":\(held),\"removed\":false}".utf8))
        }
        guard allowed(nil, false, nil, ""), !allowed("Unmount the drive first.", false, nil, ""), !allowed(nil, true, nil, "Home"),
              try !allowed(nil, true, removal(held: false), "home"), try !allowed(nil, true, removal(held: true), "Home"),
              try allowed(nil, true, removal(held: false), "Home") else { throw HelperError.invalid }

        try await connect(demo: true)
        await loadDemos()
        guard let client = engine?.client, let workspace = client.identity?.workspace,
              let reference = demos.first(where: { $0.workspace == workspace }) else { throw HelperError.invalid }
        demo = false
        guard let entry = connectedEntry else { throw HelperError.invalid }
        try await helpers.saveStorage(entry)
        let other = SavedStorage(name: "Other", endpoint: entry.endpoint, workspace: String(repeating: "9", count: 32))
        func kept(_ name: String, _ action: () async throws -> Void) async throws {
            do { try await action() } catch {
                guard engine != nil, try await helpers.storages().contains(where: { $0.id == entry.id }), try await client.status().quota > 0 else { throw HelperError.invalid }
                return Swift.print("PASS kept after", name)
            }
            Swift.print("Not refused:", name)
            throw HelperError.invalid
        }
        let reviewed = try await client.removal()
        guard reviewed.workspace == workspace, !reviewed.removed, !reviewed.held else { throw HelperError.invalid }
        try await kept("another entry") { try await self.forget(other, removing: reviewed) }
        mountPath = "/synthetic-display-only"
        try await kept("a mounted drive") { try await self.forget(entry, removing: reviewed) }
        mountPath = nil
        bridgeStatus = "pending"
        try await kept("a pending save") { try await self.forget(entry, removing: reviewed) }
        bridgeStatus = "idle"
        try await kept("another workspace") {
            try await self.forget(entry, removing: JSONDecoder().decode(ServerRemoval.self, from: Data("{\"workspace\":\"\(other.workspace!)\",\"name\":\"\",\"revision\":0,\"held\":false,\"removed\":false}".utf8)))
        }
        try await edit("mkdir", name: "Kept", contents: "")
        try await kept("an older view") { try await self.forget(entry, removing: reviewed) }
        let current = try await client.removal()
        try await helpers.pauseDemoServer(true)
        do { try await forget(entry, removing: current); throw HelperError.invalid } catch HelperError.removalUnconfirmed {}
        try await helpers.pauseDemoServer(false)
        guard engine != nil, try await helpers.storages().contains(where: { $0.id == entry.id }) else { throw HelperError.invalid }
        Swift.print("PASS kept without an answer from the server")
        await helpers.forgetDemoDevice()
        // The paused server may have received that request. Then this is the retry.
        try await forget(entry, removing: client.removal())
        guard engine == nil, try await !helpers.storages().contains(where: { $0.id == entry.id }) else { throw HelperError.invalid }
        try? await connect(demo: true, resuming: reference)
        guard engine == nil else { throw HelperError.invalid }
        Swift.print("PASS a removed drive is not served")
        try await helpers.disconnect()
        try await helpers.restoreDemo(reference)
        try await connect(demo: true, resuming: reference)
        guard files.map(\.path) == ["/Kept"] else { throw HelperError.invalid }

        // Only this Mac's connection: the server keeps the drive in service.
        demo = false
        try await helpers.saveStorage(entry)
        try await forget(entry)
        try await connect(demo: true, resuming: reference)
        guard files.map(\.path) == ["/Kept"] else { throw HelperError.invalid }
        try await disconnect()
    }
}
