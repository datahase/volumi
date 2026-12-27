/// Keeps one lost answer, or a save that is still running, from looking like a fault.
public struct WatchJudge: Sendable {
    private var missed = false
    private var unsettled: (id: String, since: ContinuousClock.Instant)?
    public init() {}

    /// One unanswered check is not an outage. Every other failure counts at once.
    public mutating func isOffline(after error: any Error) -> Bool {
        defer { missed = true }
        return missed || error as? DriveError != .unavailable
    }
    public mutating func answered() { missed = false }

    /// The journal on disk says "pending" from before a save is sent until its
    /// receipt arrives. While the mount helper runs, only the same save seen
    /// again after two seconds is unconfirmed. A refresh can follow a check at once.
    public mutating func journalState(_ state: String, id: String?, helperRunning: Bool, at now: ContinuousClock.Instant = .now) -> String {
        guard state == "pending", helperRunning, let id else {
            unsettled = nil
            return state
        }
        if unsettled?.id != id { unsettled = (id, now) }
        return now - unsettled!.since >= .seconds(2) ? state : "sending"
    }

    /// The helper knows more than the journal. A save it is sending is alive, and
    /// one it calls pending stays a warning when its next answer is missing.
    public mutating func helperAnswered(_ state: String, id: String?, at now: ContinuousClock.Instant = .now) {
        unsettled = state == "pending" ? id.map { ($0, now - .seconds(2)) } : nil
    }
}
