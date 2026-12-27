import Foundation
import Security
import os

public enum DriveError: Error, Sendable, Equatable, LocalizedError {
    case invalidEndpoint, invalidResponse, unavailable, untrusted, busy, pending, workspaceMismatch
    case server(String)

    public var errorDescription: String? {
        switch self {
        case .invalidEndpoint: "Enter a private IPv4 HTTPS address or loopback HTTP address with a port."
        case .invalidResponse: "The server returned an invalid response."
        case .unavailable: "Server unavailable. Check the connection and retry."
        case .untrusted: "The server's certificate changed or expired. Renew it on the server if needed, then open Add Storage and check its fingerprint."
        case .busy: "Another transfer is in progress."
        case .pending: "Resolve pending changes before continuing."
        case .workspaceMismatch: "This cache belongs to another workspace."
        case .server(let code):
            switch code {
            case "EAUTH", "HTTP_401": "This Mac's access expired or was revoked. Unmount the drive if it is mounted, then disconnect and pair again."
            case "EHELD": "Another Mac or session is using this drive for writing. Unmount it there first."
            case "ENOSPC": "The drive has no room for this change. Storage in Settings shows what is left and what to do."
            case "EDQUOT": "This change does not fit in the drive's storage quota."
            case "EFBIG": "This file is too large for the drive."
            case "EEXIST": "An item with this name already exists."
            case "ENOENT": "This item no longer exists. Refresh and try again."
            case "ESTALE": "This item changed on the server. Refresh and try again."
            case "ENOTEMPTY": "This folder is not empty."
            case "EACCES", "EPERM": "You do not have permission to change this item."
            case "EINVAL": "This name or change is not supported."
            case "EREMOVED", "HTTP_410": "This volume was removed from the server. Its files are still in the storage folder there. To use it again, run volumi restore on the server, then pair this Mac again."
            default: "Server returned \(code)."
            }
        }
    }
}

public struct PairedDevice: Codable, Sendable {
    public let workspace, device, token: String
}

public struct ServerRemoval: Decodable, Sendable, Equatable {
    public let workspace, name: String
    public let revision: UInt64
    public let held, removed: Bool
}

public struct DriveStatus: Decodable, Sendable, Equatable {
    public let serverAvailableBytes: UInt64?
    public let revision, used, quota: UInt64
    /// Reported by drives in the newer storage format, which has no limit.
    public var unlimitedChanges: Bool?

    /// What new files may still take. Less than the unused quota, because the
    /// server keeps room for deletes. Older servers do not say.
    public var writableBytes: UInt64?

    /// Older storage formats keep one receipt per change and stop at 65,536.
    /// Servers that report writableBytes keep the last 1,024 for tidying up and
    /// deletes. On older ones the limit covers deletes as well.
    public static let maxChanges: UInt64 = 1 << 16
    public var changesLeft: UInt64 {
        if unlimitedChanges == true { return .max }
        let limit = writableBytes == nil ? Self.maxChanges : Self.maxChanges - 1024
        return limit - min(revision, limit)
    }
    public var nearChangeLimit: Bool { changesLeft <= Self.maxChanges / 5 }

    private var unusedQuota: UInt64 { quota - min(used, quota) }
    /// The number to show as free. For older servers it is an upper bound.
    public var free: UInt64 { min(writableBytes ?? .max, unusedQuota, serverAvailableBytes ?? .max) }

    /// What new files may not use, so that open ones can be finished: SpareRoom
    /// on the server.
    private var spareRoom: UInt64 { min(2 << 30, quota / 16) }

    /// Warns while as much again is left above it. Servers that do not report
    /// writableBytes do not count it.
    public var nearlyFull: Bool { free < spareRoom * (writableBytes == nil ? 2 : 1) }

    /// Other programs change the server's free space all the time. While there is
    /// room, a drift below 1% is no reason to draw the window again.
    public func looksLike(_ shown: DriveStatus) -> Bool {
        func close(_ a: UInt64?, _ b: UInt64?) -> Bool {
            guard let a, let b else { return a == b }
            return max(a, b) - min(a, b) < max(b / 100, 1)
        }
        if self == shown { return true }
        return !nearlyFull && !shown.nearlyFull && revision == shown.revision && used == shown.used && quota == shown.quota &&
            unlimitedChanges == shown.unlimitedChanges && close(serverAvailableBytes, shown.serverAvailableBytes) &&
            close(writableBytes, shown.writableBytes)
    }

