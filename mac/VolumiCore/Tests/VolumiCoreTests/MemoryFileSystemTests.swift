import Foundation
import Testing
@testable import VolumiCore

@Test func preservesFileAfterRejectedWrite() throws {
    var core = MemoryFileSystem(fileLimit: 8)
    let file = try core.createFile(Data("write.bin".utf8), in: MemoryFileSystem.root, mode: 0o640)
    try core.write(file, at: 0, bytes: Data([1, 2, 3]))
    #expect(throws: FileSystemError.fileTooLarge) {
        try core.write(file, at: 8, bytes: Data([9]))
    }
    #expect(try core.read(file) == Data([1, 2, 3]))
    #expect(try core.attributes(of: file).mode == 0o640)
}

@Test func keepsSymlinkTargetsOpaque() throws {
    var core = MemoryFileSystem()
    let name = Data("opaque".utf8)
    let target = Data("../synthetic-target".utf8)
    let link = try core.createSymbolicLink(name, in: MemoryFileSystem.root, target: target)
    #expect(try core.lookup(name, in: MemoryFileSystem.root) == link)
    #expect(try core.attributes(of: link).kind == .symbolicLink)
    #expect(try core.readSymbolicLink(link) == target)
}


@Test func preservesIdentityAcrossRenameAndPreventsDirectoryCycles() throws {
    var core = MemoryFileSystem()
    let root = MemoryFileSystem.root
    let directoryName = Data("directory".utf8)
    let fileName = Data("file".utf8)
    let folder = try core.createDirectory(directoryName, in: root, mode: 0o755)
    let file = try core.createFile(fileName, in: root, mode: 0o600)
    try core.rename(fileName, in: root, to: fileName, in: folder)
    #expect(try core.lookup(fileName, in: folder) == file)
    #expect(throws: FileSystemError.directoryCycle) {
        try core.rename(directoryName, in: root, to: directoryName, in: folder)
    }
    #expect(throws: FileSystemError.directoryNotEmpty) {
        try core.unlink(directoryName, in: root)
    }
    try core.setMode(0o640, of: file)
    #expect(try core.attributes(of: file).mode == 0o640)
    try core.unlink(fileName, in: folder)
    #expect(throws: FileSystemError.missingItem) { try core.attributes(of: file) }
}

@Test func restoresExistingInodesAndNextIdentifier() throws {
    var core = MemoryFileSystem()
    let root = MemoryFileSystem.root
    let name = Data("persisted".utf8)
    try core.restoreRootFile(name, id: 9, bytes: Data([1, 2, 3]), mode: 0o640)
    try core.restoreRootSymbolicLink(Data("link".utf8), id: 7, target: name, mode: 0o777)
    try core.restoreNextID(30)
    #expect(try core.lookup(name, in: root) == 9)
    #expect(try core.readSymbolicLink(7) == name)
    #expect(throws: FileSystemError.invalidSnapshot) {
        try core.restoreRootFile(Data("duplicate-id".utf8), id: 9, bytes: Data(), mode: 0o600)
    }
    let next = try core.createFile(Data("new".utf8), in: root, mode: 0o600)
    #expect(next == 30)
}

@Test func replacesRenameDestinationWithoutChangingSourceIdentity() throws {
    var core = MemoryFileSystem()
    let root = MemoryFileSystem.root
    let old = Data("old".utf8)
    let new = Data("new".utf8)
    let source = try core.createFile(old, in: root, mode: 0o600)
    let replaced = try core.createFile(new, in: root, mode: 0o640)
    try core.write(source, at: 0, bytes: Data([1, 2]))
    try core.rename(old, in: root, to: new, in: root, replacing: true)
    #expect(try core.lookup(new, in: root) == source)
    #expect(try core.read(source) == Data([1, 2]))
    #expect(throws: FileSystemError.missingItem) { try core.read(replaced) }
}

@Test func renameFailuresLeaveFilesAndDirectoriesIntact() throws {
    var core = MemoryFileSystem()
    let root = MemoryFileSystem.root
    let fileName = Data("plain".utf8)
    let sourceName = Data("source-directory".utf8)
    let destinationName = Data("destination-directory".utf8)
    let entryName = Data("child".utf8)
    let file = try core.createFile(fileName, in: root, mode: 0o640)
    let source = try core.createDirectory(sourceName, in: root, mode: 0o700)
    let destination = try core.createDirectory(destinationName, in: root, mode: 0o700)
    let entry = try core.createFile(entryName, in: destination, mode: 0o600)
    let fileContents = Data("plain bytes".utf8)
    let entryContents = Data("child bytes".utf8)
    try core.write(file, at: 0, bytes: fileContents)
    try core.write(entry, at: 0, bytes: entryContents)

    #expect(throws: FileSystemError.isDirectory) {
        try core.rename(fileName, in: root, to: destinationName, in: root, replacing: true)
    }
    #expect(throws: FileSystemError.notDirectory) {
        try core.rename(sourceName, in: root, to: fileName, in: root, replacing: true)
    }
    #expect(throws: FileSystemError.directoryNotEmpty) {
        try core.rename(sourceName, in: root, to: destinationName, in: root, replacing: true)
    }
    #expect(try core.lookup(fileName, in: root) == file)
    #expect(try core.lookup(sourceName, in: root) == source)
    #expect(try core.lookup(destinationName, in: root) == destination)
    #expect(try core.children(of: source).isEmpty)
    #expect(try core.children(of: destination) == [entryName: entry])
    #expect(try core.read(file) == fileContents)
    #expect(try core.read(entry) == entryContents)
}
