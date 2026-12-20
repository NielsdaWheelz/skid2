import Foundation

public enum ThemeChoice: String, Sendable { case system, light, dark }

public struct SRGBColor: Equatable, Sendable {
    public let red, green, blue: Double

    public init(_ rgb: UInt32) {
        red = Double(rgb >> 16 & 255)
        green = Double(rgb >> 8 & 255)
        blue = Double(rgb & 255)
    }

    private init(_ r: Double, _ g: Double, _ b: Double) { red = r; green = g; blue = b }

    fileprivate func mix(_ background: Self, _ t: Double) -> Self {
        func channel(_ a: Double, _ b: Double) -> Double { a * t + b * (1 - t) }
        return Self(channel(red, background.red), channel(green, background.green), channel(blue, background.blue))
    }

    fileprivate var rounded: Self {
        Self(red.rounded(.toNearestOrEven), green.rounded(.toNearestOrEven), blue.rounded(.toNearestOrEven))
    }
}

public enum ThemePalette: Sendable {
    case light, dark

    public var paper: SRGBColor { .init(self == .dark ? 0x000000 : 0xffffff) }
    public var ink: SRGBColor { .init(self == .dark ? 0xe8e8e8 : 0x141414) }
    public var good: SRGBColor { .init(self == .dark ? 0x3ddc6f : 0x0f6b30) }
    public var bad: SRGBColor { .init(self == .dark ? 0xff5f56 : 0xb3261e) }
}

public struct ThemeTokens: Equatable, Sendable {
    public let palette: ThemePalette
    public var isDark: Bool { palette == .dark }
    public var mid: SRGBColor { palette.ink.mix(palette.paper, 0.74).rounded }
    public var paperMid: SRGBColor { palette.ink.mix(palette.paper, 0.26).rounded }
    public var faint: Double { isDark ? 0.30 : 0.22 }
    public var tint: Double { isDark ? 0.10 : 0.09 }
    public var tint2: Double { isDark ? 0.18 : 0.16 }
    public var tintSolid: SRGBColor { palette.ink.mix(palette.paper, tint).rounded }
    public var tint2Solid: SRGBColor { palette.ink.mix(palette.paper, tint2).rounded }
    public var hueTint: Double { isDark ? 0.22 : 0.13 }
    public var tint2Side: Double {
        let raw = 1 - (1 - tint2) / (1 - tint)
        return (raw * 1000).rounded() / 1000
    }
    public var bw: Double { isDark ? 1 : 1.5 }
    public var p14: Double { 14 - bw }
    public var p11: Double { 11 - bw }
    public var keyH: Double { 44 - bw }
    public var snap: Double { bw - 1 }

    public init(_ palette: ThemePalette) {
        self.palette = palette
    }
}
