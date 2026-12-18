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
