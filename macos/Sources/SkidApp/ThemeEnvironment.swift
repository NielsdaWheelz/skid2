import CoreText
import SkidCore
import SwiftUI

private extension SRGBColor {
    var color: Color { Color(.sRGB, red: red / 255, green: green / 255, blue: blue / 255) }
}

struct PageTheme: Equatable {
    let tokens: ThemeTokens
    init(_ scheme: ColorScheme) {
        #if DEBUG
        if let fixture = DebugFixtures.current { tokens = ThemeTokens(fixture.palette); return }
        #endif
        tokens = ThemeTokens(scheme == .dark ? .dark : .light)
    }
    var paper: Color { tokens.palette.paper.color }
    var ink: Color { tokens.palette.ink.color }
    var good: Color { tokens.palette.good.color }
    var bad: Color { tokens.palette.bad.color }
    var mid: Color { tokens.mid.color }
    var paperMid: Color { tokens.paperMid.color }
    var faint: Color { ink.opacity(tokens.faint) }
    var tint: Color { ink.opacity(tokens.tint) }
    var tint2: Color { ink.opacity(tokens.tint2) }
    var tint2Side: Color { ink.opacity(tokens.tint2Side) }
    var goodTint: Color { good.opacity(tokens.hueTint) }
    var badTint: Color { bad.opacity(tokens.hueTint) }
    var bw: CGFloat { tokens.bw }
    var p14: CGFloat { tokens.p14 }
    var p11: CGFloat { tokens.p11 }
    var keyH: CGFloat { tokens.keyH }
    var snap: CGFloat { tokens.snap }
}

private enum ThemeKey: EnvironmentKey { static let defaultValue = PageTheme(.light) }
private enum HoverKey: EnvironmentKey { static let defaultValue = false }
extension EnvironmentValues {
    var pageTheme: PageTheme {
        get { self[ThemeKey.self] }
        set { self[ThemeKey.self] = newValue }
    }
    var isHovered: Bool {
        get { self[HoverKey.self] }
        set { self[HoverKey.self] = newValue }
    }
}

@MainActor struct TypeStyle {
    let font: CTFont
    let extra: CGFloat
    var swift: Font { Font(font) }

    private struct Face: Hashable {
        let size: CGFloat
        let weight: Int
        let mono, italic, pnum: Bool
    }

    // A closed type scale. The app bundle embeds Fonts directly, SwiftPM uses its resource bundle.
    private static let faces: [Face: (font: CTFont, lineHeight: CGFloat)] = {
        let folder = Bundle.main.bundleURL.pathExtension == "app"
            ? Bundle.main.resourceURL!.appending(path: "Fonts")
            : Bundle.module.url(forResource: "Fonts", withExtension: nil)!
        var fonts: [Face: CTFont] = [:]
        for italic in [false, true] {
            let url = folder.appending(path: italic ? "Figtree-Italic[wght].ttf" : "Figtree[wght].ttf") as CFURL
            CTFontManagerRegisterFontsForURL(url, .process, nil)
            let base = (CTFontManagerCreateFontDescriptorsFromURL(url) as! [CTFontDescriptor])[0]
            for size: CGFloat in [10, 11, 12, 13, 14, 16, 96] {
                for weight in (size == 96 ? [300] : [400, 550, 700]) {
                    for pnum in size == 12 && weight == 400 && !italic ? [false, true] : [false] {
                        var attributes: [CFString: Any] = [kCTFontVariationAttribute: [0x77676874: weight]]
                        if !pnum {
                            attributes[kCTFontFeatureSettingsAttribute] = [[
                                kCTFontFeatureTypeIdentifierKey: kNumberSpacingType,
                                kCTFontFeatureSelectorIdentifierKey: kMonospacedNumbersSelector
                            ]]
                        }
                        let descriptor = CTFontDescriptorCreateCopyWithAttributes(base, attributes as CFDictionary)
                        let key = Face(size: size, weight: weight, mono: false, italic: italic, pnum: pnum)
                        fonts[key] = CTFontCreateWithFontDescriptor(descriptor, size, nil)
                    }
                }
            }
        }
        for size: CGFloat in [11, 11.5, 12, 12.5] {
            for (weight, w) in [(400, NSFont.Weight.regular), (550, .semibold), (700, .bold)] {
                fonts[Face(size: size, weight: weight, mono: true, italic: false, pnum: false)] =
                    NSFont.monospacedSystemFont(ofSize: size, weight: w)
            }
        }
        return fonts.mapValues { ($0, ceil(CTFontGetAscent($0) + CTFontGetDescent($0) + CTFontGetLeading($0))) }
    }()

