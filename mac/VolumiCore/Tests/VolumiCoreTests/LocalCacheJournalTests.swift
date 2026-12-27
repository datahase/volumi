import Darwin
import Foundation
import SQLite3
import Testing
@testable import VolumiCore

private func makeTempFixtureParent() throws -> String {
    let base = NSTemporaryDirectory() + "volumi-core-test-\(UUID().uuidString)"
    try FileManager.default.createDirectory(atPath: base, withIntermediateDirectories: true, attributes: [.posixPermissions: 0o700])
    guard let resolved = realpath(base, nil) else {
        throw CacheJournalError.ioFailure(errno, "realpath failed")
    }
    defer { free(resolved) }
    return String(cString: resolved)
}

@Test func cachePersistsCleanRangesAndVerifiesHashesAcrossRestart() throws {
    let parent = try makeTempFixtureParent()
    defer { try? FileManager.default.removeItem(atPath: parent) }
    let root = parent + "/fixture-clean"
    let cfg = CacheJournalConfig(workspaceID: "ws-synth-1", endpoint: "https://jetson.synthetic.invalid", cacheBudgetBytes: 4096)

    let k1 = BlockKey(inodeID: 10, version: 1, offset: 0)
    let bytes1 = Data("hello-volumi-clean-range".utf8)
    let hash1 = LocalCacheJournal.sha256Hex(bytes1)

    let journal = try LocalCacheJournal.create(at: root, config: cfg)
    try journal.storeCleanRange(key: k1, data: bytes1, expectedSHA256: hash1)
    #expect(try journal.readRange(key: k1) == bytes1)
    #expect(throws: CacheJournalError.offlineRangeMissing) {
        _ = try journal.readRange(key: BlockKey(inodeID: 10, version: 1, offset: 4096))
    }
    try journal.close()

    let reopened = try LocalCacheJournal.open(at: root)
    defer { try? reopened.close() }
    #expect(try reopened.readRange(key: k1) == bytes1)
    let st = try reopened.status()
    #expect(st.workspaceID == "ws-synth-1")
    #expect(st.cleanBytes == UInt64(bytes1.count))
    #expect(st.dirtyBytes == 0)
    #expect(st.cleanBlockCount == 1)
}

@Test func detectsTamperedOrTruncatedBlockOnDisk() throws {
    let parent = try makeTempFixtureParent()
    defer { try? FileManager.default.removeItem(atPath: parent) }
    let root = parent + "/fixture-tamper"
    let cfg = CacheJournalConfig(workspaceID: "ws-tamper", endpoint: "local://synthetic", cacheBudgetBytes: 4096)

    let k1 = BlockKey(inodeID: 12, version: 2, offset: 0)
    let bytes1 = Data(repeating: 0x41, count: 64)
    let journal = try LocalCacheJournal.create(at: root, config: cfg)
    try journal.storeCleanRange(key: k1, data: bytes1)

    let blocksDir = root + "/blocks"
    let files = try FileManager.default.contentsOfDirectory(atPath: blocksDir)
    #expect(files.count == 1)
    let blockPath = blocksDir + "/" + files[0]
    // Tampered content detected.
    try Data(repeating: 0x42, count: 64).write(to: URL(fileURLWithPath: blockPath))
    chmod(blockPath, 0o600)
    #expect(throws: CacheJournalError.corruptedCacheBlock) {
        _ = try journal.readRange(key: k1)
    }

    // Truncated block file detected.
    try Data(repeating: 0x41, count: 32).write(to: URL(fileURLWithPath: blockPath))
    chmod(blockPath, 0o600)
    #expect(throws: CacheJournalError.corruptedCacheBlock) {
        _ = try journal.readRange(key: k1)
    }
    try journal.close()

    // Corrupted SQLite database file detected on reopen.
    let dbPath = root + "/volumi-cache.sqlite"
    try Data("NOT_A_VALID_SQLITE_HEADER_BYTES_1234567890".utf8).write(to: URL(fileURLWithPath: dbPath))
    chmod(dbPath, 0o600)
    #expect(throws: CacheJournalError.self) {
        _ = try LocalCacheJournal.open(at: root)
    }
}

@Test func rejectsBadHashBeforeEvictingValidCleanBlocks() throws {
    let parent = try makeTempFixtureParent()
    defer { try? FileManager.default.removeItem(atPath: parent) }
    let root = parent + "/fixture-no-evict-on-bad"
    let cfg = CacheJournalConfig(workspaceID: "ws-validate", endpoint: "local://synthetic", cacheBudgetBytes: 100)

    let journal = try LocalCacheJournal.create(at: root, config: cfg)
    defer { try? journal.close() }

    let k1 = BlockKey(inodeID: 20, version: 1, offset: 0)
    let b1 = Data(repeating: 0x31, count: 80)
    try journal.storeCleanRange(key: k1, data: b1)

    let k2 = BlockKey(inodeID: 21, version: 1, offset: 0)
    let b2 = Data(repeating: 0x32, count: 80)
    let wrongHash = String(repeating: "0", count: 64)
    #expect(throws: CacheJournalError.hashMismatch) {
        try journal.storeCleanRange(key: k2, data: b2, expectedSHA256: wrongHash)
    }
    // Valid clean block k1 MUST still be cached untouched.
    #expect(try journal.readRange(key: k1) == b1)
    #expect(try journal.status().cleanBlockCount == 1)
}

