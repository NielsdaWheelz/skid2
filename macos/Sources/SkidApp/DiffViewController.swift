import AppKit
import SkidCore

private let gutter = NSAttributedString.Key("gutter")

// Only source text enters the pasteboard. Signs and continuation marks live in the margin.
private final class DiffLayout: NSLayoutManager {
    let theme: AppTheme
    let bold, regular: CTFont
    let availableWidth: CGFloat
    @MainActor init(_ theme: AppTheme, availableWidth: CGFloat) {
        self.theme = theme
        self.availableWidth = availableWidth
        bold = TypeStyle(12.5, 20, 700, mono: true).font
        regular = TypeStyle(12.5, 20, mono: true).font
        super.init()
    }
    required init?(coder: NSCoder) { nil }

    override func drawBackground(forGlyphRange glyphs: NSRange, at origin: NSPoint) {
        let storage = textStorage!, source = storage.string as NSString
        enumerateLineFragments(forGlyphRange: glyphs) { [self] _, used, container, range, _ in
            let index = characterIndexForGlyph(at: range.location)
            let sign = storage.attribute(gutter, at: index, effectiveRange: nil) as? String ?? ""
            var rect = NSRect(x: origin.x, y: origin.y + used.minY, width: container.size.width, height: used.height)
            if sign == "@@" {
                theme.faint.setFill()
                rect.origin.y = rect.maxY - 1
                rect.size.height = 1
                rect.fill()
                return
            }
            if !sign.isEmpty {
                (sign == "+" ? theme.goodTint : theme.badTint).setFill()
                rect.fill()
            }
            let wrap = index > 0 && source.character(at: index - 1) != 10
            if wrap || !sign.isEmpty {
                let mark = wrap ? "↳" : sign, color = wrap ? theme.mid : sign == "+" ? theme.good : theme.bad
                let attrs: [NSAttributedString.Key: Any] = [.font: wrap ? regular : bold,
                                                           .foregroundColor: color]
                let size = mark.size(withAttributes: attrs)
                mark.draw(at: NSPoint(x: rect.minX + (wrap ? 1 : 7 - size.width / 2), y: rect.midY - size.height / 2), withAttributes: attrs)
            }
        }
        super.drawBackground(forGlyphRange: glyphs, at: origin)
    }

    override func fillBackgroundRectArray(_ rects: UnsafePointer<NSRect>, count: Int, forCharacterRange range: NSRange, color: NSColor) {
        super.fillBackgroundRectArray(rects, count: count, forCharacterRange: range, color: color)
        if color == theme.tint2 {
            theme.ink.setFill()
            for i in 0..<count { rects[i].frame(withWidth: 1) }
        }
    }
}

@MainActor final class DiffViewController {
    let view = Panel()
    private let scroll = Scroll(), text = NSTextView(usingTextLayoutManager: false)
    private(set) var findCount = 0

    init() {
        text.drawsBackground = false
        text.isEditable = false
        text.autoresizingMask = [.width]
        text.textContainerInset = NSSize(width: 0, height: 16)
        text.textContainer!.lineFragmentPadding = 14
        scroll.documentView = text
        view.addSubview(scroll)
    }

    func render(_ app: AppController) {
        let theme = view.t, availableWidth = view.bounds.width - 28
        view.subviews = [scroll]
        scroll.frame = view.bounds
        let view = text
        findCount = 0
        guard case .loaded(let patch) = app.activeDiff.openFile?.load else {
            scroll.isHidden = true
            if case .failed(let message) = app.activeDiff.openFile?.load {
                self.view.label(message, 14, 16, availableWidth - 26, 24, 12, 400, theme.bad).isSelectable = true
                self.view.button("", availableWidth - 10, 16, 24, 24, glyph: .refresh, help: "refresh diff") { _ in app.refreshDiff() }
            } else { self.view.label("reading…", 14, 16, availableWidth, 20, 12, 400, theme.mid) }
            return
        }
        let layout = view.layoutManager as? DiffLayout
        if scroll.isHidden || layout?.theme != theme || layout?.availableWidth != availableWidth {
            load(patch, theme, availableWidth)
            if scroll.isHidden { view.scrollToBeginningOfDocument(nil) }
            scroll.isHidden = false
        }
        let manager = view.layoutManager!
        manager.removeTemporaryAttribute(.backgroundColor, forCharacterRange: NSRange(location: 0, length: view.textStorage!.length))
        guard case .find(let query, let index) = app.overlay, !query.isEmpty else { return }
        let hits = patch.findMatches(query: query)
        findCount = hits.count
        guard !hits.isEmpty else { return }
        let active = (index ?? 0) % hits.count
        var offset = 0, next = 0
        func highlight(_ text: String, hunk: Int?, line: Int) {
            while next < hits.count && hits[next].hunk == hunk && hits[next].line == line {
                var range = hits[next].range
                range.location += offset
                manager.addTemporaryAttribute(.backgroundColor, value: next == active ? theme.tint2 : theme.tint, forCharacterRange: range)
                if next == active { view.scrollRangeToVisible(range) }
                next += 1
            }
            offset += text.utf16.count + 1
        }
        for (h, hunk) in patch.hunks.enumerated() {
            offset += hunk.header.utf16.count + 1
            for (l, line) in hunk.lines.enumerated() { highlight(line.text, hunk: h, line: l) }
        }
        for (l, text) in patch.metadata.enumerated() { highlight(text, hunk: nil, line: l) }
    }

    private func load(_ patch: ParsedDiff, _ theme: AppTheme, _ availableWidth: CGFloat) {
        let view = text, manager = DiffLayout(theme, availableWidth: availableWidth)
        manager.allowsNonContiguousLayout = true
        view.textContainer!.replaceLayoutManager(manager)
        let text = view.textStorage!, mono = TypeStyle(12.5, 20, mono: true)
        let space = " ".size(withAttributes: [.font: mono.font]).width
        func append(_ line: String, _ sign: String = "", note: Bool = false) {
            let header = sign == "@@", style = note ? TypeStyle(12, 16) : mono, p = NSMutableParagraphStyle()
            p.minimumLineHeight = header ? 28 : note ? 16 : 20
            p.maximumLineHeight = p.minimumLineHeight
            if text.length > 0 { p.paragraphSpacingBefore = header ? 16 : note ? 12 : 0 }
            if header {
                p.lineBreakMode = .byClipping
                p.paragraphSpacing = 4
            } else {
                p.tabStops = []
                p.defaultTabInterval = 8 * space
                let columns = line.prefix { $0 == " " || $0 == "\t" }.reduce(0) { $1 == "\t" ? $0 + 8 - $0 % 8 : $0 + 1 }
                p.headIndent = min(space * CGFloat(columns), max(0, availableWidth - 120))
            }
            text.append(NSAttributedString(string: line + "\n", attributes: [
                .font: style.font, .baselineOffset: style.extra / 2 + (header ? 4 : 0), .paragraphStyle: p,
                .foregroundColor: header || note ? theme.mid : theme.ink, gutter: sign
            ]))
        }
        text.beginEditing()
        text.deleteCharacters(in: NSRange(location: 0, length: text.length))
        for hunk in patch.hunks {
            append(hunk.header, "@@")
            for line in hunk.lines { append(line.text, line.kind == .add ? "+" : line.kind == .del ? "−" : "") }
        }
        for line in patch.metadata { append(line) }
        if patch.isBinary { append("binary file", note: true) }
        if patch.isEmptyPatch { append("no patch returned", note: true) }
        if patch.isTruncated { append("truncated", note: true) }
        text.endEditing()
    }
}
