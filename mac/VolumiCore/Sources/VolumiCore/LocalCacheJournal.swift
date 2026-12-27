import CryptoKit
import Darwin
import Foundation
import SQLite3

/// Explicit, typed errors for the local synthetic block cache and pending mutation journal.
/// Never includes sensitive mutation payload bytes in error cases or descriptions.
public enum CacheJournalError: Error, Equatable, Sendable {
    case invalidInput(String)
    case insecurePath(String)
    case integrityFailure(String)
    case sqliteFailure(Int32, String)
    case ioFailure(Int32, String)
    case offlineRangeMissing
    case hashMismatch
    case corruptedCacheBlock
    case journalBudgetExceeded
    case cacheBudgetExceeded
    case insufficientDiskSpace
    case mutationNotFound
    case mutationIDReuseMismatch
    case invalidStateTransition
    case unresolvedUncertainMutation(String)
    case unresolvedConflict(String)
    case busy
    case closed
}

public enum PendingMutationState: String, Sendable, Equatable {
    case staged = "staged"
    case submittedUncertain = "submitted_uncertain"
    case committed = "committed"
    case conflict = "conflict"
    case rejected = "rejected"
}

public struct BlockKey: Hashable, Sendable, Equatable {
    public let inodeID: UInt64
    public let version: UInt64
    public let offset: UInt64

    public init(inodeID: UInt64, version: UInt64, offset: UInt64) {
        self.inodeID = inodeID
        self.version = version
        self.offset = offset
    }
}

public struct DirtyRangeInput: Sendable, Equatable {
    public let key: BlockKey
    public let data: Data
    public let expectedSHA256: String?

    public init(key: BlockKey, data: Data, expectedSHA256: String? = nil) {
        self.key = key
        self.data = data
        self.expectedSHA256 = expectedSHA256
    }
}

public struct CleanPromotion: Sendable, Equatable {
    public let fromDirtyKey: BlockKey
    public let toCleanKey: BlockKey

    public init(fromDirtyKey: BlockKey, toCleanKey: BlockKey) {
        self.fromDirtyKey = fromDirtyKey
        self.toCleanKey = toCleanKey
    }
}

/// Public summary of a pending mutation. Omits `operationPayload` from `description`
/// so sensitive bytes cannot leak into logs.
public struct PendingMutationRecord: Sendable, Equatable, CustomStringConvertible {
    public let mutationID: String
    public let workspaceID: String
    public let expectedRevision: UInt64
    public let payloadLength: Int
    public let payloadSHA256: String
    public let state: PendingMutationState
    public let committedRevision: UInt64?
    public let receiptDigest: String?
    public let errorCode: String?
    public let createdUTC: Int64
    public let updatedUTC: Int64

    public var description: String {
        "PendingMutationRecord(id=\(mutationID), workspace=\(workspaceID), expectedRev=\(expectedRevision), state=\(state.rawValue), payloadBytes=\(payloadLength))"
    }
}

public struct CacheJournalStatus: Sendable, Equatable {
    public let workspaceID: String
    public let endpoint: String
    public let cacheBudgetBytes: UInt64
    public let confirmedRevision: UInt64
    public let cleanBytes: UInt64
    public let dirtyBytes: UInt64
    public let cleanBlockCount: Int
    public let dirtyBlockCount: Int
    public let stagedCount: Int
    public let uncertainCount: Int
    public let conflictCount: Int
    public let committedCount: Int
    public let rejectedCount: Int
}

public struct CacheJournalConfig: Sendable, Equatable {
    public let workspaceID: String
    public let endpoint: String
    public let cacheBudgetBytes: UInt64
    public let minimumFreeDiskFloorBytes: UInt64

    public init(
        workspaceID: String,
        endpoint: String,
        cacheBudgetBytes: UInt64,
        minimumFreeDiskFloorBytes: UInt64 = 0
    ) {
        self.workspaceID = workspaceID
        self.endpoint = endpoint
        self.cacheBudgetBytes = cacheBudgetBytes
        self.minimumFreeDiskFloorBytes = minimumFreeDiskFloorBytes
    }
}

/// Local synthetic client-side SQLite WAL block cache and pending mutation journal.
///
/// Implements the proposed client tables (`mount_config`, `block_cache`, `pending_mutation`)
/// for isolated offline synthetic testing, independent of FSKit mount or remote transport.
///
/// Scoped contract:
/// - Enforces single-owner exclusive access per fixture via non-blocking `flock(LOCK_EX | LOCK_NB)`
///   on `volumi-cache.lock` (plus an in-process path guard) before opening SQLite or cleaning `.tmp` files.
/// - Clean blocks are never evicted before incoming bytes and SHA-256 hashes are validated.
/// - Dirty blocks (`clean = 0`) are never evicted under budget or disk-floor pressure.
/// - Reads re-verify exact length and SHA-256 against the stored SQLite metadata row.
/// - Any `.submittedUncertain` or `.conflict` mutation fences new mutations fail-closed
///   until reconciled deterministically by `mutation_id`.
/// - Payload bytes are never emitted in descriptions or error values.
/// - Uses SQLite WAL (`PRAGMA synchronous = FULL`) and `F_FULLFSYNC` (fallback `fsync`), which
///   provides tested restart consistency on a running OS only and does NOT establish kernel-crash
///   or hardware power-loss durability.
public final class LocalCacheJournal: @unchecked Sendable {
    public static let maxBlockBytes: Int = 4 * 1024 * 1024 // 4 MiB synthetic block cap
    public static let maxPayloadBytes: Int = 1024 * 1024   // 1 MiB synthetic mutation payload cap
    // Unresolved records are never removed. The newest settled ones stay so
    // idempotent retries remain resolvable, older ones make room.
    public static let retainedSettledRecords = 64
    public static let maxRetainedPayloadBytes = 16 * 1024 * 1024
    public static let maxJournalRecords = 1024
    private static let lockName = "volumi-cache.lock"
    private static let activeRootsLock = NSLock()
    private nonisolated(unsafe) static var activeRoots: Set<String> = []

    private let lock = NSLock()
    private let rootPath: String
    private let blocksDirPath: String
    private let dbPath: String
    private var lockFD: Int32 = -1
    private var db: OpaquePointer?
    private var workspaceID: String
    private var endpoint: String
    private var cacheBudgetBytes: UInt64
    private let minimumFreeDiskFloorBytes: UInt64
    private let freeDiskProvider: @Sendable (String) throws -> UInt64
    internal var testHook: (@Sendable (String) throws -> Void)?
    private var clockSeq: Int64 = 0

    /// Creates a brand-new synthetic cache/journal directory at `rootPath` (must not exist yet;
    /// parent must be an existing canonical absolute directory).
    public static func create(
        at rootPath: String,
        config: CacheJournalConfig,
        freeDiskProvider: (@Sendable (String) throws -> UInt64)? = nil
    ) throws -> LocalCacheJournal {
        try validateConfig(config)
        let normalizedRoot = try validateNewRootPath(rootPath)
        if mkdir(normalizedRoot, 0o700) != 0 {
            throw CacheJournalError.ioFailure(errno, "mkdir root failed")
        }
        let blocksDir = normalizedRoot + "/blocks"
        if mkdir(blocksDir, 0o700) != 0 {
            throw CacheJournalError.ioFailure(errno, "mkdir blocks failed")
        }
        try syncDirectory(blocksDir)
        try syncDirectory(normalizedRoot)
        try syncDirectory((normalizedRoot as NSString).deletingLastPathComponent)

        let journal = try LocalCacheJournal(
            rootPath: normalizedRoot,
            config: config,
            creating: true,
            freeDiskProvider: freeDiskProvider ?? Self.defaultFreeDiskBytes
        )
        return journal
    }

    /// Reopens an existing synthetic cache/journal directory, checking permissions, symlinks,
    /// SQLite integrity, and cleaning only abandoned `.tmp` block staging files.
    public static func open(
        at rootPath: String,
        minimumFreeDiskFloorBytes: UInt64 = 0,
        freeDiskProvider: (@Sendable (String) throws -> UInt64)? = nil
    ) throws -> LocalCacheJournal {
        let normalizedRoot = try validateExistingRootPath(rootPath)
        let placeholder = CacheJournalConfig(
            workspaceID: "reopen",
            endpoint: "local://synthetic",
            cacheBudgetBytes: 1,
            minimumFreeDiskFloorBytes: minimumFreeDiskFloorBytes
        )
        return try LocalCacheJournal(
            rootPath: normalizedRoot,
            config: placeholder,
            creating: false,
            freeDiskProvider: freeDiskProvider ?? Self.defaultFreeDiskBytes
        )
    }