@Test func evictsCleanLRUButNeverEvictsDirtyDataAndEnforcesBudget() throws {
    let parent = try makeTempFixtureParent()
    defer { try? FileManager.default.removeItem(atPath: parent) }
    let root = parent + "/fixture-budget"
    let cfg = CacheJournalConfig(workspaceID: "ws-budget", endpoint: "local://synthetic", cacheBudgetBytes: 200)

    let journal = try LocalCacheJournal.create(at: root, config: cfg)
    defer { try? journal.close() }

    let cleanOld = BlockKey(inodeID: 30, version: 1, offset: 0)
    let cleanNew = BlockKey(inodeID: 31, version: 1, offset: 0)
    let bOld = Data(repeating: 0x61, count: 80)
    let bNew = Data(repeating: 0x62, count: 80)
    try journal.storeCleanRange(key: cleanOld, data: bOld)
    try journal.storeCleanRange(key: cleanNew, data: bNew)

    // Stage a 100-byte dirty block: should evict cleanOld (LRU), keep cleanNew (80 + 100 <= 200).
    let dirtyKey = BlockKey(inodeID: 32, version: 1, offset: 0)
    let dirtyBytes = Data(repeating: 0x7A, count: 100)
    _ = try journal.stageMutation(
        mutationID: "mut-dirty-1",
        expectedRevision: 0,
        payload: Data("{\"op\":\"write\"}".utf8),
        dirtyRanges: [DirtyRangeInput(key: dirtyKey, data: dirtyBytes)]
    )

    #expect(throws: CacheJournalError.offlineRangeMissing) {
        _ = try journal.readRange(key: cleanOld)
    }
    #expect(try journal.readRange(key: cleanNew) == bNew)
    #expect(try journal.readRange(key: dirtyKey) == dirtyBytes)

    // Now add another 100-byte dirty block (total dirty = 200): evicts cleanNew, keeps both dirty blocks.
    let dirtyKey2 = BlockKey(inodeID: 33, version: 1, offset: 0)
    let dirtyBytes2 = Data(repeating: 0x79, count: 100)
    _ = try journal.stageMutation(
        mutationID: "mut-dirty-2",
        expectedRevision: 0,
        payload: Data("{\"op\":\"write2\"}".utf8),
        dirtyRanges: [DirtyRangeInput(key: dirtyKey2, data: dirtyBytes2)]
    )
    #expect(throws: CacheJournalError.offlineRangeMissing) {
        _ = try journal.readRange(key: cleanNew)
    }
    #expect(try journal.readRange(key: dirtyKey) == dirtyBytes)
    #expect(try journal.readRange(key: dirtyKey2) == dirtyBytes2)

    // Budget is now 100% dirty (200/200). Any additional clean or dirty block MUST fail with
    // cacheBudgetExceeded and preserve both dirty blocks!
    #expect(throws: CacheJournalError.cacheBudgetExceeded) {
        try journal.storeCleanRange(key: BlockKey(inodeID: 34, version: 1, offset: 0), data: Data([1]))
    }
    #expect(throws: CacheJournalError.cacheBudgetExceeded) {
        _ = try journal.stageMutation(
            mutationID: "mut-dirty-over",
            expectedRevision: 0,
            payload: Data("{\"op\":\"over\"}".utf8),
            dirtyRanges: [DirtyRangeInput(key: BlockKey(inodeID: 35, version: 1, offset: 0), data: Data([2]))]
        )
    }
    #expect(try journal.readRange(key: dirtyKey) == dirtyBytes)
    #expect(try journal.readRange(key: dirtyKey2) == dirtyBytes2)
    #expect(try journal.mutation(id: "mut-dirty-over") == nil)
}

@Test func enforcesInsufficientDiskFloorWithoutLosingDirtyData() throws {
    let parent = try makeTempFixtureParent()
    defer { try? FileManager.default.removeItem(atPath: parent) }
    let root = parent + "/fixture-diskfloor"
    let cfg = CacheJournalConfig(
        workspaceID: "ws-floor",
        endpoint: "local://synthetic",
        cacheBudgetBytes: 4096,
        minimumFreeDiskFloorBytes: 1024
    )

    final class FreeSpaceBox: @unchecked Sendable {
        var bytes: UInt64 = 10_000
    }
    let freeBox = FreeSpaceBox()

    let journal = try LocalCacheJournal.create(at: root, config: cfg, freeDiskProvider: { _ in freeBox.bytes })
    defer { try? journal.close() }

    let dirtyKey = BlockKey(inodeID: 40, version: 1, offset: 0)
    let dirtyData = Data("important-dirty".utf8)
    _ = try journal.stageMutation(
        mutationID: "mut-ok",
        expectedRevision: 0,
        payload: Data("ok".utf8),
        dirtyRanges: [DirtyRangeInput(key: dirtyKey, data: dirtyData)]
    )

    freeBox.bytes = 1000 // Below 1024 floor
    #expect(throws: CacheJournalError.insufficientDiskSpace) {
        try journal.storeCleanRange(key: BlockKey(inodeID: 41, version: 1, offset: 0), data: Data([1, 2, 3]))
    }
    #expect(throws: CacheJournalError.insufficientDiskSpace) {
        _ = try journal.stageMutation(
            mutationID: "mut-low-disk",
            expectedRevision: 0,
            payload: Data("blocked".utf8),
            dirtyRanges: [DirtyRangeInput(key: BlockKey(inodeID: 42, version: 1, offset: 0), data: Data([4, 5]))]
        )
    }
    #expect(try journal.readRange(key: dirtyKey) == dirtyData)
    #expect(try journal.mutation(id: "mut-low-disk") == nil)
}

