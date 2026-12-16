import SkidCore
import SwiftUI

struct DiffPageView: View {
    let load: DiffLoad<ParsedDiff>
    let layout: PageShellLayout
    @Environment(AppModel.self) private var model
    @Environment(\.pageTheme) private var t

    var body: some View {
        Group {
            switch load {
            case .loading: Text("reading…")
            case .failed(let reason):
                HStack {
                    Text(verbatim: reason).foregroundStyle(t.bad).textSelection(.enabled)
                    MouseDownControl(action: { _ in model.refreshDiff() }) {
                        Glyph(.refresh).frame(width: 24, height: 24)
                    }.help("refresh diff")
                }
            case .loaded(let patch):
                PatchText(patch: patch, theme: t, availableWidth: layout.blockW - 28, find: model.overlay)
                    .padding(.horizontal, -14)
            }
        }
        .font(TypeStyle(12, 16).swift).foregroundStyle(t.mid)
        .frame(width: layout.blockW - 28, alignment: .leading)
        .padding(.leading, layout.blockX - layout.L + 14)
        .frame(maxWidth: .infinity, maxHeight: .infinity, alignment: .topLeading)
    }
}

private let gutter = NSAttributedString.Key("gutter")

// Only source text enters the pasteboard. Signs and continuation marks live in the margin.
private final class DiffLayout: NSLayoutManager {
    let theme: PageTheme
    let bold, regular: CTFont
    let availableWidth: CGFloat
    @MainActor init(_ theme: PageTheme, availableWidth: CGFloat) {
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
            var rect = NSRect(x: origin.x - 14, y: origin.y + used.minY, width: container.size.width + 28, height: used.height)
            if sign == "@@" {
                NSColor(theme.faint).setFill()
                rect.origin.y = rect.maxY - 1
                rect.size.height = 1
                rect.fill()
                return
            }
            if !sign.isEmpty {
                NSColor(sign == "+" ? theme.goodTint : theme.badTint).setFill()
                rect.fill()
            }
            let wrap = index > 0 && source.character(at: index - 1) != 10
            if wrap || !sign.isEmpty {
                let mark = wrap ? "↳" : sign
                let color = wrap ? theme.mid : sign == "+" ? theme.good : theme.bad
                let attrs: [NSAttributedString.Key: Any] = [.font: wrap ? regular : bold,
                                                           .foregroundColor: NSColor(color)]
                let size = mark.size(withAttributes: attrs)
                mark.draw(at: NSPoint(x: rect.minX + (wrap ? 1 : 7 - size.width / 2), y: rect.midY - size.height / 2), withAttributes: attrs)
            }
        }
        super.drawBackground(forGlyphRange: glyphs, at: origin)
    }

    override func fillBackgroundRectArray(_ rects: UnsafePointer<NSRect>, count: Int, forCharacterRange range: NSRange, color: NSColor) {
        super.fillBackgroundRectArray(rects, count: count, forCharacterRange: range, color: color)
        if color == NSColor(theme.tint2) {
            NSColor(theme.ink).setFill()
            for i in 0..<count { rects[i].frame(withWidth: 1) }
        }
    }
}

private struct PatchText: NSViewRepresentable {
    let patch: ParsedDiff
    let theme: PageTheme
    let availableWidth: CGFloat
    let find: OverlayMode

    func makeNSView(context: Context) -> NSScrollView {
        let scroll = NSScrollView()
        scroll.hasVerticalScroller = true
        scroll.drawsBackground = false
        let view = NSTextView(usingTextLayoutManager: false)
        view.drawsBackground = false
        view.isEditable = false
        view.autoresizingMask = [.width]
        view.textContainerInset = NSSize(width: 14, height: 16)
        view.textContainer!.lineFragmentPadding = 0
        scroll.documentView = view
        return scroll
    }

    private func render(_ view: NSTextView) {
        let manager = DiffLayout(theme, availableWidth: availableWidth)
        manager.allowsNonContiguousLayout = true
        view.textContainer!.replaceLayoutManager(manager)
        let text = view.textStorage!
        let mono = TypeStyle(12.5, 20, mono: true)
        let space = " ".size(withAttributes: [.font: mono.font]).width
        func append(_ line: String, _ sign: String = "", note: Bool = false) {
            let header = sign == "@@"
            let style = note ? TypeStyle(12, 16) : mono
            let p = NSMutableParagraphStyle()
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
                p.lineBreakMode = .byCharWrapping
            }
            text.append(NSAttributedString(string: line + "\n", attributes: [
                .font: style.font, .baselineOffset: style.extra / 2 + (header ? 4 : 0), .paragraphStyle: p,
                .foregroundColor: NSColor(header || note ? theme.mid : theme.ink), gutter: sign
            ]))
        }
        text.beginEditing()
        text.deleteCharacters(in: NSRange(location: 0, length: text.length))
        for hunk in patch.hunks {
            append(hunk.header, "@@")
            for line in hunk.lines {
                append(line.text, line.kind == .add ? "+" : line.kind == .del ? "−" : "")
            }
        }
        for line in patch.metadata { append(line) }
        if patch.isBinary { append("binary file", note: true) }
        if patch.isEmptyPatch { append("no patch returned", note: true) }
        if patch.isTruncated { append("truncated", note: true) }
        text.endEditing()
    }

    func updateNSView(_ scroll: NSScrollView, context: Context) {
        let view = scroll.documentView as! NSTextView
        let layout = view.layoutManager as? DiffLayout
        if layout?.theme != theme || layout?.availableWidth != availableWidth { render(view) }
        let manager = view.layoutManager!
        manager.removeTemporaryAttribute(.backgroundColor, forCharacterRange: NSRange(location: 0, length: view.textStorage!.length))
        guard case .find(let query, let index) = find, !query.isEmpty else { return }
        let hits = patch.findMatches(query: query)
        guard !hits.isEmpty else { return }
        let active = index % hits.count
        var offset = 0, next = 0
        func highlight(_ text: String, hunk: Int?, line: Int) {
            while next < hits.count && hits[next].hunk == hunk && hits[next].line == line {
                var range = hits[next].range
                range.location += offset
                manager.addTemporaryAttribute(.backgroundColor, value: NSColor(next == active ? theme.tint2 : theme.tint), forCharacterRange: range)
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
}