    /// What is wrong and what helps, or nil while there is space.
    public var spaceAdvice: String? {
        guard nearlyFull else { return nil }
        if changesLeft == 0 { return "This drive reached its limit of changes. Copy its files to a new drive." }
        let state = free == 0 ? "Drive full. New files are refused. The rest stays free so that open files can be saved." : "Drive almost full."
        if let disk = serverAvailableBytes, disk < min(2 * spareRoom + 128 << 20, unusedQuota) {
            return state + " The server's disk has no space left. Free space there."
        }
        // Only the newer format gives space back.
        return state + (unlimitedChanges == true
            ? " Mount it and delete files in Finder to free space. Move to Trash in this app keeps them."
            : " Deleting does not free space in this drive's older format. Copy its files to a new or larger drive.")
    }
}

public struct DriveEntry: Decodable, Sendable, Identifiable, Equatable {
    public var id: String { path }
    public let path, kind: String
    public let inode, mode, version: UInt64
    public let size, links: UInt64?
    public let modifiedNs: Int64?
    public let target, hash: String?
    public let xattrs: [String: Data]?
}

public struct DirectoryPage: Decodable, Sendable {
    public let entries: [DriveEntry]
    public let revision: UInt64
}

public struct TrashPage: Decodable, Sendable {
    public struct Item: Decodable, Sendable, Identifiable {
        public var id: String { path }
        public let path, kind: String
        public let origin: String?
        public let trashedNs: Int64?
        public let bytes: Int64
    }
    public let items: [Item]
    public let more: Bool
}

public struct DriveOperation: Codable, Sendable {
    public let kind, path: String
    public let to, target, key: String?
    public let data: Data?
    public let offset, size, mode: UInt64?
    public let modifiedNs: Int64?

    public init(_ kind: String, _ path: String, to: String? = nil, target: String? = nil,
                key: String? = nil, data: Data? = nil, offset: UInt64? = nil,
                size: UInt64? = nil, mode: UInt64? = nil, modifiedNs: Int64? = nil) {
        self.kind = kind
        self.path = path
        self.to = to
        self.target = target
        self.key = key
        self.data = data
        self.offset = offset
        self.size = size
        self.mode = mode
        self.modifiedNs = modifiedNs
    }
}

struct DriveMutation: Codable, Sendable {
    let id: String
    let expectedRevision: UInt64
    let ops: [DriveOperation]
}

public struct DriveReceipt: Decodable, Sendable, Equatable {
    public let id, digest: String
    public let revision: UInt64
}

private final class NoRedirects: NSObject, URLSessionTaskDelegate {
    let pin: TailnetPin?
    let verifiedLeaf = OSAllocatedUnfairLock<Data?>(initialState: nil)

    init(pin: TailnetPin?) {
        self.pin = pin
    }

    func urlSession(_ session: URLSession, didReceive challenge: URLAuthenticationChallenge,
                    completionHandler: @escaping @Sendable (URLSession.AuthChallengeDisposition, URLCredential?) -> Void) {
        guard let pin else { return completionHandler(.performDefaultHandling, nil) }
        let space = challenge.protectionSpace
        guard space.authenticationMethod == NSURLAuthenticationMethodServerTrust, !space.isProxy(),
              space.host == pin.host, space.port == pin.port, space.protocol == "https",
              let trust = space.serverTrust, let leaf = pin.validate(trust)
        else { return completionHandler(.cancelAuthenticationChallenge, nil) }
        verifiedLeaf.withLock { $0 = leaf }
        completionHandler(.useCredential, URLCredential(trust: trust))
    }

    func urlSession(_ session: URLSession, task: URLSessionTask,
                    willPerformHTTPRedirection response: HTTPURLResponse,
                    newRequest request: URLRequest,
                    completionHandler: @escaping @Sendable (URLRequest?) -> Void) {
        completionHandler(nil)
    }
}

public final class VolumiRemoteClient: Sendable {
    public let endpoint: String
    public let identity: PairedDevice?
    private let session: URLSession
    private let delegate: NoRedirects
    public var leafSHA256: String? { delegate.pin?.digest }
    /// Journal binding only. Never transmitted to the server.
    public var cacheEndpoint: String { endpoint + (leafSHA256.map { "#leaf-sha256=" + $0 } ?? "") }

