import XCTest
@testable import VolumiCore

final class MountedFolderTests: XCTestCase {
    func testFolder() throws {
        let fm = FileManager.default
        let canonical = try XCTUnwrap(realpath(fm.temporaryDirectory.path, nil))
        defer { free(canonical) }
        let root = String(cString: canonical) + "/" + "My Drive " + UUID().uuidString
        let nested = "/A folder/It's $5 & more"
        try fm.createDirectory(atPath: root + nested, withIntermediateDirectories: true)
        defer { try? fm.removeItem(atPath: root) }
        try fm.createSymbolicLink(atPath: root + "/link", withDestinationPath: root + nested)
        var fs = statfs()
        XCTAssertEqual(statfs(root, &fs), 0)
        let source = withUnsafeBytes(of: fs.f_mntfromname) { String(decoding: $0.prefix { $0 != 0 }, as: UTF8.self) }
        func path(_ dir: String) -> String? { MountedFolder.path(root: root, directory: dir, source: source) }
        XCTAssertEqual(path("/"), root)
        XCTAssertEqual(path(nested), root + nested)
        XCTAssertEqual(MountedFolder.command(root + nested), "cd '" + root + "/A folder/It'\\''s $5 & more'")
        for dir in ["", "../", "/..", "/./A folder", "//", "/missing", "/link", "/link/..", "/x\0y"] {
            XCTAssertNil(path(dir))
        }
        XCTAssertNil(MountedFolder.path(root: root, directory: "/", source: "detached"))
        XCTAssertNil(MountedFolder.path(root: root + "/missing", directory: "/", source: source))
    }
}
