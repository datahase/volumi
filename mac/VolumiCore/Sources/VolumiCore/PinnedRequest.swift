import Foundation
import Network
import Security
import os

// One bounded HTTP/1.0 exchange per explicit private pilot request. The Go
// origin closes each response. No proxy, redirect, early data or pooled trust.
extension TailnetPin {
    static func decodeReply(_ wire: Data, url: URL) throws -> (Data, URLResponse) {
        guard let split = wire.range(of: Data("\r\n\r\n".utf8)), split.lowerBound < 16384,
              let headers = String(data: wire[..<split.lowerBound], encoding: .ascii) else { throw DriveError.invalidResponse }
        let lines = headers.components(separatedBy: "\r\n")
        let fields = lines[0].split(separator: " ", maxSplits: 2)
        guard fields.count >= 2, fields[0] == "HTTP/1.0" || fields[0] == "HTTP/1.1",
              fields[1].count == 3, let status = Int(fields[1]), (200...599).contains(status),
              let response = HTTPURLResponse(url: url, statusCode: status, httpVersion: String(fields[0]), headerFields: nil)
        else { throw DriveError.invalidResponse }
        let payload = wire[split.upperBound...]
        var lengthSeen = false
        for line in lines.dropFirst() {
            let parts = line.split(separator: ":", maxSplits: 1, omittingEmptySubsequences: false)
            guard parts.count == 2, !parts[0].isEmpty, !parts[0].contains(where: \.isWhitespace) else { throw DriveError.invalidResponse }
            switch parts[0].lowercased() {
            case "transfer-encoding", "content-encoding": throw DriveError.invalidResponse
            case "content-length":
                guard !lengthSeen, parts[1].trimmingCharacters(in: .whitespaces) == String(payload.count)
                else { throw DriveError.invalidResponse }
                lengthSeen = true
            default: break
            }
        }
        guard payload.count <= 8 << 20 else { throw DriveError.invalidResponse }
        return (Data(payload), response)
    }

    func perform(_ request: URLRequest, verified: OSAllocatedUnfairLock<Data?>) async throws -> (Data, URLResponse) {
        guard let ip = IPv4Address(host), let url = request.url,
              let parts = URLComponents(url: url, resolvingAgainstBaseURL: false),
              parts.host == host, parts.port == 47831, parts.scheme == "https", parts.user == nil,
              parts.password == nil, parts.fragment == nil, parts.percentEncodedPath.hasPrefix("/v1/") else {
            throw DriveError.invalidEndpoint
        }
        let path = parts.percentEncodedPath + (parts.percentEncodedQuery.map { "?" + $0 } ?? "")
        let body = request.httpBody ?? Data()
        guard body.count <= 8 << 20 else { throw DriveError.invalidResponse }
        var lines = ["\(request.httpBody == nil ? "GET" : "POST") \(path) HTTP/1.0",
                     "Host: \(host):47831", "Connection: close"]
        for key in ["Authorization", "X-Volumi-Workspace", "Content-Type"] {
            if let value = request.value(forHTTPHeaderField: key) { lines.append(key + ": " + value) }
        }
        if request.httpBody != nil { lines.append("Content-Length: \(body.count)") }
        guard lines.allSatisfy({ $0.utf8.allSatisfy { (32...126).contains($0) } }) else { throw DriveError.invalidEndpoint }
        let packet = Data((lines.joined(separator: "\r\n") + "\r\n\r\n").utf8) + body
        let queue = DispatchQueue(label: "Volumi.PrivateRequest")
        let (stream, output) = AsyncThrowingStream<Data, Error>.makeStream()
        // Nothing was sent. Retrying cannot help, unlike a lost connection.
        @Sendable func rejected() { output.finish(throwing: DriveError.untrusted) }
        let tls = NWProtocolTLS.Options()
        let authenticated = OSAllocatedUnfairLock<Data?>(initialState: nil)
        sec_protocol_options_set_min_tls_protocol_version(tls.securityProtocolOptions, .TLSv13)
        sec_protocol_options_set_verify_block(tls.securityProtocolOptions, { _, presented, complete in
            let trust = sec_trust_copy_ref(presented).takeRetainedValue()
            let leaf = validate(trust)
            authenticated.withLock { $0 = leaf }
            if leaf == nil { rejected() }
            complete(leaf != nil)
        }, queue)
        let connection = NWConnection(host: .ipv4(ip), port: 47831, using: NWParameters(tls: tls))
        let collected = OSAllocatedUnfairLock<Data>(initialState: Data())
        @Sendable func receive() {
            connection.receive(minimumIncompleteLength: 1, maximumLength: 65536) { data, _, end, error in
                guard error == nil else { output.finish(throwing: DriveError.unavailable); return }
                if let data {
                    let count = collected.withLock { $0.append(data); return $0.count }
                    guard count <= (8 << 20) + 16384 else { output.finish(throwing: DriveError.invalidResponse); return }
                }
                if end { output.yield(collected.withLock { $0 }); output.finish() }
                else { receive() }
            }
        }
        connection.stateUpdateHandler = { state in
            switch state {
            case .ready:
                guard let leaf = authenticated.withLock({ $0 }) else { output.finish(throwing: DriveError.invalidResponse); return }
                verified.withLock { $0 = leaf }
                connection.send(content: packet, completion: .contentProcessed { error in
                    if error != nil { output.finish(throwing: DriveError.unavailable) } else { receive() }
                })
            case .failed, .cancelled: output.finish(throwing: DriveError.unavailable)
            default: break
            }
        }
        defer { connection.stateUpdateHandler = nil; connection.cancel() }
        queue.asyncAfter(deadline: .now() + 15) { output.finish(throwing: DriveError.unavailable) }
        try Task.checkCancellation()
        connection.start(queue: queue)
        for try await bytes in stream { return try Self.decodeReply(bytes, url: url) }
        throw DriveError.unavailable
    }
}
