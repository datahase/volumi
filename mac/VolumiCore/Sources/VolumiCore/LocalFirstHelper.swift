import Darwin
import Foundation

/// What a local-first mount can promise. savedOnMac survives a helper crash.
/// Only syncedToServer has a verified server receipt.
public struct LocalSyncStatus: Decodable, Sendable, Equatable {
    public let state: String
    public let savedOnMac, syncedToServer: UInt64
    public let pending: Int

    public var synced: Bool { state == "synced" && pending == 0 && savedOnMac == syncedToServer }
    public var needsAttention: Bool { !synced && state != "syncing" }
    /// Never says "synced" for data that is only on this Mac.
    public var summary: String {
        let waiting = pending == 1 ? "1 change is" : "\(pending) changes are"
        switch state {
        case "synced" where synced: return "All saved changes are synced to the server."
        case "syncing" where pending == 0: return "Saving changes on this Mac. They are not on the server yet."
        case "synced", "syncing": return "Saved on this Mac. \(waiting) still syncing to the server."
        case "offline": return pending == 0 ? "Server offline. New changes are saved on this Mac only."
            : "Server offline. \(waiting) saved on this Mac only."
        case "full": return "Server storage is full. \(waiting) saved on this Mac only. Free space on the server."
        case "blocked" where pending == 0: return "Sync stopped. Changes may be on this Mac only. Do not delete this drive's local data."
        case "blocked": return "Sync stopped. \(waiting) saved on this Mac only. Do not delete this drive's local data."
        case "recovering": return "The drive is recovering. Keep Volumi open and wait."
        default: return "Sync status unknown. Changes may be on this Mac only."
        }
    }
}

/// Starts and ends the supervised helper of one local-first mount. It never
/// kills the helper, because macOS then waits forever for a dead mount.
/// Not thread-safe. The owner is an actor.
public final class LocalFirstHelper {
    public struct Export: Decodable, Sendable, Equatable { public let source: String; public let port: UInt16 }
    public enum Failure: Error, Equatable { case start, stillMounted, invalid }

    /// Both must hold until recovery has passed on a real mount.
    public static func allowed(development: Bool, disposable: Bool) -> Bool { development && disposable }

    public let process: Process
    public let export: Export
    private let input: FileHandle
    private let output: FileHandle
    private var buffer = Data()
    private var late = 0 // answers still to come from requests that timed out

    /// resuming continues a mount that outlived every helper.
    public init(executable: URL, endpoint: String, workspace: String, journal: String, token: String,
                resuming: Bool = false, timeout: TimeInterval = 35) throws {
        let child = Process()
        child.executableURL = executable
        child.arguments = ["--local-first", "--supervise", "--control", "--server", endpoint, "--workspace", workspace,
                           "--journal", journal, "--parent-pid", String(getpid())] + (resuming ? ["--resume-mount"] : [])
        let stdin = Pipe(), stdout = Pipe()
        child.standardInput = stdin
        child.standardOutput = stdout
        child.standardError = FileHandle.nullDevice
        input = stdin.fileHandleForWriting
        output = stdout.fileHandleForReading
        process = child
        guard fcntl(input.fileDescriptor, F_SETNOSIGPIPE, 1) == 0 else { throw Failure.start }
        try child.run()
        guard (try? input.write(contentsOf: Data((token + "\n").utf8))) != nil,
              let line = Self.line(output, &buffer, timeout),
              let started = try? JSONDecoder().decode(Export.self, from: line),
              started.port > 1023,
              started.source.range(of: #"\A127\.0\.0\.1:/[0-9a-f]{64}\z"#, options: .regularExpression) != nil else {
            // Nothing new is mounted, so ending it is safe. One that resumed a
            // mount defers this until the mount is gone.
            child.terminate()
            throw Failure.start
        }
        export = started
    }

