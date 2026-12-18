// swift-tools-version: 6.0
import PackageDescription
import Foundation

// Swift 6.4's default build engine omits the Testing macro path with the standalone CLT.
let sdk = URL(fileURLWithPath: Context.environment["SDKROOT"] ?? "/")
let plugin = sdk.deletingLastPathComponent().deletingLastPathComponent()
    .appending(path: "usr/lib/swift/host/plugins/testing/libTestingMacros.dylib").path
let testSettings: [SwiftSetting] = FileManager.default.fileExists(atPath: plugin)
    ? [.unsafeFlags(["-load-plugin-library", plugin])] : []

let package = Package(
    name: "SkidCore",
    platforms: [.macOS(.v15)],
    products: [.library(name: "SkidCore", targets: ["SkidCore"])],
    dependencies: [.package(url: "https://github.com/apple/swift-protobuf.git", exact: "1.43.0")],
    targets: [
        .target(name: "SkidCore", dependencies: [.product(name: "SwiftProtobuf", package: "swift-protobuf")]),
        .executableTarget(name: "SkidApp", dependencies: ["SkidCore"], resources: [.copy("Fonts")]),
        .testTarget(name: "SkidCoreTests", dependencies: ["SkidCore"], swiftSettings: testSettings),
        .testTarget(name: "SkidAppTests", dependencies: ["SkidApp", "SkidCore"], swiftSettings: testSettings),
        .testTarget(name: "SkidViewportTests", dependencies: ["SkidApp", "SkidCore"], swiftSettings: testSettings),
    ]
)