@Test func uncertainOutcomeFencesAcrossRestartAndReconcilesDeterministically() throws {
    let parent = try makeTempFixtureParent()
    defer { try? FileManager.default.removeItem(atPath: parent) }
    let root = parent + "/fixture-reconcile"
    let cfg = CacheJournalConfig(workspaceID: "ws-reconcile", endpoint: "local://synthetic", cacheBudgetBytes: 4096)

    let dirtyKey = BlockKey(inodeID: 50, version: 1, offset: 0)
    let cleanKey = BlockKey(inodeID: 50, version: 2, offset: 0)
    let payload = Data("SECRET_TOKEN_SHOULD_NOT_LEAK_IN_LOGS".utf8)
    let content = Data("committed-bytes-v2".utf8)

    let j1 = try LocalCacheJournal.create(at: root, config: cfg)
    let staged = try j1.stageMutation(
        mutationID: "0/m-1",
        expectedRevision: 0,
        payload: payload,
        dirtyRanges: [DirtyRangeInput(key: dirtyKey, data: content)]
    )
    // Verify payload bytes never leak in CustomStringConvertible description.
    #expect(!staged.description.contains("SECRET_TOKEN"))
    #expect(staged.payloadLength == payload.count)

    // Idempotent duplicate replay MUST match revision, payload, AND all dirty range keys/bytes.
    let replay = try j1.stageMutation(
        mutationID: "0/m-1",
        expectedRevision: 0,
        payload: payload,
        dirtyRanges: [DirtyRangeInput(key: dirtyKey, data: content)]
    )
    #expect(replay == staged)
    // Negative regressions: same ID + payload but omitted/different dirtyRanges or revision MUST fail!
    #expect(throws: CacheJournalError.mutationIDReuseMismatch) {
        _ = try j1.stageMutation(mutationID: "0/m-1", expectedRevision: 0, payload: payload, dirtyRanges: [])
    }
    #expect(throws: CacheJournalError.mutationIDReuseMismatch) {
        _ = try j1.stageMutation(
            mutationID: "0/m-1",
            expectedRevision: 0,
            payload: payload,
            dirtyRanges: [DirtyRangeInput(key: dirtyKey, data: Data("altered-bytes-v2!!".utf8))]
        )
    }
    #expect(throws: CacheJournalError.mutationIDReuseMismatch) {
        _ = try j1.stageMutation(
            mutationID: "0/m-1",
            expectedRevision: 0,
            payload: payload,
            dirtyRanges: [DirtyRangeInput(key: BlockKey(inodeID: 50, version: 1, offset: 4096), data: content)]
        )
    }
    #expect(throws: CacheJournalError.mutationIDReuseMismatch) {
        _ = try j1.stageMutation(
            mutationID: "0/m-1",
            expectedRevision: 1,
            payload: payload,
            dirtyRanges: [DirtyRangeInput(key: dirtyKey, data: content)]
        )
    }
    #expect(throws: CacheJournalError.mutationIDReuseMismatch) {
        _ = try j1.stageMutation(
            mutationID: "0/m-1",
            expectedRevision: 0,
            payload: Data("different".utf8),
            dirtyRanges: [DirtyRangeInput(key: dirtyKey, data: content)]
        )
    }

    // Mark submittedUncertain before transport send, then simulate restart.
    let uncertain = try j1.markSubmittedUncertain(mutationID: "0/m-1")
    #expect(uncertain.state == .submittedUncertain)
    try j1.close()

    // Reopen: store MUST stay fenced against new mutations until 0/m-1 is reconciled!
    let j2 = try LocalCacheJournal.open(at: root)
    defer { try? j2.close() }
    let unresolved = try j2.unresolvedMutations()
    #expect(unresolved.count == 1 && unresolved[0].mutationID == "0/m-1" && unresolved[0].state == .submittedUncertain)
    #expect(throws: CacheJournalError.unresolvedUncertainMutation("0/m-1")) {
        _ = try j2.stageMutation(mutationID: "0/m-2", expectedRevision: 0, payload: Data("next".utf8))
    }

    // Reconcile committed (e.g. GET /v1/mutations/0/m-1 returned committed revision 1 + receipt digest).
    let receipt = LocalCacheJournal.sha256Hex(payload)
    let committed = try j2.reconcileCommitted(
        mutationID: "0/m-1",
        committedRevision: 1,
        receiptDigest: receipt,
        promotions: [CleanPromotion(fromDirtyKey: dirtyKey, toCleanKey: cleanKey)]
    )
    #expect(committed.state == .committed && committed.committedRevision == 1)

    // Duplicate acknowledgement with identical revision & receipt digest is idempotent.
    let dupCommitted = try j2.reconcileCommitted(
        mutationID: "0/m-1",
        committedRevision: 1,
        receiptDigest: receipt
    )
    #expect(dupCommitted == committed)

    // Conflicting duplicate acknowledgement (different revision or digest) fails closed.
    #expect(throws: CacheJournalError.invalidStateTransition) {
        _ = try j2.reconcileCommitted(
            mutationID: "0/m-1",
            committedRevision: 2,
            receiptDigest: receipt
        )
    }

    let st = try j2.status()
    #expect(st.confirmedRevision == 1)
    #expect(st.dirtyBytes == 0 && st.cleanBytes == UInt64(content.count))
    #expect(try j2.readRange(key: cleanKey) == content)
    #expect(throws: CacheJournalError.offlineRangeMissing) {
        _ = try j2.readRange(key: dirtyKey)
    }

    // Store is now unfenced for the next mutation at expectedRevision 1.
    let nextRec = try j2.stageMutation(mutationID: "0/m-2", expectedRevision: 1, payload: Data("ok-next".utf8))
    #expect(nextRec.state == .staged)
}

