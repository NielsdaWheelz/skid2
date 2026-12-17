import AppKit
import SkidCore

extension NSPasteboard {
    func writePlain(_ text: String) {
        clearContents()
        setString(text, forType: .string)
    }
}

private extension NSRange {
    func at(_ offset: Int) -> NSRange { NSRange(location: location + offset, length: length) }
}

private extension ProjectedFragment {
    var overhang: CGFloat {
        switch box {
        case .code(let language): language.isEmpty ? 10 : 24
        case .user(let standing): standing == .idle ? 10 : 30
        case .quote: 10
        case nil: 0
        }
    }
    func boxRect(_ r: NSRect, x: CGFloat, width: CGFloat) -> NSRect {
        NSRect(x: x, y: r.minY - overhang, width: width, height: r.height + overhang + 10)
    }
    var prompt: Seq? { if case .user = box, case .text(let id, _) = id { id } else { nil } }
    var ledger: Bool { if case .ledgerRow = id { true } else { false } }
}

private extension BandDescriptor {
    func size(_ width: CGFloat) -> NSSize {
        let w = max(1, width - 28)
        switch self {
        case .marks(let strip, _, _, _, _, _): return NSSize(width: w, height: strip.height + 6)
        case .scope: return NSSize(width: width, height: 28)
        case .footer(_, _, let answer): return NSSize(width: w, height: answer ? 24 : 16)
        case .exit: return NSSize(width: w, height: 16)
        case .liveAnchor: return NSSize(width: w, height: 22)
        }
    }
}

// I3, I7: TextKit can measure during an edit, before the new fragment ranges exist.
final class BandAttachment: NSTextAttachmentCell {
    nonisolated let size: NSSize
    init(_ size: NSSize) { self.size = size; super.init(textCell: "") }
    required init(coder: NSCoder) { fatalError() }
    nonisolated override func cellFrame(for textContainer: NSTextContainer, proposedLineFragment: NSRect,
                                        glyphPosition: NSPoint, characterIndex: Int) -> NSRect { NSRect(origin: .zero, size: size) }
    nonisolated override func cellBaselineOffset() -> NSPoint { .zero }
    override func wantsToTrackMouse() -> Bool { false }
    override func draw(withFrame rect: NSRect, in view: NSView?, characterIndex i: Int, layoutManager: NSLayoutManager) {
        if let view = layoutManager.firstTextView as? TranscriptTextView, let band = view.owner.fragment(at: i)?.fragment.band {
            band.draw(rect, view.t)
        }
    }
}

