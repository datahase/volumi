import Foundation
import Darwin

public enum MountedFolder {
    // The caller also checks the live bridge and mount table before and after this walk.
    public static func path(root: String, directory: String, source: String) -> String? {
        guard root.utf8.first == 47, root.utf8.last != 47, !root.utf8.contains(0),
              directory.utf8.first == 47, !directory.utf8.contains(0), !source.isEmpty else { return nil }
        let flags = O_RDONLY | O_DIRECTORY | O_NOFOLLOW_ANY | O_NONBLOCK | O_CLOEXEC
        var fd = open(root, flags)
        guard fd >= 0 else { return nil }
        defer { close(fd) }
        var volume = statfs(), base = stat()
        guard fstatfs(fd, &volume) == 0, fstat(fd, &base) == 0,
              withUnsafeBytes(of: volume.f_mntfromname, { $0.prefix { $0 != 0 }.elementsEqual(source.utf8) })
        else { return nil }
        if directory == "/" { return root }
        for bytes in directory.utf8.dropFirst().split(separator: 47, omittingEmptySubsequences: false) {
            let name = String(decoding: bytes, as: UTF8.self)
            guard !name.isEmpty, name != ".", name != ".." else { return nil }
            let child = openat(fd, name, flags)
            guard child >= 0 else { return nil }
            close(fd)
            fd = child
            var info = stat()
            guard fstat(fd, &info) == 0, info.st_dev == base.st_dev else { return nil }
        }
        return root + directory
    }

    public static func command(_ path: String) -> String {
        "cd '" + path.replacingOccurrences(of: "'", with: "'\\''") + "'"
    }
}
