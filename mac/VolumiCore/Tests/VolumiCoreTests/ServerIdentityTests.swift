import Darwin
import Foundation
import Security
import Testing
@testable import VolumiCore

// Public-only disposable self-signed ECDSA server leaf with empty subject and critical IP SAN for IP 100.64.1.2.
// Valid for one day from 1798199610 UTC. No private key is retained.
private let publicDER = Data(base64Encoded: "MIIBaTCCARCgAwIBAgIUOHf5Gls/m275j1xqXc+VstApzBowCgYIKoZIzj0EAwIwADAeFw0yNjEyMjUxMTUzMzBaFw0yNjEyMjYxMTUzMzBaMAAwWTATBgcqhkjOPQIBBggqhkjOPQMBBwNCAATCCenU9CVaGAFCSIoDp+yAUD9SqHHe6yAYm7BU8n8+IyxWRnjjzswQDPRZKtDXZ7uyuySp825npiEGlesVXNOao2gwZjAdBgNVHQ4EFgQUQlRPRuQDq/9aWfBIUOdwRYmJv2MwDAYDVR0TAQH/BAIwADASBgNVHREBAf8ECDAGhwRkQAECMBMGA1UdJQQMMAoGCCsGAQUFBwMBMA4GA1UdDwEB/wQEAwIHgDAKBggqhkjOPQQDAgNHADBEAiAyUaAOLMvRJO2C4+PitSZMfljHRjPzuQ20gtCijo+3XwIgC5P4sbSlD9TRS+T2ImZScbRYwj3rxcIKXbIgNAzamBo=")!
private let endpoint = "https://100.64.1.2:47831"

private func trustAt(_ epoch: TimeInterval) throws -> SecTrust {
    let leaf = try #require(SecCertificateCreateWithData(nil, publicDER as CFData))
    var candidate: SecTrust?
    let result = SecTrustCreateWithCertificates(leaf, SecPolicyCreateBasicX509(), &candidate)
    try #require(result == errSecSuccess)
    let trust = try #require(candidate)
    let date = Date(timeIntervalSince1970: epoch)
    let status = SecTrustSetVerifyDate(trust, date as CFDate)
    try #require(status == errSecSuccess)
    return trust
}

@Test func pinnedPilotRequiresExactIPTimeAndFingerprint() throws {
    let fingerprint = LocalCacheJournal.sha256Hex(publicDER)
    let pin = try TailnetPin(endpoint: endpoint, leafSHA256: fingerprint)
    #expect(try pin.validate(trustAt(1798199640)) == publicDER)
    #expect(try pin.validate(trustAt(1798199000)) == nil)
    #expect(try pin.validate(trustAt(1798299500)) == nil)
    let wrong = try TailnetPin(endpoint: "https://100.64.1.3:47831", leafSHA256: fingerprint)
    #expect(try wrong.validate(trustAt(1798199640)) == nil)
    let other = try TailnetPin(endpoint: endpoint, leafSHA256: String(repeating: "a", count: 64))
    #expect(try other.validate(trustAt(1798199640)) == nil)
}

@Test func pinnedPilotRejectsDiscoveryOutsideScopeBeforeConnecting() async throws {
    let fingerprint = LocalCacheJournal.sha256Hex(publicDER)
    let valid = try VolumiRemoteClient(endpoint: endpoint, leafSHA256: fingerprint.uppercased())
    #expect(valid.leafSHA256 == fingerprint)
    #expect(valid.cacheEndpoint == endpoint + "#leaf-sha256=" + fingerprint)
    let ordinary = try VolumiRemoteClient(endpoint: endpoint)
    #expect(ordinary.cacheEndpoint == endpoint)
    await #expect(throws: DriveError.invalidEndpoint) { try await ordinary.serverIdentity() }
    let paired = try VolumiRemoteClient(endpoint: endpoint, identity: PairedDevice(
        workspace: "fixture", device: "fixture", token: "fixture"), leafSHA256: fingerprint)
    await #expect(throws: DriveError.invalidEndpoint) { try await paired.serverIdentity() }
    for url in ["https://100.64.1.2:47830", "http://100.64.1.2:47831", "https://10.1.2.3:47831",
                "https://127.0.0.1:47831", "https://100.63.1.2:47831", "https://100.128.1.2:47831",
                "https://100.64.1.2:47831#foo", "https://100.64.1.2:47831/", "https://host:47831"] {
        #expect(throws: DriveError.invalidEndpoint) { _ = try VolumiRemoteClient(endpoint: url, leafSHA256: fingerprint) }
        await #expect(throws: DriveError.invalidEndpoint) { try await VolumiRemoteClient.candidateFingerprint(endpoint: url) }
    }
    for value in ["", " ", String(fingerprint.dropFirst()), fingerprint + "\n", String(repeating: "z", count: 64)] {
        #expect(throws: DriveError.invalidEndpoint) { _ = try VolumiRemoteClient(endpoint: endpoint, leafSHA256: value) }
    }
}

