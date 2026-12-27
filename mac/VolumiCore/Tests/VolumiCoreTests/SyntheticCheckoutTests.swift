import Darwin
import Foundation
import Testing
@testable import VolumiCore

private func withCheckoutDirectory(_ run: (URL, Int32) throws -> Void) throws {
    let temporary = try #require(realpath(NSTemporaryDirectory(), nil))
    defer { free(temporary) }
    let root = URL(fileURLWithPath: String(cString: temporary), isDirectory: true)
        .appendingPathComponent("volumi-addition-\(UUID().uuidString)")
    try #require(mkdir(root.path, 0o700) == 0)
    defer { try? FileManager.default.removeItem(at: root) }
    let fd = open(root.path, O_RDONLY | O_DIRECTORY | O_NOFOLLOW_ANY | O_CLOEXEC)
    try #require(fd >= 0)
    defer { close(fd) }
    try run(root, fd)
}

@Test func checkoutPlansOnlyExplicitAdditionsInParentOrder() throws {
    try withCheckoutDirectory { root, fd in
        try #require(mkdirat(fd, "src", 0o700) == 0)
        let plan = try SyntheticCheckout.AdditionPlan(rootFD: fd, prefix: "/project/", existing: ["src"])
        try #require(mkdirat(fd, "src/new", 0o700) == 0)
        let value = Data([1, 0, 255])
        let file = root.appendingPathComponent("src/new/sample")
        try value.write(to: file, options: .withoutOverwriting)
        try #require(chmod(file.path, 0o750) == 0)
        try Data().write(to: root.appendingPathComponent("ignored"), options: .withoutOverwriting)
        let operations = try plan.operations(rootFD: fd, paths: ["src/new/sample", "src/new"])
        #expect(operations.map(\.kind) == ["mkdir", "create"])
        #expect(operations.map(\.path) == ["/project/src/new", "/project/src/new/sample"])
        #expect(operations.map(\.mode) == [0o700, 0o750])
        #expect(operations.last?.data == value)
        #expect(try plan.operations(rootFD: fd, paths: []).isEmpty)
        #expect(throws: SyntheticCheckout.Failure.unsafePath) {
            _ = try plan.operations(rootFD: fd, paths: ["src/new/sample"])
        }
        #expect(throws: SyntheticCheckout.Failure.limitExceeded) {
            _ = try plan.operations(rootFD: fd, paths: ["src/new", "src/new/sample"], usedBytes: (512 << 10) - 2)
        }
        #expect(throws: SyntheticCheckout.Failure.limitExceeded) {
            _ = try plan.operations(rootFD: fd, paths: ["src/new"], usedOperations: 64)
        }
    }
}

@Test func checkoutRejectsEscapesLinksModesAndDuplicatePaths() throws {
    try withCheckoutDirectory { root, fd in
        let plan = try SyntheticCheckout.AdditionPlan(rootFD: fd, prefix: "/", existing: [])
        let file = root.appendingPathComponent("file")
        try Data([42]).write(to: file, options: .withoutOverwriting)
        try #require(chmod(file.path, 0o600) == 0)
        for path in ["", "/", "../file", "dir/../file", "dir//file", "/file", "file/", "file\0suffix", "."] {
            #expect(throws: SyntheticCheckout.Failure.unsafePath) {
                _ = try plan.operations(rootFD: fd, paths: [path])
            }
        }
        #expect(throws: SyntheticCheckout.Failure.unsafePath) {
            _ = try plan.operations(rootFD: fd, paths: ["file", "file"])
        }
        try #require(symlinkat("file", fd, "alias") == 0)
        try #require(mkfifoat(fd, "pipe", 0o600) == 0)
        for path in ["alias", "pipe"] {
            #expect(throws: SyntheticCheckout.Failure.unsupportedEntry) {
                _ = try plan.operations(rootFD: fd, paths: [path])
            }
        }
        try #require(chmod(file.path, 0o666) == 0)
        #expect(throws: SyntheticCheckout.Failure.unsupportedEntry) {
            _ = try plan.operations(rootFD: fd, paths: ["file"])
        }
        try #require(chmod(file.path, 0o600) == 0)
        try #require(linkat(fd, "file", fd, "another", 0) == 0)
        #expect(throws: SyntheticCheckout.Failure.unsupportedEntry) {
            _ = try plan.operations(rootFD: fd, paths: ["another"])
        }
        #expect(try Data(contentsOf: file) == Data([42]))
    }
}

@Test func checkoutRejectsReplacedTrackedDirectoriesAndOriginalNames() throws {
    try withCheckoutDirectory { _, fd in
        try #require(mkdirat(fd, "original", 0o700) == 0)
        let plan = try SyntheticCheckout.AdditionPlan(rootFD: fd, prefix: "/", existing: ["original"])
        #expect(throws: SyntheticCheckout.Failure.unsafePath) {
            _ = try plan.operations(rootFD: fd, paths: ["original"])
        }
        try #require(renameat(fd, "original", fd, "retained") == 0)
        try #require(mkdirat(fd, "original", 0o700) == 0)
        try #require(mkdirat(fd, "original/new", 0o700) == 0)
        #expect(throws: SyntheticCheckout.Failure.changedIdentity) {
            _ = try plan.operations(rootFD: fd, paths: ["original/new"])
        }
    }
}
