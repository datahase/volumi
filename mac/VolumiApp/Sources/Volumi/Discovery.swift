import Darwin
import Foundation

/// A candidate is a hint for the connection screen, never a trust decision.
/// No name resolution, subnet scan, pairing request or saved token is used here.
enum Discovery {
    enum Failure: LocalizedError {
        case missing, offline, timedOut, unavailable, oversized, malformed, invalidPeer

        var errorDescription: String? {
            switch self {
            case .missing: "Tailscale was not found. Enter the server address manually."
            case .offline: "Connect this Mac to Tailscale and try again."
            case .timedOut: "Tailscale did not respond in time. Try again or enter an address."
            case .unavailable: "Could not read Tailscale status. Check that Tailscale is running."
            case .oversized: "The Tailscale device list is too large. Enter the server address manually."
            case .malformed: "Could not verify the device list. Enter the server address manually."
            case .invalidPeer: "The selected test server is not an online Tailscale peer."
            }
        }
    }

    private struct Device: Decodable {
        let Online: Bool?
        let TailscaleIPs: [String]?
        let HostName: String?
        let OS: String?
        let Tags: [String]?
        let Expired: Bool?
    }

    private struct Status: Decodable {
        let BackendState: String
        let SelfDevice: Device?
        let Peer: [String: Device]?

        enum CodingKeys: String, CodingKey {
            case BackendState, SelfDevice = "Self", Peer
        }
    }

    private static let limit = 2 << 20

    private static func isTailnetIP(_ ip: String) -> Bool {
        let octets = ip.split(separator: ".", omittingEmptySubsequences: false)
        guard octets.count == 4, octets[0] == "100", let second = UInt8(octets[1]),
              (64...127).contains(second), ip != "100.100.100.100" else { return false }
        return octets.allSatisfy { part in
            guard let n = UInt8(part) else { return false }
            return String(n) == part
        }
    }

    /// macOS asks only for Wi-Fi and Ethernet, not for a VPN or this Mac itself.
    /// It has no way to read the answer, so this is a hint after a failure.
    static func mayNeedLocalNetwork(_ endpoint: String) -> Bool {
        guard let host = URLComponents(string: endpoint)?.host else { return false }
        return !isTailnetIP(host) && !host.hasPrefix("127.")
    }

    private static func savedIP(_ value: String) -> String? {
        if isTailnetIP(value) { return value }
        guard let url = URLComponents(string: value), url.scheme == "https",
              let host = url.host, isTailnetIP(host), let port = url.port,
              (1...65535).contains(port), value == "https://\(host):\(port)" else { return nil }
        return host
    }

    struct Host: Identifiable {
        let id: String
        let name: String
    }

    static func candidates(_ bytes: Data, saved: [String], pilot: String?) throws -> [String] {
        try inventory(bytes, saved: saved, pilot: pilot).automatic
    }