    init(_ size: CGFloat, _ height: CGFloat, _ weight: Int = 400, mono: Bool = false,
         italic: Bool = false, pnum: Bool = false) {
        let face = Self.faces[Face(size: size, weight: weight, mono: mono, italic: italic, pnum: pnum)]!
        font = face.font
        extra = max(0, height - face.lineHeight)
    }
}

extension View {
    @MainActor func type(_ size: CGFloat, _ height: CGFloat, _ weight: Int = 400, mono: Bool = false,
              italic: Bool = false, pnum: Bool = false) -> some View {
        let style = TypeStyle(size, height, weight, mono: mono, italic: italic, pnum: pnum)
        return font(style.swift).lineSpacing(style.extra).padding(.vertical, style.extra / 2)
    }

    func rule(_ edge: Edge, _ color: Color, _ width: CGFloat, dashed: Bool = false) -> some View {
        let horizontal = edge == .top || edge == .bottom
        return overlay(alignment: edge == .top ? .top : edge == .bottom ? .bottom : edge == .leading ? .leading : .trailing) {
            Group {
                if dashed {
                    Canvas { context, size in
                        var line = Path()
                        line.move(to: horizontal ? CGPoint(x: 0, y: size.height / 2) : CGPoint(x: size.width / 2, y: 0))
                        line.addLine(to: horizontal ? CGPoint(x: size.width, y: size.height / 2) : CGPoint(x: size.width / 2, y: size.height))
                        context.stroke(line, with: .color(color), style: StrokeStyle(lineWidth: width, dash: [4, 3]))
                    }
                } else { color }
            }.frame(width: horizontal ? nil : width, height: horizontal ? width : nil).allowsHitTesting(false)
        }
    }
}

struct Glyph: View {
    enum Mark: Equatable {
        case left(Bool), right(Bool), blank, terminal, editor, down, back, plus, send, stop, dots
        case tick, check, smallSend, cross, refresh, open, copy
    }
    let mark: Mark
    init(_ mark: Mark) { self.mark = mark }
    private var size: CGFloat {
        switch mark {
        case .blank: 6
        case .check, .down, .cross: 8
        case .tick, .back, .smallSend: 12
        default: 16
        }
    }

