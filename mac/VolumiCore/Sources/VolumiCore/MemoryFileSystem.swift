import Foundation

public enum FileSystemError: Error, Equatable {
    case invalidName, missingItem, notDirectory, notFile, notSymbolicLink
    case alreadyExists, fileTooLarge, directoryNotEmpty, directoryCycle, invalidSnapshot, isDirectory
}

/// An in-memory inode store. The caller serializes mutations and enforces access.
public struct MemoryFileSystem: Sendable {
    public typealias InodeID = UInt64

    public enum Kind: Sendable, Equatable {
        case directory, file, symbolicLink
    }

    public struct Attributes: Sendable, Equatable {
        public let kind: Kind
        public let mode: UInt16
        public let size: Int
    }

    private enum Payload: Sendable {
        case directory([Data: InodeID])
        case file(Data)
        case symbolicLink(Data)

        var kind: Kind {
            switch self {
            case .directory: .directory
            case .file: .file
            case .symbolicLink: .symbolicLink
            }
        }

        var size: Int {
            switch self {
            case .directory: 0
            case let .file(bytes), let .symbolicLink(bytes): bytes.count
            }
        }
    }

    private struct Inode: Sendable {
        var mode: UInt16
        var parent: InodeID?
        var payload: Payload
    }

    public static let root: InodeID = 2
    private var nodes: [InodeID: Inode] = [root: Inode(mode: 0o700, parent: nil, payload: .directory([:]))]
    public private(set) var nextID: InodeID = 3
    private let fileLimit: Int

    public init(fileLimit: Int = 1024 * 1024) {
        self.fileLimit = max(0, fileLimit)
    }

    public func attributes(of item: InodeID) throws -> Attributes {
        guard let inode = nodes[item] else { throw FileSystemError.missingItem }
        return Attributes(kind: inode.payload.kind, mode: inode.mode, size: inode.payload.size)
    }

    public func lookup(_ name: Data, in directory: InodeID) throws -> InodeID {
        try Self.validate(name)
        guard let id = try children(of: directory)[name] else { throw FileSystemError.missingItem }
        return id
    }

    public func children(of directory: InodeID) throws -> [Data: InodeID] {
        guard let inode = nodes[directory] else { throw FileSystemError.missingItem }
        guard case let .directory(entries) = inode.payload else { throw FileSystemError.notDirectory }
        return entries
    }

    public mutating func createFile(_ name: Data, in directory: InodeID, mode: UInt16) throws -> InodeID {
        try insert(.file(Data()), name: name, in: directory, mode: mode)
    }

    public mutating func createDirectory(_ name: Data, in directory: InodeID, mode: UInt16) throws -> InodeID {
        try insert(.directory([:]), name: name, in: directory, mode: mode)
    }

    public mutating func createSymbolicLink(_ name: Data, in directory: InodeID, target: Data) throws -> InodeID {
        guard !target.isEmpty, !target.contains(0), target.count <= 1024 else {
            throw FileSystemError.invalidName
        }
        return try insert(.symbolicLink(target), name: name, in: directory, mode: 0o777)
    }

    public func readSymbolicLink(_ item: InodeID) throws -> Data {
        guard let inode = nodes[item] else { throw FileSystemError.missingItem }
        guard case let .symbolicLink(target) = inode.payload else { throw FileSystemError.notSymbolicLink }
        return target
    }

    public func read(_ item: InodeID) throws -> Data {
        guard let inode = nodes[item] else { throw FileSystemError.missingItem }
        guard case let .file(bytes) = inode.payload else { throw FileSystemError.notFile }
        return bytes
    }

    public mutating func write(_ item: InodeID, at offset: Int, bytes: Data) throws {
        let updated = try Self.applyingWrite(bytes, at: offset, to: read(item), limit: fileLimit)
        nodes[item]?.payload = .file(updated)
    }

    public static func applyingWrite(_ bytes: Data, at offset: Int, to contents: Data, limit: Int) throws -> Data {
        guard offset >= 0, offset <= limit, bytes.count <= limit - offset else {
            throw FileSystemError.fileTooLarge
        }
        guard !bytes.isEmpty else { return contents }
        var file = contents
        let end = offset + bytes.count
        if end > file.count {
            file.append(Data(count: end - file.count))
        }
        file.replaceSubrange(offset..<end, with: bytes)
        return file
    }

    public mutating func resize(_ item: InodeID, to size: Int) throws {
        var file = try read(item)
        guard size >= 0, size <= fileLimit else { throw FileSystemError.fileTooLarge }
        if size < file.count {
            file.removeLast(file.count - size)
        } else if size > file.count {
            file.append(Data(count: size - file.count))
        }
        nodes[item]?.payload = .file(file)
    }

