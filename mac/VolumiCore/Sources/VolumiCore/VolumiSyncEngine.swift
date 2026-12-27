import Foundation

/// One journal per workspace. Persist the exact wire body before network submission.
/// A lost response leaves the request fenced until receipt lookup or identical replay.
public actor VolumiSyncEngine {
    public nonisolated let client: VolumiRemoteClient
    private let journal: LocalCacheJournal
    private var sending = false

    public init(client: VolumiRemoteClient, journal: LocalCacheJournal) throws {
        let cached = try journal.status()
        guard cached.workspaceID == client.identity?.workspace, cached.endpoint == client.cacheEndpoint else { throw DriveError.workspaceMismatch }
        self.client = client
        self.journal = journal
    }

    public func status() throws -> CacheJournalStatus { try journal.status() }
    public func pending() throws -> [PendingMutationRecord] { try journal.unresolvedMutations() }

    public func read(_ file: DriveEntry, offset: UInt64, length: Int, offline: Bool = false) async throws -> Data {
        guard let size = file.size, file.kind == "file", offset <= size,
              (0...LocalCacheJournal.maxBlockBytes).contains(length) else { throw DriveError.invalidResponse }
        if !offline {
            let current = try await client.stat(file.path)
            guard current.inode == file.inode, current.version == file.version,
                  current.size == size else { throw DriveError.server("ESTALE") }
            guard current.mode & 0o400 != 0 else { throw DriveError.server("EACCES") }
        }
        if length == 0 || offset == size { return Data() }
        let key = BlockKey(inodeID: file.inode, version: file.version, offset: offset)
        let needed = min(UInt64(length), size - offset)
        do {
            let data = try journal.readRange(key: key, requireClean: true)
            if data.count >= needed { return Data(data.prefix(Int(needed))) }
        } catch CacheJournalError.offlineRangeMissing {}
        if offline { throw CacheJournalError.offlineRangeMissing }
        let data = try await client.read(file, offset: offset, length: length)
        try journal.storeCleanRange(key: key, data: data)
        return data
    }

    @discardableResult
    public func apply(_ ops: [DriveOperation], at revision: UInt64) async throws -> DriveReceipt {
        guard !sending else { throw DriveError.busy }
        guard try pending().isEmpty else { throw DriveError.pending }
        guard !ops.isEmpty, revision < Int64.max else { throw DriveError.invalidResponse }
        let mutation = DriveMutation(id: UUID().uuidString, expectedRevision: revision, ops: ops)
        let encoder = JSONEncoder()
        encoder.outputFormatting = [.sortedKeys, .withoutEscapingSlashes]
        let body = try encoder.encode(mutation)
        let record = try journal.stageMutation(mutationID: mutation.id, expectedRevision: revision, payload: body)
        return try await transfer(record)
    }

    public func recover() async throws {
        guard !sending else { throw DriveError.busy }
        for record in try pending() {
            guard record.state != .conflict else { throw DriveError.pending }
            _ = try await transfer(record)
        }
    }

    public func keepServerVersion(id: String) throws {
        guard !sending else { throw DriveError.busy }
        try journal.resolveConflictAsRejected(mutationID: id, resolutionCode: "OWNER_KEPT_SERVER")
    }

    private func transfer(_ record: PendingMutationRecord) async throws -> DriveReceipt {
        sending = true
        defer { sending = false }
        let id = record.mutationID
        let body = try journal.replayPayload(id: id)
        let request = try JSONDecoder().decode(DriveMutation.self, from: body)
        guard request.id == id, UUID(uuidString: id) != nil,
              request.expectedRevision == record.expectedRevision, record.expectedRevision < Int64.max else {
            throw DriveError.invalidResponse
        }
        if record.state == .staged { try journal.markSubmittedUncertain(mutationID: id) }
        var checkReceipt = record.state == .submittedUncertain
        for attempt in 0..<3 {
            do {
                var receipt: DriveReceipt?
                if checkReceipt {
                    do { receipt = try await client.receipt(id) }
                    catch DriveError.server("ENOENT") {}
                }
                if receipt == nil { receipt = try await client.submit(body) }
                guard let receipt, receipt.id == id, receipt.revision == record.expectedRevision + 1,
                      receipt.digest == record.payloadSHA256 else { throw DriveError.invalidResponse }
                try journal.reconcileCommitted(mutationID: id, committedRevision: receipt.revision,
                                               receiptDigest: receipt.digest)
                return receipt
            } catch DriveError.unavailable where attempt < 2 {
                checkReceipt = true
                try await Task.sleep(for: .milliseconds(100 << attempt))
            } catch DriveError.server(let code) {
                // A missed receipt followed by a rejected replay cannot exclude
                // an earlier in-flight submission. Keep the original request fenced.
                if checkReceipt && code != "ESTALE" {
                    throw DriveError.server(code)
                }
                if ["ESTALE", "EEXIST", "ECONFLICT", "EEXPIRED", "EIDREUSE"].contains(code) {
                    try journal.reconcileConflict(mutationID: id, errorCode: code)
                } else if ["EINVAL", "ENOENT", "ENOTDIR", "EISDIR", "ENOTEMPTY", "EFBIG", "EDQUOT",
                           "EACCES", "EPERM", "ENOATTR", "ENOSPC", "EAUTH", "EHELD"].contains(code) {
                    try journal.reconcileDefiniteNotCommitted(mutationID: id, errorCode: code)
                }
                throw DriveError.server(code)
            }
        }
        throw DriveError.unavailable
    }
}