    var body: some View {
        Canvas { context, _ in
            var path = Path()
            func lines(_ points: (CGFloat, CGFloat)...) {
                for (i, point) in points.enumerated() {
                    let p = CGPoint(x: point.0, y: point.1)
                    if i == 0 { path.move(to: p) } else { path.addLine(to: p) }
                }
            }
            switch mark {
            case .left(let opened), .right(let opened):
                path.addRect(CGRect(x: 1.75, y: 2.75, width: 12.5, height: 10.5))
                let left = mark == .left(opened)
                let x: CGFloat = left ? 6.25 : 9.75
                lines((x, 2.75), (x, 13.25))
                if opened {
                    context.fill(Path(CGRect(x: left ? 1.75 : 9.75, y: 2.75, width: 4.5, height: 10.5)), with: .foreground)
                }
            case .blank:
                lines((0.5, 2.5), (0.5, 0.5), (2.5, 0.5))
                lines((3.5, 0.5), (5.5, 0.5), (5.5, 2.5))
                lines((5.5, 3.5), (5.5, 5.5), (3.5, 5.5))
                lines((2.5, 5.5), (0.5, 5.5), (0.5, 3.5))
            case .terminal:
                path.addRect(CGRect(x: 1.75, y: 2.75, width: 12.5, height: 10.5))
                lines((4.75, 5.75), (7, 8), (4.75, 10.25))
                lines((8.5, 10.25), (11.5, 10.25))
            case .editor:
                lines((5.25, 4.75), (2, 8), (5.25, 11.25))
                lines((10.75, 4.75), (14, 8), (10.75, 11.25))
                lines((9.25, 3.25), (6.75, 12.75))
            case .down: lines((1.75, 2.75), (4.5, 5.5), (7.25, 2.75))
            case .back:
                lines((9.25, 6.25), (1.25, 6.25))
                lines((4.75, 2.75), (1.25, 6.25), (4.75, 9.75))
            case .plus:
                lines((8.25, 3.25), (8.25, 13.25))
                lines((3.25, 8.25), (13.25, 8.25))
            case .send:
                lines((12.75, 3.25), (12.75, 9.25), (3.75, 9.25))
                lines((7.25, 5.75), (3.75, 9.25), (7.25, 12.75))
            case .stop: context.fill(Path(CGRect(x: 3, y: 3, width: 10, height: 10)), with: .foreground)
            case .dots:
                for x: CGFloat in [3.5, 7.5, 11.5] { lines((x, 8.25), (x + 1.5, 8.25)) }
            case .tick: lines((2.25, 6.25), (4.75, 8.75), (9.75, 3.25))
            case .check: lines((1.25, 4.25), (3.25, 6.25), (6.75, 2.25))
            case .smallSend:
                lines((9.75, 2.25), (9.75, 7.25), (2.75, 7.25))
                lines((5.25, 4.75), (2.75, 7.25), (5.25, 9.75))
            case .cross:
                lines((1.25, 1.25), (6.75, 6.75))
                lines((6.75, 1.25), (1.25, 6.75))
            case .refresh:
                lines((14.25, 2.75), (14.25, 6.25), (10.75, 6.25))
                lines((13.9, 9.5))
                path.addArc(center: CGPoint(x: 9.41585448, y: 7.93317553), radius: 4.75,
                            startAngle: .radians(0.33615292), endAngle: .radians(-0.77781046), clockwise: false)
                path.addLine(to: CGPoint(x: 14.25, y: 6.25))
            case .open:
                lines((9.25, 10.75), (15.25, 4.75))
                lines((10.5, 4.75), (15.25, 4.75), (15.25, 9.5))
            case .copy:
                path.addRect(CGRect(x: 5.75, y: 5.75, width: 7.5, height: 7.5))
                lines((10.25, 5.75), (10.25, 2.75), (2.75, 2.75), (2.75, 10.25), (5.75, 10.25))
            }
            context.stroke(path, with: .foreground, lineWidth: mark == .blank ? 1 : 1.5)
        }.frame(width: size, height: size)
    }
}

struct InkTag: View {
    @Environment(\.pageTheme) private var t
    let word: String
    init(_ word: String) { self.word = word }
    var body: some View {
        Text(verbatim: word).type(11, 14, 550).padding(.horizontal, 6).frame(height: 20)
            .foregroundStyle(t.paper).background(t.ink).fixedSize()
    }
}

struct BadTag: View {
    @Environment(\.pageTheme) private var t
    let word: String
    init(_ word: String) { self.word = word }
    var body: some View {
        Text(verbatim: word).type(11, 14, 550).padding(.horizontal, 6).frame(height: 20)
            .foregroundStyle(t.bad).border(t.bad, width: 1).fixedSize()
    }
}

struct UnderscoreMark: View {
    static let epoch = Date(timeIntervalSinceReferenceDate: 0)
    @Environment(\.accessibilityReduceMotion) private var reduced
    @Environment(\.pageTheme) private var t
    var body: some View {
        let mark = Rectangle().fill(t.good).frame(width: 8, height: 2)
        if reduced { mark }
        else {
            TimelineView(.periodic(from: Self.epoch, by: 0.5)) { clock in
                mark.opacity(Int(floor(clock.date.timeIntervalSinceReferenceDate * 2)).isMultiple(of: 2) ? 1 : 0)
            }
        }
    }
}

struct TurnClock: View {
    let since: Int64
    var prefix = ""
    var body: some View {
        TimelineView(.periodic(from: UnderscoreMark.epoch, by: 1)) { clock in
            Text(verbatim: prefix + formatElapsed(seconds: Int(clock.date.timeIntervalSince1970 - Double(since) / 1000)))
                .type(12, 16)
        }
    }
}

struct RefillClock: View {
    let row: QuotaDisplayRow
    @Environment(\.pageTheme) private var t
    var body: some View {
        TimelineView(.periodic(from: UnderscoreMark.epoch, by: 60)) { clock in
            if let duration = row.refillDuration(nowMs: Int64(clock.date.timeIntervalSince1970 * 1000)) {
                Text("refills in \(duration)").type(12, 16).foregroundStyle(t.mid).frame(maxWidth: .infinity, alignment: .trailing)
            }
        }
    }
}
