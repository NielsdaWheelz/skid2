import CoreText
import SkidCore
import AppKit

private extension SRGBColor {
    var color: NSColor { NSColor(srgbRed: red / 255, green: green / 255, blue: blue / 255, alpha: 1) }
}

struct AppTheme: Equatable {
    let tokens: ThemeTokens
    init(_ appearance: NSAppearance) {
        tokens = ThemeTokens(appearance.bestMatch(from: [.aqua, .darkAqua]) == .darkAqua ? .dark : .light)
    }
    var paper: NSColor { tokens.palette.paper.color }
    var ink: NSColor { tokens.palette.ink.color }
    var good: NSColor { tokens.palette.good.color }
    var bad: NSColor { tokens.palette.bad.color }
    var mid: NSColor { tokens.mid.color }
    var paperMid: NSColor { tokens.paperMid.color }
    var faint: NSColor { ink.withAlphaComponent(tokens.faint) }
    var tint: NSColor { ink.withAlphaComponent(tokens.tint) }
    var tint2: NSColor { ink.withAlphaComponent(tokens.tint2) }
    var tintSolid: NSColor { tokens.tintSolid.color }
    var tint2Solid: NSColor { tokens.tint2Solid.color }
    var tint2Side: NSColor { ink.withAlphaComponent(tokens.tint2Side) }
    var goodTint: NSColor { good.withAlphaComponent(tokens.hueTint) }
    var badTint: NSColor { bad.withAlphaComponent(tokens.hueTint) }
    var bw: CGFloat { tokens.bw }
    var p14: CGFloat { tokens.p14 }
    var p11: CGFloat { tokens.p11 }
    var keyH: CGFloat { tokens.keyH }
    var snap: CGFloat { tokens.snap }
}

@MainActor struct TypeStyle {
    let font: NSFont
    let height, extra: CGFloat
    var attributes: [NSAttributedString.Key: Any] {
        let p = NSMutableParagraphStyle()
        p.minimumLineHeight = height
        p.maximumLineHeight = height
        return [.font: font, .paragraphStyle: p, .baselineOffset: extra / 2]
    }

    private struct Face: Hashable { let size: CGFloat, weight: Int, mono: Bool, italic: Bool, pnum: Bool }
    // The signed app embeds Fonts directly. SwiftPM copies it into the resource bundle.
    private static let faces: [Face: NSFont] = {
        let folder = (Bundle.main.bundleURL.pathExtension == "app" ? Bundle.main : Bundle.module).resourceURL
        var fonts: [Face: NSFont] = [:]
        for italic in [false, true] {
            guard let url = folder?.appending(path: italic ? "Fonts/Figtree-Italic[wght].ttf" : "Fonts/Figtree[wght].ttf"),
                  let base = (CTFontManagerCreateFontDescriptorsFromURL(url as CFURL) as? [CTFontDescriptor])?.first else { continue }
            CTFontManagerRegisterFontsForURL(url as CFURL, .process, nil)
            for weight in [300, 400, 550, 700] {
                for pnum in [false, true] {
                    var a: [CFString: Any] = [kCTFontVariationAttribute: [0x77676874: weight]]
                    if !pnum {
                        a[kCTFontFeatureSettingsAttribute] = [[kCTFontFeatureTypeIdentifierKey: kNumberSpacingType,
                                                               kCTFontFeatureSelectorIdentifierKey: kMonospacedNumbersSelector]]
                    }
                    let d = CTFontDescriptorCreateCopyWithAttributes(base, a as CFDictionary)
                    for size: CGFloat in pnum ? [12] : weight == 300 ? [96] : [10, 11, 12, 13, 14, 16] {
                        fonts[Face(size: size, weight: weight, mono: false, italic: italic, pnum: pnum)] = CTFontCreateWithFontDescriptor(d, size, nil)
                    }
                }
            }
        }
        for size: CGFloat in [11, 11.5, 12, 12.5] {
            for (weight, w) in [(400, NSFont.Weight.regular), (550, .semibold), (700, .bold)] {
                let base = NSFont.monospacedSystemFont(ofSize: size, weight: w)
                fonts[Face(size: size, weight: weight, mono: true, italic: false, pnum: false)] = base
                var slant = CGAffineTransform(a: 1, b: 0, c: 0.2, d: 1, tx: 0, ty: 0)
                fonts[Face(size: size, weight: weight, mono: true, italic: true, pnum: false)] =
                    CTFontCreateCopyWithSymbolicTraits(base, 0, nil, .traitItalic, .traitItalic) ??
                    CTFontCreateCopyWithAttributes(base, 0, &slant, nil)
            }
        }
        return fonts
    }()

    init(_ size: CGFloat, _ height: CGFloat, _ weight: Int = 400, mono: Bool = false, italic: Bool = false, pnum: Bool = false) {
        font = Self.faces[Face(size: size, weight: weight, mono: mono, italic: italic, pnum: pnum)] ?? .systemFont(ofSize: size)
        self.height = height
        extra = max(0, height - ceil(font.ascender - font.descender + font.leading))
    }
}