    /// Restores a flat adapter fixture with the original inode number.
    public mutating func restoreRootFile(_ name: Data, id: InodeID, bytes: Data, mode: UInt16) throws {
        guard bytes.count <= fileLimit else { throw FileSystemError.invalidSnapshot }
        try restoreRootEntry(name, id: id, payload: .file(bytes), mode: mode)
    }

    public mutating func restoreRootSymbolicLink(_ name: Data, id: InodeID,
                                                 target: Data, mode: UInt16) throws {
        guard !target.isEmpty, !target.contains(0), target.count <= 1024 else {
            throw FileSystemError.invalidSnapshot
        }
        try restoreRootEntry(name, id: id, payload: .symbolicLink(target), mode: mode)
    }

    private mutating func restoreRootEntry(_ name: Data, id: InodeID,
                                           payload: Payload, mode: UInt16) throws {
        try Self.validate(name)
        var entries = try children(of: Self.root)
        guard id >= 3, id < UInt64.max, nodes[id] == nil, entries[name] == nil else {
            throw FileSystemError.invalidSnapshot
        }
        entries[name] = id
        nodes[Self.root]?.payload = .directory(entries)
        nodes[id] = Inode(mode: mode & 0o777, parent: Self.root, payload: payload)
        nextID = max(nextID, id + 1)
    }

    public mutating func restoreNextID(_ id: InodeID) throws {
        guard id >= nextID, id < UInt64.max else { throw FileSystemError.invalidSnapshot }
        nextID = id
    }

    public mutating func setMode(_ mode: UInt16, of item: InodeID) throws {
        guard nodes[item] != nil else { throw FileSystemError.missingItem }
        nodes[item]?.mode = mode & 0o777
    }

    public mutating func unlink(_ name: Data, in directory: InodeID) throws {
        let id = try lookup(name, in: directory)
        if case let .directory(entries) = nodes[id]?.payload, !entries.isEmpty {
            throw FileSystemError.directoryNotEmpty
        }
        var entries = try children(of: directory)
        entries.removeValue(forKey: name)
        nodes[directory]?.payload = .directory(entries)
        nodes.removeValue(forKey: id)
    }

    /// Moves an entry, optionally replacing a compatible destination.
    public mutating func rename(_ source: Data, in sourceDirectory: InodeID,
                                to destination: Data, in destinationDirectory: InodeID, replacing: Bool = false) throws {
        try Self.validate(destination)
        let id = try lookup(source, in: sourceDirectory)
        if sourceDirectory == destinationDirectory, source == destination { return }
        var targetEntries = try children(of: destinationDirectory)
        let replaced = targetEntries[destination]
        if let replaced {
            guard replacing else { throw FileSystemError.alreadyExists }
            let sourceIsDirectory = nodes[id]?.payload.kind == .directory
            let targetIsDirectory = nodes[replaced]?.payload.kind == .directory
            if sourceIsDirectory && !targetIsDirectory { throw FileSystemError.notDirectory }
            if !sourceIsDirectory && targetIsDirectory { throw FileSystemError.isDirectory }
            if case let .directory(entries) = nodes[replaced]?.payload, !entries.isEmpty {
                throw FileSystemError.directoryNotEmpty
            }
        }
        var ancestor: InodeID? = destinationDirectory
        while let current = ancestor {
            guard current != id else { throw FileSystemError.directoryCycle }
            ancestor = nodes[current]?.parent
        }
        if sourceDirectory == destinationDirectory {
            targetEntries.removeValue(forKey: source)
        } else {
            var oldEntries = try children(of: sourceDirectory)
            oldEntries.removeValue(forKey: source)
            nodes[sourceDirectory]?.payload = .directory(oldEntries)
        }
        targetEntries[destination] = id
        nodes[destinationDirectory]?.payload = .directory(targetEntries)
        nodes[id]?.parent = destinationDirectory
        if let replaced { nodes.removeValue(forKey: replaced) }
    }

    private mutating func insert(_ payload: Payload, name: Data, in directory: InodeID, mode: UInt16) throws -> InodeID {
        try Self.validate(name)
        var entries = try children(of: directory)
        guard entries[name] == nil else { throw FileSystemError.alreadyExists }
        let id = nextID
        nextID += 1
        nodes[id] = Inode(mode: mode & 0o777, parent: directory, payload: payload)
        entries[name] = id
        nodes[directory]?.payload = .directory(entries)
        return id
    }

    private static func validate(_ name: Data) throws {
        guard !name.isEmpty, name.count <= 255, !name.contains(0), !name.contains(47),
              name != Data([46]), name != Data([46, 46]) else {
            throw FileSystemError.invalidName
        }
    }
}