    private init(
        rootPath: String,
        config: CacheJournalConfig,
        creating: Bool,
        freeDiskProvider: @escaping @Sendable (String) throws -> UInt64
    ) throws {
        self.rootPath = rootPath
        self.blocksDirPath = rootPath + "/blocks"
        self.dbPath = rootPath + "/volumi-cache.sqlite"
        self.workspaceID = config.workspaceID
        self.endpoint = config.endpoint
        self.cacheBudgetBytes = config.cacheBudgetBytes
        self.minimumFreeDiskFloorBytes = config.minimumFreeDiskFloorBytes
        self.freeDiskProvider = freeDiskProvider

        let acquiredLockFD = try Self.acquireExclusiveLock(rootPath: rootPath, creating: creating)
        self.lockFD = acquiredLockFD

        var handle: OpaquePointer?
        let openFlags = creating
            ? (SQLITE_OPEN_READWRITE | SQLITE_OPEN_CREATE | SQLITE_OPEN_FULLMUTEX)
            : (SQLITE_OPEN_READWRITE | SQLITE_OPEN_FULLMUTEX)
        let rc = sqlite3_open_v2(dbPath, &handle, openFlags, nil)
        guard rc == SQLITE_OK, let opened = handle else {
            let msg = handle.map { String(cString: sqlite3_errmsg($0)) } ?? "open failed"
            if let h = handle { sqlite3_close(h) }
            Self.releaseExclusiveLock(rootPath: rootPath, fd: acquiredLockFD)
            self.lockFD = -1
            throw CacheJournalError.sqliteFailure(rc, msg)
        }
        self.db = opened
        do {
            try chmodPrivateIfExists(dbPath)
            try configurePragmasLocked()
            if creating {
                try createSchemaLocked()
                try insertInitialConfigLocked(config)
            } else {
                try verifyIntegrityLocked()
                try loadConfigLocked()
                var hasOwner = false
                try queryRows(opened, sql: "PRAGMA table_info(block_cache);") { stmt in
                    if columnString(stmt, 1) == "dirty_owner" { hasOwner = true }
                }
                if !hasOwner {
                    // Existing dirty blocks stay pinned. Their owner cannot be inferred.
                    try execSimple(opened, sql: "ALTER TABLE block_cache ADD COLUMN dirty_owner TEXT;")
                }
                try cleanupOrphanedTempBlocksLocked()
                try Self.syncDirectory(blocksDirPath)
                try Self.syncDirectory(rootPath)
            }
        } catch {
            sqlite3_close(opened)
            self.db = nil
            Self.releaseExclusiveLock(rootPath: rootPath, fd: acquiredLockFD)
            self.lockFD = -1
            throw error
        }
    }

    deinit {
        if let handle = db {
            sqlite3_close(handle)
            db = nil
        }
        if lockFD >= 0 {
            Self.releaseExclusiveLock(rootPath: rootPath, fd: lockFD)
            lockFD = -1
        }
    }

    public func close() throws {
        lock.lock()
        defer { lock.unlock() }
        var closeErr: Error?
        if let handle = db {
            let rc = sqlite3_close(handle)
            db = nil
            if rc != SQLITE_OK {
                closeErr = CacheJournalError.sqliteFailure(rc, "sqlite3_close failed")
            }
        }
        if lockFD >= 0 {
            Self.releaseExclusiveLock(rootPath: rootPath, fd: lockFD)
            lockFD = -1
        }
        if let closeErr { throw closeErr }
    }

    /// Follows a server to a renewed certificate or address. Refused while any
    /// change is unresolved, because its replay belongs to the old identity.
    public func rebind(to endpoint: String) throws {
        try Self.validateConfig(.init(workspaceID: workspaceID, endpoint: endpoint, cacheBudgetBytes: cacheBudgetBytes))
        let now = try status()
        guard now.dirtyBlockCount == 0, now.stagedCount == 0, now.uncertainCount == 0, now.conflictCount == 0 else {
            throw DriveError.pending
        }
        try withLockedDB { db in
            try execParams(db, sql: "UPDATE mount_config SET endpoint = ?1;") { bindText($0, 1, endpoint) }
            self.endpoint = endpoint
        }
    }

    public func status() throws -> CacheJournalStatus {
        try withLockedDB { db in
            let confirmedRev = try queryConfirmedRevisionLocked(db)
            var cleanBytes: UInt64 = 0
            var dirtyBytes: UInt64 = 0
            var cleanCount = 0
            var dirtyCount = 0
            try queryRows(db, sql: "SELECT clean, COUNT(*), COALESCE(SUM(length), 0) FROM block_cache GROUP BY clean;") { stmt in
                let isClean = sqlite3_column_int64(stmt, 0) != 0
                let cnt = Int(sqlite3_column_int64(stmt, 1))
                let bytes = UInt64(max(0, sqlite3_column_int64(stmt, 2)))
                if isClean {
                    cleanCount = cnt
                    cleanBytes = bytes
                } else {
                    dirtyCount = cnt
                    dirtyBytes = bytes
                }
            }
            var staged = 0, uncertain = 0, conflict = 0, committed = 0, rejected = 0
            try queryRows(db, sql: "SELECT state, COUNT(*) FROM pending_mutation GROUP BY state;") { stmt in
                let raw = columnString(stmt, 0)
                let cnt = Int(sqlite3_column_int64(stmt, 1))
                switch PendingMutationState(rawValue: raw) {
                case .staged: staged = cnt
                case .submittedUncertain: uncertain = cnt
                case .conflict: conflict = cnt
                case .committed: committed = cnt
                case .rejected: rejected = cnt
                case nil: break
                }
            }
            return CacheJournalStatus(
                workspaceID: workspaceID,
                endpoint: endpoint,
                cacheBudgetBytes: cacheBudgetBytes,
                confirmedRevision: confirmedRev,
                cleanBytes: cleanBytes,
                dirtyBytes: dirtyBytes,
                cleanBlockCount: cleanCount,
                dirtyBlockCount: dirtyCount,
                stagedCount: staged,
                uncertainCount: uncertain,
                conflictCount: conflict,
                committedCount: committed,
                rejectedCount: rejected
            )
        }
    }

    /// Stores a clean cached range after validating bounds, SHA-256, disk floor, and budget.
    /// Never evicts clean blocks before validation succeeds; never evicts dirty blocks.
    public func storeCleanRange(key: BlockKey, data: Data, expectedSHA256: String? = nil) throws {
        let computed = try validateBlockInput(key: key, data: data, expectedSHA256: expectedSHA256)
        try withLockedDB { db in
            try checkDiskFloorLocked(additionalBytes: UInt64(data.count))
            let ts = nextTimestampLocked()
            let (evictPaths, relName) = try prepareAdmissionAndPersistBlockLocked(
                db: db,
                key: key,
                data: data,
                sha256: computed,
                clean: true,
                accessUTC: ts
            )
            // After SQLite commit, unlink evicted clean files best-effort.
            for rel in evictPaths where rel != relName {
                unlinkIfUnreferencedLocked(db, relativePath: rel)
            }
        }
    }

    /// Reads a cached range (clean or dirty), re-validating exact length and SHA-256 on disk.
    /// Updates `access_utc` for LRU tracking on valid reads.
    public func readRange(key: BlockKey) throws -> Data {
        try readRange(key: key, requireClean: false)
    }

    func readRange(key: BlockKey, requireClean: Bool) throws -> Data {
        try withLockedDB { db in
            guard let row = try fetchBlockRowLocked(db, key: key) else {
                throw CacheJournalError.offlineRangeMissing
            }
            if requireClean && !row.clean { throw CacheJournalError.invalidStateTransition }
            let data = try readValidatedBlockFile(relativeName: row.localPath, expectedLength: row.length, expectedSHA256: row.sha256)
            let ts = nextTimestampLocked()
            try execParams(
                db,
                sql: "UPDATE block_cache SET access_utc = ?1 WHERE inode_id = ?2 AND version = ?3 AND offset = ?4;"
            ) { stmt in
                sqlite3_bind_int64(stmt, 1, ts)
                sqlite3_bind_int64(stmt, 2, Int64(bitPattern: key.inodeID))
                sqlite3_bind_int64(stmt, 3, Int64(bitPattern: key.version))
                sqlite3_bind_int64(stmt, 4, Int64(bitPattern: key.offset))
            }
            return data
        }
    }