enum Glyph: Equatable {
    case left(Bool), right(Bool), blank, terminal, editor, down, back, plus, send, stop, dots
    case tick, check, smallSend, cross, refresh, open, copy
    @MainActor func draw(in rect: NSRect, color: NSColor) {
        guard let context = NSGraphicsContext.current?.cgContext else { return }
        let size: CGFloat = switch self {
        case .blank: 6
        case .check, .down, .cross: 8
        case .tick, .back, .smallSend: 12
        default: 16
        }
        context.saveGState()
        context.translateBy(x: rect.midX - size / 2, y: rect.midY - size / 2)
        color.set()
        let path = CGMutablePath()
        func lines(_ points: (CGFloat, CGFloat)...) {
            for (i, point) in points.enumerated() {
                let p = CGPoint(x: point.0, y: point.1)
                if i == 0 { path.move(to: p) } else { path.addLine(to: p) }
            }
        }
        switch self {
        case .left(let opened), .right(let opened):
            path.addRect(CGRect(x: 1.75, y: 2.75, width: 12.5, height: 10.5))
            let left = self == .left(opened), x: CGFloat = left ? 6.25 : 9.75
            lines((x, 2.75), (x, 13.25))
            if opened { context.fill(CGRect(x: left ? 1.75 : 9.75, y: 2.75, width: 4.5, height: 10.5)) }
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
        case .stop: context.fill(CGRect(x: 3, y: 3, width: 10, height: 10))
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
                        startAngle: 0.33615292, endAngle: -0.77781046, clockwise: false)
            path.addLine(to: CGPoint(x: 14.25, y: 6.25))
        case .open:
            lines((9.25, 10.75), (15.25, 4.75))
            lines((10.5, 4.75), (15.25, 4.75), (15.25, 9.5))
        case .copy:
            path.addRect(CGRect(x: 5.75, y: 5.75, width: 7.5, height: 7.5))
            lines((10.25, 5.75), (10.25, 2.75), (2.75, 2.75), (2.75, 10.25), (5.75, 10.25))
        }
        context.setLineWidth(self == .blank ? 1 : 1.5)
        context.addPath(path)
        context.strokePath()
        context.restoreGState()
    }
}

class Panel: NSView { override var isFlipped: Bool { true } }

class Scroll: NSScrollView {
    var onScroll: (() -> Void)?
    override init(frame: NSRect) {
        super.init(frame: frame)
        drawsBackground = false
        hasVerticalScroller = true
        autohidesScrollers = true
        automaticallyAdjustsContentInsets = false
    }
    required init?(coder: NSCoder) { nil }
    override func reflectScrolledClipView(_ clip: NSClipView) {
        super.reflectScrolledClipView(clip)
        onScroll?()
    }
}

final class TranscriptScroll: NSScrollView {
    var following = true
    private(set) var liveScroll = false
    private(set) var momentum = false
    private(set) var wasElasticOverscroll = false
    private(set) var isReconciling = false
    var onMotionSettled: (() -> Void)?
    var onFollowingChanged: (() -> Void)?
    var onLiveScrollNearTop: (() -> Void)?
    #if DEBUG
    var onScrollWrite: ((CGFloat) -> Void)?
    #endif

    var legalBottom: CGFloat { max(0, (documentView?.frame.height ?? 0) - contentView.bounds.height) }
    var isElasticOverscroll: Bool {
        guard !isHiddenOrHasHiddenAncestor else { return false }
        let y = contentView.bounds.minY
        return y < -0.25 || y > legalBottom + 0.25
    }
    var isNativeMotionActive: Bool { liveScroll || momentum || isElasticOverscroll }

