// swift-tools-version: 6.0
import PackageDescription

let package = Package(
    name: "VolumiCore",
    platforms: [.macOS(.v15)],
    products: [.library(name: "VolumiCore", targets: ["VolumiCore"])],
    targets: [
        .target(name: "VolumiCore"),
        .testTarget(name: "VolumiCoreTests", dependencies: ["VolumiCore"]),
    ]
)