    /// Stages a pending mutation and optional dirty block ranges atomically in SQLite WAL
    /// and local block files (tested restart consistency on a running OS; does not establish
    /// kernel-crash or hardware power-loss durability).
    ///
    /// Fails closed if any unresolved `.submittedUncertain` or `.conflict` mutation exists.
    /// Exact duplicate `(mutationID, expectedRevision, payload, dirtyRanges)` returns the
    /// existing record idempotently; any difference in revision, payload, or dirty range keys/bytes
    /// throws `mutationIDReuseMismatch`.
    @discardableResult
    public func stageMutation(
        mutationID: String,
        expectedRevision: UInt64,
        payload: Data,
        dirtyRanges: [DirtyRangeInput] = []
    ) throws -> PendingMutationRecord {
        try validateMutationID(mutationID)
        guard !payload.isEmpty, payload.count <= Self.maxPayloadBytes else {
            throw CacheJournalError.invalidInput("mutation payload must be 1..\(Self.maxPayloadBytes) bytes")
        }
        var validatedRanges: [(DirtyRangeInput, String)] = []
        var totalNewRangeBytes: UInt64 = 0
        var seenKeys: Set<BlockKey> = []
        for range in dirtyRanges {
            guard seenKeys.insert(range.key).inserted else {
                throw CacheJournalError.invalidInput("duplicate dirty range key in mutation")
            }
            let hash = try validateBlockInput(key: range.key, data: range.data, expectedSHA256: range.expectedSHA256)
            validatedRanges.append((range, hash))
            totalNewRangeBytes += UInt64(range.data.count)
        }
        let payloadHash = Self.sha256Hex(payload)
        let requestFingerprint = Self.computeRequestFingerprint(
            expectedRevision: expectedRevision,
            payloadHash: payloadHash,
            payloadLength: payload.count,
            validatedRanges: validatedRanges
        )

        return try withLockedDB { db in
            // Check existing record first for idempotent replay vs. reuse mismatch
            // binding expectedRevision, payload, AND all dirty range keys/lengths/hashes.
            if let existing = try fetchMutationWithFingerprintLocked(db, mutationID: mutationID) {
                if existing.record.expectedRevision == expectedRevision &&
                    existing.payload == payload &&
                    existing.requestFingerprint == requestFingerprint
                {
                    return existing.record
                }
                throw CacheJournalError.mutationIDReuseMismatch
            }

            // Fail closed while any uncertain or conflicting mutation remains unresolved.
            try ensureNotFencedLocked(db)
            try execSimple(db, sql: """
                DELETE FROM pending_mutation WHERE mutation_id IN (
                    SELECT mutation_id FROM pending_mutation WHERE state IN ('committed', 'rejected')
                    ORDER BY updated_utc DESC, rowid DESC LIMIT -1 OFFSET \(Self.retainedSettledRecords))
                AND mutation_id NOT IN (SELECT dirty_owner FROM block_cache WHERE dirty_owner IS NOT NULL);
                """)
            try queryRows(db, sql: """
                SELECT COUNT(*), COALESCE(SUM(length(operation_payload)), 0) FROM pending_mutation;
                """) { stmt in
                guard sqlite3_column_int64(stmt, 0) < Self.maxJournalRecords,
                      sqlite3_column_int64(stmt, 1) <= Self.maxRetainedPayloadBytes - payload.count else {
                    throw CacheJournalError.journalBudgetExceeded
                }
            }
            try checkDiskFloorLocked(additionalBytes: totalNewRangeBytes + UInt64(payload.count))

            // Plan clean evictions for all dirty ranges BEFORE mutating anything.
            let plan = try planEvictionsLocked(db, incomingKeysAndSizes: validatedRanges.map { ($0.0.key, UInt64($0.0.data.count)) })

            // Write and F_FULLFSYNC all new block files first before opening the SQLite commit.
            var writtenFiles: [(DirtyRangeInput, String, String)] = []
            do {
                for (range, hash) in validatedRanges {
                    let relName = Self.blockFileName(key: range.key, clean: false, sha256: hash)
                    try writeBlockFileDurably(relativeName: relName, data: range.data)
                    writtenFiles.append((range, hash, relName))
                }
                if !writtenFiles.isEmpty {
                    try Self.syncDirectory(blocksDirPath)
                }
            } catch {
                // Clean up newly staged block files not referenced by existing rows.
                for (_, _, relName) in writtenFiles {
                    unlinkIfUnreferencedLocked(db, relativePath: relName)
                }
                throw error
            }

            let ts = nextTimestampLocked()
            var removedCleanPaths: [String] = []
            do {
                try inTransactionLocked(db) {
                    for evict in plan.evictions {
                        try execParams(
                            db,
                            sql: "DELETE FROM block_cache WHERE inode_id = ?1 AND version = ?2 AND offset = ?3 AND clean = 1;"
                        ) { stmt in
                            sqlite3_bind_int64(stmt, 1, Int64(bitPattern: evict.key.inodeID))
                            sqlite3_bind_int64(stmt, 2, Int64(bitPattern: evict.key.version))
                            sqlite3_bind_int64(stmt, 3, Int64(bitPattern: evict.key.offset))
                        }
                        removedCleanPaths.append(evict.localPath)
                    }
                    for (range, hash, relName) in writtenFiles {
                        if let oldRow = try fetchBlockRowLocked(db, key: range.key), oldRow.localPath != relName {
                            removedCleanPaths.append(oldRow.localPath)
                        }
                        try upsertBlockRowLocked(
                            db: db,
                            key: range.key,
                            length: UInt64(range.data.count),
                            sha256: hash,
                            localPath: relName,
                            clean: false,
                            dirtyOwner: mutationID,
                            accessUTC: ts
                        )
                    }
                    try execParams(
                        db,
                        sql: """
                        INSERT INTO pending_mutation
                        (mutation_id, workspace_id, expected_revision, operation_payload, payload_sha256, request_fingerprint, state, created_utc, updated_utc)
                        VALUES (?1, ?2, ?3, ?4, ?5, ?6, ?7, ?8, ?9);
                        """
                    ) { stmt in
                        bindText(stmt, 1, mutationID)
                        bindText(stmt, 2, workspaceID)
                        sqlite3_bind_int64(stmt, 3, Int64(bitPattern: expectedRevision))
                        bindBlob(stmt, 4, payload)
                        bindText(stmt, 5, payloadHash)
                        bindText(stmt, 6, requestFingerprint)
                        bindText(stmt, 7, PendingMutationState.staged.rawValue)
                        sqlite3_bind_int64(stmt, 8, ts)
                        sqlite3_bind_int64(stmt, 9, ts)
                    }
                    try fireHook("before-db-commit")
                }
            } catch {
                for (_, _, relName) in writtenFiles {
                    unlinkIfUnreferencedLocked(db, relativePath: relName)
                }
                throw error
            }

            try? fireHook("after-db-commit-before-unlink")
            let activeNewPaths = Set(writtenFiles.map { $0.2 })
            for rel in removedCleanPaths where !activeNewPaths.contains(rel) {
                unlinkIfUnreferencedLocked(db, relativePath: rel)
            }

            return PendingMutationRecord(
                mutationID: mutationID,
                workspaceID: workspaceID,
                expectedRevision: expectedRevision,
                payloadLength: payload.count,
                payloadSHA256: payloadHash,
                state: .staged,
                committedRevision: nil,
                receiptDigest: nil,
                errorCode: nil,
                createdUTC: ts,
                updatedUTC: ts
            )
        }
    }

    /// Marks a staged mutation as `.submittedUncertain` BEFORE sending over transport,
    /// so a crash or lost reply leaves an explicit durable fence on restart.
    @discardableResult
    public func markSubmittedUncertain(mutationID: String) throws -> PendingMutationRecord {
        try withLockedDB { db in
            guard let existing = try fetchMutationRecordLocked(db, mutationID: mutationID) else {
                throw CacheJournalError.mutationNotFound
            }
            if existing.state == .submittedUncertain {
                return existing
            }
            guard existing.state == .staged else {
                throw CacheJournalError.invalidStateTransition
            }
            let ts = nextTimestampLocked()
            try inTransactionLocked(db) {
                try execParams(
                    db,
                    sql: "UPDATE pending_mutation SET state = ?1, updated_utc = ?2 WHERE mutation_id = ?3;"
                ) { stmt in
                    bindText(stmt, 1, PendingMutationState.submittedUncertain.rawValue)
                    sqlite3_bind_int64(stmt, 2, ts)
                    bindText(stmt, 3, mutationID)
                }
            }
            return try fetchMutationRecordLocked(db, mutationID: mutationID)!
        }
    }

