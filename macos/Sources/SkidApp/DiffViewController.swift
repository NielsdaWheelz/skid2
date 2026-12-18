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

final class DiffTextView: NSTextView {
    weak var scrollOwner: TranscriptScroll?
    override func scrollPageUp(_ sender: Any?) { scrollOwner?.navigatePage(down: false) }
    override func scrollPageDown(_ sender: Any?) { scrollOwner?.navigatePage(down: true) }
    override func scrollToBeginningOfDocument(_ sender: Any?) { scrollOwner?.navigate(to: 0, follow: false) }
    override func scrollToEndOfDocument(_ sender: Any?) {
        if let scroll = scrollOwner { scroll.navigate(to: scroll.legalBottom, follow: true) }
    }
    override func keyDown(with event: NSEvent) {
        if event.characters == " " {
            switch event.modifierFlags.intersection([.shift, .command, .option, .control]) {
            case []: scrollPageDown(nil); return
            case .shift: scrollPageUp(nil); return
            default: break
            }
        }
        super.keyDown(with: event)
    }
}

@MainActor final class DiffViewController {
    let view = Panel()
    let scroll = TranscriptScroll(), text = DiffTextView(usingTextLayoutManager: false)
    private var appliedQuery = ""
    private(set) var findCount = 0

    init(_ controller: AppController) {
        scroll.isHidden = true
        scroll.autoresizingMask = []
        scroll.onMotionSettled = { [weak self, weak controller] in
            guard let self, let controller, controller.showDiff else { return }
            self.render(controller, revealActive: false)
            if controller.isFindOpen { controller.mainWindow.strip.render(controller, controller.layout) }
        }
        text.drawsBackground = false
        text.isEditable = false
        text.isHorizontallyResizable = false
        text.isVerticallyResizable = false
        text.autoresizingMask = []
        text.textContainerInset = NSSize(width: 0, height: 16)
        text.textContainer!.lineFragmentPadding = 14
        text.textContainer!.widthTracksTextView = false
        text.scrollOwner = scroll
        view.addSubview(scroll)
    }

    func findCount(forQuery query: String) -> Int {
        (!scroll.isHidden && !query.isEmpty && appliedQuery == query) ? findCount : 0
    }

    private func captureAnchor() -> (charIndex: Int, offsetFromTop: CGFloat)? {
        guard let manager = text.layoutManager, let container = text.textContainer, text.textStorage!.length > 0 else { return nil }
        let visible = scroll.documentVisibleRect, insetY = text.textContainerInset.height
        let bounds = NSRect(x: 0, y: max(0, visible.minY - insetY), width: container.size.width, height: visible.height)
        let glyphs = manager.glyphRange(forBoundingRect: bounds, in: container)
        guard glyphs.length > 0 else { return nil }
        var anchor: (Int, CGFloat)?
        manager.enumerateLineFragments(forGlyphRange: glyphs) { _, used, _, range, stop in
            let lineMinY = used.minY + insetY
            guard lineMinY + used.height > visible.minY, lineMinY < visible.maxY else { return }
            anchor = (manager.characterIndexForGlyph(at: range.location), lineMinY - visible.minY)
            stop.pointee = true
        }
        return anchor
    }