    override init(frame: NSRect) {
        super.init(frame: frame)
        drawsBackground = false
        hasVerticalScroller = true
        autohidesScrollers = true
        automaticallyAdjustsContentInsets = false
        contentView.postsBoundsChangedNotifications = true
        let nc = NotificationCenter.default
        nc.addObserver(self, selector: #selector(handleWillStartLiveScroll), name: NSScrollView.willStartLiveScrollNotification, object: self)
        nc.addObserver(self, selector: #selector(handleDidLiveScroll), name: NSScrollView.didLiveScrollNotification, object: self)
        nc.addObserver(self, selector: #selector(handleDidEndLiveScroll), name: NSScrollView.didEndLiveScrollNotification, object: self)
        nc.addObserver(self, selector: #selector(handleBoundsDidChange), name: NSView.boundsDidChangeNotification, object: contentView)
    }
    required init?(coder: NSCoder) { nil }
    nonisolated deinit { NotificationCenter.default.removeObserver(self) }

    override func viewDidHide() {
        super.viewDidHide()
        liveScroll = false
        momentum = false
        wasElasticOverscroll = false
    }

    override func scrollWheel(with event: NSEvent) {
        if event.phase.isEmpty && event.momentumPhase.isEmpty {
            performNonPhaseWheel { super.scrollWheel(with: event) }
            return
        }
        if !isHiddenOrHasHiddenAncestor && (event.momentumPhase.contains(.began) || event.momentumPhase.contains(.changed)) {
            momentum = true
        }
        super.scrollWheel(with: event)
    }

    private func performNonPhaseWheel(_ perform: @MainActor () -> Void) {
        guard !isHiddenOrHasHiddenAncestor else { return }
        withReconciling(perform)
        updateIntentAfterUserScroll()
        if isElasticOverscroll {
            wasElasticOverscroll = true
        } else if wasElasticOverscroll && !isNativeMotionActive {
            wasElasticOverscroll = false
            onMotionSettled?()
        }
    }

    #if DEBUG
    func handleNonPhaseWheel(_ perform: @MainActor () -> Void) { performNonPhaseWheel(perform) }
    #endif

    func withReconciling(_ body: @MainActor () -> Void) {
        let prior = isReconciling
        isReconciling = true
        defer { isReconciling = prior }
        body()
    }

    func scrollToY(_ y: CGFloat) {
        let clamped = min(max(0, y), legalBottom)
        #if DEBUG
        onScrollWrite?(clamped)
        #endif
        contentView.scroll(to: NSPoint(x: 0, y: clamped))
        reflectScrolledClipView(contentView)
    }

    func navigate(to y: CGFloat, follow: Bool) {
        guard !isHiddenOrHasHiddenAncestor, !isNativeMotionActive else { return }
        withReconciling {
            let changed = following != follow
            following = follow
            scrollToY(y)
            if changed { onFollowingChanged?() }
        }
    }

    func navigatePage(down: Bool) {
        let step = max(40, contentView.bounds.height - 24)
        let target = down ? min(legalBottom, contentView.bounds.minY + step) : max(0, contentView.bounds.minY - step)
        navigate(to: target, follow: down && target >= legalBottom - 1.0)
    }

    func endMomentum() {
        guard momentum else { return }
        momentum = false
        if isElasticOverscroll {
            wasElasticOverscroll = true
        } else if !isNativeMotionActive {
            wasElasticOverscroll = false
            onMotionSettled?()
        }
    }

    private func updateIntentAfterUserScroll() {
        let y = contentView.bounds.minY, bottom = legalBottom
        if y >= 0, y <= bottom {
            let next = y >= bottom - 1.0
            if next != following {
                following = next
                onFollowingChanged?()
            }
        }
        if y <= 200 { onLiveScrollNearTop?() }
    }

    @objc private func handleWillStartLiveScroll(_ notification: Notification) {
        guard !isHiddenOrHasHiddenAncestor else { return }
        liveScroll = true
    }

    @objc private func handleDidLiveScroll(_ notification: Notification) {
        guard !isHiddenOrHasHiddenAncestor else { return }
        updateIntentAfterUserScroll()
    }

    @objc private func handleDidEndLiveScroll(_ notification: Notification) {
        liveScroll = false
        momentum = false
        guard !isHiddenOrHasHiddenAncestor else {
            wasElasticOverscroll = false
            return
        }
        if isElasticOverscroll {
            wasElasticOverscroll = true
        } else {
            wasElasticOverscroll = false
            onMotionSettled?()
        }
    }

    @objc private func handleBoundsDidChange(_ notification: Notification) {
        guard !isReconciling else { return }
        if isElasticOverscroll {
            wasElasticOverscroll = true
            return
        }
        guard wasElasticOverscroll, !isNativeMotionActive else { return }
        wasElasticOverscroll = false
        onMotionSettled?()
    }
}

final class Press: NSButton {
    let run: (NSView) -> Void
    let glyph: Glyph?
    let fill, hover: NSColor
    init(_ glyph: Glyph?, _ fill: NSColor?, _ hover: NSColor, _ run: @escaping (NSView) -> Void) {
        self.run = run
        self.glyph = glyph
        self.fill = fill ?? .clear
        self.hover = fill ?? hover
        super.init(frame: .zero)
        isBordered = false
        addTrackingArea(.init(rect: .zero, options: [.activeInKeyWindow, .inVisibleRect, .mouseEnteredAndExited], owner: self))
    }
    required init?(coder: NSCoder) { nil }
    override var isFlipped: Bool { true }
    override var acceptsFirstResponder: Bool { false }
    override func hitTest(_ point: NSPoint) -> NSView? { super.hitTest(point) == nil ? nil : self }
    override func mouseEntered(with event: NSEvent) { if isEnabled { paint(hover); needsDisplay = true } }
    override func mouseExited(with event: NSEvent) { paint(fill); needsDisplay = true }
    override func mouseDown(with event: NSEvent) { if isEnabled { run(self) } }
    override func draw(_ dirtyRect: NSRect) {
        if glyph == .copy {
            if layer?.backgroundColor == hover.cgColor { Glyph.copy.draw(in: NSRect(x: 160, y: 0, width: 16, height: 26), color: t.ink) }
        } else { glyph?.draw(in: bounds, color: contentTintColor ?? t.ink) }
        let text = attributedTitle
        text.draw(in: bounds.insetBy(dx: 0, dy: (bounds.height - ceil(text.size().height)) / 2))
    }
}

private final class Mark: Panel {
    let glyph: Glyph
    init(_ glyph: Glyph) { self.glyph = glyph; super.init(frame: .zero) }
    required init?(coder: NSCoder) { nil }
    override func draw(_ dirtyRect: NSRect) { glyph.draw(in: bounds, color: glyph == .smallSend ? t.mid : t.ink) }
}

extension NSView {
    func icon(_ glyph: Glyph, _ x: CGFloat, _ y: CGFloat, _ size: CGFloat = 12) { put(Mark(glyph), x, y, size, size) }
    func checkbox(_ checked: Bool, _ x: CGFloat, _ y: CGFloat) {
        let outline = box(x, y, 12, 12, .clear, border: t.ink, line: t.bw)
        if checked { outline.icon(.check, 0, 0) }
    }
    var t: AppTheme { AppTheme(NSApp.effectiveAppearance) }
    func paint(_ color: NSColor) { wantsLayer = true; layer?.backgroundColor = color.cgColor }
    @discardableResult func put<V: NSView>(_ child: V, _ x: CGFloat, _ y: CGFloat, _ w: CGFloat, _ h: CGFloat) -> V {
        if child.superview !== self { addSubview(child) }
        child.frame = NSRect(x: x, y: y, width: max(0, w), height: max(0, h))
        return child
    }
    @discardableResult func box(_ x: CGFloat, _ y: CGFloat, _ w: CGFloat, _ h: CGFloat, _ color: NSColor,
                                border: NSColor? = nil, line: CGFloat = 1) -> Panel {
        let panel = put(Panel(), x, y, w, h)
        panel.paint(color)
        if let border { panel.layer?.borderColor = border.cgColor; panel.layer?.borderWidth = line }
        return panel
    }
    @discardableResult func label(_ text: String, _ x: CGFloat, _ y: CGFloat, _ w: CGFloat, _ h: CGFloat,
                                  _ size: CGFloat = 13, _ weight: Int = 400, _ color: NSColor? = nil,
                                  mono: Bool = false, align: NSTextAlignment = .left) -> NSTextField {
        let label = NSTextField(labelWithString: text)
        label.font = TypeStyle(size, h, weight, mono: mono).font
        label.textColor = color ?? t.ink
        label.alignment = align
        label.lineBreakMode = .byTruncatingTail
        let height = ceil(label.intrinsicContentSize.height)
        return put(label, x, y + (h - height) / 2, w, height)
    }
    @discardableResult func button(_ text: String, _ x: CGFloat, _ y: CGFloat, _ w: CGFloat, _ h: CGFloat,
                                   size: CGFloat = 13, weight: Int = 400, color: NSColor? = nil, fill: NSColor? = nil,
                                   glyph: Glyph? = nil, enabled: Bool = true, help: String? = nil, hover: NSColor? = nil,
                                   action: @escaping (NSView) -> Void) -> Press {
        let b = put(Press(glyph, fill, hover ?? t.tint, action), x, y, w, h), p = NSMutableParagraphStyle()
        p.alignment = .center
        p.lineBreakMode = .byTruncatingTail
        let ink = color ?? (enabled ? t.ink : t.mid)
        b.attributedTitle = NSAttributedString(string: text, attributes: [.font: TypeStyle(size, h, weight).font,
                                                                         .foregroundColor: ink, .paragraphStyle: p])
        b.contentTintColor = ink
        b.paint(b.fill)
        b.isEnabled = enabled
        b.toolTip = help
        return b
    }
}

// Original SVG coordinates. The OpenAI mark uses circular arcs, in radians.
@MainActor private enum ProviderPaths {
    private static func centered(_ path: CGPath, size: CGFloat, box: CGFloat, x: CGFloat = 0, y: CGFloat = 0) -> CGPath {
        let inset = (14 - size) / 2, scale = size / box
        var transform = CGAffineTransform(a: scale, b: 0, c: 0, d: scale, tx: inset - x * scale, ty: inset - y * scale)
        return path.copy(using: &transform)!
    }

    static let claude: CGPath = {
        let p = CGMutablePath()
        p.move(to: .init(x: 4.7144, y: 15.9555))
        p.addLine(to: .init(x: 9.4318, y: 13.3084))
        p.addLine(to: .init(x: 9.5108, y: 13.0777))
        p.addLine(to: .init(x: 9.4318, y: 12.9502))
        p.addLine(to: .init(x: 9.2011, y: 12.9502))
        p.addLine(to: .init(x: 8.4118, y: 12.9016))
        p.addLine(to: .init(x: 5.7162, y: 12.8287))
        p.addLine(to: .init(x: 3.3787, y: 12.7316))
        p.addLine(to: .init(x: 1.1141, y: 12.6102))
        p.addLine(to: .init(x: 0.5434, y: 12.4887))
        p.addLine(to: .init(x: 0.0091, y: 11.7845))
        p.addLine(to: .init(x: 0.0637, y: 11.4323))
        p.addLine(to: .init(x: 0.5434, y: 11.1105))
        p.addLine(to: .init(x: 1.2294, y: 11.1713))
        p.addLine(to: .init(x: 2.7473, y: 11.2745))
        p.addLine(to: .init(x: 5.024, y: 11.4323))
        p.addLine(to: .init(x: 6.6754, y: 11.5295))
        p.addLine(to: .init(x: 9.1222, y: 11.7845))
        p.addLine(to: .init(x: 9.5108, y: 11.7845))
        p.addLine(to: .init(x: 9.5654, y: 11.6266))
        p.addLine(to: .init(x: 9.4318, y: 11.5295))
        p.addLine(to: .init(x: 9.3286, y: 11.4323))
        p.addLine(to: .init(x: 6.973, y: 9.8356))
        p.addLine(to: .init(x: 4.423, y: 8.1477))
        p.addLine(to: .init(x: 3.0874, y: 7.1763))
        p.addLine(to: .init(x: 2.3649, y: 6.6845))
        p.addLine(to: .init(x: 2.0006, y: 6.2231))
        p.addLine(to: .init(x: 1.8428, y: 5.2153))
        p.addLine(to: .init(x: 2.4985, y: 4.4928))
        p.addLine(to: .init(x: 3.3788, y: 4.5535))
        p.addLine(to: .init(x: 3.6034, y: 4.6142))
        p.addLine(to: .init(x: 4.4959, y: 5.3002))
        p.addLine(to: .init(x: 6.4023, y: 6.7756))
        p.addLine(to: .init(x: 8.8916, y: 8.6092))
        p.addLine(to: .init(x: 9.2559, y: 8.9127))
        p.addLine(to: .init(x: 9.4016, y: 8.8095))
        p.addLine(to: .init(x: 9.4198, y: 8.7367))
        p.addLine(to: .init(x: 9.2558, y: 8.4634))
        p.addLine(to: .init(x: 7.9019, y: 6.0167))
        p.addLine(to: .init(x: 6.4569, y: 3.5274))
        p.addLine(to: .init(x: 5.8134, y: 2.4954))
        p.addLine(to: .init(x: 5.6434, y: 1.876))
        p.addCurve(to: .init(x: 5.5402, y: 1.1475), control1: .init(x: 5.5827, y: 1.621), control2: .init(x: 5.5402, y: 1.4086))
        p.addLine(to: .init(x: 6.287, y: 0.1335))
        p.addLine(to: .init(x: 6.6997, y: 0))
        p.addLine(to: .init(x: 7.6954, y: 0.1336))
        p.addLine(to: .init(x: 8.1144, y: 0.4978))
        p.addLine(to: .init(x: 8.7336, y: 1.9125))
        p.addLine(to: .init(x: 9.7354, y: 4.1407))
        p.addLine(to: .init(x: 11.2897, y: 7.1703))
        p.addLine(to: .init(x: 11.745, y: 8.0688))
        p.addLine(to: .init(x: 11.9879, y: 8.9006))
        p.addLine(to: .init(x: 12.0789, y: 9.1556))
        p.addLine(to: .init(x: 12.2368, y: 9.1556))
        p.addLine(to: .init(x: 12.2368, y: 9.0099))
        p.addLine(to: .init(x: 12.3643, y: 7.3039))
        p.addLine(to: .init(x: 12.6011, y: 5.2092))
        p.addLine(to: .init(x: 12.8318, y: 2.5135))
        p.addLine(to: .init(x: 12.9107, y: 1.7546))
        p.addLine(to: .init(x: 13.2871, y: 0.8439))
        p.addLine(to: .init(x: 14.0339, y: 0.3521))
        p.addLine(to: .init(x: 14.6167, y: 0.6314))
        p.addLine(to: .init(x: 15.0964, y: 1.3174))
        p.addLine(to: .init(x: 15.0296, y: 1.7607))
        p.addLine(to: .init(x: 14.7443, y: 3.6124))
        p.addLine(to: .init(x: 14.1857, y: 6.5145))
        p.addLine(to: .init(x: 13.8214, y: 8.4574))
        p.addLine(to: .init(x: 14.0339, y: 8.4574))
        p.addLine(to: .init(x: 14.2768, y: 8.2145))
        p.addLine(to: .init(x: 15.2603, y: 6.9092))
        p.addLine(to: .init(x: 16.9117, y: 4.8449))
        p.addLine(to: .init(x: 17.6403, y: 4.0253))
        p.addLine(to: .init(x: 18.4903, y: 3.1207))
        p.addLine(to: .init(x: 19.0367, y: 2.6896))
        p.addLine(to: .init(x: 20.0688, y: 2.6896))
        p.addLine(to: .init(x: 20.8278, y: 3.8189))
        p.addLine(to: .init(x: 20.4878, y: 4.9846))
        p.addLine(to: .init(x: 19.4253, y: 6.3324))
        p.addLine(to: .init(x: 18.5449, y: 7.4738))
        p.addLine(to: .init(x: 17.2821, y: 9.1738))
        p.addLine(to: .init(x: 16.4928, y: 10.5338))
        p.addLine(to: .init(x: 16.5657, y: 10.6431))
        p.addLine(to: .init(x: 16.7539, y: 10.6248))
        p.addLine(to: .init(x: 19.6074, y: 10.0178))
        p.addLine(to: .init(x: 21.1495, y: 9.7384))
        p.addLine(to: .init(x: 22.9891, y: 9.4227))
        p.addLine(to: .init(x: 23.8209, y: 9.8113))
        p.addLine(to: .init(x: 23.9119, y: 10.2059))
        p.addLine(to: .init(x: 23.5841, y: 11.0134))
        p.addLine(to: .init(x: 21.6171, y: 11.4991))
        p.addLine(to: .init(x: 19.3099, y: 11.9605))
        p.addLine(to: .init(x: 15.8735, y: 12.7741))
        p.addLine(to: .init(x: 15.831, y: 12.8045))
        p.addLine(to: .init(x: 15.8796, y: 12.8652))
        p.addLine(to: .init(x: 17.4278, y: 13.0109))
        p.addLine(to: .init(x: 18.0896, y: 13.0473))
        p.addLine(to: .init(x: 19.7106, y: 13.0473))
        p.addLine(to: .init(x: 22.7281, y: 13.272))
        p.addLine(to: .init(x: 23.5173, y: 13.794))
        p.addLine(to: .init(x: 23.9909, y: 14.4316))
        p.addLine(to: .init(x: 23.9119, y: 14.9173))
        p.addLine(to: .init(x: 22.6977, y: 15.5366))
        p.addLine(to: .init(x: 21.0584, y: 15.148))
        p.addLine(to: .init(x: 17.2334, y: 14.2373))
        p.addLine(to: .init(x: 15.9221, y: 13.9094))
        p.addLine(to: .init(x: 15.7399, y: 13.9094))
        p.addLine(to: .init(x: 15.7399, y: 14.0187))
        p.addLine(to: .init(x: 16.8328, y: 15.0873))
        p.addLine(to: .init(x: 18.8363, y: 16.8965))
        p.addLine(to: .init(x: 21.3438, y: 19.2279))
        p.addLine(to: .init(x: 21.4713, y: 19.8047))
        p.addLine(to: .init(x: 21.1495, y: 20.2601))
        p.addLine(to: .init(x: 20.8095, y: 20.2115))
        p.addLine(to: .init(x: 18.6056, y: 18.554))
        p.addLine(to: .init(x: 17.7556, y: 17.8072))
        p.addLine(to: .init(x: 15.831, y: 16.1862))
        p.addLine(to: .init(x: 15.7035, y: 16.1862))
        p.addLine(to: .init(x: 15.7035, y: 16.3562))
        p.addLine(to: .init(x: 16.1467, y: 17.0058))
        p.addLine(to: .init(x: 18.4903, y: 20.5272))
        p.addLine(to: .init(x: 18.6117, y: 21.6079))
        p.addLine(to: .init(x: 18.4417, y: 21.96))
        p.addLine(to: .init(x: 17.8346, y: 22.1725))
        p.addLine(to: .init(x: 17.1667, y: 22.0511))
        p.addLine(to: .init(x: 15.7946, y: 20.1265))
        p.addLine(to: .init(x: 14.38, y: 17.959))
        p.addLine(to: .init(x: 13.2386, y: 16.0162))
        p.addLine(to: .init(x: 13.0989, y: 16.0952))
        p.addLine(to: .init(x: 12.4249, y: 23.3504))
        p.addLine(to: .init(x: 12.1093, y: 23.7207))
        p.addLine(to: .init(x: 11.3807, y: 24))
        p.addLine(to: .init(x: 10.7736, y: 23.5386))
        p.addLine(to: .init(x: 10.4518, y: 22.7918))
        p.addLine(to: .init(x: 10.7736, y: 21.3165))
        p.addLine(to: .init(x: 11.1622, y: 19.3919))
        p.addLine(to: .init(x: 11.4779, y: 17.8619))
        p.addLine(to: .init(x: 11.7632, y: 15.9615))
        p.addLine(to: .init(x: 11.9332, y: 15.3301))
        p.addLine(to: .init(x: 11.9211, y: 15.2876))
        p.addLine(to: .init(x: 11.7814, y: 15.3058))
        p.addLine(to: .init(x: 10.3486, y: 17.273))
        p.addLine(to: .init(x: 8.169, y: 20.2176))
        p.addLine(to: .init(x: 6.4447, y: 22.0632))
        p.addLine(to: .init(x: 6.0319, y: 22.2272))
        p.addLine(to: .init(x: 5.3155, y: 21.8568))
        p.addLine(to: .init(x: 5.3822, y: 21.195))
        p.addLine(to: .init(x: 5.783, y: 20.6061))
        p.addLine(to: .init(x: 8.169, y: 17.5704))
        p.addLine(to: .init(x: 9.6079, y: 15.6884))
        p.addLine(to: .init(x: 10.5369, y: 14.6016))
        p.addLine(to: .init(x: 10.5307, y: 14.4437))
        p.addLine(to: .init(x: 10.4761, y: 14.4437))
        p.addLine(to: .init(x: 4.1376, y: 18.5601))
        p.addLine(to: .init(x: 3.0083, y: 18.7058))
        p.addLine(to: .init(x: 2.5226, y: 18.2504))
        p.addLine(to: .init(x: 2.5834, y: 17.5037))
        p.addLine(to: .init(x: 2.8141, y: 17.2608))
        p.addLine(to: .init(x: 4.7205, y: 15.9494))
        p.closeSubpath()
        return centered(p, size: 12, box: 24)
    }()

    static let codex: CGPath = {
        let p = CGMutablePath()
        p.move(to: .init(x: 22.2819, y: 9.8211))
        p.addRelativeArc(center: .init(x: 16.6021523895141, y: 7.935072118133009), radius: 5.9847,
                         startAngle: 0.3206058439324939, delta: -0.8504715895085148)
        p.addRelativeArc(center: .init(x: 16.523595932551444, y: 7.922215840785039), radius: 6.0462,
                         startAngle: -0.5214641437063107, delta: -1.2604832225044396)
        p.addRelativeArc(center: .init(x: 10.745986211484663, y: 6.0651249612493405), radius: 6.0651,
                         startAngle: -0.7322577998521939, delta: -2.093596543697895)
        p.addRelativeArc(center: .init(x: 6.182903624068486, y: 10.044507611358133), radius: 5.9847,
                         startAngle: -1.7730519796030462, delta: -0.8506517823083837)
        p.addRelativeArc(center: .init(x: 6.209248778926861, y: 10.122006924004596), radius: 6.0462,
                         startAngle: -2.6147237124782383, delta: -1.262290182372615)
        p.addRelativeArc(center: .init(x: 7.3986334066664, y: 16.07002008963966), radius: 5.98,
                         startAngle: -2.8197402049880327, delta: -0.8510755339682508)
        p.addRelativeArc(center: .init(x: 7.482298812062623, y: 16.072762137145904), radius: 6.051,
                         startAngle: 2.6197413901026683, delta: -1.2602311896395646)
        p.addRelativeArc(center: .init(x: 13.226286382701126, y: 18.015394397729114), radius: 5.9847,
                         startAngle: 2.4154448730813427, delta: -0.8502651676761834)
        p.addRelativeArc(center: .init(x: 13.265472293317563, y: 17.944302563738244), radius: 6.0557,
                         startAngle: 1.5717165002024176, delta: -1.2612736335045456)
        p.addRelativeArc(center: .init(x: 17.826402309052998, y: 13.927329468260117), radius: 5.9894,
                         startAngle: 1.3681742346253398, delta: -0.8499516825062072)
        p.addRelativeArc(center: .init(x: 17.78123188735002, y: 13.872803266581721), radius: 6.0557,
                         startAngle: 0.5223496491916166, delta: -1.2552877350868734)
        p.closeSubpath()
        p.move(to: .init(x: 13.2599, y: 22.4292))
        p.addRelativeArc(center: .init(x: 13.252816063461289, y: 17.95370560632201), radius: 4.4755,
                         startAngle: 1.5692135004075307, delta: 0.6975347973058692)
        p.addLine(to: .init(x: 10.5254, y: 21.308))
        p.addLine(to: .init(x: 15.3037, y: 18.5498))
        p.addRelativeArc(center: .init(x: 14.90161157116154, y: 17.8642112490755), radius: 0.7948,
                         startAngle: 1.0403726133616427, delta: -1.0349765744369637)
        p.addLine(to: .init(x: 15.6964, y: 11.1316))
        p.addLine(to: .init(x: 17.7164, y: 12.3002))
        p.addRelativeArc(center: .init(x: 17.68431057625202, y: 12.363534578892756), radius: 0.071,
                         startAngle: -1.1018308279741489, delta: 0.9415028810056393)
        p.addLine(to: .init(x: 17.7544, y: 17.9348))
        p.addRelativeArc(center: .init(x: 13.250410209619767, y: 17.92520999736028), radius: 4.504,
                         startAngle: 0.002129220667384162, delta: 1.5665601351236011)
        p.closeSubpath()
        p.move(to: .init(x: 3.5992, y: 18.3038))
        p.addRelativeArc(center: .init(x: 7.4680426530291815, y: 16.063239988283705), radius: 4.4708,
                         startAngle: 2.616660657068824, delta: 0.6987367438056005)
        p.addLine(to: .init(x: 3.2066, y: 15.3753))
        p.addLine(to: .init(x: 7.9896, y: 18.1335))
        p.addRelativeArc(center: .init(x: 8.3799, y: 17.468356895097003), radius: 0.7712,
                         startAngle: 2.101446720280757, delta: -1.0613007869717206)
        p.addLine(to: .init(x: 14.613, y: 14.765))
        p.addLine(to: .init(x: 14.613, y: 17.0974))
        p.addRelativeArc(center: .init(x: 14.53268275561748, y: 17.09375304856098), radius: 0.0804,
                         startAngle: 0.04537566196400637, delta: 0.8992634026374614)
        p.addLine(to: .init(x: 9.74, y: 19.9502))
        p.addRelativeArc(center: .init(x: 7.49413379033075, y: 16.05162518242039), radius: 4.4992,
                         startAngle: 1.0481555478125415, delta: 1.5691773880473168)
        p.closeSubpath()
        p.move(to: .init(x: 2.3408, y: 7.8956))
        p.addRelativeArc(center: .init(x: 6.221439722719016, y: 10.144124036441521), radius: 4.485,
                         startAngle: -2.6164422440982538, delta: 0.7010421185156963)
        p.addLine(to: .init(x: 4.7063, y: 11.6))
        p.addRelativeArc(center: .init(x: 5.472634112692047, y: 11.610049264873252), radius: 0.7664,
                         startAngle: -3.1284799802323406, delta: -1.067476011758007)
        p.addLine(to: .init(x: 10.9086, y: 15.6308))
        p.addLine(to: .init(x: 8.8885, y: 16.7993))
        p.addRelativeArc(center: .init(x: 8.853, y: 16.732440146575094), radius: 0.0757,
                         startAngle: 1.0826874959595927, delta: 0.976217661670608)
        p.addLine(to: .init(x: 3.9872, y: 14.0128))
        p.addRelativeArc(center: .init(x: 6.245922701536325, y: 10.116110667045108), radius: 4.504,
                         startAngle: 2.0961194756184542, delta: 1.567050525860072)
        p.closeSubpath()
        p.move(to: .init(x: 18.9371, y: 11.7514))
        p.addLine(to: .init(x: 13.1038, y: 8.364))
        p.addLine(to: .init(x: 15.1192, y: 7.2))
        p.addRelativeArc(center: .init(x: 15.1547, y: 7.266859853424907), radius: 0.0757,
                         startAngle: -2.0589051576302007, delta: 0.976217661670608)
        p.addLine(to: .init(x: 20.0205, y: 9.9913))
        p.addRelativeArc(center: .init(x: 17.774283124773156, y: 13.884132016597448), radius: 4.4944,
                         startAngle: -1.047450117046332, delta: 2.2614645407525265)
        p.addLine(to: .init(x: 19.344, y: 12.4183))
        p.addRelativeArc(center: .init(x: 18.554369335074348, y: 12.442453943965129), radius: 0.79,
                         startAngle: -0.030579378179048905, delta: -1.0346053402535684)
        p.closeSubpath()
        p.move(to: .init(x: 20.9478, y: 8.7283))
        p.addLine(to: .init(x: 20.8058, y: 8.6431))
        p.addLine(to: .init(x: 16.0323, y: 5.8613))
        p.addRelativeArc(center: .init(x: 15.6396, y: 6.5304842197780815), radius: 0.7759,
                         startAngle: -1.0401140196338565, delta: -1.0613646143220803)
        p.addLine(to: .init(x: 9.409, y: 9.2297))
        p.addLine(to: .init(x: 9.409, y: 6.8974))
        p.addRelativeArc(center: .init(x: 9.47483904021475, y: 6.890496321009738), radius: 0.0662,
                         startAngle: 3.0371175175398775, delta: 1.0741782368859534)
        p.addLine(to: .init(x: 14.2677, y: 4.0493))
        p.addRelativeArc(center: .init(x: 16.51360172719158, y: 7.947854356655538), radius: 4.4992,
                         startAngle: -2.0934462161873877, delta: 2.263504944106274)
        p.closeSubpath()
        p.move(to: .init(x: 8.3065, y: 12.863))
        p.addLine(to: .init(x: 6.2865, y: 11.6992))
        p.addRelativeArc(center: .init(x: 6.3279723321735695, y: 11.63032180559796), radius: 0.0804,
                         startAngle: 2.1127667330388964, delta: 0.8767705770281706)
        p.addLine(to: .init(x: 6.2485, y: 6.0742))
        p.addRelativeArc(center: .init(x: 10.747696189252085, y: 6.080055819285581), radius: 4.4992,
                         startAngle: -3.1402911286656194, delta: 2.26313016465579)
        p.addLine(to: .init(x: 13.4822, y: 2.701))
        p.addLine(to: .init(x: 8.704, y: 5.459))
        p.addRelativeArc(center: .init(x: 9.10608842883846, y: 6.144588750924502), radius: 0.7948,
                         startAngle: -2.1012200402281507, delta: -1.0349765744369637)
        p.closeSubpath()
        p.move(to: .init(x: 9.4041, y: 10.4976))
        p.addLine(to: .init(x: 12.0061, y: 8.9978))
        p.addLine(to: .init(x: 14.613, y: 10.4976))
        p.addLine(to: .init(x: 14.613, y: 13.497))
        p.addLine(to: .init(x: 12.0156, y: 14.9967))
        p.addLine(to: .init(x: 9.4089, y: 13.497))
        p.closeSubpath()
        return centered(p, size: 13, box: 24)
    }()

    static let agy: CGPath = {
        let p = CGMutablePath()
        p.move(to: .init(x: 89.6992, y: 93.695))
        p.addCurve(to: .init(x: 94.9492, y: 88.445), control1: .init(x: 94.3659, y: 97.195), control2: .init(x: 101.366, y: 94.8617))
        p.addCurve(to: .init(x: 55.8659, y: 18.445), control1: .init(x: 75.6992, y: 69.7783), control2: .init(x: 79.7825, y: 18.445))
        p.addCurve(to: .init(x: 16.7825, y: 88.445), control1: .init(x: 31.9492, y: 18.445), control2: .init(x: 36.0325, y: 69.7783))
        p.addCurve(to: .init(x: 22.0325, y: 93.695), control1: .init(x: 9.78251, y: 95.445), control2: .init(x: 17.3658, y: 97.195))
        p.addCurve(to: .init(x: 55.8659, y: 59.8617), control1: .init(x: 40.1159, y: 81.445), control2: .init(x: 38.9492, y: 59.8617))
        p.addCurve(to: .init(x: 89.6992, y: 93.695), control1: .init(x: 72.7825, y: 59.8617), control2: .init(x: 71.6159, y: 81.445))
        p.closeSubpath()
        return centered(p, size: 14, box: 90, x: 10.5, y: 12)
    }()
}

@MainActor func drawProviderMark(_ provider: Skid_V1_Provider, at origin: NSPoint, color: NSColor, in ctx: CGContext) {
    let path: CGPath
    switch provider {
    case .claude: path = ProviderPaths.claude
    case .codex: path = ProviderPaths.codex
    case .agy: path = ProviderPaths.agy
    default: return
    }
    ctx.saveGState()
    ctx.translateBy(x: origin.x, y: origin.y)
    ctx.setFillColor(color.cgColor)
    ctx.addPath(path)
    ctx.fillPath()
    ctx.restoreGState()
}

@MainActor func providerMarkImage(_ provider: Skid_V1_Provider) -> NSImage {
    let image = NSImage(size: NSSize(width: 14, height: 14), flipped: true) { _ in
        drawProviderMark(provider, at: .zero, color: .black, in: NSGraphicsContext.current!.cgContext)
        return true
    }
    image.isTemplate = true
    return image
}