    private static func line(_ file: FileHandle, _ buffer: inout Data, _ timeout: TimeInterval) -> Data? {
        let deadline = ProcessInfo.processInfo.systemUptime + timeout
        while true {
            if let end = buffer.firstIndex(of: 10) {
                let line = Data(buffer[buffer.startIndex..<end])
                buffer = Data(buffer[buffer.index(after: end)...])
                return line
            }
            var ready = pollfd(fd: file.fileDescriptor, events: Int16(POLLIN), revents: 0)
            let left = deadline - ProcessInfo.processInfo.systemUptime
            guard left > 0, buffer.count < 16384, poll(&ready, 1, Int32(left * 1000) + 1) == 1 else { return nil }
            let more = file.availableData
            guard !more.isEmpty else { return nil }
            buffer.append(more)
        }
    }

    /// Sends what an ended mount left in its journal. It deletes nothing, so it
    /// can be repeated. The helper gives up after 40 seconds and says what is left.
    public static func recover(executable: URL, endpoint: String, workspace: String, journal: String,
                               token: String, timeout: TimeInterval = 70) throws -> LocalSyncStatus {
        let child = Process()
        child.executableURL = executable
        child.arguments = ["--local-first", "--recover-only", "--server", endpoint, "--workspace", workspace,
                           "--journal", journal, "--parent-pid", String(getpid())]
        let stdin = Pipe(), stdout = Pipe()
        child.standardInput = stdin
        child.standardOutput = stdout
        child.standardError = FileHandle.nullDevice
        guard fcntl(stdin.fileHandleForWriting.fileDescriptor, F_SETNOSIGPIPE, 1) == 0 else { throw Failure.start }
        try child.run()
        try? stdin.fileHandleForWriting.write(contentsOf: Data((token + "\n").utf8))
        try? stdin.fileHandleForWriting.close()
        var buffer = Data()
        let line = Self.line(stdout.fileHandleForReading, &buffer, timeout)
        // Nothing is mounted, so ending it early is safe.
        if line == nil, child.isRunning { child.terminate() }
        child.waitUntilExit()
        guard let line, let status = try? JSONDecoder().decode(LocalSyncStatus.self, from: line),
              status.synced == (child.terminationReason == .exit && child.terminationStatus == 0) else { throw Failure.invalid }
        return status
    }

    /// Only on a person's request. Programs that still wait for the server get
    /// an error. Everything that was saved stays in the journal.
    public func abandon(timeout: TimeInterval = 10) throws {
        while late > 0 {
            guard Self.line(output, &buffer, timeout) != nil else { throw Failure.invalid }
            late -= 1
        }
        try input.write(contentsOf: Data("abandon\n".utf8))
        guard let answer = Self.line(output, &buffer, timeout) else { late += 1; throw Failure.invalid }
        guard try JSONDecoder().decode([String: Bool].self, from: answer) == ["abandoned": true] else { throw Failure.invalid }
    }

    /// nil means unknown, which must never be shown as synced.
    public func status(timeout: TimeInterval = 0.5) -> LocalSyncStatus? {
        guard process.isRunning else { return nil }
        while late > 0 {
            guard Self.line(output, &buffer, timeout) != nil else { return nil }
            late -= 1
        }
        guard (try? input.write(contentsOf: Data("sync-status\n".utf8))) != nil else { return nil }
        guard let answer = Self.line(output, &buffer, timeout) else { late += 1; return nil }
        return try? JSONDecoder().decode(LocalSyncStatus.self, from: answer)
    }

    /// Call after the unmount. The helper itself decides when the kernel is
    /// done with it, which can take 75 seconds. Safe to call again.
    public func finish(timeout: TimeInterval = 100) throws {
        if process.isRunning { process.terminate() }
        let deadline = ProcessInfo.processInfo.systemUptime + timeout
        while process.isRunning {
            guard ProcessInfo.processInfo.systemUptime < deadline else { throw Failure.stillMounted }
            Thread.sleep(forTimeInterval: 0.025)
        }
        guard process.terminationReason == .exit, process.terminationStatus == 0 else { throw Failure.invalid }
    }

    /// Where the system's mount list shows this export.
    public static func mountPoint(of source: String, in table: String) -> String? {
        let found = table.split(separator: "\n").filter { $0.hasPrefix(source + " on /") }
        guard found.count == 1, let end = found[0].range(of: " (", options: .backwards) else { return nil }
        return String(found[0].dropFirst(source.count + 4)[..<end.lowerBound])
    }
}