@Test func pinnedPilotBindsNonceReplyAndVerifiedPublicPEM() throws {
    let fingerprint = LocalCacheJournal.sha256Hex(publicDER)
    let nonce = String(repeating: "a", count: 32)
    let workspace = String(repeating: "b", count: 32)
    func identity(name: String = "Test server", service: String = "volumi", version: Int = 1,
                  challenge: String? = nil, hash: String? = nil, ws: String? = nil, leaf: Data = publicDER) throws -> ServerIdentity {
        let reply = ServerIdentity.Reply(service: service, name: name, workspace: ws ?? workspace,
                                         nonce: challenge ?? nonce, leafSHA256: hash ?? fingerprint,
                                         version: version, pairingAvailable: true)
        return try ServerIdentity(reply: reply, nonce: nonce, pin: fingerprint, leaf: leaf)
    }
    let result = try identity()
    #expect(result.workspace == workspace && result.pairingAvailable)
    let encoded = result.leafPEM.split(separator: "\n").dropFirst().dropLast().joined()
    #expect(Data(base64Encoded: encoded) == publicDER)
    #expect(throws: DriveError.invalidResponse) { _ = try identity(challenge: workspace) }
    #expect(throws: DriveError.invalidResponse) { _ = try identity(hash: "bad") }
    #expect(throws: DriveError.invalidResponse) { _ = try identity(ws: "a") }
    #expect(throws: DriveError.invalidResponse) { _ = try identity(service: "other") }
    #expect(throws: DriveError.invalidResponse) { _ = try identity(version: 2) }
    #expect(throws: DriveError.invalidResponse) { _ = try identity(leaf: Data()) }
    for name in ["", "a\nb", "bad\n", "-invalid", String(repeating: "a", count: 64)] {
        #expect(throws: DriveError.invalidResponse) { _ = try identity(name: name) }
    }
}

@Test func pinnedPilotRefusesJournalReplayAcrossLeafChanges() throws {
    let device = PairedDevice(workspace: "workspace", device: "fixture", token: "fixture")
    let original = try VolumiRemoteClient(endpoint: endpoint, identity: device,
        leafSHA256: LocalCacheJournal.sha256Hex(publicDER))
    let parent = FileManager.default.temporaryDirectory.resolvingSymlinksInPath()
        .appendingPathComponent("volumi-leaf-" + UUID().uuidString)
    try FileManager.default.createDirectory(at: parent, withIntermediateDirectories: false,
                                            attributes: [.posixPermissions: 0o700])
    let resolved = try #require(realpath(parent.path, nil))
    defer { free(resolved) }
    let cache = try LocalCacheJournal.create(at: String(cString: resolved) + "/cache",
        config: .init(workspaceID: device.workspace, endpoint: original.cacheEndpoint, cacheBudgetBytes: 1024))
    defer { try? cache.close() }
    _ = try VolumiSyncEngine(client: original, journal: cache)
    let id = UUID().uuidString
    let body = Data("synthetic pending".utf8)
    _ = try cache.stageMutation(mutationID: id, expectedRevision: 0, payload: body)
    for digest in [nil, String(repeating: "b", count: 64)] {
        let other = try VolumiRemoteClient(endpoint: endpoint, identity: device, leafSHA256: digest)
        #expect(throws: DriveError.workspaceMismatch) { _ = try VolumiSyncEngine(client: other, journal: cache) }
        #expect(try cache.replayPayload(id: id) == body)
    }
}

@Test func privateResponseFraming() throws {
    let url = try #require(URL(string: endpoint))
    func reply(_ message:String) throws -> Data {
        try TailnetPin.decodeReply(Data(message.utf8),url:url).0
    }
    #expect(try reply("HTTP/1.0 200 OK\r\nContent-Length: 2\r\n\r\n{}") == Data("{}".utf8))
    for malformed in ["HTTP/2 200 OK\r\n\r\n{}", "HTTP/1.1 200 OK\r\nContent-Length: 3\r\n\r\n{}",
                      "HTTP/1.0 200 OK\r\nContent-Length: 2\r\nContent-Length: 2\r\n\r\n{}",
                      "HTTP/1.0 200 OK\r\nTransfer-Encoding: chunked\r\n\r\n{}",
                      "HTTP/1.0 200 OK\r\nContent-Encoding: gzip\r\n\r\n{}", "HTTP/1.0 200 OK\r\n"] {
        #expect(throws: DriveError.invalidResponse) { try reply(malformed) }
    }
}
