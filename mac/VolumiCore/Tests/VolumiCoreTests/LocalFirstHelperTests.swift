import Foundation
import Testing
@testable import VolumiCore

private let export = "127.0.0.1:/" + String(repeating: "a", count: 64)

/// A stand-in helper. It records its arguments and input. No mount is made.
private func launch(_ body: String, resuming: Bool = false, timeout: TimeInterval = 5) throws -> (LocalFirstHelper, URL) {
    let folder = FileManager.default.temporaryDirectory.appendingPathComponent("volumi-lf-" + UUID().uuidString)
    try FileManager.default.createDirectory(at: folder, withIntermediateDirectories: false)
    let script = folder.appendingPathComponent("helper")
    let text = """
    #!/bin/sh
    echo "$@" > "\(folder.path)/arguments"
    read token; echo "$token" > "\(folder.path)/token"
    up() { echo '{"source":"\(export)","port":50000}'; }
    say() { echo "{\\"state\\":\\"$1\\",\\"savedOnMac\\":$2,\\"syncedToServer\\":$3,\\"pending\\":$4}"; }
    \(body)
    """
    try Data(text.utf8).write(to: script)
    try FileManager.default.setAttributes([.posixPermissions: 0o700], ofItemAtPath: script.path)
    return (try LocalFirstHelper(executable: script, endpoint: "http://127.0.0.1:1", workspace: "w", journal: "/j",
                                 token: "secret", resuming: resuming, timeout: timeout), folder)
}

@Test func localFirstLaunchIsSupervisedAndKeepsTheTokenOffTheCommandLine() throws {
    let (helper, folder) = try launch("trap 'exit 0' TERM; up; while read c; do say synced 4 4 0; done; exit 9", resuming: true)
    let arguments = try String(contentsOf: folder.appendingPathComponent("arguments"), encoding: .utf8)
    #expect(arguments.hasPrefix("--local-first --supervise --control ") && arguments.contains("--resume-mount"))
    #expect(!arguments.contains("secret"))
    #expect(try String(contentsOf: folder.appendingPathComponent("token"), encoding: .utf8) == "secret\n")
    #expect(helper.export == .init(source: export, port: 50000))
    #expect(helper.status(timeout: 5)?.synced == true)
}

@Test func localFirstRefusesAHelperThatDidNotStart() {
    for body in ["exit 1", "echo '{\"source\":\"192.168.1.2:/x\",\"port\":50000}'; sleep 5", "exec sleep 5"] {
        #expect(throws: LocalFirstHelper.Failure.start) { try launch(body, timeout: 0.5) }
    }
}

@Test func localFirstNeverPairsALateAnswerWithANewQuestion() throws {
    let (helper, _) = try launch("up; read c; sleep 1; say synced 1 1 0; read c; say syncing 9 1 8; read c")
    #expect(helper.status(timeout: 0.2) == nil)
    #expect(helper.status(timeout: 5) == LocalSyncStatus(state: "syncing", savedOnMac: 9, syncedToServer: 1, pending: 8))
}

@Test func localFirstFinishWaitsForTheHelperAndNeverKillsIt() throws {
    let (helper, folder) = try launch("trap 'touch \"${0%/*}/asked\"' TERM; up; while [ ! -e \"${0%/*}/gone\" ]; do sleep 0.05; done; exit 0")
    #expect(throws: LocalFirstHelper.Failure.stillMounted) { try helper.finish(timeout: 0.5) }
    #expect(helper.process.isRunning && FileManager.default.fileExists(atPath: folder.path + "/asked"))
    try Data().write(to: folder.appendingPathComponent("gone"))
    try helper.finish(timeout: 5)
    let (failed, _) = try launch("up; exit 3")
    #expect(throws: LocalFirstHelper.Failure.invalid) { try failed.finish(timeout: 5) }
}