@Test func injectedFailureBoundariesPreserveCommittedAndDirtyStateAcrossReopen() throws {
    let parent = try makeTempFixtureParent()
    defer { try? FileManager.default.removeItem(atPath: parent) }
    let root = parent + "/fixture-hooks"
    let cfg = CacheJournalConfig(workspaceID: "ws-hooks", endpoint: "local://synthetic", cacheBudgetBytes: 160)

    let j1 = try LocalCacheJournal.create(at: root, config: cfg)
    let kClean = BlockKey(inodeID: 90, version: 1, offset: 0)
    let bClean = Data(repeating: 0x51, count: 80)
    try j1.storeCleanRange(key: kClean, data: bClean)

    let kDirty = BlockKey(inodeID: 91, version: 1, offset: 0)
    let bDirty = Data(repeating: 0x52, count: 60)
    _ = try j1.stageMutation(
        mutationID: "m-base",
        expectedRevision: 0,
        payload: Data("base".utf8),
        dirtyRanges: [DirtyRangeInput(key: kDirty, data: bDirty)]
    )

    // 1. Injected failure BEFORE block file sync: temp file removed, clean & dirty blocks intact.
    j1.testHook = { point in
        if point == "before-block-sync" {
            throw CacheJournalError.ioFailure(EIO, "injected before-block-sync")
        }
    }
    let kFailSync = BlockKey(inodeID: 92, version: 1, offset: 0)
    #expect(throws: CacheJournalError.ioFailure(EIO, "injected before-block-sync")) {
        _ = try j1.stageMutation(
            mutationID: "m-fail-sync",
            expectedRevision: 0,
            payload: Data("fail-sync".utf8),
            dirtyRanges: [DirtyRangeInput(key: kFailSync, data: Data(repeating: 0x53, count: 80))]
        )
    }
    #expect(try j1.mutation(id: "m-fail-sync") == nil)
    #expect(try j1.readRange(key: kClean) == bClean)
    #expect(try j1.readRange(key: kDirty) == bDirty)

    // 2. Injected failure BEFORE SQLite commit (after block file written): transaction rolls back,
    //    clean block NOT evicted, dirty block intact, uncommitted block file cleaned up.
    j1.testHook = { point in
        if point == "before-db-commit" {
            throw CacheJournalError.ioFailure(ENOSPC, "injected before-db-commit")
        }
    }
    #expect(throws: CacheJournalError.ioFailure(ENOSPC, "injected before-db-commit")) {
        _ = try j1.stageMutation(
            mutationID: "m-fail-commit",
            expectedRevision: 0,
            payload: Data("fail-commit".utf8),
            dirtyRanges: [DirtyRangeInput(key: kFailSync, data: Data(repeating: 0x54, count: 80))]
        )
    }
    #expect(try j1.mutation(id: "m-fail-commit") == nil)
    #expect(try j1.readRange(key: kClean) == bClean)
    #expect(try j1.readRange(key: kDirty) == bDirty)

    // 3. Injected failure AFTER SQLite commit (before old evicted clean file unlink):
    //    new mutation and dirty block are committed and survive reopen.
    j1.testHook = { point in
        if point == "after-db-commit-before-unlink" {
            throw CacheJournalError.ioFailure(EIO, "injected post-commit")
        }
    }
    let bNew = Data(repeating: 0x55, count: 80)
    let rec = try j1.stageMutation(
        mutationID: "m-ok-after-commit",
        expectedRevision: 0,
        payload: Data("ok-after".utf8),
        dirtyRanges: [DirtyRangeInput(key: kFailSync, data: bNew)]
    )
    #expect(rec.state == .staged)
    j1.testHook = nil
    try j1.close()

    // Reopen verifies exact committed state: kClean was evicted to stay within 160B budget,
    // kDirty (60B) and kFailSync (80B) are both intact with matching SHA-256 hashes.
    let j2 = try LocalCacheJournal.open(at: root)
    defer { try? j2.close() }
    #expect(try j2.readRange(key: kDirty) == bDirty)
    #expect(try j2.readRange(key: kFailSync) == bNew)
    #expect(throws: CacheJournalError.offlineRangeMissing) {
        _ = try j2.readRange(key: kClean)
    }
    #expect(try j2.mutation(id: "m-ok-after-commit")?.state == .staged)
    #expect(try j2.mutation(id: "m-fail-commit") == nil)
}