    /// Reconciles a `.staged` or `.submittedUncertain` mutation as durably committed on the
    /// authoritative store, advancing `confirmed_revision` and optionally promoting dirty ranges to clean.
    @discardableResult
    public func reconcileCommitted(
        mutationID: String,
        committedRevision: UInt64,
        receiptDigest: String,
        promotions: [CleanPromotion] = []
    ) throws -> PendingMutationRecord {
        guard Self.isValidHexSHA256(receiptDigest) else {
            throw CacheJournalError.invalidInput("invalid receipt digest")
        }
        return try withLockedDB { db in
            guard let existing = try fetchMutationRecordLocked(db, mutationID: mutationID) else {
                throw CacheJournalError.mutationNotFound
            }
            if existing.state == .committed {
                if existing.committedRevision == committedRevision && existing.receiptDigest == receiptDigest {
                    return existing
                }
                throw CacheJournalError.invalidStateTransition
            }
            guard existing.state == .staged || existing.state == .submittedUncertain else {
                throw CacheJournalError.invalidStateTransition
            }
            let currentConfirmed = try queryConfirmedRevisionLocked(db)
            guard committedRevision >= currentConfirmed else {
                throw CacheJournalError.invalidInput("committed revision regresses confirmed revision")
            }

            let ts = nextTimestampLocked()
            var oldPathsToCheck: [String] = []
            try inTransactionLocked(db) {
                var destinations = Set<BlockKey>()
                for promo in promotions {
                    guard destinations.insert(promo.toCleanKey).inserted else {
                        throw CacheJournalError.invalidStateTransition
                    }
                    try requireOwnershipLocked(db, key: promo.fromDirtyKey, mutationID: mutationID)
                    if promo.toCleanKey != promo.fromDirtyKey,
                       let displaced = try fetchBlockRowLocked(db, key: promo.toCleanKey), !displaced.clean {
                        throw CacheJournalError.invalidStateTransition
                    }
                }
                for promo in promotions {
                    guard let dirtyRow = try fetchBlockRowLocked(db, key: promo.fromDirtyKey), !dirtyRow.clean else {
                        throw CacheJournalError.offlineRangeMissing
                    }
                    // Verify on-disk dirty bytes before promoting to clean!
                    _ = try readValidatedBlockFile(
                        relativeName: dirtyRow.localPath,
                        expectedLength: dirtyRow.length,
                        expectedSHA256: dirtyRow.sha256
                    )
                    try execParams(
                        db,
                        sql: "DELETE FROM block_cache WHERE inode_id = ?1 AND version = ?2 AND offset = ?3;"
                    ) { stmt in
                        sqlite3_bind_int64(stmt, 1, Int64(bitPattern: promo.fromDirtyKey.inodeID))
                        sqlite3_bind_int64(stmt, 2, Int64(bitPattern: promo.fromDirtyKey.version))
                        sqlite3_bind_int64(stmt, 3, Int64(bitPattern: promo.fromDirtyKey.offset))
                    }
                    if let displaced = try fetchBlockRowLocked(db, key: promo.toCleanKey), displaced.localPath != dirtyRow.localPath {
                        oldPathsToCheck.append(displaced.localPath)
                    }
                    try upsertBlockRowLocked(
                        db: db,
                        key: promo.toCleanKey,
                        length: dirtyRow.length,
                        sha256: dirtyRow.sha256,
                        localPath: dirtyRow.localPath,
                        clean: true,
                        accessUTC: ts
                    )
                }
                try execParams(
                    db,
                    sql: """
                    UPDATE pending_mutation
                    SET state = ?1, committed_revision = ?2, receipt_digest = ?3, error_code = NULL, updated_utc = ?4
                    WHERE mutation_id = ?5;
                    """
                ) { stmt in
                    bindText(stmt, 1, PendingMutationState.committed.rawValue)
                    sqlite3_bind_int64(stmt, 2, Int64(bitPattern: committedRevision))
                    bindText(stmt, 3, receiptDigest)
                    sqlite3_bind_int64(stmt, 4, ts)
                    bindText(stmt, 5, mutationID)
                }
                try execParams(
                    db,
                    sql: "UPDATE mount_config SET confirmed_revision = ?1 WHERE workspace_id = ?2;"
                ) { stmt in
                    sqlite3_bind_int64(stmt, 1, Int64(bitPattern: committedRevision))
                    bindText(stmt, 2, workspaceID)
                }
            }
            for rel in oldPathsToCheck {
                unlinkIfUnreferencedLocked(db, relativePath: rel)
            }
            return try fetchMutationRecordLocked(db, mutationID: mutationID)!
        }
    }

    /// Reconciles a `.staged` or `.submittedUncertain` mutation that is DEFINITELY not committed
    /// (e.g., pre-commit quota rejection or authoritative `GET /v1/mutations/{id}` returning `ErrMissing`).
    /// Dirty ranges remain preserved on disk unless the caller explicitly discards them.
    @discardableResult
    public func reconcileDefiniteNotCommitted(mutationID: String, errorCode: String) throws -> PendingMutationRecord {
        guard !errorCode.isEmpty, errorCode.count <= 64 else {
            throw CacheJournalError.invalidInput("invalid error code")
        }
        return try withLockedDB { db in
            guard let existing = try fetchMutationRecordLocked(db, mutationID: mutationID) else {
                throw CacheJournalError.mutationNotFound
            }
            guard existing.state == .staged || existing.state == .submittedUncertain else {
                throw CacheJournalError.invalidStateTransition
            }
            let ts = nextTimestampLocked()
            try inTransactionLocked(db) {
                try execParams(
                    db,
                    sql: "UPDATE pending_mutation SET state = ?1, error_code = ?2, updated_utc = ?3 WHERE mutation_id = ?4;"
                ) { stmt in
                    bindText(stmt, 1, PendingMutationState.rejected.rawValue)
                    bindText(stmt, 2, errorCode)
                    sqlite3_bind_int64(stmt, 3, ts)
                    bindText(stmt, 4, mutationID)
                }
            }
            return try fetchMutationRecordLocked(db, mutationID: mutationID)!
        }
    }

    /// Records a version conflict or expired/unavailable outcome (`ErrExpired`).
    /// Keeps the mutation record and all dirty blocks intact, and fences new mutations fail-closed
    /// until explicit resolution.
    @discardableResult
    public func reconcileConflict(mutationID: String, errorCode: String) throws -> PendingMutationRecord {
        guard !errorCode.isEmpty, errorCode.count <= 64 else {
            throw CacheJournalError.invalidInput("invalid error code")
        }
        return try withLockedDB { db in
            guard let existing = try fetchMutationRecordLocked(db, mutationID: mutationID) else {
                throw CacheJournalError.mutationNotFound
            }
            guard existing.state == .staged || existing.state == .submittedUncertain || existing.state == .conflict else {
                throw CacheJournalError.invalidStateTransition
            }
            let ts = nextTimestampLocked()
            try inTransactionLocked(db) {
                try execParams(
                    db,
                    sql: "UPDATE pending_mutation SET state = ?1, error_code = ?2, updated_utc = ?3 WHERE mutation_id = ?4;"
                ) { stmt in
                    bindText(stmt, 1, PendingMutationState.conflict.rawValue)
                    bindText(stmt, 2, errorCode)
                    sqlite3_bind_int64(stmt, 3, ts)
                    bindText(stmt, 4, mutationID)
                }
            }
            return try fetchMutationRecordLocked(db, mutationID: mutationID)!
        }
    }

    /// Explicitly resolves a recorded `.conflict` mutation (e.g., owner inspected conflict and
    /// chose to mark it superseded/rejected while preserving or explicitly discarding dirty blocks).
    @discardableResult
    public func resolveConflictAsRejected(
        mutationID: String,
        resolutionCode: String,
        discardDirtyKeys: [BlockKey] = []
    ) throws -> PendingMutationRecord {
        guard !resolutionCode.isEmpty, resolutionCode.count <= 64 else {
            throw CacheJournalError.invalidInput("invalid resolution code")
        }
        return try withLockedDB { db in
            guard let existing = try fetchMutationRecordLocked(db, mutationID: mutationID) else {
                throw CacheJournalError.mutationNotFound
            }
            guard existing.state == .conflict else {
                throw CacheJournalError.invalidStateTransition
            }
            let ts = nextTimestampLocked()
            var pathsToRemove: [String] = []
            try inTransactionLocked(db) {
                for key in discardDirtyKeys {
                    try requireOwnershipLocked(db, key: key, mutationID: mutationID)
                    if let row = try fetchBlockRowLocked(db, key: key), !row.clean {
                        pathsToRemove.append(row.localPath)
                        try execParams(
                            db,
                            sql: "DELETE FROM block_cache WHERE inode_id = ?1 AND version = ?2 AND offset = ?3 AND clean = 0;"
                        ) { stmt in
                            sqlite3_bind_int64(stmt, 1, Int64(bitPattern: key.inodeID))
                            sqlite3_bind_int64(stmt, 2, Int64(bitPattern: key.version))
                            sqlite3_bind_int64(stmt, 3, Int64(bitPattern: key.offset))
                        }
                    }
                }
                try execParams(
                    db,
                    sql: "UPDATE pending_mutation SET state = ?1, error_code = ?2, updated_utc = ?3 WHERE mutation_id = ?4;"
                ) { stmt in
                    bindText(stmt, 1, PendingMutationState.rejected.rawValue)
                    bindText(stmt, 2, resolutionCode)
                    sqlite3_bind_int64(stmt, 3, ts)
                    bindText(stmt, 4, mutationID)
                }
            }
            for rel in pathsToRemove {
                unlinkIfUnreferencedLocked(db, relativePath: rel)
            }
            return try fetchMutationRecordLocked(db, mutationID: mutationID)!
        }
    }

    public func mutation(id mutationID: String) throws -> PendingMutationRecord? {
        try withLockedDB { db in
            try fetchMutationRecordLocked(db, mutationID: mutationID)
        }
    }

    /// Only the sync engine receives the original request. Never log these bytes.
    func replayPayload(id: String) throws -> Data {
        try withLockedDB { db in
            guard let stored = try fetchMutationWithFingerprintLocked(db, mutationID: id),
                  stored.record.payloadSHA256 == Self.sha256Hex(stored.payload),
                  stored.record.payloadLength == stored.payload.count else {
                throw CacheJournalError.integrityFailure("invalid replay payload")
            }
            return stored.payload
        }
    }

