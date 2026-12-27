import Darwin
import Foundation

/// A private, explicit working copy for a quiescent synthetic project. This
/// never mounts a filesystem. Newly created files and folders require opt-in.
public actor SyntheticCheckout {
    public enum Failure: Error, Sendable {
        case unsafePath, unsupportedEntry, limitExceeded, changedIdentity, changedDuringRead
        case alreadyPublished, invalidDigest, notAPFS
    }

    public nonisolated let root: URL
    public nonisolated let revision: UInt64

    private struct Identity: Equatable {
        let device: dev_t
        let inode: ino_t
        let birthSeconds: Int
        let birthNanos: Int

        init(_ info: stat) {
            device = info.st_dev
            inode = info.st_ino
            birthSeconds = info.st_birthtimespec.tv_sec
            birthNanos = info.st_birthtimespec.tv_nsec
        }
    }

    private struct Tracked {
        let remote: DriveEntry
        let local: Identity
        let relative: String
    }

    private let engine: VolumiSyncEngine
    private let rootID: Identity
    private let tracked: [Tracked]
    private let additions: AdditionPlan
    private var publishing = false
    private var published = false

    private init(root: URL, revision: UInt64, engine: VolumiSyncEngine, rootID: Identity,
                 tracked: [Tracked], additions: AdditionPlan) {
        self.root = root
        self.revision = revision
        self.engine = engine
        self.rootID = rootID
        self.tracked = tracked
        self.additions = additions
    }

    private static func posix() -> POSIXError {
        POSIXError(POSIXErrorCode(rawValue: errno) ?? .EIO)
    }

    private static func metadata(_ fd: Int32) throws -> stat {
        var info = stat()
        guard fstat(fd, &info) == 0 else { throw posix() }
        return info
    }

    private static func directory(_ path: String) throws -> FileHandle {
        let fd = open(path, O_RDONLY | O_DIRECTORY | O_NOFOLLOW_ANY | O_CLOEXEC)
        guard fd >= 0 else { throw posix() }
        return FileHandle(fileDescriptor: fd, closeOnDealloc: true)
    }

    private static func validate(_ name: String) throws {
        guard !name.isEmpty, name != ".", name != "..", !name.utf8.contains(47),
              !name.utf8.contains(0), name.utf8.count <= 255 else { throw Failure.unsafePath }
    }

    // mkdirat, symlinkat and linkat lack O_NOFOLLOW_ANY. Pass only a leaf
    // name to those calls and pin each enclosing directory independently.
    private static func location(_ relative: String, under rootFD: Int32) throws -> (FileHandle, String) {
        let components = relative.utf8.split(separator: 47, omittingEmptySubsequences: false)
        guard let last = components.last else { throw Failure.unsafePath }
        let leaf = String(decoding: last, as: UTF8.self)
        try validate(leaf)
        let parent = components.count == 1 ? "." : String(decoding: relative.utf8.dropLast(last.count + 1), as: UTF8.self)
        let fd = openat(rootFD, parent, O_RDONLY | O_DIRECTORY | O_NOFOLLOW_ANY | O_CLOEXEC)
        guard fd >= 0 else { throw posix() }
        return (FileHandle(fileDescriptor: fd, closeOnDealloc: true), leaf)
    }

    private static func applyMetadata(_ entry: DriveEntry, fd: Int32) throws {
        for (key, data) in entry.xattrs ?? [:] {
            guard key.hasPrefix("user."), key.utf8.count <= 127, !key.utf8.contains(0),
                  data.count <= 65536 else { throw Failure.unsupportedEntry }
            let result = data.withUnsafeBytes { bytes in
                fsetxattr(fd, key, bytes.baseAddress, bytes.count, 0, XATTR_CREATE)
            }
            guard result == 0 else { throw posix() }
        }
        guard fchmod(fd, mode_t(entry.mode & 0o777)) == 0 else { throw posix() }
    }

    /// The caller supplies a trusted, canonical, owner-only directory.
    /// A failed checkout leaves its newly allocated directory intact.
    public static func create(engine: VolumiSyncEngine, parent: URL,
                              remotePath: String = "/") async throws -> SyntheticCheckout {
        guard parent.isFileURL, remotePath.hasPrefix("/"), !remotePath.utf8.contains(0) else {
            throw Failure.unsafePath
        }
        if remotePath != "/" {
            for name in remotePath.dropFirst().split(separator: "/", omittingEmptySubsequences: false) {
                try validate(String(name))
            }
        }
        let parentHandle = try directory(parent.path)
        defer { try? parentHandle.close() }
        let info = try metadata(parentHandle.fileDescriptor)
        guard info.st_uid == getuid(), info.st_mode & 0o077 == 0 else { throw Failure.unsafePath }
        var fs = statfs()
        guard fstatfs(parentHandle.fileDescriptor, &fs) == 0 else { throw posix() }
        let isAPFS = withUnsafeBytes(of: fs.f_fstypename) { $0.starts(with: "apfs\0".utf8) }
        guard isAPFS else { throw Failure.notAPFS }
        guard try await engine.pending().isEmpty else { throw DriveError.pending }
        let revision = try await engine.client.status().revision
        let prefix = remotePath == "/" ? "/" : remotePath + "/"
        var queue = [remotePath]
        var entries: [(String, DriveEntry)] = []
        var paths = Set<String>()
        var bytes: UInt64 = 0
        var seen = Set<UInt64>()
        while let folder = queue.popLast() {
            let page = try await engine.client.list(folder)
            guard page.revision == revision else { throw DriveError.server("ESTALE") }
            let expectedPrefix = folder == "/" ? "/" : folder + "/"
            for listed in page.entries {
                guard entries.count < 256 else { throw Failure.limitExceeded }
                // The list omits attributes to avoid copying large values for every alias.
                let entry = try await engine.client.stat(listed.path)
                guard entry.path.utf8.elementsEqual(listed.path.utf8), entry.inode == listed.inode,
                      entry.version == listed.version else { throw DriveError.server("ESTALE") }
                guard entries.count < 256, entry.path.utf8.starts(with: expectedPrefix.utf8),
                      entry.path.utf8.count < 768, entry.inode >= 2 else { throw Failure.limitExceeded }
                let name = String(decoding: entry.path.utf8.dropFirst(expectedPrefix.utf8.count), as: UTF8.self)
                try validate(name)
                let relative = String(decoding: entry.path.utf8.dropFirst(prefix.utf8.count), as: UTF8.self)
                guard paths.insert(relative).inserted else { throw Failure.unsafePath }
                switch entry.kind {
                case "dir":
                    guard entry.mode & 0o500 == 0o500 else { throw Failure.unsupportedEntry }
                    queue.append(entry.path)
                case "file":
                    guard let size = entry.size, size <= 4 << 20, entry.mode & 0o400 != 0 else {
                        throw Failure.unsupportedEntry
                    }
                    if seen.insert(entry.inode).inserted { bytes += size }
                case "symlink":
                    guard let target = entry.target, !target.hasPrefix("/"),
                          entry.xattrs?.isEmpty != false else { throw Failure.unsafePath }
                    // Only direct descendants of the containing directory. Check
                    // every component against the manifest before creating links.
                    for component in target.utf8.split(separator: 47, omittingEmptySubsequences: false) {
                        try validate(String(decoding: component, as: UTF8.self))
                    }
                default: throw Failure.unsupportedEntry
                }
                bytes += UInt64((entry.xattrs ?? [:]).values.reduce(0) { $0 + $1.count })
                guard bytes <= 32 << 20 else { throw Failure.limitExceeded }
                entries.append((relative, entry))
            }
        }

        // Leave the same 10 GiB minimum as the synthetic client, including
        // room for a separate cache copy and small-file allocation overhead.
        guard UInt64(fs.f_bavail) * UInt64(fs.f_bsize) >= (10 << 30) + 2 * bytes + (8 << 20) else {
            throw Failure.limitExceeded
        }
        let name = "Volumi-Checkout-" + UUID().uuidString
        guard mkdirat(parentHandle.fileDescriptor, name, 0o700) == 0 else { throw posix() }
        let root = parent.appendingPathComponent(name, isDirectory: true)
        let handle = try directory(root.path)
        defer { try? handle.close() }
        let rootFD = handle.fileDescriptor
        let rootID = try Identity(metadata(rootFD))
        var tracked: [Tracked] = []
        var firstFiles: [UInt64: Tracked] = [:]
        var directories: [(String, DriveEntry)] = []
        for (relative, entry) in entries where entry.kind != "symlink" {
            if entry.kind == "dir" {
                let (destination, leaf) = try location(relative, under: rootFD)
                defer { try? destination.close() }
                guard mkdirat(destination.fileDescriptor, leaf, 0o700) == 0 else { throw posix() }
                directories.append((relative, entry))
                continue
            }
            if let first = firstFiles[entry.inode] {
                guard first.remote.version == entry.version, first.remote.hash == entry.hash,
                      first.remote.links == entry.links else { throw Failure.changedIdentity }
                let (source, original) = try location(first.relative, under: rootFD)
                defer { try? source.close() }
                let (destination, leaf) = try location(relative, under: rootFD)
                defer { try? destination.close() }
                guard linkat(source.fileDescriptor, original, destination.fileDescriptor, leaf, 0) == 0 else { throw posix() }
                tracked.append(Tracked(remote: entry, local: first.local, relative: relative))
                continue
            }
            let data = try await engine.read(entry, offset: 0, length: Int(entry.size ?? 0))
            guard LocalCacheJournal.sha256Hex(data) == entry.hash else { throw Failure.invalidDigest }
            let fd = openat(rootFD, relative, O_CREAT | O_EXCL | O_WRONLY | O_NOFOLLOW_ANY | O_CLOEXEC, 0o600)
            guard fd >= 0 else { throw posix() }
            let file = FileHandle(fileDescriptor: fd, closeOnDealloc: true)
            try file.write(contentsOf: data)
            try applyMetadata(entry, fd: fd)
            let item = Tracked(remote: entry, local: try Identity(metadata(fd)), relative: relative)
            try file.close()
            firstFiles[entry.inode] = item
            tracked.append(item)
        }

        let kinds = Dictionary(uniqueKeysWithValues: entries.map { ($0.0, $0.1.kind) })
        for (relative, entry) in entries where entry.kind == "symlink" {
            guard let target = entry.target else { throw Failure.unsafePath }
            let prefix = relative.utf8.lastIndex(of: 47).map { String(decoding: relative.utf8[...$0], as: UTF8.self) } ?? ""
            let destination = prefix + target
            guard kinds[destination] == "file" || kinds[destination] == "dir" else { throw Failure.unsafePath }
            let (parent, leaf) = try location(relative, under: rootFD)
            defer { try? parent.close() }
            guard symlinkat(target, parent.fileDescriptor, leaf) == 0 else { throw posix() }
        }
        for (relative, entry) in directories.reversed() {
            let fd = openat(rootFD, relative, O_RDONLY | O_DIRECTORY | O_NOFOLLOW_ANY | O_CLOEXEC)
            guard fd >= 0 else { throw posix() }
            defer { close(fd) }
            try applyMetadata(entry, fd: fd)
        }
        let additions = try AdditionPlan(rootFD: rootFD, prefix: prefix, existing: paths)
        guard try await engine.client.status().revision == revision else { throw DriveError.server("ESTALE") }
        return SyntheticCheckout(root: root, revision: revision, engine: engine, rootID: rootID,
                                 tracked: tracked, additions: additions)
    }

    /// Publish one bounded batch at the checkout revision. Added paths are
    /// ignored. Missing, replaced, or externally linked originals fail closed.
    public func publishChanges() async throws -> DriveReceipt? {
        try await publishChanges(adding: [])
    }

    /// Opt in to each relative path, including every new parent directory.
    /// File bytes and low permission bits are copied. No subtree is scanned.
    public func publishChanges(adding paths: [String]) async throws -> DriveReceipt? {
        guard !publishing else { throw DriveError.busy }
        guard !published else { throw Failure.alreadyPublished }
        publishing = true
        defer { publishing = false }
        let handle = try Self.directory(root.path)
        defer { try? handle.close() }
        guard try Identity(Self.metadata(handle.fileDescriptor)) == rootID else { throw Failure.changedIdentity }
        guard try await engine.client.status().revision == revision else { throw DriveError.server("ESTALE") }
        var processed = Set<UInt64>()
        var changes: [DriveOperation] = []
        var total = 0
        for item in tracked {
            let fd = openat(handle.fileDescriptor, item.relative, O_RDONLY | O_NOFOLLOW_ANY | O_NONBLOCK | O_CLOEXEC)
            guard fd >= 0 else { throw Failure.changedIdentity }
            let file = FileHandle(fileDescriptor: fd, closeOnDealloc: true)
            defer { try? file.close() }
            let info = try Self.metadata(fd)
            let expectedLinks = tracked.filter { $0.remote.inode == item.remote.inode }.count
            guard info.st_mode & S_IFMT == S_IFREG, Identity(info) == item.local,
                  info.st_nlink == expectedLinks, item.remote.links == UInt64(expectedLinks) else {
                throw Failure.changedIdentity
            }
            guard processed.insert(item.remote.inode).inserted else { continue }
            guard info.st_size <= 4 << 20 else { throw Failure.limitExceeded }
            let data = try file.read(upToCount: Int(info.st_size) + 1) ?? Data()
            let after = try Self.metadata(fd)
            guard data.count == info.st_size, after.st_size == info.st_size,
                  after.st_ctimespec.tv_sec == info.st_ctimespec.tv_sec,
                  after.st_ctimespec.tv_nsec == info.st_ctimespec.tv_nsec else { throw Failure.changedDuringRead }
            if LocalCacheJournal.sha256Hex(data) != item.remote.hash {
                total += data.count
                guard changes.count < 64, total <= 512 << 10 else { throw Failure.limitExceeded }
                changes.append(DriveOperation("replace", item.remote.path, data: data))
            }
        }
        if !paths.isEmpty {
            changes += try additions.operations(rootFD: handle.fileDescriptor, paths: paths,
                                                usedBytes: total, usedOperations: changes.count)
        }
        guard !changes.isEmpty else { return nil }
        let receipt = try await engine.apply(changes, at: revision)
        published = true
        return receipt
    }

    /// Captures all original names and identities, including empty directories
    /// and symlinks. An APFS alias cannot be treated as a newly created inode.
    struct AdditionPlan {
        private let prefix: String
        private let existing: [String: Identity]
        private let rootID: Identity

        init(rootFD: Int32, prefix: String, existing paths: Set<String>) throws {
            self.prefix = prefix
            rootID = try Identity(metadata(rootFD))
            var original: [String: Identity] = [:]
            for path in paths {
                original[path] = try Self.identity(path, rootFD: rootFD)
            }
            existing = original
        }

        private static func identity(_ path: String, rootFD: Int32) throws -> Identity {
            let (parent, leaf) = try location(path, under: rootFD)
            defer { try? parent.close() }
            var info = stat()
            guard fstatat(parent.fileDescriptor, leaf, &info, AT_SYMLINK_NOFOLLOW) == 0 else {
                throw Failure.changedIdentity
            }
            return Identity(info)
        }

        func operations(rootFD: Int32, paths: [String], usedBytes: Int = 0,
                        usedOperations: Int = 0) throws -> [DriveOperation] {
            guard paths.count <= 64 - usedOperations, paths.count + existing.count <= 256 else {
                throw Failure.limitExceeded
            }
            guard try Identity(metadata(rootFD)) == rootID else { throw Failure.changedIdentity }
            for (path, expected) in existing {
                guard try Self.identity(path, rootFD: rootFD) == expected else { throw Failure.changedIdentity }
            }
            var identities = existing
            var remaining = (512 << 10) - usedBytes
            var operations: [DriveOperation] = []
            // Every exact parent sorts before its children in UTF-8 byte order.
            for path in paths.sorted(by: { $0.utf8.lexicographicallyPrecedes($1.utf8) }) {
                guard !path.isEmpty, path.utf8.count + prefix.utf8.count < 768,
                      identities[path] == nil else { throw Failure.unsafePath }
                for part in path.utf8.split(separator: 47, omittingEmptySubsequences: false) {
                    try validate(String(decoding: part, as: UTF8.self))
                }
                let (parent, leaf) = try location(path, under: rootFD)
                defer { try? parent.close() }
                var expected = rootID
                if let slash = path.utf8.lastIndex(of: 47) {
                    let enclosing = String(decoding: path.utf8[..<slash], as: UTF8.self)
                    guard let known = identities[enclosing] else { throw Failure.unsafePath }
                    expected = known
                }
                guard try Identity(metadata(parent.fileDescriptor)) == expected else { throw Failure.unsafePath }
                var info = stat()
                guard fstatat(parent.fileDescriptor, leaf, &info, AT_SYMLINK_NOFOLLOW) == 0 else { throw posix() }
                let kind = info.st_mode & S_IFMT
                let isFolder = kind == S_IFDIR
                guard isFolder || (kind == S_IFREG && info.st_nlink == 1),
                      info.st_uid == getuid(), info.st_dev == rootID.device,
                      info.st_mode & 0o7022 == 0, info.st_mode & 0o400 != 0,
                      !isFolder || info.st_mode & 0o700 == 0o700 else { throw Failure.unsupportedEntry }
                let id = Identity(info)
                guard !identities.values.contains(id) else { throw Failure.changedIdentity }
                identities[path] = id
                let mode = UInt64(info.st_mode & 0o777)
                if isFolder {
                    operations.append(DriveOperation("mkdir", prefix + path, mode: mode))
                    continue
                }
                guard info.st_size >= 0, info.st_size <= remaining else { throw Failure.limitExceeded }
                let fd = openat(parent.fileDescriptor, leaf, O_RDONLY | O_NOFOLLOW_ANY | O_NONBLOCK | O_CLOEXEC)
                guard fd >= 0 else { throw posix() }
                let file = FileHandle(fileDescriptor: fd, closeOnDealloc: true)
                defer { try? file.close() }
                guard try Identity(metadata(fd)) == id else { throw Failure.changedIdentity }
                let data = try file.read(upToCount: Int(info.st_size) + 1) ?? Data()
                let after = try metadata(fd)
                guard data.count == info.st_size, after.st_size == info.st_size,
                      after.st_ctimespec.tv_sec == info.st_ctimespec.tv_sec,
                      after.st_ctimespec.tv_nsec == info.st_ctimespec.tv_nsec else { throw Failure.changedDuringRead }
                remaining -= data.count
                operations.append(DriveOperation("create", prefix + path, data: data, mode: mode))
            }
            return operations
        }
    }
}