    public static func validateEndpoint(_ endpoint:String) throws {
        guard let url = URLComponents(string: endpoint), let port = url.port, let host = url.host,
              (1...65535).contains(port) else {
            throw DriveError.invalidEndpoint
        }
        let octets = host.split(separator: ".").compactMap { UInt8($0) }
        guard octets.count == 4, octets.map(String.init).joined(separator: ".") == host else {
            throw DriveError.invalidEndpoint
        }
        let isPrivate = octets[0] == 10 || (octets[0] == 172 && (16...31).contains(octets[1]))
            || (octets[0] == 192 && octets[1] == 168) || (octets[0] == 100 && (64...127).contains(octets[1]))
        guard endpoint == "http://127.0.0.1:\(port)" ||
                ((isPrivate || host == "127.0.0.1") && endpoint == "https://\(host):\(port)") else {
            throw DriveError.invalidEndpoint
        }
    }

    public init(endpoint: String, identity: PairedDevice? = nil, leafSHA256: String? = nil) throws {
        try Self.validateEndpoint(endpoint)
        self.endpoint = endpoint
        self.identity = identity
        let config = URLSessionConfiguration.ephemeral
        config.urlCache = nil
        config.httpCookieStorage = nil
        config.urlCredentialStorage = nil
        config.connectionProxyDictionary = [:]
        config.timeoutIntervalForRequest = 5
        config.timeoutIntervalForResource = 15
        let pin = try leafSHA256.map { try TailnetPin(endpoint: endpoint, leafSHA256: $0) }
        if pin != nil { config.tlsMinimumSupportedProtocolVersion = .TLSv13 }
        delegate = NoRedirects(pin: pin)
        session = URLSession(configuration: config, delegate: delegate, delegateQueue: nil)
    }

    deinit { session.invalidateAndCancel() }

    private func request<Response: Decodable>(_ route: String, query: [String: String] = [:],
                                               body: Data? = nil) async throws -> Response {
        guard var components = URLComponents(string: endpoint + "/v1/" + route) else {
            throw DriveError.invalidEndpoint
        }
        if !query.isEmpty {
            components.queryItems = query.map { URLQueryItem(name: $0.key, value: $0.value) }
            components.percentEncodedQuery = components.percentEncodedQuery?.replacingOccurrences(of: "+", with: "%2B")
        }
        guard let url = components.url else { throw DriveError.invalidEndpoint }
        var request = URLRequest(url: url)
        if route == "identity" {
            guard identity == nil, leafSHA256 != nil, body == nil else { throw DriveError.invalidEndpoint }
        } else if let identity {
            request.setValue("Bearer " + identity.token, forHTTPHeaderField: "Authorization")
            request.setValue(identity.workspace, forHTTPHeaderField: "X-Volumi-Workspace")
        } else if route != "pair" {
            throw DriveError.server("UNPAIRED")
        }
        if let body {
            request.httpMethod = "POST"
            request.setValue("application/json", forHTTPHeaderField: "Content-Type")
            request.httpBody = body
        }
        let result: (Data, URLResponse)
        do {
            if let pin = delegate.pin {
                result = try await pin.perform(request, verified: delegate.verifiedLeaf)
            } else {
                result = try await session.data(for: request)
            }
        } catch DriveError.untrusted {
            throw DriveError.untrusted
        } catch {
            throw DriveError.unavailable
        }
        let (data, response) = result
        guard let http = response as? HTTPURLResponse, data.count <= 8 << 20 else {
            throw DriveError.invalidResponse
        }
        guard (200..<300).contains(http.statusCode) else {
            let code = (try? JSONDecoder().decode([String: String].self, from: data))?["error"]
            if let code, code.range(of: "^[A-Z_0-9]{1,48}$", options: .regularExpression) != nil {
                throw DriveError.server(code)
            }
            throw DriveError.server("HTTP_\(http.statusCode)")
        }
        guard let value = try? JSONDecoder().decode(Response.self, from: data) else {
            throw DriveError.invalidResponse
        }
        return value
    }

