// swift-tools-version: 5.9

import PackageDescription

let package = Package(
    name: "AmbyTranscoder",
    platforms: [.macOS(.v12)],
    products: [
        .executable(name: "amby-transcoder", targets: ["AmbyTranscoder"]),
    ],
    targets: [
        .executableTarget(name: "AmbyTranscoder"),
        .testTarget(
            name: "AmbyTranscoderTests",
            dependencies: ["AmbyTranscoder"]
        ),
    ]
)
