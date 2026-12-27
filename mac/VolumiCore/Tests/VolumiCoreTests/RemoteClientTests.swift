import Darwin
import Foundation
import Testing
@testable import VolumiCore

@Test func restrictsEndpointBeforeSendingPairingOrDeviceSecrets() throws {
    for endpoint in ["http://127.0.0.1:9090", "https://10.0.0.1:443", "https://172.16.0.2:9000",
                     "https://192.168.1.10:8080", "https://100.127.1.2:443"] {
        #expect(try VolumiRemoteClient(endpoint: endpoint).endpoint == endpoint)
    }
    for endpoint in ["http://0.0.0.0:1", "http://127.0.0.1:0", "http://127.0.0.1:65536",
                     "http://localhost:8080", "http://10.0.0.2:443", "http://secret@127.0.0.1:8080",
                     "http://127.0.0.1:8080/a", "https://8.8.8.8:443", "https://172.32.0.1:443",
                     "https://100.128.0.1:443", "https://172.016.2.3:443", "https://10.0.0.1:443?x=y"] {
        #expect(throws: DriveError.invalidEndpoint) { _ = try VolumiRemoteClient(endpoint: endpoint) }
    }
}

@Test func journalRefusesWrongWorkspaceBeforeReplay() throws {
    let parent = FileManager.default.temporaryDirectory.resolvingSymlinksInPath()
        .appendingPathComponent("volumi-scope-" + UUID().uuidString)
    try FileManager.default.createDirectory(at: parent, withIntermediateDirectories: false,
                                            attributes: [.posixPermissions: 0o700])
    defer { try? FileManager.default.removeItem(at: parent) }
    let resolved = try #require(realpath(parent.path, nil))
    defer { free(resolved) }
    let endpoint = "http://127.0.0.1:9999"
    let journal = try LocalCacheJournal.create(at: String(cString: resolved) + "/cache",
        config: .init(workspaceID: "original", endpoint: endpoint, cacheBudgetBytes: 1024))
    defer { try? journal.close() }
    let client = try VolumiRemoteClient(endpoint: endpoint, identity: PairedDevice(
        workspace: "other", device: "fixture", token: "fixture"))
    #expect(throws: DriveError.workspaceMismatch) { _ = try VolumiSyncEngine(client: client, journal: journal) }
    let moved = try VolumiRemoteClient(endpoint: "http://127.0.0.1:9998", identity: PairedDevice(
        workspace: "original", device: "fixture", token: "fixture"))
    #expect(throws: DriveError.workspaceMismatch) { _ = try VolumiSyncEngine(client: moved, journal: journal) }
    // A renewed certificate keeps the cache, but only with nothing unresolved.
    try journal.rebind(to: moved.cacheEndpoint)
    _ = try VolumiSyncEngine(client: moved, journal: journal)
    _ = try journal.stageMutation(mutationID: UUID().uuidString, expectedRevision: 0, payload: Data("{}".utf8))
    #expect(throws: DriveError.pending) { try journal.rebind(to: endpoint) }
    #expect(try journal.status().endpoint == moved.cacheEndpoint)
}

/// Answers every request with one refusal, in order.
private func refusingServer(_ replies: [(Int, String)]) throws -> String {
    let fd = socket(AF_INET, SOCK_STREAM, 0)
    var address = sockaddr_in()
    address.sin_family = sa_family_t(AF_INET)
    address.sin_addr.s_addr = inet_addr("127.0.0.1")
    var size = socklen_t(MemoryLayout<sockaddr_in>.size)
    try withUnsafeMutablePointer(to: &address) { raw in
        try raw.withMemoryRebound(to: sockaddr.self, capacity: 1) {
            try #require(fd >= 0 && bind(fd, $0, size) == 0 && listen(fd, 4) == 0 && getsockname(fd, $0, &size) == 0)
        }
    }
    Thread.detachNewThread {
        defer { close(fd) }
        for (status, body) in replies {
            let peer = accept(fd, nil, nil)
            guard peer >= 0 else { return }
            var seen = Data(), buffer = [UInt8](repeating: 0, count: 65536)
            func complete() -> Bool {
                guard let end = seen.range(of: Data("\r\n\r\n".utf8)) else { return false }
                let head = String(decoding: seen[..<end.lowerBound], as: UTF8.self).lowercased()
                let line = head.components(separatedBy: "\r\n").first { $0.hasPrefix("content-length:") }
                let length = line.flatMap { Int($0.dropFirst(15).trimmingCharacters(in: .whitespaces)) } ?? 0
                return seen.count - end.upperBound >= length
            }
            while !complete() {
                let n = recv(peer, &buffer, buffer.count, 0)
                guard n > 0 else { break }
                seen.append(contentsOf: buffer[..<n])
            }
            let reply = Data("HTTP/1.1 \(status) Refused\r\nContent-Length: \(body.utf8.count)\r\nConnection: close\r\n\r\n\(body)".utf8)
            _ = reply.withUnsafeBytes { send(peer, $0.baseAddress, reply.count, 0) }
            close(peer)
        }
    }
    return "http://127.0.0.1:\(UInt16(bigEndian: address.sin_port))"
}

