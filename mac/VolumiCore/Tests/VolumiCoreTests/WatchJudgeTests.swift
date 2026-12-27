import Testing
@testable import VolumiCore

// #expect cannot call a mutating method in its own expression.
private func check<T: Equatable>(_ got: T, _ want: T, at: SourceLocation = #_sourceLocation) {
    #expect(got == want, sourceLocation: at)
}

@Suite struct WatchJudgeTests {
    @Test func oneLostAnswerIsQuietTwoAreNot() {
        var judge = WatchJudge()
        check(judge.isOffline(after: DriveError.unavailable), false)
        check(judge.isOffline(after: DriveError.unavailable), true)
        judge.answered()
        check(judge.isOffline(after: DriveError.unavailable), false)
    }
    @Test func otherFailuresCountAtOnce() {
        for error in [DriveError.server("HTTP_401"), .server("ESTALE"), .invalidResponse, .pending] {
            var judge = WatchJudge()
            check(judge.isOffline(after: error), true)
        }
        var judge = WatchJudge()
        check(judge.isOffline(after: CancellationError()), true)
    }
    @Test func runningSavesAreNotUnconfirmed() {
        var judge = WatchJudge()
        for id in ["a", "b", "c"] { check(judge.journalState("pending", id: id, helperRunning: true), "sending") }
        check(judge.journalState("idle", id: nil, helperRunning: true), "idle")
        check(judge.journalState("pending", id: "c", helperRunning: true), "sending")
    }
    @Test func realWarningsStay() {
        var judge = WatchJudge()
        check(judge.journalState("conflict", id: "a", helperRunning: true), "conflict")
        check(judge.journalState("pending", id: "a", helperRunning: false), "pending")
        check(judge.journalState("pending", id: nil, helperRunning: true), "pending")
        let start = ContinuousClock.now // the drive is watched about every 3 seconds
        check(judge.journalState("pending", id: "a", helperRunning: true, at: start), "sending")
        check(judge.journalState("pending", id: "a", helperRunning: true, at: start + .seconds(3)), "pending")
        check(judge.journalState("pending", id: "a", helperRunning: true, at: start + .seconds(3)), "pending")
        check(judge.journalState("conflict", id: "a", helperRunning: true, at: start + .seconds(3)), "conflict")
    }
    @Test func twoQuickLooksAtOneSaveAreNotAFault() {
        var judge = WatchJudge()
        let start = ContinuousClock.now
        for ms in [0, 100, 900, 1900] {
            check(judge.journalState("pending", id: "a", helperRunning: true, at: start + .milliseconds(ms)), "sending")
        }
        check(judge.journalState("pending", id: "a", helperRunning: true, at: start + .seconds(2)), "pending")
    }
    @Test func aSaveTheHelperIsSendingIsAlive() {
        var judge = WatchJudge()
        let start = ContinuousClock.now
        for n in 0..<5 { // the helper answers every other time
            check(judge.journalState("pending", id: "a", helperRunning: true, at: start + .seconds(6 * n)), "sending")
            judge.helperAnswered("sending", id: nil, at: start + .seconds(6 * n + 3))
        }
        // Once it stops answering, the same save warns after one more look.
        check(judge.journalState("pending", id: "a", helperRunning: true, at: start + .seconds(30)), "sending")
        check(judge.journalState("pending", id: "a", helperRunning: true, at: start + .seconds(33)), "pending")
    }
    @Test func aFailedSaveKeepsItsWarning() {
        var judge = WatchJudge()
        judge.helperAnswered("pending", id: "a")
        check(judge.journalState("pending", id: "a", helperRunning: true), "pending")
        check(judge.journalState("pending", id: "b", helperRunning: true), "sending")
    }
    @Test func onlyVisibleDriveChangesRedraw() {
        func drive(disk: UInt64? = 500 << 30, revision: UInt64 = 5, used: UInt64 = 0, writable: UInt64? = 1 << 30) -> DriveStatus {
            DriveStatus(serverAvailableBytes: disk, revision: revision, used: used, quota: 2 << 30, writableBytes: writable)
        }
        #expect(drive(disk: 501 << 30).looksLike(drive()))
        #expect(!drive(disk: 490 << 30).looksLike(drive()))
        #expect(!drive(disk: nil).looksLike(drive()))
        #expect(!drive(revision: 6).looksLike(drive()))
        #expect(!drive(used: 1).looksLike(drive()))
        #expect(!drive(writable: 1 << 29).looksLike(drive()))
        // Near the limit every byte counts.
        #expect(!drive(writable: 0).looksLike(drive(writable: 1)))
        #expect(!drive(writable: 1000).looksLike(drive(writable: 1001)))
    }
}
