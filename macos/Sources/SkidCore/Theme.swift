import Foundation

public enum ThemeChoice: String, Sendable { case system, light, dark }

public struct SRGBColor: Equatable, Sendable {
    // Keep encoded components on theme.py's 0...255 scale until the final CSS rounding.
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

    fileprivate var luminance: Double {
        func linear(_ byte: Double) -> Double {
            let v = byte / 255
            return v <= 0.04045 ? v / 12.92 : pow((v + 0.055) / 1.055, 2.4)
        }
        return 0.2126 * linear(red) + 0.7152 * linear(green) + 0.0722 * linear(blue)
    }
}

public struct ThemePalette: Equatable, Sendable {
    public let paper, ink, good, bad: SRGBColor

    public init(paper: SRGBColor, ink: SRGBColor, good: SRGBColor, bad: SRGBColor) {
        self.paper = paper
        self.ink = ink
        self.good = good
        self.bad = bad
    }

    public static let light = Self(paper: .init(0xffffff), ink: .init(0x141414), good: .init(0x0f6b30), bad: .init(0xb3261e))
    public static let dark = Self(paper: .init(0x000000), ink: .init(0xe8e8e8), good: .init(0x3ddc6f), bad: .init(0xff5f56))
    public static let phosphor = Self(paper: .init(0x020a05), ink: .init(0x8fe8a4), good: .init(0x39ff6a), bad: .init(0xffb000))
    public static let neon = Self(paper: .init(0x0c0420), ink: .init(0xc7f6ff), good: .init(0x05ffa1), bad: .init(0xff6f9c))
    public static let navy = Self(paper: .init(0xf5f5f5), ink: .init(0x141c6b), good: .init(0x0c5f2a), bad: .init(0xa3201a))
}

public struct ThemeTokens: Equatable, Sendable {
    public let palette: ThemePalette
    public let isDark: Bool
    public var mid: SRGBColor { palette.ink.mix(palette.paper, 0.74).rounded }
    public var paperMid: SRGBColor { palette.ink.mix(palette.paper, 0.26).rounded }
    public var faint: Double { isDark ? 0.30 : 0.22 }
    public var tint: Double { isDark ? 0.10 : 0.09 }
    public var tint2: Double { isDark ? 0.18 : 0.16 }
    public var hueTint: Double { isDark ? 0.22 : 0.13 }
    public var tint2Side: Double {
        let raw = 1 - (1 - tint2) / (1 - tint)
        return (raw * 1000).rounded() / 1000
    }
    public var bw: Double { isDark ? 1 : 1.5 }
    public var p14: Double { 14 - bw }
    public var p10: Double { 10 - bw }
    public var p11: Double { 11 - bw }
    public var keyH: Double { 44 - bw }
    public var snap: Double { bw - 1 }

    public init(_ palette: ThemePalette) {
        self.palette = palette
        isDark = palette.paper.luminance < palette.ink.luminance
    }

    public func verifyContrast() -> Bool {
        let p = palette.paper, i = palette.ink, g = palette.good, b = palette.bad
        func passes(_ a: SRGBColor, _ b: SRGBColor) -> Bool {
            let x = a.luminance, y = b.luminance
            return (max(x, y) + 0.05) / (min(x, y) + 0.05) >= 4.5
        }
        let grounds = [p, i.mix(p, tint), i.mix(p, tint2)]
        let goodTint = g.mix(p, hueTint), badTint = b.mix(p, hueTint)
        // theme.py measures the unrounded mixtures, even for the two solid CSS tokens.
        return [i.mix(p, 0.74), g, b].allSatisfy { text in grounds.allSatisfy { passes(text, $0) } }
            && passes(i, goodTint) && passes(i, badTint)
            && passes(g, goodTint) && passes(b, badTint) && passes(i.mix(p, 0.26), i)
    }
}