    static func inventory(_ bytes: Data, saved: [String], pilot: String?) throws -> (automatic: [String], hosts: [Host]) {
        guard bytes.count <= limit else { throw Failure.oversized }
        guard let status = try? JSONDecoder().decode(Status.self, from: bytes) else { throw Failure.malformed }
        guard status.BackendState == "Running", let local = status.SelfDevice,
              local.Online == true, local.Expired != true,
              let addresses = local.TailscaleIPs, addresses.contains(where: isTailnetIP)
        else { throw Failure.offline }

        let known = Set(saved.compactMap(savedIP))
        var seen = Set<String>()
        var choices: [String] = []
        var hosts: [Host] = []
        for peer in (status.Peer ?? [:]).values where peer.Online == true && peer.Expired != true {
            for ip in peer.TailscaleIPs ?? [] where isTailnetIP(ip) && !addresses.contains(ip) {
                guard seen.insert(ip).inserted else { throw Failure.malformed }
                // Names from status are display hints. Never resolve them or
                // contact unadvertised machines until the user chooses one.
                if peer.OS?.lowercased() == "linux", pilot == nil || pilot == ip {
                    let name = peer.HostName ?? ""
                    let safe = name.range(of: #"^[A-Za-z0-9._-]{1,63}$"#, options: .regularExpression) != nil
                    hosts.append(Host(id: "https://\(ip):47831", name: safe ? name : "Linux"))
                }
                // A test may narrow the real peer set, never advertise a peer.
                if let pilot, ip != pilot { continue }
                if known.contains(ip) || peer.HostName?.lowercased().hasPrefix("volumi-") == true
                            || peer.Tags?.contains("tag:volumi") == true {
                    choices.append(ip)
                }
            }
        }
        if let pilot, !seen.contains(pilot) { throw Failure.invalidPeer }
        choices.sort { a, b in
            known.contains(a) == known.contains(b) ? a < b : known.contains(a)
        }
        return (choices.prefix(4).map { "https://\($0):47831" }, hosts.sorted { $0.id < $1.id })
    }

    static func endpoints(saved: [String]) async throws -> (automatic: [String], hosts: [Host]) {
        let task = Task.detached(priority: .userInitiated) {
            try Task.checkCancellation()
            let status = try readStatus()
            try Task.checkCancellation()
            return try inventory(status, saved: saved, pilot: ProcessInfo.processInfo.environment["VOLUMI_TEST_PEER"])
        }
        return try await withTaskCancellationHandler {
            try await task.value
        } onCancel: {
            task.cancel()
        }
    }

    private static func readStatus() throws -> Data {
        let path = "/Applications/Tailscale.app/Contents/MacOS/Tailscale"
        guard FileManager.default.isExecutableFile(atPath: path) else { throw Failure.missing }
        let process = Process()
        let pipe = Pipe()
        process.executableURL = URL(fileURLWithPath: path)
        process.arguments = ["status", "--json"]
        // Finder-launched apps have no terminal. Explicitly select the CLI
        // in this child only, otherwise Tailscale tries to start its GUI.
        process.environment = ["TAILSCALE_BE_CLI":"1", "PATH":"/usr/bin:/bin:/usr/sbin:/sbin"]
        process.standardInput = FileHandle.nullDevice
        process.standardError = FileHandle.nullDevice
        process.standardOutput = pipe
        do { try process.run() } catch { throw Failure.unavailable }
        defer {
            if process.isRunning { process.terminate() }
            try? pipe.fileHandleForReading.close()
        }

        var data = Data()
        var buffer = [UInt8](repeating: 0, count: 16384)
        var fd = pollfd(fd: pipe.fileHandleForReading.fileDescriptor, events: Int16(POLLIN), revents: 0)
        let deadline = ContinuousClock.now + .seconds(4)
        var eof = false
        while !eof || process.isRunning {
            try Task.checkCancellation()
            guard ContinuousClock.now < deadline else { throw Failure.timedOut }
            if eof {
                usleep(10_000)
                continue
            }
            let ready = poll(&fd, 1, 50)
            if ready == 0 || (ready < 0 && errno == EINTR) { continue }
            guard ready > 0, fd.revents & Int16(POLLIN | POLLHUP) != 0 else { throw Failure.unavailable }
            let count = Darwin.read(fd.fd, &buffer, buffer.count)
            if count < 0 && errno == EINTR { continue }
            guard count >= 0 else { throw Failure.unavailable }
            guard count <= limit - data.count else { throw Failure.oversized }
            data.append(contentsOf: buffer.prefix(count))
            eof = count == 0
        }
        guard process.terminationReason == .exit, process.terminationStatus == 0 else { throw Failure.unavailable }
        return data
    }
}

#if VOLUMI_DISCOVERY_TEST
@main struct DiscoveryCheck {
    static func main() throws {
        func device(_ ip: String, _ name: String = "other", online: Bool = true,
                    tag: String = "", expired: Bool = false) -> [String: Any] {
            ["OS":"linux", "Online": online, "HostName": name, "Tags": [tag], "Expired": expired, "TailscaleIPs": [ip, "::1"]]
        }
        let peers = ["a": device("100.64.0.2", "Volumi-Home"), "b": device("100.64.0.3", tag: "tag:volumi"),
                     "c": device("100.64.0.4"), "d": device("100.64.0.5"),
                     "e": device("100.64.0.6", "volumi-away", online: false),
                     "f": device("100.64.0.7", "volumi-expired", expired: true),
                     "g": device("100.128.0.1", "volumi-public"), "h": device("100.64.0.1", "volumi-self"),
                     "i": device("100.64.00.8", "volumi-bad"), "j": device("100.100.100.100", "volumi-dns")]
        func status(_ state: String = "Running", online: Bool = true, all: [String: [String: Any]] = peers) throws -> Data {
            try JSONSerialization.data(withJSONObject: ["BackendState": state, "Self": device("100.64.0.1", online: online), "Peer": all])
        }
        let json = try status()
        let matches = try Discovery.candidates(json, saved: ["https://100.64.0.4:443", "https://a@100.64.0.5:443"], pilot: nil)
        precondition(matches == [4,2,3].map { "https://100.64.0.\($0):47831" })
        let pilot = try Discovery.candidates(json, saved: [], pilot: "100.64.0.5")
        precondition(pilot.isEmpty)
        let explicit = try Discovery.candidates(json, saved: ["https://100.64.0.5:47831"], pilot: "100.64.0.5")
        precondition(explicit == ["https://100.64.0.5:47831"])
        let many = Dictionary(uniqueKeysWithValues: (10...20).map { (String($0), device("100.64.0.\($0)", "volumi-lab")) })
        let bounded = try Discovery.candidates(status(all: many), saved: [], pilot: nil)
        precondition(bounded == (10...13).map { "https://100.64.0.\($0):47831" })
        func reject(_ input: Data, _ failure: Discovery.Failure, pilot: String? = nil) throws {
            do { _ = try Discovery.candidates(input, saved: [], pilot: pilot); fatalError("unexpected acceptance") }
            catch let error as Discovery.Failure { precondition(error == failure) }
        }
        try reject(status("Stopped"), .offline)
        try reject(status(online: false), .offline)
        try reject(json, .invalidPeer, pilot: "100.64.0.6")
        try reject(json, .invalidPeer, pilot: "100.64.0.1")
        try reject(status(all: ["a": peers["a"]!, "b": peers["a"]!]), .malformed)
        try reject(Data(), .malformed)
        try reject(Data(count: (2 << 20) + 1), .oversized)
        let picker = try Discovery.inventory(json, saved: [], pilot: nil)
        precondition(picker.hosts.map(\.id).contains("https://100.64.0.5:47831") &&
                     !picker.automatic.contains("https://100.64.0.5:47831"))
        precondition(!picker.hosts.map(\.id).contains("https://100.64.0.6:47831"))
        precondition(["https://192.168.1.10:9443", "https://10.0.0.2:47831"].allSatisfy(Discovery.mayNeedLocalNetwork))
        precondition(!["https://100.64.0.2:47831", "https://127.0.0.1:9443", "http://127.0.0.1:9443", ""].contains(where: Discovery.mayNeedLocalNetwork))
        print("PASS 15 offline discovery checks")
    }
}
#endif