@Test func recoveryReportsWhatIsLeftAndOnlyBelievesACleanExit() throws {
    let folder = FileManager.default.temporaryDirectory.appendingPathComponent("volumi-lf-" + UUID().uuidString)
    try FileManager.default.createDirectory(at: folder, withIntermediateDirectories: false)
    func recover(_ body: String, timeout: TimeInterval = 5) throws -> LocalSyncStatus {
        let script = folder.appendingPathComponent(UUID().uuidString)
        try Data("#!/bin/sh\necho \"$@\" > '\(folder.path)/arguments'\nread token\n\(body)\n".utf8).write(to: script)
        try FileManager.default.setAttributes([.posixPermissions: 0o700], ofItemAtPath: script.path)
        return try LocalFirstHelper.recover(executable: script, endpoint: "http://127.0.0.1:1", workspace: "w",
                                            journal: "/j", token: "secret", timeout: timeout)
    }
    func say(_ state: String, _ synced: Int, _ pending: Int) -> String {
        "echo '{\"state\":\"\(state)\",\"savedOnMac\":9,\"syncedToServer\":\(synced),\"pending\":\(pending)}'"
    }
    #expect(try recover(say("synced", 9, 0) + "; exit 0").synced)
    let arguments = try String(contentsOf: folder.appendingPathComponent("arguments"), encoding: .utf8)
    #expect(arguments.hasPrefix("--local-first --recover-only ") && !arguments.contains("secret") && !arguments.contains("--release"))
    let left = try recover(say("offline", 4, 5) + "; exit 1")
    #expect(!left.synced && left.pending == 5)
    for body in [say("synced", 9, 0) + "; exit 1", say("offline", 4, 5) + "; exit 0", "exit 1", "echo no; exit 0"] {
        #expect(throws: LocalFirstHelper.Failure.invalid) { try recover(body) }
    }
    #expect(throws: LocalFirstHelper.Failure.invalid) { try recover("exec sleep 5", timeout: 0.3) }
}

@Test func givingUpNeedsTheHelpersAnswer() throws {
    let (helper, _) = try launch(#"up; read c; [ "$c" = abandon ] && echo '{"abandoned":true}'; read c; say offline 9 1 8; read c"#)
    try helper.abandon(timeout: 5)
    #expect(helper.status(timeout: 5)?.pending == 8)
    let (silent, _) = try launch("up; read c; exit 3")
    #expect(throws: LocalFirstHelper.Failure.invalid) { try silent.abandon(timeout: 5) }
}

@Test func onlyVerifiedServerCopiesAreCalledSynced() {
    let done = LocalSyncStatus(state: "synced", savedOnMac: 7, syncedToServer: 7, pending: 0)
    #expect(done.summary.contains("synced to the server") && !done.needsAttention)
    for (state, attention) in [("synced", true), ("syncing", false), ("offline", true), ("blocked", true), ("full", true), ("recovering", true), ("new", true)] {
        let s = LocalSyncStatus(state: state, savedOnMac: 9, syncedToServer: 7, pending: 2)
        #expect(!s.synced && !s.summary.contains("synced to") && s.needsAttention == attention)
    }
    #expect(LocalSyncStatus(state: "syncing", savedOnMac: 7, syncedToServer: 7, pending: 0).summary.hasPrefix("Saving changes"))
    let stopped = LocalSyncStatus(state: "blocked", savedOnMac: 0, syncedToServer: 0, pending: 0)
    #expect(stopped.summary.contains("may be on this Mac only") && stopped.needsAttention)
    #expect(!LocalFirstHelper.allowed(development: false, disposable: true))
    #expect(!LocalFirstHelper.allowed(development: true, disposable: false))
}

@Test func mountPointComesFromTheExactExport() {
    let table = "other:/x on /a (nfs)\n\(export) on /private/my (old) drive (nfs, nodev)\n"
    #expect(LocalFirstHelper.mountPoint(of: export, in: table) == "/private/my (old) drive")
    #expect(LocalFirstHelper.mountPoint(of: String(export.dropLast()), in: table) == nil)
    #expect(LocalFirstHelper.mountPoint(of: export, in: table + table) == nil)
}
