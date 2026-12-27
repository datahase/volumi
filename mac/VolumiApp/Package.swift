// swift-tools-version: 6.0
import PackageDescription

let package = Package(
    name: "VolumiApp",
    platforms: [.macOS(.v15)],
    dependencies: [.package(path: "../VolumiCore")],
    targets: [
        .executableTarget(name: "Volumi", dependencies: ["VolumiCore"]),
        .executableTarget(name: "VolumiCheck", dependencies: ["VolumiCore"])
    ]
)