    public func unresolvedMutations() throws -> [PendingMutationRecord] {
        try withLockedDB { db in
            var out: [PendingMutationRecord] = []
            try queryRows(
                db,
                sql: """
                SELECT mutation_id, workspace_id, expected_revision, length(operation_payload),
                       payload_sha256, state, committed_revision, receipt_digest, error_code,
                       created_utc, updated_utc
                FROM pending_mutation
                WHERE state IN ('staged', 'submitted_uncertain', 'conflict')
                ORDER BY created_utc ASC, mutation_id ASC;
                """
            ) { stmt in
                if let rec = parseMutationRecord(stmt) {
                    out.append(rec)
                }
            }
            return out
        }
    }

    // MARK: - Internal helpers

    private struct BlockRow {
        let key: BlockKey
        let length: UInt64
        let sha256: String
        let localPath: String
        let clean: Bool
        let accessUTC: Int64
    }

    private struct EvictionPlan {
        let evictions: [BlockRow]
    }

    private func withLockedDB<T>(_ body: (OpaquePointer) throws -> T) throws -> T {
        lock.lock()
        defer { lock.unlock() }
        guard let handle = db else { throw CacheJournalError.closed }
        return try body(handle)
    }

    private func nextTimestampLocked() -> Int64 {
        let nowNs = Int64(Date().timeIntervalSince1970 * 1_000_000)
        clockSeq = max(clockSeq + 1, nowNs)
        return clockSeq
    }

    private func configurePragmasLocked() throws {
        guard let db else { throw CacheJournalError.closed }
        try execSimple(db, sql: "PRAGMA journal_mode = WAL;")
        try execSimple(db, sql: "PRAGMA synchronous = FULL;")
        try execSimple(db, sql: "PRAGMA foreign_keys = ON;")
        try execSimple(db, sql: "PRAGMA busy_timeout = 5000;")
    }

    private func createSchemaLocked() throws {
        guard let db else { throw CacheJournalError.closed }
        try execSimple(db, sql: """
        CREATE TABLE mount_config (
            workspace_id TEXT PRIMARY KEY NOT NULL,
            endpoint TEXT NOT NULL,
            cache_budget_bytes INTEGER NOT NULL CHECK(cache_budget_bytes > 0),
            confirmed_revision INTEGER NOT NULL DEFAULT 0 CHECK(confirmed_revision >= 0)
        );
        CREATE TABLE block_cache (
            inode_id INTEGER NOT NULL,
            version INTEGER NOT NULL,
            offset INTEGER NOT NULL,
            length INTEGER NOT NULL CHECK(length >= 0),
            sha256 TEXT NOT NULL,
            local_path TEXT NOT NULL,
            clean INTEGER NOT NULL CHECK(clean IN (0, 1)),
            dirty_owner TEXT,
            access_utc INTEGER NOT NULL,
            PRIMARY KEY (inode_id, version, offset)
        );
        CREATE INDEX idx_block_cache_clean_lru ON block_cache (clean, access_utc ASC);
        CREATE TABLE pending_mutation (
            mutation_id TEXT PRIMARY KEY NOT NULL,
            workspace_id TEXT NOT NULL,
            expected_revision INTEGER NOT NULL,
            operation_payload BLOB NOT NULL,
            payload_sha256 TEXT NOT NULL,
            request_fingerprint TEXT NOT NULL,
            state TEXT NOT NULL CHECK(state IN ('staged', 'submitted_uncertain', 'committed', 'conflict', 'rejected')),
            committed_revision INTEGER,
            receipt_digest TEXT,
            error_code TEXT,
            created_utc INTEGER NOT NULL,
            updated_utc INTEGER NOT NULL
        );
        CREATE INDEX idx_pending_mutation_state ON pending_mutation (state, created_utc ASC);
        """)
    }

    private func insertInitialConfigLocked(_ config: CacheJournalConfig) throws {
        guard let db else { throw CacheJournalError.closed }
        try inTransactionLocked(db) {
            try execParams(
                db,
                sql: "INSERT INTO mount_config (workspace_id, endpoint, cache_budget_bytes, confirmed_revision) VALUES (?1, ?2, ?3, 0);"
            ) { stmt in
                bindText(stmt, 1, config.workspaceID)
                bindText(stmt, 2, config.endpoint)
                sqlite3_bind_int64(stmt, 3, Int64(bitPattern: config.cacheBudgetBytes))
            }
        }
    }

    private func verifyIntegrityLocked() throws {
        guard let db else { throw CacheJournalError.closed }
        var result: String?
        try queryRows(db, sql: "PRAGMA integrity_check;") { stmt in
            if result == nil {
                result = columnString(stmt, 0)
            }
        }
        guard result == "ok" else {
            throw CacheJournalError.integrityFailure("sqlite integrity_check failed: \(result ?? "unknown")")
        }
    }

    private func loadConfigLocked() throws {
        guard let db else { throw CacheJournalError.closed }
        var count = 0
        try queryRows(db, sql: "SELECT workspace_id, endpoint, cache_budget_bytes FROM mount_config;") { stmt in
            count += 1
            workspaceID = columnString(stmt, 0)
            endpoint = columnString(stmt, 1)
            let budget = sqlite3_column_int64(stmt, 2)
            if budget <= 0 {
                cacheBudgetBytes = 0
            } else {
                cacheBudgetBytes = UInt64(budget)
            }
        }
        guard count == 1, cacheBudgetBytes > 0, !workspaceID.isEmpty else {
            throw CacheJournalError.integrityFailure("missing or invalid mount_config")
        }
    }

    private func queryConfirmedRevisionLocked(_ db: OpaquePointer) throws -> UInt64 {
        var rev: UInt64 = 0
        try queryRows(db, sql: "SELECT confirmed_revision FROM mount_config WHERE workspace_id = ?1;", bind: { stmt in
            self.bindText(stmt, 1, self.workspaceID)
        }) { stmt in
            rev = UInt64(bitPattern: sqlite3_column_int64(stmt, 0))
        }
        return rev
    }

    private func ensureNotFencedLocked(_ db: OpaquePointer) throws {
        var foundUncertain: String?
        var foundConflict: String?
        try queryRows(
            db,
            sql: "SELECT mutation_id, state FROM pending_mutation WHERE state IN ('submitted_uncertain', 'conflict') ORDER BY created_utc ASC LIMIT 1;"
        ) { stmt in
            let id = columnString(stmt, 0)
            let st = columnString(stmt, 1)
            if st == PendingMutationState.submittedUncertain.rawValue {
                foundUncertain = id
            } else if st == PendingMutationState.conflict.rawValue {
                foundConflict = id
            }
        }
        if let id = foundUncertain {
            throw CacheJournalError.unresolvedUncertainMutation(id)
        }
        if let id = foundConflict {
            throw CacheJournalError.unresolvedConflict(id)
        }
    }

    private func checkDiskFloorLocked(additionalBytes: UInt64) throws {
        guard minimumFreeDiskFloorBytes > 0 else { return }
        let available = try freeDiskProvider(rootPath)
        if available < additionalBytes || available - additionalBytes < minimumFreeDiskFloorBytes {
            throw CacheJournalError.insufficientDiskSpace
        }
    }

    private func planEvictionsLocked(
        _ db: OpaquePointer,
        incomingKeysAndSizes: [(BlockKey, UInt64)]
    ) throws -> EvictionPlan {
        var rows: [BlockRow] = []
        try queryRows(
            db,
            sql: "SELECT inode_id, version, offset, length, sha256, local_path, clean, access_utc FROM block_cache ORDER BY access_utc ASC, inode_id ASC, version ASC, offset ASC;"
        ) { stmt in
            rows.append(parseBlockRow(stmt))
        }

        let incomingKeys = Set(incomingKeysAndSizes.map { $0.0 })
        var totalUsed: UInt64 = 0
        var dirtyLocked: UInt64 = 0
        var evictableClean: [BlockRow] = []

        for row in rows {
            if incomingKeys.contains(row.key) {
                guard row.clean else { throw CacheJournalError.invalidStateTransition }
                // Will be replaced by incoming range.
                continue
            }
            totalUsed += row.length
            if row.clean {
                evictableClean.append(row)
            } else {
                dirtyLocked += row.length
            }
        }

        let incomingTotal = incomingKeysAndSizes.reduce(UInt64(0)) { $0 + $1.1 }
        if dirtyLocked + incomingTotal > cacheBudgetBytes {
            throw CacheJournalError.cacheBudgetExceeded
        }

        var projected = totalUsed + incomingTotal
        var toEvict: [BlockRow] = []
        for candidate in evictableClean {
            if projected <= cacheBudgetBytes { break }
            toEvict.append(candidate)
            projected -= candidate.length
        }

        if projected > cacheBudgetBytes {
            throw CacheJournalError.cacheBudgetExceeded
        }
        return EvictionPlan(evictions: toEvict)
    }