final class TranscriptTextView: NSTextView {
    var owner: TranscriptViewController { delegate as! TranscriptViewController }
    override var textContainerOrigin: NSPoint { (delegate as? TranscriptViewController)?.origin ?? .zero }
    // I3, I7, I9: a dirty divider or border can lie entirely outside the glyphs.
    override func draw(_ dirtyRect: NSRect) {
        let origin = textContainerOrigin
        owner.decorate(in: dirtyRect, at: origin)
        super.draw(dirtyRect)
        owner.drawOverlay(in: dirtyRect, at: origin)
    }
    override func becomeFirstResponder() -> Bool {
        guard super.becomeFirstResponder() else { return false }
        owner.clearFocus()
        return true
    }
    override func mouseDown(with event: NSEvent) {
        if owner.activate(convert(event.locationInWindow, from: nil)) { return }
        owner.clearFocus() // I11: a question can own focus while this is already first responder.
        super.mouseDown(with: event)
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
    override var writablePasteboardTypes: [NSPasteboard.PasteboardType] { owner.selectedPlainText().isEmpty ? [] : [.string] }
    override func writeSelection(to board: NSPasteboard, types: [NSPasteboard.PasteboardType]) -> Bool {
        let plain = owner.selectedPlainText()
        guard types.contains(.string), !plain.isEmpty else { return false }
        board.clearContents()
        return board.setString(plain, forType: .string)
    }
    override func writeSelection(to board: NSPasteboard, type: NSPasteboard.PasteboardType) -> Bool {
        let plain = owner.selectedPlainText()
        return type == .string && !plain.isEmpty && board.setString(plain, forType: type)
    }
    override func menu(for event: NSEvent) -> NSMenu? {
        let menu = NSMenu(), app = owner.controller
        menu.addItem(withTitle: "Copy", action: #selector(copy(_:)), keyEquivalent: "c").target = self
        if app.canRunCommand(.quoteSelection) { menu.addItem(MenuItem("Quote in Reply") { app.run(.quoteSelection) }) }
        guard let lm = layoutManager, lm.numberOfGlyphs > 0 else { return menu }
        let point = convert(event.locationInWindow, from: nil), origin = textContainerOrigin
        let pt = NSPoint(x: point.x - origin.x, y: point.y - origin.y), container = owner.container
        let g = lm.glyphIndex(for: pt, in: container, fractionOfDistanceThroughGlyph: nil)
        guard g < lm.numberOfGlyphs else { return menu }
        let i = lm.characterIndexForGlyph(at: g)
        if let entry = owner.fragment(at: i), entry.fragment.isCode {
            let f = entry.fragment, r = owner.rect(entry.range, at: origin)
            if f.boxRect(r, x: origin.x, width: owner.width).contains(point) {
                menu.addItem(MenuItem("Copy Code Block") { NSPasteboard.general.writePlain(String(f.text.dropLast())) })
            }
        }
        if lm.boundingRect(forGlyphRange: NSRange(location: g, length: 1), in: container).contains(pt),
           let link = textStorage!.attribute(.link, at: i, effectiveRange: nil) as? URL {
            menu.addItem(MenuItem("Copy Link") { NSPasteboard.general.writePlain(link.absoluteString) })
        }
        return menu
    }
}

@MainActor final class TranscriptViewController: NSObject, NSTextViewDelegate {
    unowned let controller: AppController
    let view = Panel(), scroll = Scroll(), pill = NSButton()
    let textView = TranscriptTextView(usingTextLayoutManager: false)
    private var partialTask: Task<Void, Never>? // I8: coalesce bursts between full renders.
    private var timer: Timer? // I7: clocks advance without wire events.
    private(set) var pendingPlacement = true // I9, I10: wait for complete root history.
    private var openLedgers: Set<Seq> = [] // I7: manual disclosure across backfill.
    private(set) var fragments: [EmittedFragment] = [] // I3–I5: storage provenance and old coordinates.
    private var matches: [TranscriptHit] = [] // I6: recover hit identity before passive reindexing.
    isolated deinit { timer?.invalidate() }

    init(_ controller: AppController) {
        self.controller = controller
        super.init()
        layoutManager.allowsNonContiguousLayout = false
        container.lineFragmentPadding = 0
        container.widthTracksTextView = false
        textView.isEditable = false
        textView.isSelectable = true
        textView.isRichText = false
        textView.drawsBackground = false
        textView.usesFindBar = false
        textView.isHorizontallyResizable = false
        textView.isVerticallyResizable = false
        textView.linkTextAttributes = [.cursor: NSCursor.pointingHand]
        textView.delegate = self
        scroll.autoresizingMask = []
        scroll.documentView = textView
        pill.isHidden = true
        pill.target = self
        pill.action = #selector(jumpToTail)
        pill.isBordered = false
        pill.lineBreakMode = .byTruncatingMiddle
        view.subviews = [scroll, pill]
    }

    var layoutManager: NSLayoutManager { textView.layoutManager! }
    var container: NSTextContainer { textView.textContainer! }
    var storage: NSTextStorage { textView.textStorage! }
    var width: CGFloat { container.size.width }
    var scrollY: CGFloat { scroll.contentView.bounds.minY }
    var isNearBottom: Bool { textView.bounds.maxY - scroll.documentVisibleRect.maxY <= 24 }
    var findCount: Int { matches.count }
    var activeHit: TranscriptHit? {
        guard !controller.showDiff, case .find(_, let i?) = controller.overlay, matches.indices.contains(i) else { return nil }
        return matches[i]
    }
    private var store: SkidStore { controller.store! }
    private var root: Bool { controller.inspectedScope == nil }
    var feed: TurnFeed { controller.inspectedScope?.feed ?? store.feed }
    private var partials: [Skid_V1_MessageRole: String] { root ? store.selectedPartials : [:] }
    private var pending: Set<RawUTF8> { Set((controller.selectedSession?.pendingInteractions ?? []).map { RawUTF8($0.providerRequestID) }) }
    private var nowMs: Int64 { Int64(Date().timeIntervalSince1970 * 1000) }
    func fragment(at i: Int) -> EmittedFragment? { fragments.first { NSLocationInRange(i, $0.range) } }
    func item(_ id: FragmentID) -> EmittedFragment? { fragments.first { $0.fragment.id == id } }
    private var selection: [NSRange] { textView.selectedRanges.map(\.rangeValue) }
    func clearSelection() { textView.setSelectedRange(NSRange(location: 0, length: 0)) }
    func clearFocus() {
        if controller.focus != nil { controller.focus = nil; controller.render() }
    }
    func selectedPlainText() -> String {
        serializeClipboard(storageText: storage.string as NSString, ranges: selection, fragments: fragments)
    }
    private var turns: [Turn] { feed.rows.compactMap { if case .turn(let t) = $0 { t } else { nil } } }
    var copyableTurn: Turn? {
        if textView.window?.firstResponder === textView {
            let ranges = selection
            let ids = Set(fragments.compactMap { f in ranges.contains { NSIntersectionRange($0, f.range).length > 0 } ? f.fragment.turnID : nil })
            if let turn = turns.first(where: { ids.contains($0.id) && !$0.saidMarkdown.isEmpty }) { return turn }
        }
        return turns.last { !$0.saidMarkdown.isEmpty }
    }
    func textView(_ textView: NSTextView, clickedOnLink link: Any, at charIndex: Int) -> Bool {
        guard let url = link as? URL, sessionLink(url) else { return false }
        controller.selectSession(url.lastPathComponent)
        return true
    }
    func sessionLink(_ url: URL) -> Bool { (url.scheme == nil || url.scheme == "skid") && store.sessions[url.lastPathComponent] != nil }

    func reset() {
        scroll.onScroll = nil
        partialTask?.cancel()
        partialTask = nil
        timer?.invalidate()
        timer = nil
        pendingPlacement = true
        openLedgers.removeAll()
        clearSelection()
        fragments.removeAll()
        matches.removeAll()
        storage.deleteCharacters(in: NSRange(location: 0, length: storage.length))
        pill.isHidden = true
    }

    func becameVisible(_ store: SkidStore) {
        let pending = pendingPlacement
        if !controller.isFindOpen, store.visitUnreadAnchor == nil { pendingPlacement = true }
        store.onTranscriptBecameVisible()
        if store.visitUnreadAnchor == nil { pendingPlacement = pending }
    }

    func partialsChanged() {
        guard root, partialTask == nil else { return }
        partialTask = Task { [weak self] in
            try? await Task.sleep(for: .seconds(1.0 / 30))
            guard let self, !Task.isCancelled else { return }
            render(controller.layout)
        }
    }

    // I9: the empty clock's last line can end above a wrapped object in the same row.
    var contentHeight: CGFloat {
        guard let last = fragments.last else { return 0 }
        let lm = layoutManager
        var y = lm.extraLineFragmentTextContainer === container ? lm.extraLineFragmentRect.minY : lm.usedRect(for: container).maxY
        let cells = last.fragment.tableCells
        for cell in cells.reversed().prefix(while: { $0.row == cells.last!.row }) {
            let g = lm.glyphIndexForCharacter(at: last.range.location + NSMaxRange(cell.range) - 1)
            y = max(y, lm.lineFragmentRect(forGlyphAt: g, effectiveRange: nil).maxY + (last.fragment.ledger ? 3 : 6))
        }
        return ceil(y)
    }
    private var top: CGFloat { max(12, (fragments.first?.fragment.overhang ?? 0) + (fragments.first?.fragment.hasDivider == true ? 28 : 0)) }
    private var bottom: CGFloat { fragments.last?.fragment.box == nil ? 12 : 22 }
    var origin: NSPoint {
        guard !fragments.isEmpty else { return .zero }
        let l = controller.layout
        return NSPoint(x: l.blockX - l.L, y: max(top, textView.bounds.height - contentHeight - bottom))
    }
    func rect(_ range: NSRange) -> NSRect { rect(range, at: origin) }
    func rect(_ range: NSRange, at p: NSPoint) -> NSRect {
        let g = layoutManager.glyphRange(forCharacterRange: range, actualCharacterRange: nil)
        return layoutManager.boundingRect(forGlyphRange: g, in: container).offsetBy(dx: p.x, dy: p.y)
    }
    func bandRect(_ f: EmittedFragment, at p: NSPoint) -> NSRect {
        let g = layoutManager.glyphIndexForCharacter(at: f.range.location)
        let line = layoutManager.lineFragmentRect(forGlyphAt: g, effectiveRange: nil)
        let loc = layoutManager.location(forGlyphAt: g), size = f.fragment.band!.size(width)
        return NSRect(x: p.x + line.minX + loc.x, y: p.y + line.minY + loc.y - size.height, width: size.width, height: size.height)
    }
    // I5, I6, I11: NSWindow changes the responder before the text view gets mouseDown.
    func quietClick(at windowPoint: NSPoint) -> Bool {
        let p = origin, point = textView.convert(windowPoint, from: nil)
        for f in fragments {
            if case .marks(_, _, _, false, true, _) = f.fragment.band, bandRect(f, at: p).contains(point) { return true }
            if case .footer(_, _, true) = f.fragment.band, copyRect(bandRect(f, at: p)).contains(point) {
                NSPasteboard.general.writePlain(turns.first { $0.id == f.fragment.turnID }!.answerMarkdown)
                controller.statusNotice = .info("copied")
                return true
            }
        }
        return false
    }
    func activate(_ point: NSPoint) -> Bool {
        let p = origin
        for f in fragments where f.fragment.band != nil && bandRect(f, at: p).contains(point) {
            switch f.fragment.band {
            case .scope(let id, _, _): controller.inspectScope(id)
            case .marks(_, _, _, let manual, let opened, let ids):
                if manual { openLedgers.subtract(ids) }
                else if !opened { openLedgers.formUnion(ids) }
                else { return true }
                controller.focus = nil
                controller.render()
            default: return false
            }
            return true
        }
        return false
    }

    private func jump(_ y: CGFloat) {
        if root { pendingPlacement = false }
        textView.scroll(NSPoint(x: 0, y: y))
        controller.reevaluateRead()
    }
    @objc func jumpToTail() { jump(textView.bounds.maxY) }
    func jumpToPlan(_ id: Seq) {
        if let plan = item(.text(id, -1)) { jump(rect(plan.range).minY - scroll.contentSize.height / 2) }
    }
    var activeRange: NSRange? {
        guard let hit = activeHit, let f = item(hit.fragment) else { return nil }
        return hit.range.at(f.range.location)
    }
    private typealias Anchor = (FragmentID, Int, CGFloat)
    private func captureAnchors(at p: NSPoint) -> (Anchor?, [Anchor]) {
        let visible = scroll.documentVisibleRect
        let bounds = NSRect(x: 0, y: visible.minY - p.y, width: width, height: visible.height)
        let glyphs = layoutManager.glyphRange(forBoundingRect: bounds, in: container)
        let chars = layoutManager.characterRange(forGlyphRange: glyphs, actualGlyphRange: nil)
        func anchor(_ f: EmittedFragment, _ range: NSRange) -> Anchor? {
            let part = NSIntersectionRange(range, chars)
            guard part.length > 0 else { return nil }
            let span = layoutManager.glyphRange(forCharacterRange: part, actualCharacterRange: nil)
            var result: Anchor?
            layoutManager.enumerateLineFragments(forGlyphRange: span) { [self] _, _, _, lineGlyphs, stop in
                let charIndex = max(part.location, layoutManager.characterIndexForGlyph(at: lineGlyphs.location))
                let glyph = rect(NSRange(location: charIndex, length: 1), at: p)
                guard glyph.maxY > visible.minY, glyph.minY < visible.maxY else { return }
                result = (f.fragment.id, charIndex - f.range.location, glyph.minY - visible.minY)
                stop.pointee = true
            }
            return result
        }
        let findAnchor = activeHit.flatMap { hit in
            item(hit.fragment).flatMap { anchor($0, hit.range.at($0.range.location)) }
        }
        return (findAnchor, fragments.compactMap { anchor($0, $0.range) })
    }
    private func refreshPill(_ now: Int64) {
        pill.isHidden = true
        guard root, !scroll.isHidden, !controller.isFindOpen, !isNearBottom,
              let status = tailStatus(feed: feed, partials: partials, pendingIDs: pending, nowMs: now, unreadCount: store.unreadBelowCount) else { return }
        let title = switch status { case .live(let s): s; case .unread(let n): "↓ \(n) new" }
        pill.attributedTitle = NSAttributedString(string: title + "   ⌘↓", attributes: [.font: TypeStyle(12, 16).font, .foregroundColor: view.t.ink])
        let w = min(width, ceil(pill.attributedTitle.size().width) + 20)
        pill.frame = NSRect(x: origin.x + width - w, y: view.bounds.height - 24, width: w, height: 24)
        pill.paint(view.t.paper.blended(withFraction: view.t.tokens.tint, of: view.t.ink)!)
        pill.isHidden = false
    }
    private var beats: [Beat] { turns.flatMap { $0.work.compactMap { if case .beat(let b) = $0 { b } else { nil } } } }

    func render(_ layout: PageShellLayout, restoringRootY: CGFloat? = nil, revealFind: Bool = false, columnShifted: Bool = false) {
        partialTask?.cancel()
        partialTask = nil
        update(nowMs, layout, restoringRootY, revealFind, columnShifted: columnShifted)
        let ids = pending
        if controller.isTranscriptVisible && (feed.liveTurn != nil || partials.values.contains { !$0.isEmpty } ||
            beats.contains { $0.deeds.contains { $0.active(pendingIDs: ids) } }) {
            if timer == nil {
                timer = Timer.scheduledTimer(withTimeInterval: 0.5, repeats: true) { [weak self] _ in
                    MainActor.assumeIsolated { if let self { self.tick(now: self.nowMs) } }
                }
                timer?.tolerance = 0.05
            }
        } else { timer?.invalidate(); timer = nil }
    }
    func tick(now: Int64) { update(now, nil, nil, false) }

    private typealias Change = (old: ProjectedFragment, new: EmittedFragment)

    // I9, I10: render and clock ticks share one settled placement and read decision.
    private func update(_ now: Int64, _ layout: PageShellLayout?, _ restoring: CGFloat?, _ reveal: Bool, columnShifted: Bool = false) {
        let rootPending = root && pendingPlacement, visible = controller.isTranscriptVisible && !controller.isFindOpen
        let follow = visible && isNearBottom, oldHeight = textView.bounds.height
        let oldOrigin = origin
        let preserve = !follow && !rootPending && restoring == nil && oldHeight > 0
        let (findAnchor, anchors) = preserve ? captureAnchors(at: oldOrigin) : (nil, [])
        let oldPen = penRect(at: oldOrigin), oldBrackets = brackets(at: oldOrigin)
        let oldDivider = dividerRect(at: oldOrigin)
        scroll.onScroll = nil
        let changes: [Change]
        if let layout {
            scroll.frame = view.bounds
            scroll.isHidden = controller.showDiff
            changes = sync(now, max(1, layout.blockW), reveal)
        } else { changes = advance(now) }
        layoutManager.ensureLayout(for: container)
        let height = scroll.contentSize.height
        textView.frame.size = NSSize(width: scroll.contentSize.width, height: max(height, top + contentHeight + bottom))
        // I3, I7, I9: AppKit caches the origin even when a short document grows inside the same frame.
        let newOrigin = origin
        if columnShifted || newOrigin != oldOrigin {
            textView.invalidateTextContainerOrigin()
            textView.needsDisplay = true
        } else {
            let pen = penRect(at: newOrigin), divider = dividerRect(at: newOrigin), segments = brackets(at: newOrigin)
            if let oldPen, oldPen != pen { textView.setNeedsDisplay(oldPen) }
            if let pen, pen != oldPen || layout == nil { textView.setNeedsDisplay(pen) }
            for (a, b) in [(oldBrackets, segments), (segments, oldBrackets)] {
                for (i, s) in a.enumerated() where !b.indices.contains(i) || b[i] != s {
                    textView.setNeedsDisplay(NSRect(x: newOrigin.x, y: s.top, width: 6, height: s.bottom - s.top))
                }
            }
            if oldDivider != divider {
                if let oldDivider { textView.setNeedsDisplay(oldDivider) }
                if let divider { textView.setNeedsDisplay(divider) }
            }
            for (old, new) in changes { invalidate(old, new, at: newOrigin) }
        }
        if reveal, let range = activeRange {
            if root { pendingPlacement = false }
            textView.scroll(NSPoint(x: 0, y: rect(range).midY - height / 2))
        } else if let restoring { textView.scroll(NSPoint(x: 0, y: restoring)) }
        else if rootPending && visible {
            if store.history == .complete {
                let y = dividerRect(at: newOrigin).map { $0.minY - height / 3 }
                textView.scroll(NSPoint(x: 0, y: y ?? textView.bounds.height))
                pendingPlacement = false
            } else if store.visitUnreadAnchor == nil { textView.scroll(NSPoint(x: 0, y: textView.bounds.height)) }
        } else if follow { textView.scroll(NSPoint(x: 0, y: textView.bounds.height)) }
        else {
            // I6, I9: sync checks fragment and range. Backfill can change just the disclosure key.
            var anchors = anchors
            if activeHit != nil, let findAnchor { anchors.insert(findAnchor, at: 0) }
            for (id, offset, y) in anchors {
                guard let f = item(id), offset < f.range.length else { continue }
                let line = rect(NSRange(location: f.range.location + offset, length: 1), at: newOrigin)
                textView.scroll(NSPoint(x: 0, y: line.minY - min(y, height - line.height)))
                break
            }
        }
        refreshPill(now)
        controller.reevaluateRead()
        scroll.onScroll = { [weak self] in
            guard let self else { return }
            if root { pendingPlacement = false }
            refreshPill(nowMs)
            controller.reevaluateRead()
        }
    }

    // I7: a clock digit change needs the same selection transaction as a wire event.
    private func advance(_ now: Int64) -> [Change] {
        let ids = pending, streaming = partials.values.contains { !$0.isEmpty }
        let active = beats.filter { !$0.deeds.isEmpty && ($0.closedMs == nil || $0.deeds.contains { $0.active(pendingIDs: ids) }) }
        let rows = Dictionary(uniqueKeysWithValues: active.flatMap { b in b.deeds.map { ($0.id, (beat: b, deed: $0)) } })
        for (f, _) in fragments {
            if let status = f.excludedSearchRange, case .ledgerRow(let key) = f.id,
               let deed = rows[key]?.deed,
               (f.text as NSString).substring(with: status) != formatDuration(seconds: deed.seconds(until: now)) + "\n" {
                return sync(now, width, false)
            }
        }
        var changes: [Change] = []
        for i in fragments.indices {
            let (old, range) = fragments[i]
            let key: Seq
            switch old.id { case .band(.marks, let k), .ledgerRow(let k): key = k; default: continue }
            guard let row = rows[key] else { continue }
            fragments[i].fragment.tick(beat: row.beat, deed: row.deed, width: width, pending: ids, now: now, streaming: streaming)
            let f = fragments[i].fragment
            if let band = f.band, band.size(width) != old.band?.size(width) {
                let cell = NSRange(location: range.location, length: 1)
                storage.beginEditing()
                attach(band, at: cell)
                storage.endEditing()
                layoutManager.invalidateLayout(forCharacterRange: range, actualCharacterRange: nil)
            }
            if old.band != f.band || old.margin != f.margin { changes.append((old, fragments[i])) }
        }
        return changes
    }

    private func invalidate(_ old: ProjectedFragment, _ new: EmittedFragment, at p: NSPoint) {
        let f = new.fragment
        if old.band != f.band { textView.setNeedsDisplay(bandRect(new, at: p)) }
        if old.margin != f.margin {
            let r = rect(new.range, at: p)
            textView.setNeedsDisplay(NSRect(x: p.x + (f.ledger ? 14 : 0), y: r.minY, width: f.ledger ? 40 : width, height: r.height))
        }
        if old.box != f.box {
            let r = rect(new.range, at: p), pad = max(old.overhang, f.overhang)
            textView.setNeedsDisplay(NSRect(x: p.x, y: r.minY - pad, width: width, height: r.height + pad + 12))
        }
    }

    private func sync(_ now: Int64, _ w: CGFloat, _ reveal: Bool) -> [Change] {
        let query: String, index: Int?
        if !controller.showDiff, case .find(let q, let i) = controller.overlay { (query, index) = (q, i) }
        else { (query, index) = ("", nil) }
        let session = root ? controller.selectedSession : nil
        let projected = projectTranscript(feed: feed, partials: partials, pendingIDs: pending, openLedgers: openLedgers,
            includeClosedLedgers: !query.isEmpty, divider: root ? store.unreadDividerTarget : nil, nowMs: now, blockWidth: w,
            isFailed: session?.phase == .failed, isWakeable: session.map { $0.isTerminal && isWakeCandidate($0, hosts: store.hosts) } == true)
        let found = findTranscriptMatches(in: projected, query: query)
        let previous = activeHit
        matches = found.matches
        let current = reveal ? (matches.isEmpty ? nil : (index ?? 0) % matches.count) : previous.flatMap { old in
            matches.firstIndex { $0.fragment == old.fragment && $0.range == old.range }
        }
        if current != index { controller.setOverlay(.find(query: query, activeIndex: current)) }
        let doc = found.displayed(in: projected, activeTempLedger: activeHit?.tempLedgerID)
        let old = fragments, selected = selection, t = view.t
        let next = emittedFragments(doc)
        let (pairs, edits) = transcriptEdits(old: old, new: next)
        let restyle = w != width || textView.selectedTextAttributes[.backgroundColor] as? NSColor != t.tint2
        if restyle {
            container.size = NSSize(width: w, height: .greatestFiniteMagnitude)
            textView.selectedTextAttributes = [.backgroundColor: t.tint2]
        }
        storage.beginEditing()
        for e in edits.reversed() {
            storage.replaceCharacters(in: NSRange(location: e.oldStart, length: e.oldText.utf16.count), with: e.newText)
        }
        // I4: a changing clock keeps the native table. A new row order needs one common table.
        let sameRows = old.lazy.filter { $0.fragment.ledger }.elementsEqual(doc.lazy.filter(\.ledger)) { a, b in
            a.fragment.id == b.id && a.fragment.tableCells[0].row == b.tableCells[0].row
        }
        var table: NSTextTable?, changes: [Change] = []
        for (j, (f, range)) in next.enumerated() {
            let prior = pairs[j].map { old[$0].fragment }
            if let prior, prior.band != f.band || prior.margin != f.margin || prior.box != f.box {
                changes.append((prior, next[j]))
            }
            if f.tableCells.first?.row == 0 { table = nil }
            if !restyle, !f.ledger || sameRows, let prior, f.topGap == prior.topGap {
                if f.band != nil, f.band?.size(w) == prior.band?.size(w) { continue }
                // I6, I7: a ticking margin mark changes no cell attributes.
                if case .ledger(_, let failed, let dir, let name) = f.margin,
                   case .ledger(_, failed, dir, name) = prior.margin,
                   f.tableCells == prior.tableCells, f.text.utf8.elementsEqual(prior.text.utf8) { continue }
                if f == prior, f.text.utf8.elementsEqual(prior.text.utf8),
                   !f.runs.contains(where: { run in
                       guard let url = run.link else { return false }
                       return sessionLink(url) == (storage.attribute(.underlineStyle, at: range.location + run.range.location, effectiveRange: nil) != nil)
                   }) { continue }
                if f.ledger {
                    let style = storage.attribute(.paragraphStyle, at: NSMaxRange(range) - 1, effectiveRange: nil) as! NSParagraphStyle
                    table = (style.textBlocks[0] as! NSTextTableBlock).table
                }
            }
            apply(f, range, &table)
        }
        fragments = next
        storage.endEditing()
        let length = storage.length
        if !edits.isEmpty {
            let mapped = remapSelection(oldRanges: selected, oldFragments: old.map { ($0.fragment.id, $0.range) },
                                        newFragments: next.map { ($0.fragment.id, $0.range) }, hunks: edits, newLength: length)
            if mapped != selection { textView.selectedRanges = mapped.map(NSValue.init(range:)) }
        }
        layoutManager.removeTemporaryAttribute(.backgroundColor, forCharacterRange: NSRange(location: 0, length: length))
        guard !matches.isEmpty else { return changes }
        let offsets = Dictionary(uniqueKeysWithValues: next.map { ($0.fragment.id, $0.range.location) })
        for (i, hit) in matches.enumerated() {
            if let offset = offsets[hit.fragment] {
                layoutManager.addTemporaryAttribute(.backgroundColor, value: i == current ? t.tint2 : t.tint, forCharacterRange: hit.range.at(offset))
            }
        }
        return changes
    }

    private func attach(_ band: BandDescriptor, at range: NSRange) {
        let attachment = NSTextAttachment()
        attachment.attachmentCell = BandAttachment(band.size(width))
        storage.addAttribute(.attachment, value: attachment, range: range)
    }

    private func apply(_ f: ProjectedFragment, _ range: NSRange, _ table: inout NSTextTable?) {
        if !f.tableCells.isEmpty { return applyTable(f, range.location, &table) }
        let t = view.t, p = NSMutableParagraphStyle()
        var size: CGFloat = f.style == .heading ? 16 : 14, height: CGFloat = f.style == .heading ? 24 : 22
        var weight = f.style == .body ? 400 : 700, color = t.ink
        p.headIndent = 14; p.tailIndent = -14
        if f.style == .meta { size = 12; height = 16; weight = 550; color = t.mid }
        if f.isCode { size = 12.5; height = 20; p.headIndent = 20 }
        if case .user(let standing) = f.box, case .text(_, let part) = f.id {
            p.headIndent = (width < 600 ? 48 : 96) + (part == -1 ? 34 : 14)
            if part != 0 { size = 12 }
            if part == -1 { height = 16; color = t.mid }
            else { weight = 550; color = standing == .waiting ? t.mid : t.ink }
        }
        if f.band != nil {
            height = 0
            if case .scope = f.band { p.headIndent = 0; p.tailIndent = 0 }
        }
        switch f.margin {
        case .list(let depth, let marker): p.headIndent += CGFloat(depth * 18) + (marker == "–" ? 0 : 22)
        case .error: p.headIndent = f.isWorking ? 32 : 14; color = t.bad
        case .exit(_, let wake): p.headIndent = 92; p.tailIndent = wake ? -182 : -14; size = 12; height = 16; color = t.mid
        default: break
        }
        let base = TypeStyle(size, height, weight, mono: f.isCode, italic: f.isThought)
        p.minimumLineHeight = height; p.maximumLineHeight = height
        p.firstLineHeadIndent = p.headIndent
        if case .list(_, let marker) = f.margin { p.firstLineHeadIndent -= (marker + " ").size(withAttributes: base.attributes).width }
        let cell = NSRange(location: range.location, length: 1)
        let previous = storage.attribute(.attachment, at: range.location, effectiveRange: nil) as? NSTextAttachment
        storage.setAttributes([.font: base.font, .foregroundColor: color, .paragraphStyle: p, .baselineOffset: base.extra / 2], range: range)
        if let band = f.band {
            if let previous, (previous.attachmentCell as? BandAttachment)?.size == band.size(width) {
                storage.addAttribute(.attachment, value: previous, range: cell)
            } else { attach(band, at: cell) }
        }
        if f.topGap > 0 {
            let first = (storage.string as NSString).paragraphRange(for: cell)
            let top = p.mutableCopy() as! NSMutableParagraphStyle
            top.paragraphSpacingBefore = f.topGap
            storage.addAttribute(.paragraphStyle, value: top, range: first)
        }
        for run in f.runs {
            apply(run, at: range.location, size: size, height: height, weight: weight, thought: f.isThought)
        }
    }

    private func apply(_ run: InlineRun, at offset: Int, size: CGFloat, height: CGFloat, weight: Int, thought: Bool) {
        let t = view.t, intent = run.intent, code = intent.contains(.code)
        let style = TypeStyle(code ? 12.5 : size, height, intent.contains(.stronglyEmphasized) ? 700 : weight,
                              mono: code, italic: thought || intent.contains(.emphasized))
        var attrs: [NSAttributedString.Key: Any] = [.font: style.font]
        if code { attrs[.backgroundColor] = t.tint; attrs[.baselineOffset] = style.extra / 2 }
        if intent.contains(.strikethrough) { attrs[.strikethroughStyle] = NSUnderlineStyle.single.rawValue }
        if let url = run.link {
            attrs[.link] = url
            if sessionLink(url) { attrs[.backgroundColor] = t.tint }
            else { attrs[.underlineStyle] = NSUnderlineStyle.single.rawValue }
        }
        storage.addAttributes(attrs, range: run.range.at(offset))
    }

    private func applyTable(_ f: ProjectedFragment, _ base: Int, _ shared: inout NSTextTable?) {
        let ledger = f.ledger, cells = f.tableCells, t = view.t
        let table = shared ?? NSTextTable()
        if shared == nil {
            shared = table
            table.numberOfColumns = cells.prefix { $0.row == 0 }.count
            table.collapsesBorders = true
            table.hidesEmptyCells = true
            table.layoutAlgorithm = .fixedLayoutAlgorithm
            table.setWidth(f.topGap, type: .absoluteValueType, for: .margin, edge: .minY)
            table.setWidth(ledger ? 54 : 14, type: .absoluteValueType, for: .margin, edge: .minX)
            table.setWidth(14, type: .absoluteValueType, for: .margin, edge: .maxX)
        }
        var widths: [CGFloat] = [48, max(1, width - 296), 140, 40]
        if !ledger {
            widths = Array(repeating: 6, count: table.numberOfColumns)
            for c in cells { widths[c.col] = max(widths[c.col], min(32, CGFloat(c.range.length - 1))) }
            let sum = widths.reduce(0, +)
            widths = widths.map { 100 * $0 / sum }
        }
        var runs = f.runs[...]
        for c in cells {
            let block = NSTextTableBlock(table: table, startingRow: c.row, rowSpan: 1, startingColumn: c.col, columnSpan: c.colSpan)
            block.setValue(c.colSpan > 1 ? 100 : widths[c.col], type: ledger ? .absoluteValueType : .percentageValueType, for: .width)
            for edge in [NSRectEdge.minY, .maxY] { block.setWidth(ledger ? 3 : 5, type: .absoluteValueType, for: .padding, edge: edge) }
            if !ledger {
                block.setWidth(1, type: .absoluteValueType, for: .border, edge: .maxY)
                block.setBorderColor(c.row == 0 ? t.ink : t.faint, for: .maxY)
            }
            let p = NSMutableParagraphStyle(), span = c.range.at(base)
            p.textBlocks = [block]
            p.alignment = switch c.alignment { case .left: .left; case .center: .center; case .right: .right }
            let small = ledger || c.row == 0, size: CGFloat = small ? 12 : 13
            p.minimumLineHeight = small ? 16 : 20
            storage.setAttributes([.paragraphStyle: p, .foregroundColor: small ? t.mid : t.ink,
                                   .font: TypeStyle(size, p.minimumLineHeight, italic: f.isThought).font], range: span)
            while let run = runs.first, run.range.location < NSMaxRange(c.range) {
                apply(run, at: base, size: size, height: p.minimumLineHeight, weight: 400, thought: f.isThought)
                runs.removeFirst()
            }
            if case .ledger(_, let failed, let dir, let name) = f.margin {
                if c.col == 1 {
                    storage.addAttribute(.font, value: TypeStyle(11, 16, mono: true).font, range: NSRange(location: span.location, length: dir + name))
                    storage.addAttribute(.foregroundColor, value: t.ink, range: NSRange(location: span.location + dir, length: name))
                } else if c.col == 2 && failed {
                    storage.addAttribute(.foregroundColor, value: t.bad, range: NSRange(location: span.location, length: 6))
                }
            }
        }
    }
}

private func copyRect(_ r: NSRect) -> NSRect { NSRect(x: r.maxX - 40, y: r.minY, width: 40, height: r.height) }

@MainActor private func label(_ text: String, _ r: NSRect, _ color: NSColor, _ align: NSTextAlignment = .left, mono: Bool = false) {
    let p = NSMutableParagraphStyle()
    p.alignment = align
    p.lineBreakMode = .byTruncatingTail
    text.draw(in: r.insetBy(dx: 0, dy: (r.height - 16) / 2),
              withAttributes: [.font: TypeStyle(mono ? 11 : 12, 16, mono: mono).font, .foregroundColor: color, .paragraphStyle: p])
}

private extension StripMark {
    @MainActor func draw(_ t: AppTheme, _ x: CGFloat, _ y: CGFloat) {
        let color = switch tone { case .mid: t.mid; case .ink: t.ink; case .good: t.good; case .bad: t.bad }
        color.set()
        let r = rect.offsetBy(dx: x, dy: y)
        if hollow { r.frame(withWidth: 1) } else { r.fill() }
    }
}

private extension BandDescriptor {
    @MainActor func draw(_ r: NSRect, _ t: AppTheme) {
        switch self {
        case .scope(_, let title, let status):
            t.tint.setFill(); r.fill()
            label(title, r.insetBy(dx: 14, dy: 0).divided(atDistance: 108, from: .maxXEdge).remainder, t.ink)
            label("\(status)  →", r.insetBy(dx: 14, dy: 0), status == .failed ? t.bad : t.mid, .right)
        case .footer(let word, let elapsed, let answer):
            label(word, r, t.mid)
            label(elapsed, answer ? r.divided(atDistance: 46, from: .maxXEdge).remainder : r, t.mid, .right)
            if answer { label("copy", copyRect(r), t.mid, .center) }
        case .exit(let stamp, let wake):
            label(stamp, r, stamp.hasPrefix("failed") ? t.bad : t.mid)
            if wake { label("send a message to wake it", r, t.mid, .right) }
        case .liveAnchor: break
        case .marks(let strip, let readout, let hits, _, let opened, _):
            if opened { t.tint.setFill(); r.fill() }
            for mark in strip.marks { mark.draw(t, r.minX, r.minY + 3) }
            let left = r.minX + strip.width + 8
            var line = NSRect(x: left, y: r.maxY - 19, width: r.maxX - left, height: 16)
            if hits > 0 {
                let chip = line.divided(atDistance: 72, from: .maxXEdge)
                t.ink.set(); chip.slice.frame(withWidth: 1)
                label("\(hits) found", chip.slice, t.ink, .center)
                line = chip.remainder
            }
            switch readout {
            case .idle: break
            case .summary(let count, let exceptions): label(([count] + exceptions).joined(separator: " · "), line, t.mid)
            case .failed(let object): label("failed " + object, line, t.bad, .right)
            case .running(let name, let suffix), .waiting(let name, let suffix):
                let parts = line.insetBy(dx: 4, dy: 0).divided(atDistance: ceil(suffix.size(withAttributes: TypeStyle(12, 16).attributes).width) + 6, from: .maxXEdge)
                label(name, parts.remainder, t.mid, .right, mono: true)
                label(suffix, parts.slice, t.ink, .right)
            }
        }
    }
}

extension TranscriptViewController {
    fileprivate func drawOverlay(in dirtyRect: NSRect, at origin: NSPoint) {
        if let range = activeRange {
            let r = rect(range, at: origin)
            if r.intersects(dirtyRect) { view.t.ink.set(); r.frame(withWidth: 1) }
        }
        if NSWorkspace.shared.accessibilityDisplayShouldReduceMotion || Int(floor(CACurrentMediaTime() * 2)) & 1 == 0,
           let pen = penRect(at: origin), pen.intersects(dirtyRect) {
            view.t.good.setFill(); pen.fill()
        }
    }

    // I7, I8: during a render the feed is already new. Snapshot the old pen and
    // settled brackets from the same emitted document that supplied their glyphs.
    func penRect(at p: NSPoint) -> NSRect? {
        guard let f = item(.partial(.assistant)) ?? item(.partial(.thought)) ??
            fragments.last(where: { $0.fragment.turnID != nil && !$0.fragment.ledger }) else { return nil }
        if case .marks(let strip, _, _, _, _, _) = f.fragment.band, let pen = strip.penOrigin {
            let r = bandRect(f, at: p)
            return NSRect(x: r.minX + pen.x, y: r.minY + 3 + pen.y, width: 8, height: 2)
        }
        switch f.fragment.id {
        case .partial, .band(.liveAnchor, _): break
        case .text where f.fragment.isThought || (!f.fragment.isWorking && f.fragment.prompt == nil): break
        default: return nil
        }
        let r = rect(NSRange(location: NSMaxRange(f.range) - 1, length: 1), at: p)
        return NSRect(x: f.fragment.band == nil ? r.minX : p.x + 14, y: r.maxY - 6, width: 8, height: 2)
    }

    func dividerY(_ f: EmittedFragment, at p: NSPoint) -> CGFloat { rect(f.range, at: p).minY - f.fragment.overhang - 28 }
    private func dividerRect(at p: NSPoint) -> NSRect? {
        fragments.first { $0.fragment.hasDivider }.map { NSRect(x: p.x, y: dividerY($0, at: p), width: width, height: 28) }
    }

    func brackets(at p: NSPoint) -> [(top: CGFloat, bottom: CGFloat, settled: Bool)] {
        let settled = Set(fragments.compactMap { if case .band(.footer, let id) = $0.fragment.id { id } else { nil } })
        var segments: [(CGFloat, CGFloat, Bool)] = []
        var i = 0
        while i < fragments.count {
            let first = fragments[i]
            i += 1
            guard first.fragment.isWorking else { continue }
            let id = first.fragment.turnID
            while i < fragments.count, fragments[i].fragment.isWorking, fragments[i].fragment.turnID == id { i += 1 }
            segments.append((rect(first.range, at: p).minY, rect(fragments[i - 1].range, at: p).maxY,
                             id.map(settled.contains) == true))
        }
        return segments
    }

    fileprivate func decorate(in dirtyRect: NSRect, at origin: NSPoint) {
        guard !fragments.isEmpty else { return }
        let t = view.t, x = origin.x, w = width
        let y0 = max(0, dirtyRect.minY - origin.y - 12), y1 = max(y0, dirtyRect.maxY - origin.y + 60)
        let band = NSRect(x: 0, y: y0, width: w, height: y1 - y0)
        let glyphs = layoutManager.glyphRange(forBoundingRectWithoutAdditionalLayout: band, in: container)
        let chars = layoutManager.characterRange(forGlyphRange: glyphs, actualGlyphRange: nil)
        if dirtyRect.minX < x + 6 {
            for (top, bottom, settled) in brackets(at: origin) where bottom > dirtyRect.minY && top < dirtyRect.maxY {
                let end = bottom - (settled ? 4 : 0)
                t.mid.setFill()
                NSRect(x: x, y: top + 4, width: 1, height: end - top - 4).fill()
                NSRect(x: x, y: top + 4, width: 5, height: 1).fill()
                if settled { NSRect(x: x, y: end - 1, width: 5, height: 1).fill() }
            }
        }
        for (i, entry) in fragments.enumerated() {
            let (f, span) = entry
            let groupEnd: EmittedFragment?
            if let prompt = f.prompt, i == 0 || fragments[i - 1].fragment.prompt != prompt {
                groupEnd = fragments[i...].prefix { $0.fragment.prompt == prompt }.last
            } else { groupEnd = nil }
            let group = groupEnd.map { NSUnionRange(span, $0.range) } ?? span
            guard NSIntersectionRange(group, chars).length > 0 else { continue }
            let r = rect(span, at: origin), y = r.minY
            if f.hasDivider {
                let dy = dividerY(entry, at: origin)
                label("new since you were here", NSRect(x: x + 14, y: dy, width: 148, height: 16), t.mid)
                t.faint.setFill(); NSRect(x: x + 162, y: dy + 8, width: w - 176, height: 1).fill()
            }
            if case .user(let standing) = f.box, case .text(_, let part) = f.id {
                let left = x + (w < 600 ? 48 : 96)
                if let last = groupEnd {
                    let box = NSRect(x: left, y: y - f.overhang, width: x + w - left, height: rect(last.range, at: origin).maxY - y + f.overhang + 10)
                    if standing != .waiting { t.tint2.setFill(); box.fill() }
                    (standing == .waiting ? t.mid : t.ink).set(); box.frame(withWidth: standing == .waiting ? 1 : t.bw)
                    if standing != .idle {
                        label(standing == .waiting ? "queued" : "read during the turn above",
                              NSRect(x: left + 14, y: box.minY + 10, width: box.width - 28, height: 16), t.mid)
                    }
                }
                guard NSIntersectionRange(span, chars).length > 0 else { continue }
                if part == -1 { label("re", NSRect(x: left + 12, y: y, width: 18, height: 16), t.mid) }
                if part == 1 {
                    t.paper.setFill()
                    for run in f.runs {
                        layoutManager.enumerateEnclosingRects(forGlyphRange: layoutManager.glyphRange(forCharacterRange: run.range.at(span.location), actualCharacterRange: nil),
                            withinSelectedGlyphRange: NSRange(location: NSNotFound, length: 0), in: container) { region, _ in
                            region.offsetBy(dx: x, dy: origin.y).insetBy(dx: -2, dy: 2).fill()
                        }
                    }
                }
            } else if f.box != nil {
                let box = f.boxRect(r, x: x, width: w)
                t.tint.setFill(); box.fill()
                if case .code(let language) = f.box {
                    label(language, NSRect(x: x + w - 110, y: box.minY + 10, width: 96, height: 14), t.mid, .right)
                    let dirty = NSIntersectionRange(layoutManager.glyphRange(forCharacterRange: span, actualCharacterRange: nil), glyphs)
                    layoutManager.enumerateLineFragments(forGlyphRange: dirty) { [self] _, used, _, line, _ in
                        let index = layoutManager.characterIndexForGlyph(at: line.location)
                        if index > 0 && (storage.string as NSString).character(at: index - 1) != 10 {
                            label("↳", NSRect(x: x + 6, y: origin.y + used.minY, width: 14, height: 20), t.mid)
                        }
                    }
                }
            }
            switch f.margin {
            case .error:
                let badge = NSRect(x: x + (f.isWorking ? 14 : 0), y: y + 5, width: 12, height: 12)
                t.bad.set(); badge.frame(withWidth: 1); label("!", badge, t.bad, .center)
            case .exit(let stamp, let wake):
                BandDescriptor.exit(stamp: stamp, wakeable: wake).draw(NSRect(x: x + 14, y: y, width: w - 28, height: 16), t)
            case .ledger(let mark, _, _, _): mark.draw(t, x + 14, y)
            default: break
            }
        }
    }
}
