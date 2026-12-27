import SwiftUI
import VolumiCore

struct Nearby: Identifiable {
    let id: String
    let identity: ServerIdentity

}

@MainActor @Observable
final class NearbyServers {
    var failureStage: Int32 = 23
    var results: [Nearby] = []
    var message = "Find a server on your private network."
    var connected = false
    var scanning = false
    var hosts: [Discovery.Host] = []
    var failedHost: Discovery.Host?

    func discover(saved: [String], manual: String? = nil, checking host: Discovery.Host? = nil) async {
        guard !scanning else { return }
        connected = false
        scanning = true
        defer { scanning = false }
        results = []
        failedHost = nil
        message = host.map { "Checking " + $0.name + " for Volumi Server…" } ?? "Looking for private servers…"
        do {
            hosts = []
            let inventory = try await Discovery.endpoints(saved: manual.map { [$0] } ?? saved)
            connected = true
            hosts = inventory.hosts
            if let host, !hosts.contains(where: { $0.id == host.id && $0.name == host.name }) {
                failedHost = host
                message = "The selected computer is offline or its details have changed. Check Tailscale or choose another computer."
                return
            }
            let addresses = inventory.automatic
            for endpoint in addresses where manual == nil || manual == endpoint {
                guard !Task.isCancelled else { return }
                do {
                    failureStage = 31
                    let pin = try await VolumiRemoteClient.candidateFingerprint(endpoint: endpoint)
                    failureStage = 32
                    let client = try VolumiRemoteClient(endpoint: endpoint, leafSHA256: pin)
                    let identity = try await client.serverIdentity()
                    results.append(Nearby(id: endpoint, identity: identity))
                    failureStage = 33
                } catch { continue }
            }
            if !results.isEmpty {
                message = results.count == 1 ? "One server responded. Choose it to verify its identity." : "Choose a server to verify its identity."
            } else if let host {
                failedHost = host
                message = "The computer is online, but Volumi Server could not be verified."
            } else if let manual, !addresses.contains(manual) {
                message = "This address is not an online Tailscale device, so it was not checked. Check the address and that Tailscale is connected on both computers."
            } else if manual != nil {
                message = "No response from Volumi. Check that the server is running and allows this Mac."
            } else {
                message = hosts.isEmpty ? "No servers found. Check your server or enter its address." : "Choose a computer below to check for Volumi."
            }
        } catch {
            failedHost = host
            message = error.localizedDescription
        }
    }
}