@Test func conflictAndExpiredOutcomePreserveDirtyBytesAndFenceUntilResolved() throws {
    let parent = try makeTempFixtureParent()
    defer { try? FileManager.default.removeItem(atPath: parent) }
    let root = parent + "/fixture-conflict"
    let cfg = CacheJournalConfig(workspaceID: "ws-conflict", endpoint: "local://synthetic", cacheBudgetBytes: 4096)

    let dirtyKey = BlockKey(inodeID: 60, version: 1, offset: 0)
    let dirtyBytes = Data("preserve-me-on-conflict".utf8)

    let j1 = try LocalCacheJournal.create(at: root, config: cfg)
    _ = try j1.stageMutation(
        mutationID: "0/m-conflict",
        expectedRevision: 0,
        payload: Data("edit".utf8),
        dirtyRanges: [DirtyRangeInput(key: dirtyKey, data: dirtyBytes)]
    )
    _ = try j1.markSubmittedUncertain(mutationID: "0/m-conflict")
    let conflicted = try j1.reconcileConflict(mutationID: "0/m-conflict", errorCode: "ERR_EXPIRED_OUTCOME_UNAVAILABLE")
    #expect(conflicted.state == .conflict)
    try j1.close()

    let j2 = try LocalCacheJournal.open(at: root)
    defer { try? j2.close() }
    // Dirty bytes preserved and new mutations blocked across restart!
    #expect(try j2.readRange(key: dirtyKey) == dirtyBytes)
    #expect(throws: CacheJournalError.unresolvedConflict("0/m-conflict")) {
        _ = try j2.stageMutation(mutationID: "0/m-after", expectedRevision: 0, payload: Data("blocked".utf8))
    }

    // Explicit resolution keeping dirty bytes unblocks new mutations while retaining dirty data.
    let resolved = try j2.resolveConflictAsRejected(
        mutationID: "0/m-conflict",
        resolutionCode: "OWNER_KEPT_LOCAL_COPY",
        discardDirtyKeys: []
    )
    #expect(resolved.state == .rejected)
    #expect(try j2.readRange(key: dirtyKey) == dirtyBytes)
    let after = try j2.stageMutation(mutationID: "0/m-after", expectedRevision: 0, payload: Data("allowed".utf8))
    #expect(after.state == .staged)
    let rejected = try j2.reconcileDefiniteNotCommitted(mutationID: "0/m-after", errorCode: "ERR_QUOTA")
    #expect(rejected.state == .rejected && rejected.errorCode == "ERR_QUOTA")
}

@Test func rejectsSymlinksCredentialsInEndpointAndCleansOrphanedTempFiles() throws {
    let parent = try makeTempFixtureParent()
    defer { try? FileManager.default.removeItem(atPath: parent) }

    // Reject credentials embedded in endpoint URL.
    let badCfg = CacheJournalConfig(workspaceID: "ws-sec", endpoint: "https://user:pass@jetson.invalid", cacheBudgetBytes: 1024)
    #expect(throws: CacheJournalError.invalidInput("invalid endpoint (must not embed credentials)")) {
        _ = try LocalCacheJournal.create(at: parent + "/bad-endpoint", config: badCfg)
    }

    // Create valid fixture, drop an orphaned .tmp file, verify reopen cleans only .tmp and preserves committed block.
    let root = parent + "/fixture-sec"
    let cfg = CacheJournalConfig(workspaceID: "ws-sec", endpoint: "local://synthetic", cacheBudgetBytes: 4096)
    let k1 = BlockKey(inodeID: 70, version: 1, offset: 0)
    let b1 = Data("committed-block".utf8)
    let j1 = try LocalCacheJournal.create(at: root, config: cfg)
    try j1.storeCleanRange(key: k1, data: b1)
    try j1.close()

    let orphanTmp = root + "/blocks/abandoned.tmp"
    try Data("partial".utf8).write(to: URL(fileURLWithPath: orphanTmp))
    chmod(orphanTmp, 0o600)

    // Reject symlinked root path on open.
    let symlinkRoot = parent + "/symlink-root"
    try FileManager.default.createSymbolicLink(atPath: symlinkRoot, withDestinationPath: root)
    #expect(throws: CacheJournalError.insecurePath("root directory must be owned 0700 directory")) {
        _ = try LocalCacheJournal.open(at: symlinkRoot)
    }

    let j2 = try LocalCacheJournal.open(at: root)
    defer { try? j2.close() }
    #expect(!FileManager.default.fileExists(atPath: orphanTmp))
    #expect(try j2.readRange(key: k1) == b1)
}