    func render(_ app: AppController, revealActive: Bool = false) {
        let theme = view.t, bounds = view.bounds, availableWidth = max(1, bounds.width - 28)
        guard case .loaded(let patch) = app.activeDiff.openFile?.load else {
            scroll.isHidden = true
            findCount = 0
            appliedQuery = ""
            view.subviews = [scroll]
            if case .failed(let message) = app.activeDiff.openFile?.load {
                view.label(message, 14, 16, max(0, availableWidth - 26), 24, 12, 400, theme.bad).isSelectable = true
                view.button("", max(0, availableWidth - 10), 16, 24, 24, glyph: .refresh, help: "refresh diff") { _ in app.refreshDiff() }
            } else {
                view.label("reading…", 14, 16, availableWidth, 20, 12, 400, theme.mid)
            }
            return
        }
        guard !scroll.isNativeMotionActive else { return }
        if view.subviews.count != 1 || view.subviews.first !== scroll { view.subviews = [scroll] }
        let needsTop = scroll.isHidden
        let layout = text.layoutManager as? DiffLayout
        let needsReload = needsTop || layout?.theme != theme || layout?.availableWidth != availableWidth
        let oldSize = scroll.frame.size, oldBottom = scroll.legalBottom
        let anchor = (!needsTop && !scroll.following && (needsReload || bounds.size != oldSize)) ? captureAnchor() : nil

        scroll.withReconciling {
            let shrinkHeight = bounds.height < oldSize.height
            if shrinkHeight {
                if scroll.frame != bounds { scroll.frame = bounds }
            } else if bounds.width != oldSize.width {
                scroll.frame.size.width = bounds.width
            }
            if scroll.documentView == nil { scroll.documentView = text }
            if needsReload { load(patch, theme, availableWidth) }
            let manager = text.layoutManager!, container = text.textContainer!, insetY = text.textContainerInset.height
            if needsReload || bounds.size != oldSize {
                container.size = NSSize(width: bounds.width, height: .greatestFiniteMagnitude)
                manager.ensureLayout(for: container)
                let usedH = ceil(manager.usedRect(for: container).maxY + insetY * 2)
                text.frame = NSRect(origin: .zero, size: NSSize(width: bounds.width, height: max(bounds.height, usedH)))
            }
            if !shrinkHeight && scroll.frame != bounds { scroll.frame = bounds }

            manager.removeTemporaryAttribute(.backgroundColor, forCharacterRange: NSRange(location: 0, length: text.textStorage!.length))
            findCount = 0
            appliedQuery = ""
            var matchY: CGFloat?
            if case .find(let query, let index) = app.overlay, !query.isEmpty {
                appliedQuery = query
                let hits = patch.findMatches(query: query)
                findCount = hits.count
                if !hits.isEmpty {
                    let active = index.map { $0 % hits.count }
                    var offset = 0, next = 0
                    func highlight(_ lineText: String, hunk: Int?, line: Int) {
                        while next < hits.count && hits[next].hunk == hunk && hits[next].line == line {
                            var range = hits[next].range
                            range.location += offset
                            manager.addTemporaryAttribute(.backgroundColor, value: next == active ? theme.tint2 : theme.tint, forCharacterRange: range)
                            if next == active && revealActive {
                                let glyphs = manager.glyphRange(forCharacterRange: range, actualCharacterRange: nil)
                                let rect = manager.boundingRect(forGlyphRange: glyphs, in: container).offsetBy(dx: 0, dy: insetY)
                                matchY = rect.midY - bounds.height / 2
                            }
                            next += 1
                        }
                        offset += lineText.utf16.count + 1
                    }
                    for (h, hunk) in patch.hunks.enumerated() {
                        offset += hunk.header.utf16.count + 1
                        for (l, line) in hunk.lines.enumerated() { highlight(line.text, hunk: h, line: l) }
                    }
                    for (l, lineText) in patch.metadata.enumerated() { highlight(lineText, hunk: nil, line: l) }
                }
            }

            let newBottom = scroll.legalBottom, clipY = scroll.contentView.bounds.minY
            if revealActive, let matchY {
                scroll.following = false
                scroll.scrollToY(matchY)
            } else if needsTop {
                scroll.following = false
                scroll.scrollToY(0)
            } else if scroll.following {
                if newBottom != oldBottom && abs(clipY - newBottom) >= 0.5 { scroll.scrollToY(newBottom) }
            } else if let anchor, text.textStorage!.length > 0 {
                let charIdx = min(anchor.charIndex, text.textStorage!.length - 1)
                let glyphIdx = manager.glyphIndexForCharacter(at: charIdx)
                let lineMinY = manager.lineFragmentRect(forGlyphAt: glyphIdx, effectiveRange: nil).minY + text.textContainerInset.height
                let targetY = min(max(0, lineMinY - anchor.offsetFromTop), newBottom)
                if abs(targetY - clipY) >= 0.5 { scroll.scrollToY(targetY) }
            }
        }
        if scroll.isHidden { scroll.isHidden = false }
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