    private func prepareAdmissionAndPersistBlockLocked(
        db: OpaquePointer,
        key: BlockKey,
        data: Data,
        sha256: String,
        clean: Bool,
        accessUTC: Int64
    ) throws -> ([String], String) {
        let plan = try planEvictionsLocked(db, incomingKeysAndSizes: [(key, UInt64(data.count))])
        let relName = Self.blockFileName(key: key, clean: clean, sha256: sha256)
        try writeBlockFileDurably(relativeName: relName, data: data)
        try Self.syncDirectory(blocksDirPath)

        var removedPaths: [String] = []
        do {
            try inTransactionLocked(db) {
                for evict in plan.evictions {
                    try execParams(
                        db,
                        sql: "DELETE FROM block_cache WHERE inode_id = ?1 AND version = ?2 AND offset = ?3 AND clean = 1;"
                    ) { stmt in
                        sqlite3_bind_int64(stmt, 1, Int64(bitPattern: evict.key.inodeID))
                        sqlite3_bind_int64(stmt, 2, Int64(bitPattern: evict.key.version))
                        sqlite3_bind_int64(stmt, 3, Int64(bitPattern: evict.key.offset))
                    }
                    removedPaths.append(evict.localPath)
                }
                if let existing = try fetchBlockRowLocked(db, key: key), existing.localPath != relName {
                    removedPaths.append(existing.localPath)
                }
                try upsertBlockRowLocked(
                    db: db,
                    key: key,
                    length: UInt64(data.count),
                    sha256: sha256,
                    localPath: relName,
                    clean: clean,
                    accessUTC: accessUTC
                )
                try fireHook("before-db-commit")
            }
        } catch {
            unlinkIfUnreferencedLocked(db, relativePath: relName)
            throw error
        }
        try? fireHook("after-db-commit-before-unlink")
        return (removedPaths, relName)
    }

    private func upsertBlockRowLocked(
        db: OpaquePointer,
        key: BlockKey,
        length: UInt64,
        sha256: String,
        localPath: String,
        clean: Bool,
        dirtyOwner: String? = nil,
        accessUTC: Int64
    ) throws {
        try execParams(
            db,
            sql: """
            INSERT INTO block_cache (inode_id, version, offset, length, sha256, local_path, clean, access_utc, dirty_owner)
            VALUES (?1, ?2, ?3, ?4, ?5, ?6, ?7, ?8, ?9)
            ON CONFLICT(inode_id, version, offset) DO UPDATE SET
                length = excluded.length,
                sha256 = excluded.sha256,
                local_path = excluded.local_path,
                clean = excluded.clean,
                dirty_owner = excluded.dirty_owner,
                access_utc = excluded.access_utc;
            """
        ) { stmt in
            sqlite3_bind_int64(stmt, 1, Int64(bitPattern: key.inodeID))
            sqlite3_bind_int64(stmt, 2, Int64(bitPattern: key.version))
            sqlite3_bind_int64(stmt, 3, Int64(bitPattern: key.offset))
            sqlite3_bind_int64(stmt, 4, Int64(bitPattern: length))
            bindText(stmt, 5, sha256)
            bindText(stmt, 6, localPath)
            sqlite3_bind_int64(stmt, 7, clean ? 1 : 0)
            sqlite3_bind_int64(stmt, 8, accessUTC)
            if let dirtyOwner { bindText(stmt, 9, dirtyOwner) }
        }
    }

    private func requireOwnershipLocked(_ db: OpaquePointer, key: BlockKey, mutationID: String) throws {
        var owned = false
        try queryRows(db, sql: """
            SELECT 1 FROM block_cache WHERE inode_id = ?1 AND version = ?2 AND offset = ?3
            AND clean = 0 AND dirty_owner = ?4;
            """, bind: { stmt in
                sqlite3_bind_int64(stmt, 1, Int64(bitPattern: key.inodeID))
                sqlite3_bind_int64(stmt, 2, Int64(bitPattern: key.version))
                sqlite3_bind_int64(stmt, 3, Int64(bitPattern: key.offset))
                self.bindText(stmt, 4, mutationID)
            }) { _ in owned = true }
        guard owned else { throw CacheJournalError.invalidStateTransition }
    }

    private func fetchBlockRowLocked(_ db: OpaquePointer, key: BlockKey) throws -> BlockRow? {
        var found: BlockRow?
        try queryRows(
            db,
            sql: "SELECT inode_id, version, offset, length, sha256, local_path, clean, access_utc FROM block_cache WHERE inode_id = ?1 AND version = ?2 AND offset = ?3;",
            bind: { stmt in
                sqlite3_bind_int64(stmt, 1, Int64(bitPattern: key.inodeID))
                sqlite3_bind_int64(stmt, 2, Int64(bitPattern: key.version))
                sqlite3_bind_int64(stmt, 3, Int64(bitPattern: key.offset))
            }
        ) { stmt in
            found = parseBlockRow(stmt)
        }
        return found
    }

    // Leave an orphan if the database cannot establish that unlink is safe.
    private func unlinkIfUnreferencedLocked(_ db: OpaquePointer, relativePath: String) {
        guard (try? isLocalPathReferencedLocked(db, relativePath: relativePath)) == false else { return }
        unlinkIfRegularUnderBlocks(relativePath)
    }

    private func isLocalPathReferencedLocked(_ db: OpaquePointer, relativePath: String) throws -> Bool {
        try fireHook("before-reference-query")
        var count: Int64 = 0
        try queryRows(
            db,
            sql: "SELECT COUNT(*) FROM block_cache WHERE local_path = ?1;",
            bind: { stmt in self.bindText(stmt, 1, relativePath) }
        ) { stmt in
            count = sqlite3_column_int64(stmt, 0)
        }
        return count > 0
    }

    private func fetchMutationRecordLocked(_ db: OpaquePointer, mutationID: String) throws -> PendingMutationRecord? {
        try validateMutationID(mutationID)
        var found: PendingMutationRecord?
        try queryRows(
            db,
            sql: """
            SELECT mutation_id, workspace_id, expected_revision, length(operation_payload),
                   payload_sha256, state, committed_revision, receipt_digest, error_code,
                   created_utc, updated_utc
            FROM pending_mutation WHERE mutation_id = ?1;
            """,
            bind: { stmt in self.bindText(stmt, 1, mutationID) }
        ) { stmt in
            found = parseMutationRecord(stmt)
        }
        return found
    }

    private func fetchMutationWithFingerprintLocked(
        _ db: OpaquePointer,
        mutationID: String
    ) throws -> (record: PendingMutationRecord, payload: Data, requestFingerprint: String)? {
        try validateMutationID(mutationID)
        var found: (PendingMutationRecord, Data, String)?
        try queryRows(
            db,
            sql: """
            SELECT mutation_id, workspace_id, expected_revision, length(operation_payload),
                   payload_sha256, state, committed_revision, receipt_digest, error_code,
                   created_utc, updated_utc, operation_payload, request_fingerprint
            FROM pending_mutation WHERE mutation_id = ?1;
            """,
            bind: { stmt in self.bindText(stmt, 1, mutationID) }
        ) { stmt in
            if let rec = parseMutationRecord(stmt) {
                let bytesPtr = sqlite3_column_blob(stmt, 11)
                let byteLen = Int(sqlite3_column_bytes(stmt, 11))
                let data = bytesPtr.map { Data(bytes: $0, count: byteLen) } ?? Data()
                let fp = columnString(stmt, 12)
                found = (rec, data, fp)
            }
        }
        return found
    }

    private static func computeRequestFingerprint(
        expectedRevision: UInt64,
        payloadHash: String,
        payloadLength: Int,
        validatedRanges: [(DirtyRangeInput, String)]
    ) -> String {
        let sorted = validatedRanges.sorted { lhs, rhs in
            if lhs.0.key.inodeID != rhs.0.key.inodeID { return lhs.0.key.inodeID < rhs.0.key.inodeID }
            if lhs.0.key.version != rhs.0.key.version { return lhs.0.key.version < rhs.0.key.version }
            return lhs.0.key.offset < rhs.0.key.offset
        }
        var canonical = "v1|rev=\(expectedRevision)|plen=\(payloadLength)|phash=\(payloadHash)|rcount=\(sorted.count)"
        for (range, hash) in sorted {
            canonical += "|r:\(range.key.inodeID):\(range.key.version):\(range.key.offset):\(range.data.count):\(hash)"
        }
        return sha256Hex(Data(canonical.utf8))
    }

