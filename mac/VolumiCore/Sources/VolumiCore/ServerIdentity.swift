import Foundation
import Security
import Network

/// Identity checked over a pinned TLS connection. The public PEM is derived
/// from the verified connection, never a value supplied in the JSON reply.
public struct ServerIdentity: Sendable {
    public let service, name, workspace, nonce, leafSHA256, leafPEM: String
    public let version: Int
    public let pairingAvailable, shortPairing: Bool

    struct Reply: Decodable {
        let service, name, workspace, nonce, leafSHA256: String
        let version: Int
        let pairingAvailable: Bool
        var shortPairing: Bool? = nil
    }

    init(reply: Reply, nonce: String, pin: String, leaf: Data) throws {
        guard reply.service == "volumi", reply.version == 1,
              reply.nonce == nonce, reply.leafSHA256 == pin,
              LocalCacheJournal.sha256Hex(leaf) == pin,
              reply.name.range(of: #"\A[A-Za-z0-9]([A-Za-z0-9 ._-]{0,61}[A-Za-z0-9])?\z"#, options: .regularExpression) != nil,
              reply.workspace.range(of: #"\A[0-9a-f]{32}\z"#, options: .regularExpression) != nil
        else { throw DriveError.invalidResponse }
        self.service = reply.service
        self.version = reply.version
        self.name = reply.name
        self.workspace = reply.workspace
        self.nonce = nonce
        self.leafSHA256 = pin
        self.pairingAvailable = reply.pairingAvailable
        self.shortPairing = reply.shortPairing == true
        let body = leaf.base64EncodedString(options: [.lineLength64Characters, .endLineWithLineFeed])
        self.leafPEM = "-----BEGIN CERTIFICATE-----\n" + body + "\n-----END CERTIFICATE-----\n"
    }
}

/// Explicit trust for a numeric pilot address only. The address range does
/// not by itself authenticate a device or establish its current network route.
struct TailnetPin: Sendable {
    let host: String
    let port: Int
    let digest: String

    static func pilotHost(_ endpoint: String) throws -> String {
        try VolumiRemoteClient.validateEndpoint(endpoint)
        guard let url = URLComponents(string: endpoint), let host = url.host,
              url.scheme == "https", host.hasPrefix("100."), url.port == 47831 else { throw DriveError.invalidEndpoint }
        return host
    }

    init(endpoint: String, leafSHA256: String) throws {
        let host = try Self.pilotHost(endpoint)
        guard leafSHA256.utf8.count == 64,
              leafSHA256.utf8.allSatisfy({ (48...57).contains($0) || (65...70).contains($0) || (97...102).contains($0) })
        else { throw DriveError.invalidEndpoint }
        self.host = host
        self.port = 47831
        self.digest = leafSHA256.lowercased()
    }

    // Keep Apple TLS policy, IP address and validity checks. Limit trust to
    // this exact leaf on this connection, with no system trust modifications.
    func validate(_ trust: SecTrust) -> Data? {
        guard SecTrustSetNetworkFetchAllowed(trust, false) == errSecSuccess,
              let leaf = (SecTrustCopyCertificateChain(trust) as? [SecCertificate])?.first else { return nil }
        let data = SecCertificateCopyData(leaf) as Data
        guard data.count <= 4096, LocalCacheJournal.sha256Hex(data) == digest,
              SecTrustSetPolicies(trust, SecPolicyCreateSSL(true, host as CFString)) == errSecSuccess,
              SecTrustSetAnchorCertificates(trust, [leaf] as CFArray) == errSecSuccess,
              SecTrustSetAnchorCertificatesOnly(trust, true) == errSecSuccess,
              SecTrustEvaluateWithError(trust, nil) else { return nil }
        return data
    }
}

extension VolumiRemoteClient {
    /// Untrusted display value only. No HTTP request or application bytes.
    /// Always reject the handshake. Compare against an independent source
    /// before supplying any fingerprint to the pinned client.
    public static func candidateFingerprint(endpoint: String) async throws -> String {
        let host = try TailnetPin.pilotHost(endpoint)
        guard let ip = IPv4Address(host) else { throw DriveError.invalidEndpoint }
        try Task.checkCancellation()
        let queue = DispatchQueue(label: "Volumi.Fingerprint")
        let (stream, output) = AsyncStream<String>.makeStream(bufferingPolicy: .bufferingOldest(1))
        let tls = NWProtocolTLS.Options()
        sec_protocol_options_set_min_tls_protocol_version(tls.securityProtocolOptions, .TLSv13)
        sec_protocol_options_set_verify_block(tls.securityProtocolOptions, { _, presented, complete in
            let trust = sec_trust_copy_ref(presented).takeRetainedValue()
            defer { complete(false); output.finish() }
            guard SecTrustSetNetworkFetchAllowed(trust, false) == errSecSuccess,
                  let leaf = (SecTrustCopyCertificateChain(trust) as? [SecCertificate])?.first else { return }
            let data = SecCertificateCopyData(leaf) as Data
            if data.count <= 4096 { output.yield(LocalCacheJournal.sha256Hex(data)) }
        }, queue)
        let connection = NWConnection(host: .ipv4(ip), port: 47831, using: NWParameters(tls: tls))
        connection.stateUpdateHandler = { state in
            switch state {
            case .failed, .cancelled, .ready: output.finish()
            default: break
            }
        }
        defer { connection.cancel() }
        queue.asyncAfter(deadline: .now() + 5) { output.finish() }
        connection.start(queue: queue)
        for await digest in stream {
            try Task.checkCancellation()
            return digest
        }
        try Task.checkCancellation()
        throw DriveError.unavailable
    }
}