@Test func serializesConcurrentReadsAndMutationsSafely() async throws {
    let parent = try makeTempFixtureParent()
    defer { try? FileManager.default.removeItem(atPath: parent) }
    let root = parent + "/fixture-concurrent"
    let cfg = CacheJournalConfig(workspaceID: "ws-conc", endpoint: "local://synthetic", cacheBudgetBytes: 64 * 1024)
    let journal = try LocalCacheJournal.create(at: root, config: cfg)
    defer { try? journal.close() }

    let seedKey = BlockKey(inodeID: 80, version: 1, offset: 0)
    let seedData = Data("concurrent-seed-bytes".utf8)
    try journal.storeCleanRange(key: seedKey, data: seedData)

    try await withThrowingTaskGroup(of: Void.self) { group in
        for i in 0..<8 {
            group.addTask {
                for j in 0..<4 {
                    let read = try journal.readRange(key: seedKey)
                    #expect(read == seedData)
                    let key = BlockKey(inodeID: UInt64(100 + i), version: UInt64(j + 1), offset: 0)
                    let payload = Data("task-\(i)-iter-\(j)".utf8)
                    _ = try journal.stageMutation(
                        mutationID: "m-\(i)-\(j)",
                        expectedRevision: 0,
                        payload: payload,
                        dirtyRanges: [DirtyRangeInput(key: key, data: payload)]
                    )
                    #expect(try journal.readRange(key: key) == payload)
                }
            }
        }
        try await group.waitForAll()
    }

    let st = try journal.status()
    #expect(st.stagedCount == 32)
    #expect(st.dirtyBlockCount == 32)
    #expect(st.cleanBlockCount == 1)
}

@Test func enforcesSingleOwnerExclusiveLockAcrossOpensAndProcesses() throws {
    let parent = try makeTempFixtureParent()
    defer { try? FileManager.default.removeItem(atPath: parent) }
    let root = parent + "/fixture-lock"
    let cfg = CacheJournalConfig(workspaceID: "ws-lock", endpoint: "local://synthetic", cacheBudgetBytes: 4096)

    let j1 = try LocalCacheJournal.create(at: root, config: cfg)
    // Drop a synthetic .tmp file while j1 is open; a rejected second open MUST NOT delete it.
    let activeTmp = root + "/blocks/in-flight.tmp"
    try Data("active-temp".utf8).write(to: URL(fileURLWithPath: activeTmp))
    chmod(activeTmp, 0o600)

    // Same-process concurrent open MUST fail with .busy without touching activeTmp.
    #expect(throws: CacheJournalError.busy) {
        _ = try LocalCacheJournal.open(at: root)
    }
    #expect(FileManager.default.fileExists(atPath: activeTmp))

    // Separate OS process attempting non-blocking flock(LOCK_EX | LOCK_NB) on volumi-cache.lock MUST also fail!
    let proc = Process()
    proc.executableURL = URL(fileURLWithPath: "/usr/bin/python3")
    proc.arguments = [
        "-c",
        """
        import fcntl, os, sys
        fd = os.open(sys.argv[1], os.O_RDWR)
        try:
            fcntl.flock(fd, fcntl.LOCK_EX | fcntl.LOCK_NB)
            sys.exit(0)
        except BlockingIOError:
            sys.exit(42)
        finally:
            os.close(fd)
        """,
        root + "/volumi-cache.lock",
    ]
    try proc.run()
    proc.waitUntilExit()
    #expect(proc.terminationStatus == 42)
    #expect(FileManager.default.fileExists(atPath: activeTmp))

    // After closing j1, reopen succeeds and cleans up the abandoned .tmp file.
    try j1.close()
    let j2 = try LocalCacheJournal.open(at: root)
    defer { try? j2.close() }
    #expect(!FileManager.default.fileExists(atPath: activeTmp))
}