    /// Probe only with an out-of-band approved leaf, before sending any code or token.
    public func serverIdentity() async throws -> ServerIdentity {
        guard identity == nil, let pin = leafSHA256 else { throw DriveError.invalidEndpoint }
        let nonce = UUID().uuidString.replacingOccurrences(of: "-", with: "").lowercased()
        let reply: ServerIdentity.Reply = try await request("identity", query: ["nonce": nonce])
        guard let leaf = delegate.verifiedLeaf.withLock({ $0 }) else { throw DriveError.invalidResponse }
        return try ServerIdentity(reply: reply, nonce: nonce, pin: pin, leaf: leaf)
    }

    public func pair(code: String) async throws -> PairedDevice {
        let result: PairedDevice = try await request("pair", body: JSONEncoder().encode(["code": code]))
        for field in [result.workspace, result.device, result.token] {
            guard field.range(of: "^[A-Za-z0-9_-]{1,256}$", options: .regularExpression) != nil else {
                throw DriveError.invalidResponse
            }
        }
        return result
    }

    /// The server checked its published files at exactly this revision.
    /// This does not flush any mounted client's kernel buffers.
    public func stable(revision: UInt64) async throws {
        struct Evidence: Decodable { let stable: Bool; let revision: UInt64 }
        let response: Evidence = try await request("stable", query: ["revision": String(revision)])
        guard response.stable, response.revision == revision else { throw DriveError.invalidResponse }
    }

    /// Revalidate server storage only. This never acknowledges a journal entry.
    public func recheckStorage(minimum: UInt64) async throws -> UInt64 {
        struct Evidence: Decodable { let stable: Bool; let revision: UInt64 }
        let response: Evidence = try await request("stable", query: ["recover": "1"])
        guard response.stable, response.revision >= minimum else { throw DriveError.invalidResponse }
        try await stable(revision: response.revision)
        return response.revision
    }

    public func status() async throws -> DriveStatus { try await request("status") }
    /// Returns a fresh workspace status on change, or the current status at timeout.
    public func watch(after revision: UInt64, timeoutMs: Int = 3000) async throws -> DriveStatus {
        guard (1...4000).contains(timeoutMs) else { throw DriveError.invalidResponse }
        return try await request("watch", query: ["revision": String(revision), "timeoutMs": String(timeoutMs)])
    }
    /// What the server would take out of service. Changes nothing.
    public func removal() async throws -> ServerRemoval { try await request("remove") }
    /// Takes exactly the reviewed drive out of service. The server keeps its files.
    public func remove(_ reviewed: ServerRemoval) async throws -> ServerRemoval {
        struct Request: Encodable { let workspace: String; let revision: UInt64 }
        return try await request("remove", body: JSONEncoder().encode(Request(workspace: reviewed.workspace, revision: reviewed.revision)))
    }
    public func list(_ path: String = "/") async throws -> DirectoryPage {
        try await request("list", query: ["path": path])
    }
    /// Items moved to Trash, newest first. Older servers do not know this route.
    public func trash() async throws -> TrashPage { try await request("trash") }
    public func stat(_ path: String) async throws -> DriveEntry {
        try await request("stat", query: ["path": path])
    }
    public func receipt(_ id: String) async throws -> DriveReceipt {
        guard UUID(uuidString: id) != nil else { throw DriveError.invalidResponse }
        return try await request("mutations/" + id)
    }
    func submit(_ data: Data) async throws -> DriveReceipt {
        try await request("mutations", body: data)
    }

    public func read(_ file: DriveEntry, offset: UInt64, length: Int) async throws -> Data {
        struct RangeReply: Decodable {
            let data: Data
            let hash: String
            let version: UInt64
            let eof: Bool
        }
        guard (1...LocalCacheJournal.maxBlockBytes).contains(length),
              file.kind == "file", let size = file.size, offset <= size else {
            throw DriveError.invalidResponse
        }
        let reply: RangeReply = try await request("read", query: [
            "path": file.path, "inode": String(file.inode), "offset": String(offset),
            "length": String(length), "version": String(file.version)
        ])
        let expected = min(UInt64(length), size - offset)
        guard reply.version == file.version, reply.data.count == expected,
              reply.eof == (offset + expected == size),
              LocalCacheJournal.sha256Hex(reply.data) == reply.hash else { throw DriveError.invalidResponse }
        return reply.data
    }
}