@Test(arguments: [(401, "EAUTH"), (409, "EHELD")])
func refusedFirstAttemptIsNotAnUnconfirmedSave(status: Int, code: String) async throws {
    let parent = FileManager.default.temporaryDirectory.appendingPathComponent("volumi-refused-" + UUID().uuidString)
    try FileManager.default.createDirectory(at: parent, withIntermediateDirectories: false, attributes: [.posixPermissions: 0o700])
    defer { try? FileManager.default.removeItem(at: parent) }
    let resolved = try #require(realpath(parent.path, nil))
    defer { free(resolved) }
    let endpoint = try refusingServer([(status, #"{"error":"\#(code)"}"#)])
    let journal = try LocalCacheJournal.create(at: String(cString: resolved) + "/cache",
        config: .init(workspaceID: "ws", endpoint: endpoint, cacheBudgetBytes: 1024))
    defer { try? journal.close() }
    let engine = try VolumiSyncEngine(client: VolumiRemoteClient(endpoint: endpoint, identity: PairedDevice(
        workspace: "ws", device: "fixture", token: "fixture")), journal: journal)
    await #expect(throws: DriveError.server(code)) { try await engine.apply([.init("mkdir", "/a")], at: 0) }
    #expect(try await engine.pending().isEmpty)
}

@Test func warnsBeforeTheChangeLimit() throws {
    let early = DriveStatus(serverAvailableBytes: nil, revision: 1000, used: 0, quota: 1)
    #expect(!early.nearChangeLimit && early.changesLeft == 64536)
    let late = DriveStatus(serverAvailableBytes: nil, revision: 65000, used: 0, quota: 1)
    #expect(late.nearChangeLimit && late.changesLeft == 536)
    let reply = Data(#"{"revision":70000,"used":0,"quota":1,"maxNames":1,"unlimitedChanges":true}"#.utf8)
    func full(_ used: UInt64, of quota: UInt64, disk: UInt64? = nil) -> Bool {
        DriveStatus(serverAvailableBytes: disk, revision: 1, used: used, quota: quota).nearlyFull
    }
    #expect(!full(80 << 20, of: 100 << 20) && full(90 << 20, of: 100 << 20))
    #expect(!full(95 << 30, of: 100 << 30) && full(97 << 30, of: 100 << 30))
    #expect(full(0, of: 100 << 30, disk: 1 << 20)) // the server's disk
    let unlimited = try JSONDecoder().decode(DriveStatus.self, from: reply)
    #expect(!unlimited.nearChangeLimit)
}

@Test func showsWhatTheServerWillTake() throws {
    func status(_ writable: String, rest: String = "") throws -> DriveStatus {
        try JSONDecoder().decode(DriveStatus.self, from: Data(#"{"revision":65000,"used":900000000,"quota":1000000000,"serverAvailableBytes":5000000000\#(writable)\#(rest)}"#.utf8))
    }
    let old = try status("")
    #expect(old.free == 100_000_000 && old.changesLeft == 536 && old.nearlyFull)
    let open = try status(#","writableBytes":70000000"#, rest: #","unlimitedChanges":true"#)
    #expect(open.free == 70_000_000 && !open.nearlyFull && open.spaceAdvice == nil)
    let full = try status(#","writableBytes":0"#, rest: #","unlimitedChanges":true"#)
    #expect(full.free == 0 && full.spaceAdvice?.contains("delete files in Finder") == true)
    // The older formats keep the content of deleted files.
    let limited = DriveStatus(serverAvailableBytes: nil, revision: 5, used: 9, quota: 1 << 30, writableBytes: 0)
    #expect(limited.changesLeft == 64507 && limited.spaceAdvice?.contains("Deleting does not free space") == true)
    #expect(try status(#","writableBytes":0"#).spaceAdvice?.contains("limit of changes") == true)
    let disk = DriveStatus(serverAvailableBytes: 0, revision: 5, used: 9, quota: 1 << 30, unlimitedChanges: true, writableBytes: 0)
    #expect(disk.spaceAdvice?.contains("server's disk") == true)
    // Not empty, but what is left is the room for open files.
    func large(disk: UInt64, writable: UInt64) -> DriveStatus {
        DriveStatus(serverAvailableBytes: disk, revision: 5, used: 9, quota: 100 << 30, unlimitedChanges: true, writableBytes: writable)
    }
    #expect(large(disk: 2 << 30, writable: 0).spaceAdvice?.contains("server's disk") == true)
    #expect(large(disk: 50 << 30, writable: 0).spaceAdvice?.contains("delete files in Finder") == true)
    #expect(large(disk: 50 << 30, writable: 2 << 30).spaceAdvice == nil)
    #expect(large(disk: 50 << 30, writable: 2 << 30 - 1).spaceAdvice?.hasPrefix("Drive almost full") == true)
}