@Test func reconciliationCannotTakeOrDisplaceAnotherMutationsDirtyBytes() throws {
    let parent = try makeTempFixtureParent()
    defer { try? FileManager.default.removeItem(atPath: parent) }
    let root = parent + "/owners"
    let config = CacheJournalConfig(workspaceID: "owners", endpoint: "local://synthetic", cacheBudgetBytes: 256)
    let a = BlockKey(inodeID: 81, version: 1, offset: 0)
    let b = BlockKey(inodeID: 81, version: 2, offset: 0)
    let c = BlockKey(inodeID: 81, version: 3, offset: 0)
    let first = try LocalCacheJournal.create(at: root, config: config)
    for (id, key) in [("a", a), ("b", b)] {
        let bytes = Data(id.utf8)
        _ = try first.stageMutation(mutationID: id, expectedRevision: 0, payload: bytes,
                                    dirtyRanges: [DirtyRangeInput(key: key, data: bytes)])
    }
    try first.close()
    let journal = try LocalCacheJournal.open(at: root)
    defer { try? journal.close() }
    let receipt = LocalCacheJournal.sha256Hex(Data("a".utf8))
    #expect(throws: CacheJournalError.invalidInput("invalid mutationID")) {
        _ = try journal.reconcileCommitted(mutationID: "a\0other", committedRevision: 1, receiptDigest: receipt,
            promotions: [CleanPromotion(fromDirtyKey: a, toCleanKey: c)])
    }
    for (source, target) in [(b, c), (a, b)] {
        #expect(throws: CacheJournalError.invalidStateTransition) {
            _ = try journal.reconcileCommitted(mutationID: "a", committedRevision: 1, receiptDigest: receipt,
                promotions: [CleanPromotion(fromDirtyKey: source, toCleanKey: target)])
        }
        #expect(try journal.status().dirtyBlockCount == 2)
        #expect(try journal.mutation(id: "a")?.state == .staged)
        #expect(try journal.readRange(key: a) == Data("a".utf8))
        #expect(try journal.readRange(key: b) == Data("b".utf8))
    }
    _ = try journal.reconcileConflict(mutationID: "a", errorCode: "conflict")
    #expect(throws: CacheJournalError.invalidStateTransition) {
        _ = try journal.resolveConflictAsRejected(mutationID: "a", resolutionCode: "reject", discardDirtyKeys: [a, b])
    }
    #expect(try journal.mutation(id: "a")?.state == .conflict)
    #expect(try journal.readRange(key: a) == Data("a".utf8))
    _ = try journal.resolveConflictAsRejected(mutationID: "a", resolutionCode: "reject", discardDirtyKeys: [a])
    #expect(throws: CacheJournalError.offlineRangeMissing) { _ = try journal.readRange(key: a) }
    #expect(try journal.readRange(key: b) == Data("b".utf8))
    _ = try journal.reconcileCommitted(mutationID: "b", committedRevision: 1, receiptDigest: receipt,
        promotions: [CleanPromotion(fromDirtyKey: b, toCleanKey: c)])
    #expect(try journal.readRange(key: c) == Data("b".utf8))
    #expect(try journal.status().dirtyBlockCount == 0)
}

@Test func failedReferenceQueryPreservesBlockFile() throws {
    let parent = try makeTempFixtureParent()
    defer { try? FileManager.default.removeItem(atPath: parent) }
    let root = parent + "/reference"
    let config = CacheJournalConfig(workspaceID: "reference", endpoint: "local://synthetic", cacheBudgetBytes: 2)
    let journal = try LocalCacheJournal.create(at: root, config: config)
    defer { try? journal.close() }
    let key = BlockKey(inodeID: 80, version: 1, offset: 0)
    let other = BlockKey(inodeID: 81, version: 1, offset: 0)
    try journal.storeCleanRange(key: key, data: Data("aa".utf8))
    let directory = root + "/blocks/"
    let oldName = try #require(FileManager.default.contentsOfDirectory(atPath: directory).first)
    journal.testHook = { point in
        if point == "before-reference-query" { throw CacheJournalError.sqliteFailure(10, "injected") }
    }
    try journal.storeCleanRange(key: other, data: Data("bb".utf8))
    #expect(try journal.readRange(key: other) == Data("bb".utf8))
    #expect(try Data(contentsOf: URL(fileURLWithPath: directory + oldName)) == Data("aa".utf8))
}

@Test func retainedJournalLimitsPreserveDuplicateReceiptsAndRejectNewMutations() throws {
    let parent = try makeTempFixtureParent()
    defer { try? FileManager.default.removeItem(atPath: parent) }
    let config = CacheJournalConfig(workspaceID: "bounds", endpoint: "local://synthetic", cacheBudgetBytes: 8)
    for size in [1, LocalCacheJournal.maxPayloadBytes] {
        let root = parent + "/budget-\(size)"
        let journal = try LocalCacheJournal.create(at: root, config: config)
        let payload = Data(repeating: 0x43, count: size)
        let count = min(LocalCacheJournal.maxJournalRecords, LocalCacheJournal.maxRetainedPayloadBytes / size)
        for i in 0..<count {
            _ = try journal.stageMutation(mutationID: "m-\(i)", expectedRevision: 0, payload: payload)
        }
        let receipt = try journal.reconcileCommitted(mutationID: "m-0", committedRevision: 1,
            receiptDigest: LocalCacheJournal.sha256Hex(payload))
        try journal.close()
        let restored = try LocalCacheJournal.open(at: root)
        defer { try? restored.close() }
        #expect(throws: CacheJournalError.journalBudgetExceeded) {
            _ = try restored.stageMutation(mutationID: "overflow", expectedRevision: 1, payload: Data([1]))
        }
        #expect(try restored.mutation(id: "overflow") == nil)
        #expect(try restored.status().stagedCount == count - 1)
        #expect(try restored.stageMutation(mutationID: "m-0", expectedRevision: 0, payload: payload) == receipt)
        #expect(try restored.replayPayload(id: "m-1") == payload)
    }
}