    private static func acquireExclusiveLock(rootPath: String, creating: Bool) throws -> Int32 {
        activeRootsLock.lock()
        let inserted = activeRoots.insert(rootPath).inserted
        activeRootsLock.unlock()
        guard inserted else {
            throw CacheJournalError.busy
        }

        let lockPath = rootPath + "/" + lockName
        let flags: Int32 = creating
            ? (O_RDWR | O_CREAT | O_EXCL | O_NOFOLLOW)
            : (O_RDWR | O_NOFOLLOW)
        let fd = Darwin.open(lockPath, flags, 0o600)
        guard fd >= 0 else {
            let err = errno
            activeRootsLock.lock()
            activeRoots.remove(rootPath)
            activeRootsLock.unlock()
            if err == ELOOP {
                throw CacheJournalError.insecurePath("lock file must not be a symlink")
            }
            throw CacheJournalError.ioFailure(err, "open lock file failed")
        }

        var st = stat()
        guard fstat(fd, &st) == 0,
              (st.st_mode & S_IFMT) == S_IFREG,
              st.st_uid == getuid(),
              st.st_nlink == 1,
              (st.st_mode & 0o777) == 0o600 else {
            _ = Darwin.close(fd)
            activeRootsLock.lock()
            activeRoots.remove(rootPath)
            activeRootsLock.unlock()
            throw CacheJournalError.insecurePath("lock file attributes invalid")
        }

        if flock(fd, LOCK_EX | LOCK_NB) != 0 {
            let err = errno
            _ = Darwin.close(fd)
            activeRootsLock.lock()
            activeRoots.remove(rootPath)
            activeRootsLock.unlock()
            if err == EWOULDBLOCK || err == EAGAIN {
                throw CacheJournalError.busy
            }
            throw CacheJournalError.ioFailure(err, "flock failed")
        }
        return fd
    }

    private static func releaseExclusiveLock(rootPath: String, fd: Int32) {
        _ = flock(fd, LOCK_UN)
        _ = Darwin.close(fd)
        activeRootsLock.lock()
        activeRoots.remove(rootPath)
        activeRootsLock.unlock()
    }

    // MARK: - Block file I/O with O_NOFOLLOW + F_FULLFSYNC

    private static func blockFileName(key: BlockKey, clean: Bool, sha256: String) -> String {
        let prefix = clean ? "c" : "d"
        return "\(prefix)-\(key.inodeID)-\(key.version)-\(key.offset)-\(sha256.prefix(16)).blk"
    }

    private func validatedBlockPath(relativeName: String) throws -> String {
        guard !relativeName.isEmpty,
              !relativeName.contains("/"),
              !relativeName.contains("\\"),
              !relativeName.contains("\0"),
              relativeName != ".",
              relativeName != ".."
        else {
            throw CacheJournalError.insecurePath("invalid relative block path")
        }
        return blocksDirPath + "/" + relativeName
    }

    private func writeBlockFileDurably(relativeName: String, data: Data) throws {
        let finalPath = try validatedBlockPath(relativeName: relativeName)
        let tmpName = "\(relativeName).\(UUID().uuidString).tmp"
        let tmpPath = blocksDirPath + "/" + tmpName

        let fd = Darwin.open(tmpPath, O_WRONLY | O_CREAT | O_EXCL | O_NOFOLLOW, 0o600)
        guard fd >= 0 else {
            throw CacheJournalError.ioFailure(errno, "open temp block failed")
        }
        var closed = false
        var renamed = false
        defer {
            if !closed { _ = Darwin.close(fd) }
            if !renamed { _ = Darwin.unlink(tmpPath) }
        }

        if !data.isEmpty {
            try data.withUnsafeBytes { rawBuf in
                guard let base = rawBuf.baseAddress else { return }
                var written = 0
                while written < rawBuf.count {
                    let n = Darwin.write(fd, base.advanced(by: written), rawBuf.count - written)
                    if n < 0 {
                        if errno == EINTR { continue }
                        throw CacheJournalError.ioFailure(errno, "write block failed")
                    }
                    written += n
                }
            }
        }

        try fireHook("before-block-sync")
        try Self.syncFileDescriptor(fd)
        if Darwin.close(fd) != 0 {
            closed = true
            throw CacheJournalError.ioFailure(errno, "close block failed")
        }
        closed = true

        if Darwin.rename(tmpPath, finalPath) != 0 {
            throw CacheJournalError.ioFailure(errno, "rename block failed")
        }
        renamed = true
    }

    private func readValidatedBlockFile(relativeName: String, expectedLength: UInt64, expectedSHA256: String) throws -> Data {
        let path = try validatedBlockPath(relativeName: relativeName)
        let fd = Darwin.open(path, O_RDONLY | O_NOFOLLOW)
        guard fd >= 0 else {
            if errno == ELOOP {
                throw CacheJournalError.insecurePath("symlink rejected for cache block")
            }
            throw CacheJournalError.corruptedCacheBlock
        }
        defer { _ = Darwin.close(fd) }

        var st = stat()
        guard fstat(fd, &st) == 0 else {
            throw CacheJournalError.corruptedCacheBlock
        }
        guard (st.st_mode & S_IFMT) == S_IFREG,
              st.st_uid == getuid(),
              st.st_nlink == 1,
              (st.st_mode & 0o777) == 0o600
        else {
            throw CacheJournalError.insecurePath("unexpected cache block file attributes")
        }
        guard st.st_size >= 0, UInt64(st.st_size) == expectedLength else {
            throw CacheJournalError.corruptedCacheBlock
        }

        var data = Data(count: Int(expectedLength))
        if expectedLength > 0 {
            let ok = data.withUnsafeMutableBytes { rawBuf -> Bool in
                guard let base = rawBuf.baseAddress else { return false }
                var total = 0
                while total < rawBuf.count {
                    let n = Darwin.read(fd, base.advanced(by: total), rawBuf.count - total)
                    if n < 0 {
                        if errno == EINTR { continue }
                        return false
                    }
                    if n == 0 { return false }
                    total += n
                }
                return true
            }
            guard ok else {
                throw CacheJournalError.corruptedCacheBlock
            }
        }

        guard Self.sha256Hex(data) == expectedSHA256 else {
            throw CacheJournalError.corruptedCacheBlock
        }
        return data
    }

    private func cleanupOrphanedTempBlocksLocked() throws {
        guard let dir = opendir(blocksDirPath) else {
            throw CacheJournalError.ioFailure(errno, "opendir blocks failed")
        }
        defer { closedir(dir) }
        while let ent = readdir(dir) {
            let name = withUnsafePointer(to: ent.pointee.d_name) { ptr -> String in
                ptr.withMemoryRebound(to: CChar.self, capacity: Int(NAME_MAX) + 1) {
                    String(cString: $0)
                }
            }
            guard name.hasSuffix(".tmp") else { continue }
            let path = blocksDirPath + "/" + name
            var st = stat()
            if lstat(path, &st) == 0 && (st.st_mode & S_IFMT) == S_IFREG && st.st_uid == getuid() && st.st_nlink == 1 {
                _ = Darwin.unlink(path)
            }
        }
    }

    private func unlinkIfRegularUnderBlocks(_ relativeName: String) {
        guard let path = try? validatedBlockPath(relativeName: relativeName) else { return }
        var st = stat()
        if lstat(path, &st) == 0 && (st.st_mode & S_IFMT) == S_IFREG && st.st_uid == getuid() && st.st_nlink == 1 {
            _ = Darwin.unlink(path)
        }
    }

    private func chmodPrivateIfExists(_ path: String) throws {
        var st = stat()
        if lstat(path, &st) == 0 {
            guard (st.st_mode & S_IFMT) == S_IFREG, st.st_uid == getuid() else {
                throw CacheJournalError.insecurePath("database file is not an owned regular file")
            }
            _ = chmod(path, 0o600)
        }
    }

    private func fireHook(_ point: String) throws {
        if let hook = testHook {
            try hook(point)
        }
    }

    private static func syncFileDescriptor(_ fd: Int32) throws {
        if fcntl(fd, F_FULLFSYNC) == 0 {
            return
        }
        if errno == ENOTSUP || errno == EINVAL {
            if fsync(fd) == 0 {
                return
            }
        }
        throw CacheJournalError.ioFailure(errno, "sync file failed")
    }

    private static func syncDirectory(_ path: String) throws {
        let fd = Darwin.open(path, O_RDONLY | O_DIRECTORY | O_NOFOLLOW)
        guard fd >= 0 else {
            throw CacheJournalError.ioFailure(errno, "open directory for sync failed")
        }
        defer { _ = Darwin.close(fd) }
        try syncFileDescriptor(fd)
    }

    private static func defaultFreeDiskBytes(for path: String) throws -> UInt64 {
        var sfs = statfs()
        guard statfs(path, &sfs) == 0 else {
            throw CacheJournalError.ioFailure(errno, "statfs failed")
        }
        return UInt64(sfs.f_bavail) * UInt64(sfs.f_bsize)
    }

    // MARK: - Validation helpers

    private static func validateConfig(_ config: CacheJournalConfig) throws {
        guard !config.workspaceID.isEmpty, config.workspaceID.count <= 128,
              !config.workspaceID.contains("/"), !config.workspaceID.contains("\0") else {
            throw CacheJournalError.invalidInput("invalid workspaceID")
        }
        guard !config.endpoint.isEmpty, config.endpoint.count <= 512,
              !config.endpoint.contains("@") else {
            throw CacheJournalError.invalidInput("invalid endpoint (must not embed credentials)")
        }
        guard config.cacheBudgetBytes > 0 else {
            throw CacheJournalError.invalidInput("cacheBudgetBytes must be positive")
        }
    }