@Test func settledRecordsMakeRoomButUnresolvedOnesStay() throws {
    let parent = try makeTempFixtureParent()
    defer { try? FileManager.default.removeItem(atPath: parent) }
    let journal = try LocalCacheJournal.create(at: parent + "/cache", config:
        CacheJournalConfig(workspaceID: "bounds", endpoint: "local://synthetic", cacheBudgetBytes: 8))
    defer { try? journal.close() }
    let payload = Data(repeating: 0x43, count: 1)
    _ = try journal.stageMutation(mutationID: "waiting", expectedRevision: 0, payload: payload)
    let total = LocalCacheJournal.maxJournalRecords + 100
    for i in 0..<total {
        _ = try journal.stageMutation(mutationID: "m-\(i)", expectedRevision: 0, payload: payload)
        _ = try journal.reconcileCommitted(mutationID: "m-\(i)", committedRevision: UInt64(i + 1),
                                           receiptDigest: LocalCacheJournal.sha256Hex(payload))
    }
    #expect(try journal.mutation(id: "m-0") == nil)
    #expect(try journal.mutation(id: "m-\(total - 1)")?.state == .committed)
    #expect(try journal.mutation(id: "m-\(total - LocalCacheJournal.retainedSettledRecords)")?.state == .committed)
    #expect(try journal.replayPayload(id: "waiting") == payload)
    #expect(try journal.status().stagedCount == 1)
}

@Test func legacyDirtyRowsRemainReadableAndPinnedWithoutProvenOwnership() throws {
    let parent = try makeTempFixtureParent()
    defer { try? FileManager.default.removeItem(atPath: parent) }
    let root = parent + "/legacy"
    let config = CacheJournalConfig(workspaceID: "legacy", endpoint: "local://synthetic", cacheBudgetBytes: 32)
    let key = BlockKey(inodeID: 82, version: 1, offset: 0)
    let data = Data("historical".utf8)
    let first = try LocalCacheJournal.create(at: root, config: config)
    _ = try first.stageMutation(mutationID: "legacy", expectedRevision: 0, payload: data,
                                dirtyRanges: [DirtyRangeInput(key: key, data: data)])
    try first.close()
    var db: OpaquePointer?
    try #require(sqlite3_open_v2(root + "/volumi-cache.sqlite", &db, SQLITE_OPEN_READWRITE, nil) == SQLITE_OK)
    let result = sqlite3_exec(db, "ALTER TABLE block_cache DROP COLUMN dirty_owner;", nil, nil, nil)
    try #require(sqlite3_close(db) == SQLITE_OK)
    try #require(result == SQLITE_OK)

    let upgraded = try LocalCacheJournal.open(at: root)
    defer { try? upgraded.close() }
    #expect(throws: CacheJournalError.invalidStateTransition) {
        _ = try upgraded.reconcileCommitted(mutationID: "legacy", committedRevision: 1,
            receiptDigest: LocalCacheJournal.sha256Hex(data), promotions: [CleanPromotion(fromDirtyKey: key, toCleanKey: key)])
    }
    #expect(try upgraded.mutation(id: "legacy")?.state == .staged)
    #expect(try upgraded.status().dirtyBlockCount == 1)
    #expect(try upgraded.readRange(key: key) == data)
}

@Test func syncReadRefusesUnconfirmedDirtyBytes() async throws {
    let parent = try makeTempFixtureParent()
    defer { try? FileManager.default.removeItem(atPath: parent) }
    let endpoint = "http://127.0.0.1:9090"
    let journal = try LocalCacheJournal.create(at: parent + "/cache", config:
        .init(workspaceID: "fixture", endpoint: endpoint, cacheBudgetBytes: 4096))
    defer { try? journal.close() }
    let client = try VolumiRemoteClient(endpoint: endpoint, identity: PairedDevice(
        workspace: "fixture", device: "fixture", token: "fixture"))
    let engine = try VolumiSyncEngine(client: client, journal: journal)
    let key = BlockKey(inodeID: 3, version: 1, offset: 0)
    let dirty = Data("dirty".utf8)
    let id = UUID().uuidString
    try journal.stageMutation(mutationID: id, expectedRevision: 1, payload: Data([1]), dirtyRanges: [DirtyRangeInput(key: key, data: dirty)])
    let file = try JSONDecoder().decode(DriveEntry.self, from:
        Data(#"{"path":"/file","kind":"file","inode":3,"version":1,"mode":420,"size":5}"#.utf8))
    for rejected in [false, true] {
        if rejected { try journal.reconcileDefiniteNotCommitted(mutationID: id, errorCode: "EACCES") }
        await #expect(throws: CacheJournalError.invalidStateTransition) {
            _ = try await engine.read(file, offset: 0, length: 5, offline: true)
        }
        #expect(try journal.readRange(key: key) == dirty)
    }
}