    private func validateMutationID(_ id: String) throws {
        guard !id.isEmpty, id.count <= 128, !id.contains("\0"), !id.contains("\\"),
              id != ".", id != ".." else {
            throw CacheJournalError.invalidInput("invalid mutationID")
        }
    }

    private func validateBlockInput(key: BlockKey, data: Data, expectedSHA256: String?) throws -> String {
        guard key.inodeID >= 2 else {
            throw CacheJournalError.invalidInput("invalid inodeID")
        }
        guard data.count <= Self.maxBlockBytes else {
            throw CacheJournalError.invalidInput("block exceeds maximum synthetic block size")
        }
        let computed = Self.sha256Hex(data)
        if let expected = expectedSHA256 {
            guard Self.isValidHexSHA256(expected), expected == computed else {
                throw CacheJournalError.hashMismatch
            }
        }
        return computed
    }

    private static func isLexicallyCanonicalAbsolute(_ path: String) -> Bool {
        guard path.hasPrefix("/"), path != "/", !path.hasSuffix("/"), !path.contains("//"), !path.contains("\0") else {
            return false
        }
        for part in path.split(separator: "/") {
            if part == "." || part == ".." {
                return false
            }
        }
        return true
    }

    private static func validateNewRootPath(_ rootPath: String) throws -> String {
        guard isLexicallyCanonicalAbsolute(rootPath) else {
            throw CacheJournalError.insecurePath("root path must be canonical")
        }
        let parent = (rootPath as NSString).deletingLastPathComponent
        guard let resolvedParent = realPathString(parent), resolvedParent == parent else {
            throw CacheJournalError.insecurePath("parent path must be canonical without symlinks")
        }
        var st = stat()
        if lstat(rootPath, &st) == 0 {
            throw CacheJournalError.insecurePath("root directory already exists")
        }
        return rootPath
    }

    private static func validateExistingRootPath(_ rootPath: String) throws -> String {
        guard isLexicallyCanonicalAbsolute(rootPath) else {
            throw CacheJournalError.insecurePath("root path must be canonical")
        }
        let parent = (rootPath as NSString).deletingLastPathComponent
        guard let resolvedParent = realPathString(parent), resolvedParent == parent else {
            throw CacheJournalError.insecurePath("parent path must be canonical without symlinks")
        }
        var st = stat()
        guard lstat(rootPath, &st) == 0 else {
            throw CacheJournalError.insecurePath("root directory does not exist")
        }
        guard (st.st_mode & S_IFMT) == S_IFDIR,
              st.st_uid == getuid(),
              (st.st_mode & 0o777) == 0o700 else {
            throw CacheJournalError.insecurePath("root directory must be owned 0700 directory")
        }
        let blocksDir = rootPath + "/blocks"
        var bst = stat()
        guard lstat(blocksDir, &bst) == 0,
              (bst.st_mode & S_IFMT) == S_IFDIR,
              bst.st_uid == getuid(),
              (bst.st_mode & 0o777) == 0o700 else {
            throw CacheJournalError.insecurePath("blocks directory missing or insecure")
        }
        return rootPath
    }

    private static func realPathString(_ path: String) -> String? {
        guard let cstr = realpath(path, nil) else { return nil }
        defer { free(cstr) }
        return String(cString: cstr)
    }

    public static func sha256Hex(_ data: Data) -> String {
        let digest = SHA256.hash(data: data)
        return digest.map { String(format: "%02x", $0) }.joined()
    }

    private static func isValidHexSHA256(_ hex: String) -> Bool {
        guard hex.count == 64 else { return false }
        return hex.utf8.allSatisfy { b in
            (b >= 48 && b <= 57) || (b >= 97 && b <= 102)
        }
    }

    // MARK: - SQLite helpers

    private func inTransactionLocked(_ db: OpaquePointer, _ body: () throws -> Void) throws {
        try execSimple(db, sql: "BEGIN IMMEDIATE;")
        do {
            try body()
            try execSimple(db, sql: "COMMIT;")
        } catch {
            _ = try? execSimple(db, sql: "ROLLBACK;")
            throw error
        }
    }

    private func execSimple(_ db: OpaquePointer, sql: String) throws {
        var errMsg: UnsafeMutablePointer<CChar>?
        let rc = sqlite3_exec(db, sql, nil, nil, &errMsg)
        if rc != SQLITE_OK {
            let msg = errMsg.map { String(cString: $0) } ?? String(cString: sqlite3_errmsg(db))
            if let errMsg { sqlite3_free(errMsg) }
            throw CacheJournalError.sqliteFailure(rc, msg)
        }
    }

    private func execParams(_ db: OpaquePointer, sql: String, bind: (OpaquePointer) -> Void) throws {
        var stmt: OpaquePointer?
        let rc = sqlite3_prepare_v2(db, sql, -1, &stmt, nil)
        guard rc == SQLITE_OK, let s = stmt else {
            throw CacheJournalError.sqliteFailure(rc, String(cString: sqlite3_errmsg(db)))
        }
        defer { sqlite3_finalize(s) }
        bind(s)
        let stepRC = sqlite3_step(s)
        guard stepRC == SQLITE_DONE else {
            throw CacheJournalError.sqliteFailure(stepRC, String(cString: sqlite3_errmsg(db)))
        }
    }

    private func queryRows(
        _ db: OpaquePointer,
        sql: String,
        bind: ((OpaquePointer) -> Void)? = nil,
        row: (OpaquePointer) throws -> Void
    ) throws {
        var stmt: OpaquePointer?
        let rc = sqlite3_prepare_v2(db, sql, -1, &stmt, nil)
        guard rc == SQLITE_OK, let s = stmt else {
            throw CacheJournalError.sqliteFailure(rc, String(cString: sqlite3_errmsg(db)))
        }
        defer { sqlite3_finalize(s) }
        bind?(s)
        while true {
            let stepRC = sqlite3_step(s)
            if stepRC == SQLITE_ROW {
                try row(s)
            } else if stepRC == SQLITE_DONE {
                break
            } else {
                throw CacheJournalError.sqliteFailure(stepRC, String(cString: sqlite3_errmsg(db)))
            }
        }
    }

    private func bindText(_ stmt: OpaquePointer, _ idx: Int32, _ value: String) {
        let transient = unsafeBitCast(-1, to: sqlite3_destructor_type.self)
        _ = value.withCString { cstr in
            sqlite3_bind_text(stmt, idx, cstr, -1, transient)
        }
    }

    private func bindBlob(_ stmt: OpaquePointer, _ idx: Int32, _ data: Data) {
        let transient = unsafeBitCast(-1, to: sqlite3_destructor_type.self)
        data.withUnsafeBytes { rawBuf in
            _ = sqlite3_bind_blob(stmt, idx, rawBuf.baseAddress, Int32(rawBuf.count), transient)
        }
    }

    private func columnString(_ stmt: OpaquePointer, _ idx: Int32) -> String {
        guard let cstr = sqlite3_column_text(stmt, idx) else { return "" }
        return String(cString: cstr)
    }

    private func parseBlockRow(_ stmt: OpaquePointer) -> BlockRow {
        let key = BlockKey(
            inodeID: UInt64(bitPattern: sqlite3_column_int64(stmt, 0)),
            version: UInt64(bitPattern: sqlite3_column_int64(stmt, 1)),
            offset: UInt64(bitPattern: sqlite3_column_int64(stmt, 2))
        )
        return BlockRow(
            key: key,
            length: UInt64(bitPattern: sqlite3_column_int64(stmt, 3)),
            sha256: columnString(stmt, 4),
            localPath: columnString(stmt, 5),
            clean: sqlite3_column_int64(stmt, 6) != 0,
            accessUTC: sqlite3_column_int64(stmt, 7)
        )
    }

    private func parseMutationRecord(_ stmt: OpaquePointer) -> PendingMutationRecord? {
        let stateStr = columnString(stmt, 5)
        guard let state = PendingMutationState(rawValue: stateStr) else { return nil }
        let committedRev: UInt64? = sqlite3_column_type(stmt, 6) == SQLITE_NULL
            ? nil : UInt64(bitPattern: sqlite3_column_int64(stmt, 6))
        let receiptDigest: String? = sqlite3_column_type(stmt, 7) == SQLITE_NULL
            ? nil : columnString(stmt, 7)
        let errorCode: String? = sqlite3_column_type(stmt, 8) == SQLITE_NULL
            ? nil : columnString(stmt, 8)
        return PendingMutationRecord(
            mutationID: columnString(stmt, 0),
            workspaceID: columnString(stmt, 1),
            expectedRevision: UInt64(bitPattern: sqlite3_column_int64(stmt, 2)),
            payloadLength: Int(sqlite3_column_int64(stmt, 3)),
            payloadSHA256: columnString(stmt, 4),
            state: state,
            committedRevision: committedRev,
            receiptDigest: receiptDigest,
            errorCode: errorCode,
            createdUTC: sqlite3_column_int64(stmt, 9),
            updatedUTC: sqlite3_column_int64(stmt, 10)
        )
    }
}
