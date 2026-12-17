import AppKit
import SkidCore

@MainActor final class TranscriptViewController {
    private final class Preview: Scroll { override func hitTest(_ point: NSPoint) -> NSView? { nil } }
    let view = Panel()
    private unowned let controller: AppController
    private let scroll = Scroll(), preview = Preview()
    private let page, sample: Page
    private var scopedFeed: (id: RawUTF8, revision: Int, active: RawUTF8, feed: TurnFeed)?
    private var visitID: Int?, previewID: String?, previewDirty = false
    private var previewTask: Task<Void, Never>?, partialTask: Task<Void, Never>?
    private var more: Press?
    private var timer: Timer?
    isolated deinit { timer?.invalidate() }
    private(set) var isNearBottom = true
    private(set) var pendingPlacement = false
    var findCount: Int { page.findCount }
    var hasActiveFindMatch: Bool { page.hasActiveFindMatch }
    var scrollY: CGFloat { scroll.contentView.bounds.minY }

    init(_ controller: AppController) {
        self.controller = controller
        page = Page(controller)
        sample = Page(controller, live: false)
        for (port, doc) in [(scroll, page), (preview, sample)] {
            view.addSubview(port)
            port.documentView = doc
        }
    }

    func reset() {
        timer?.invalidate()
        timer = nil
        previewTask?.cancel()
        partialTask?.cancel()
        partialTask = nil
        previewID = nil
        previewDirty = false
        visitID = nil
        scopedFeed = nil
        page.clear()
        sample.clear()
    }

    func invalidatePreview() { previewDirty = true }

    func becameVisible(_ store: SkidStore) {
        // Arm before the synchronous callback. No new anchor means no new placement.
        let pending = pendingPlacement
        if !controller.isFindOpen, store.visitUnreadAnchor == nil { pendingPlacement = true }
        store.onTranscriptBecameVisible()
        if store.visitUnreadAnchor == nil { pendingPlacement = pending }
    }

    func partialsChanged() {
        guard controller.inspectedScope == nil, partialTask == nil else { return }
        partialTask = Task { [weak self] in
            try? await Task.sleep(for: .seconds(1.0 / 30))
            guard let self, !Task.isCancelled else { return }
            if let store = controller.store { render(store, controller.layout) }
        }
    }

    func render(_ store: SkidStore, _ layout: PageShellLayout, restoringRootY: CGFloat? = nil) {
        partialTask?.cancel()
        partialTask = nil
        // A frame change can reflect an intermediate clip before the new rows exist.
        scroll.onScroll = nil
        if visitID != store.visitID {
            visitID = store.visitID
            scopedFeed = nil
            page.clear()
            pendingPlacement = true
            isNearBottom = false
        }
        let scope = controller.inspectedScope
        let rootPending = scope == nil && pendingPlacement
        let oldHeight = page.bounds.height, oldViewport = scroll.contentSize.height
        let follow = controller.isTranscriptVisible && !controller.isFindOpen
        let autoFollow = isNearBottom && follow
        let anchors = !autoFollow && !rootPending && restoringRootY == nil && oldHeight > 0
            ? page.anchors(in: scroll.documentVisibleRect) : []
        scroll.frame = view.bounds
        scroll.isHidden = controller.showDiff || controller.previewID != nil
        let divider = scope == nil ? store.unreadDividerTarget : nil
        let feed: TurnFeed
        if let scope {
            let id = RawUTF8(scope.id), revision = store.selectedEventsRevision
            let active = RawUTF8(store.selectedSession?.activeTurnID ?? "")
            if let cached = scopedFeed, cached.id == id, cached.revision == revision, cached.active == active {
                feed = cached.feed
            } else {
                feed = fold(events: store.selectedEvents, activeTurnID: active.raw, scopeID: scope.id,
                            reusing: scopedFeed?.id == id ? scopedFeed?.feed : nil)
                scopedFeed = (id, revision, active, feed)
            }
        } else {
            scopedFeed = nil
            feed = store.feed
        }
        let revealed = page.update(feed, scope == nil ? store.selectedSession : nil, layout, divider,
                                   scope == nil ? store.selectedPartials : [:], anchors: anchors)
        if revealed && rootPending {
            pendingPlacement = false
        } else if let restoringRootY, !rootPending {
            page.scroll(NSPoint(x: 0, y: restoringRootY))
        } else if rootPending && follow {
            if store.history == .complete {
                if let y = page.rowY("divider") {
                    page.scroll(NSPoint(x: 0, y: y - scroll.contentSize.height / 3))
                } else { page.scroll(NSPoint(x: 0, y: page.bounds.maxY)) }
                pendingPlacement = false
            } else if store.visitUnreadAnchor == nil { page.scroll(NSPoint(x: 0, y: page.bounds.maxY)) }
        } else if autoFollow && (page.bounds.height != oldHeight || scroll.contentSize.height < oldViewport) {
            page.scroll(NSPoint(x: 0, y: page.bounds.maxY))
        }
        if controller.isTranscriptVisible && page.isLive {
            if timer == nil {
                timer = Timer.scheduledTimer(withTimeInterval: 0.5, repeats: true) { [weak self] _ in
                    MainActor.assumeIsolated { self?.tick(now: Int64(Date().timeIntervalSince1970 * 1000)) }
                }
            }
        } else {
            timer?.invalidate()
            timer = nil
        }
        more?.removeFromSuperview()
        more = nil
        let count = scope == nil ? store.unreadBelowCount : 0
        if !scroll.isHidden, !controller.isFindOpen, count > 0 {
            more = view.button("↓ \(count) new   ⌘↓", layout.blockX - layout.L + layout.blockW - 112,
                               view.bounds.height - 24, 112, 24, size: 12,
                               fill: view.t.paper.blended(withFraction: view.t.tokens.tint, of: view.t.ink)) {
                [unowned self] _ in jumpToTail()
            }
        }
        measure()
        scroll.onScroll = { [weak self] in
            guard let self else { return }
            if controller.inspectedScope == nil { pendingPlacement = false }
            measure()
        }
        preview.isHidden = controller.previewID == nil
        if controller.previewID != previewID || (previewID != nil && previewDirty) {
            previewTask?.cancel()
            if controller.previewID != previewID { sample.clear() }
            previewID = controller.previewID
            previewDirty = false
            if let id = previewID {
                previewTask = Task { [weak self] in
                    do {
                        let result = try await store.client.getEvents(.with { $0.sessionID = id; $0.beforeSeq = .max })
                        guard let self, !Task.isCancelled else { return }
                        sample.update(fold(events: result.events, activeTurnID: store.sessions[id]?.activeTurnID ?? ""), store.sessions[id], controller.layout)
                    } catch { if !Task.isCancelled { self?.controller.statusNotice = error.localizedDescription } }
                }
            }
        }
        if let id = previewID {
            preview.frame = view.bounds
            if let feed = sample.feed { sample.update(feed, store.sessions[id], layout) }
        }
    }

    private var atBottom: Bool { page.bounds.maxY - scroll.contentView.bounds.maxY <= 24 }
    private func measure() {
        page.displayRows()
        isNearBottom = atBottom
        controller.reevaluateRead()
        more?.isHidden = isNearBottom
    }

    func revealActiveMatch() {
        if controller.inspectedScope == nil { pendingPlacement = false }
        page.revealActiveMatch()
        measure()
    }

    func jumpToTail() {
        if controller.inspectedScope == nil { pendingPlacement = false }
        page.scroll(NSPoint(x: 0, y: page.bounds.maxY))
    }
    func jumpToPlan(_ id: Seq) {
        guard let y = page.rowY("plan\(id)") else { return }
        if controller.inspectedScope == nil { pendingPlacement = false }
        page.scroll(NSPoint(x: 0, y: y - scroll.contentSize.height / 2))
    }

    func tick(now: Int64) {
        let follow = isNearBottom && !controller.isFindOpen
        let anchors = follow || pendingPlacement ? [] : page.anchors(in: scroll.documentVisibleRect)
        let callback = scroll.onScroll
        scroll.onScroll = nil
        if page.tick(now) {
            if follow { page.scroll(NSPoint(x: 0, y: page.bounds.maxY)) }
            else { page.restore(anchors, in: scroll) }
            measure()
        }
        scroll.onScroll = callback
    }
}

private extension PageBlock {
    var grounded: Bool { switch self { case .table, .quote, .code: true; default: false } }
    func gap(after other: Self) -> CGFloat {
        switch (other, self) {
        case (.leadIn, _), (.listItem, .listItem): 0
        default: grounded || other.grounded ? 12 : 8
        }
    }
}

final class PenView: Panel {
    override func hitTest(_ point: NSPoint) -> NSView? { nil }
    override func draw(_ dirtyRect: NSRect) { t.good.setFill(); bounds.fill() }
}

final class BracketView: Panel {
    var segments: [(top: CGFloat, bottom: CGFloat, settled: Bool)] = []
    override func hitTest(_ point: NSPoint) -> NSView? { nil }
    override func draw(_ dirtyRect: NSRect) {
        t.mid.setFill()
        for (top, bottom, settled) in segments {
            let foot = bottom - (settled ? 4 : 0)
            guard foot > top + 4 else { continue }
            NSRect(x: 0, y: top + 4, width: 1, height: foot - top - 4).fill()
            NSRect(x: 0, y: top + 4, width: 5, height: 1).fill()
            if settled { NSRect(x: 0, y: foot - 1, width: 5, height: 1).fill() }
        }
    }
}

private typealias Span = (key: String, value: NSAttributedString)

// A speech is a viewport anchor even when an earlier page changes the beat that contains it.
private enum Part {
    case user(Speech, Standing)
    case prose(Speech, elapsed: Int?)
    case plan(Seq, String)
    case line(Beat, start: Int64)
    case receipt(Seq, String, Int)
    case error(Seq, String)
    case scope(Seq, ScopeCard)
    case exit(Seq, Skid_V1_SessionExitedEvent, Int64, last: Bool)

    var id: Seq {
        switch self {
        case .user(let m, _), .prose(let m, _): m.id
        case .line(let b, _): b.id
        case .plan(let s, _), .receipt(let s, _, _), .error(let s, _), .scope(let s, _), .exit(let s, _, _, _): s
        }
    }
    var key: String {
        switch self {
        case .line: "line\(id)"
        case .plan: "plan\(id)"
        case .receipt: "receipt\(id)"
        default: String(id)
        }
    }
}

private struct Section {
    let part: Part
    let gap: CGFloat
    let turn: Seq?
    let working: Bool
    let divider: Bool
}

private extension TurnFeed {
    func sections(_ divider: DividerTarget?) -> [Section] {
        var sections: [Section] = []
        for (index, row) in rows.enumerated() {
            var gap: CGFloat = sections.isEmpty ? 0 : 28
            func add(_ part: Part, _ turn: Seq? = nil, work: Bool = false, target: DividerTarget? = nil) {
                sections.append(Section(part: part, gap: gap, turn: turn, working: work, divider: divider != nil && target == divider))
                gap = 14
            }
            switch row {
            case .loose(let m, let standing): add(.user(m, standing))
            case .error(let id, let msg): add(.error(id, msg), target: .row(id))
            case .exit(let id, let exit, let ms): add(.exit(id, exit, ms, last: index == rows.count - 1), target: .row(id))
            case .scopeCard(let id, let card): add(.scope(id, card))
            case .turn(let turn):
                let id = turn.id
                for m in turn.prompt { add(.user(m, .idle), id); gap = 20 }
                for item in turn.work {
                    let target = DividerTarget.work(turnID: id, workID: item.id)
                    switch item {
                    case .beat(let beat):
                        for (i, m) in beat.said.enumerated() {
                            let provisional = turn.provisionalAnswer?.id == m.id
                            if i > 0 { gap = provisional ? 14 : 8 }
                            add(.prose(m, elapsed: nil), id, work: !provisional, target: i == 0 ? target : nil)
                        }
                        if !beat.deeds.isEmpty {
                            if !beat.said.isEmpty { gap = 1 }
                            add(.line(beat, start: turn.startMs), id,
                                work: true, target: beat.said.isEmpty ? target : nil)
                        }
                    case .error(let s, let msg): add(.error(s, msg), id, work: true, target: target)
                    case .plan(let s, _, let status): add(.plan(s, status), id, work: true, target: target)
                    case .interjection(let m): add(.user(m, .idle), id, work: true)
                    case .scopeCard(let s, let card): add(.scope(s, card), id, work: true)
                    }
                }
                if let ms = turn.end.ms {
                    let elapsed = Int(max(0, ms - turn.startMs) / 1000)
                    if let answer = turn.answer {
                        add(.prose(answer, elapsed: elapsed), id, target: .answer(turnID: id))
                    } else {
                        let label = if case .stopped = turn.end { "stopped" } else { "ended" }
                        add(.receipt(id, label, elapsed), id, target: .receipt(turnID: id))
                    }
                }
            }
        }
        return sections
    }

    var liveTurn: Turn? {
        for case .turn(let turn) in rows.reversed() { return turn.end.isLive ? turn : nil }
        return nil
    }
}

@MainActor private func prose(_ source: String, _ t: AppTheme, _ links: Set<String>, baseItalic: Bool,
                              size: CGFloat = 14, weight: Int = 400,
                              alignment: MarkdownTableColumn.Alignment = .left) -> NSAttributedString {
    let value = (try? AttributedString(markdown: source, options: .init(interpretedSyntax: .inlineOnlyPreservingWhitespace)))
        ?? AttributedString(source)
    let height: CGFloat = size == 16 ? 24 : size == 14 ? 22 : size == 13 ? 20 : 16
    let paragraph = NSMutableParagraphStyle()
    paragraph.minimumLineHeight = height
    paragraph.maximumLineHeight = height
    paragraph.alignment = alignment == .right ? .right : alignment == .center ? .center : .left
    let result = NSMutableAttributedString()
    for run in value.runs {
        let intent = run.inlinePresentationIntent ?? [], range = run.range
        let code = intent.contains(.code), bold = intent.contains(.stronglyEmphasized) ? 700 : weight
        let style = code ? TypeStyle(12.5, height, mono: true) : TypeStyle(size, height, bold, italic: baseItalic || intent.contains(.emphasized))
        var attrs: [NSAttributedString.Key: Any] = [.paragraphStyle: paragraph, .font: style.font,
            .baselineOffset: style.extra / 2, .foregroundColor: size == 12 ? t.mid : t.ink]
        if code { attrs[.backgroundColor] = t.tint }
        if intent.contains(.strikethrough) { attrs[.strikethroughStyle] = NSUnderlineStyle.single.rawValue }
        if let url = run.link {
            attrs[.link] = url
            if (url.scheme == "skid" || url.scheme == nil) && links.contains(url.lastPathComponent) {
                attrs[.backgroundColor] = t.tint
            } else { attrs[.underlineStyle] = NSUnderlineStyle.single.rawValue }
        }
        result.append(NSAttributedString(string: String(value[range].characters), attributes: attrs))
    }
    return result
}

@MainActor private func markdown(_ id: Seq, blocks: [PageBlock], italic: Bool, theme: AppTheme, links: Set<String>) -> [Span] {
    var spans: [Span] = []
    for (i, block) in blocks.enumerated() {
        let key = "\(id).\(i)"
        func add(_ text: String, key: String = key, size: CGFloat = 14, weight: Int = 400,
                 alignment: MarkdownTableColumn.Alignment = .left) {
            spans.append((key, prose(text, theme, links, baseItalic: italic, size: size, weight: weight, alignment: alignment)))
        }
        switch block {
        case .heading(let title): add(title, size: 16, weight: 700)
        case .leadIn(let title): add(title, weight: 700)
        case .paragraph(let text), .quote(let text), .listItem(_, _, let text): add(text)
        case .code(_, let text, _): spans.append((key, styled(text, TypeStyle(12.5, 20, mono: true), theme.ink)))
        case .table(let table):
            for (c, col) in table.columns.enumerated() { add(col.header, key: "\(key).-1.\(c)", size: 12, alignment: col.alignment) }
            for (r, row) in table.rows.enumerated() {
                for (c, cell) in row.enumerated() { add(cell, key: "\(key).\(r).\(c)", size: 13, alignment: table.columns[c].alignment) }
            }
        }
    }
    return spans
}

private final class Block: Panel {
    let gap: CGFloat
    let working: Seq?
    let queued: Bool

    init(_ section: Section, width: CGFloat) {
        gap = section.gap
        working = section.working ? section.turn : nil
        queued = if case .user(_, .waiting) = section.part { true } else { false }
        super.init(frame: NSRect(x: 0, y: 0, width: width, height: 0))
        identifier = .init(section.part.key)
    }
    required init?(coder: NSCoder) { nil }
    var line: DeedLineView? { subviews.first { $0 is DeedLineView } as? DeedLineView }
}

private final class Page: Panel, NSTextViewDelegate {
    // A durable provisional answer can sit between two streaming roles.
    private final class Tail: Panel {
        override func hitTest(_ point: NSPoint) -> NSView? {
            let hit = super.hitTest(point)
            return hit === self ? nil : hit
        }
    }

    private struct Inputs: Equatable {
        let appearance: NSAppearance.Name, links: Set<String>, width: CGFloat, divider: DividerTarget?
        let pending: Set<RawUTF8>, failed: Bool, wakeable: Bool, query: String
        var index: Int
    }
    enum Anchor {
        case match(String, NSRange, CGFloat, CGFloat?)
        case row(NSUserInterfaceItemIdentifier, CGFloat)
    }

    @MainActor private struct Match {
        let hit: FindHit, view: NSTextView
        var key: String { hit.key }
        var range: NSRange { hit.range }
        var rect: NSRect {
            let manager = view.layoutManager!
            let glyphs = manager.glyphRange(forCharacterRange: range, actualCharacterRange: nil)
            return manager.boundingRect(forGlyphRange: glyphs, in: view.textContainer!)
        }
    }

    private var activeMatch: Match?
    private let history = Panel(), tail = Tail()
    private let bracket = BracketView()
    private let pen: PenView?
    private var blocks: [Block] = []
    private var inputs: Inputs?
    private var cache: [Seq: [Span]] = [:]
    private var openLedgers: Set<Seq> = [], expanded: Set<String> = []
    private(set) var feed: TurnFeed?
    private(set) var findCount = 0
    private unowned let controller: AppController

    init(_ controller: AppController, live: Bool = true) {
        self.controller = controller
        pen = live ? PenView() : nil
        super.init(frame: .zero)
        subviews = [history, tail]
    }
    required init?(coder: NSCoder) { nil }

    var isLive: Bool {
        feed?.liveTurn != nil || !tail.subviews.isEmpty ||
            blocks.contains { $0.line?.beat.deeds.contains { $0.active(pendingIDs: inputs?.pending ?? []) } == true }
    }
    var hasActiveFindMatch: Bool { activeMatch != nil }
    func rowY(_ id: String) -> CGFloat? {
        for block in blocks {
            if block.identifier?.rawValue == id || (id == "divider" && block.subviews.first?.identifier?.rawValue == id) {
                return history.frame.minY + block.frame.minY
            }
        }
        return nil
    }

    func displayRows() {
        let clip = convert(visibleRect, to: history)
        let visible = blocks.filter { $0.frame.intersects(clip) }
        if visible != history.subviews { history.subviews = visible }
    }
    // Offscreen blocks are detached from history until displayRows runs after scrolling.
    private var anchorRows: [(NSView, [NSView])] { [(history, blocks), (tail, tail.subviews)] }

    func anchors(in viewport: NSRect) -> [Anchor] {
        var result: [Anchor] = []
        if controller.isFindOpen, let hit = activeMatch, hit.view.isDescendant(of: self),
           let port = hit.view.enclosingScrollView {
            let rect = hit.rect, inPage = convert(rect, from: hit.view)
            if inPage.intersects(viewport) && (port === enclosingScrollView || port.documentView.map {
                $0.convert(rect, from: hit.view).intersects(port.documentVisibleRect)
            } == true) {
                let x = port === enclosingScrollView ? nil : port.documentVisibleRect.minX
                result.append(.match(hit.key, hit.range, inPage.minY - viewport.minY, x))
            }
        }
        for (parent, views) in anchorRows {
            let clip = convert(viewport, to: parent)
            for view in views where view.frame.intersects(clip) {
                if let id = view.identifier { result.append(.row(id, view.frame.minY - clip.minY)) }
            }
        }
        return result
    }

    func restore(_ anchors: [Anchor], in port: NSScrollView) {
        for anchor in anchors {
            switch anchor {
            case let .match(key, range, offset, x):
                guard let hit = activeMatch, hit.key == key, hit.range == range else { continue }
                let rect = hit.rect
                if let x, let strip = hit.view.enclosingScrollView, let body = strip.documentView {
                    let r = body.convert(rect, from: hit.view)
                    body.scroll(NSPoint(x: min(r.minX, max(x, r.maxX - strip.contentSize.width)), y: 0))
                }
                let r = convert(rect, from: hit.view)
                scroll(NSPoint(x: 0, y: min(r.minY, max(r.minY - offset, r.maxY - port.contentSize.height))))
                return
            case let .row(id, offset):
                for (parent, views) in anchorRows {
                    if let row = views.first(where: { $0.identifier == id }) {
                        scroll(NSPoint(x: 0, y: parent.frame.minY + row.frame.minY - offset))
                        return
                    }
                }
            }
        }
    }

    func clear() {
        activeMatch = nil
        feed = nil
        cache.removeAll()
        inputs = nil
        openLedgers.removeAll()
        expanded.removeAll()
        blocks = []
        findCount = 0
        pen?.removeFromSuperview()
        bracket.removeFromSuperview()
        history.subviews = []
        tail.subviews = []
    }

    func textView(_ textView: NSTextView, clickedOnLink link: Any, at charIndex: Int) -> Bool {
        guard let url = link as? URL, url.scheme == nil || url.scheme == "skid",
              inputs?.links.contains(url.lastPathComponent) == true else { return false }
        controller.selectSession(url.lastPathComponent)
        return true
    }

    @discardableResult
    func update(_ feed: TurnFeed, _ session: Skid_V1_Session?, _ l: PageShellLayout,
                _ divider: DividerTarget? = nil, _ partials: [Skid_V1_MessageRole: String]? = nil, anchors: [Anchor] = []) -> Bool {
        guard let port = enclosingScrollView, let store = controller.store else { return false }
        let query: String, index: Int
        if partials != nil, !controller.showDiff, case .find(let q, let i) = controller.overlay { (query, index) = (q, i) }
        else { (query, index) = ("", 0) }
        let pending = Set((session?.pendingInteractions ?? []).map { RawUTF8($0.providerRequestID) })
        let next = Inputs(appearance: effectiveAppearance.name, links: Set(store.sessions.keys), width: l.blockW, divider: divider,
                          pending: pending, failed: session?.phase == .failed,
                          wakeable: session.map { $0.isTerminal && isWakeCandidate($0, hosts: store.hosts) } == true,
                          query: query, index: index)
        let reveal = inputs?.query != query || inputs?.index != index
        if self.feed !== feed || inputs != next {
            if inputs?.appearance != next.appearance || inputs?.links != next.links { cache.removeAll() }
            activeMatch = rebuild(next, feed, reveal: reveal)
            self.feed = feed
        }
        tail.subviews = []
        for role: Skid_V1_MessageRole in [.thought, .assistant] {
            guard let words = partials?[role], !words.isEmpty else { continue }
            let value = styled(words, TypeStyle(14, 22, italic: role == .thought), t.ink)
            let host = role == .assistant || partials?[.assistant]?.isEmpty != false
            let text = drawText(value, in: tail, x: 14, y: 0, width: l.blockW - 28, host: host)
            text.identifier = .init(role == .thought ? "thought" : "assistant")
        }
        history.frame.origin.x = l.blockX - l.L
        reflow(now: Int64(Date().timeIntervalSince1970 * 1000))
        if partials == nil { scroll(NSPoint(x: 0, y: frame.height)); displayRows() }
        if reveal, revealActiveMatch() { return true }
        restore(anchors, in: port)
        return false
    }

    private func glyphEnd(_ text: NSTextView) -> CGPoint {
        let manager = text.layoutManager!, container = text.textContainer!
        manager.ensureLayout(for: container)
        guard manager.numberOfGlyphs > 0 else { return CGPoint(x: 0, y: 15) }
        let last = manager.numberOfGlyphs - 1
        let line = manager.lineFragmentUsedRect(forGlyphAt: last, effectiveRange: nil)
        return CGPoint(x: line.maxX + 1, y: line.minY + manager.location(forGlyphAt: last).y + 1)
    }

    // The tail fits between durable work and queued boxes. No text is measured on a clock tick.
    private func reflow(now: Int64) {
        guard let port = enclosingScrollView, let input = inputs else { return }
        let live = feed?.liveTurn, w = input.width
        let hasActive = live?.work.contains { work in
            switch work {
            case .beat(let b): b.deeds.contains { $0.active(pendingIDs: input.pending) }
            case .plan(_, let id, "plan"): !id.raw.isEmpty && input.pending.contains(id)
            default: false
            }
        } == true
        let streaming = !tail.subviews.isEmpty
        var y: CGFloat = 0, lastGroup: Seq?, point: CGPoint?
        var segments: [(CGFloat, CGFloat, Bool)] = []
        func enclose(_ group: Seq, _ top: CGFloat, _ bottom: CGFloat, settled: Bool) {
            if lastGroup == group { segments[segments.count - 1].1 = bottom }
            else { segments.append((top, bottom, settled)) }
            lastGroup = group
        }
        let split = blocks.firstIndex(where: \.queued) ?? blocks.endIndex
        let durable = blocks[..<split]
        let provisional = tail.subviews.first?.identifier?.rawValue == "thought" && live?.provisionalAnswer != nil
            ? durable.last : nil
        for block in durable where block !== provisional {
            y += block.gap
            block.frame.origin.y = y
            if let line = block.line, line.beat.closedMs == nil {
                let height = line.frame.height
                line.step(now, pen: !streaming && !line.beat.deeds.contains { $0.active(pendingIDs: input.pending) })
                let delta = line.frame.height - height
                if delta != 0 {
                    block.frame.size.height += delta
                    for child in block.subviews where child.frame.minY > line.frame.minY { child.frame.origin.y += delta }
                }
                if let p = line.strip.penOrigin {
                    point = CGPoint(x: line.frame.minX + p.x, y: y + line.frame.minY + 3 + p.y)
                }
            }
            if let group = block.working { enclose(group, y, block.frame.maxY, settled: group != live?.id) }
            y = block.frame.maxY
        }

        let tailStart = y
        if streaming {
            for text in tail.subviews {
                let thought = text.identifier?.rawValue == "thought"
                if y > 0 {
                    if let provisional, thought { y += provisional.gap }
                    else if y == tailStart, let live, live.work.isEmpty { y += live.prompt.isEmpty ? 28 : 20 }
                    else { y += 14 }
                }
                text.frame.origin.y = y - tailStart
                if thought { enclose(live?.id ?? 0, y, y + text.frame.height, settled: false) }
                if let host = text as? NSTextView {
                    let end = glyphEnd(host)
                    point = CGPoint(x: host.frame.minX + end.x, y: y + end.y)
                }
                y += text.frame.height
                if thought, let provisional {
                    provisional.frame.origin.y = y + 14
                    y = provisional.frame.maxY
                }
            }
        } else if let live {
            if let beat = live.openBeat, beat.deeds.isEmpty, let last = beat.said.last,
               let block = blocks.last(where: { $0.identifier?.rawValue == String(last.id) }) {
                func host(in view: NSView) -> NSTextView? {
                    if let text = view as? NSTextView { return text }
                    for child in view.subviews.reversed() { if let text = host(in: child) { return text } }
                    return nil
                }
                if let text = host(in: block) {
                    let end = block.convert(glyphEnd(text), from: text)
                    point = CGPoint(x: end.x, y: block.frame.minY + end.y)
                }
            } else if live.openBeat == nil && !hasActive {
                if y > 0 { y += !live.work.isEmpty ? 14 : live.prompt.isEmpty ? 28 : 20 }
                point = CGPoint(x: 14, y: y + 15)
                enclose(live.id, y, y + 22, settled: false)
                y += 22
            }
        }
        let tailHeight = y - tailStart
        for box in blocks[split...] {
            if y > 0 { y += 28 }
            box.frame.origin.y = y
            y = box.frame.maxY
        }
        let h = max(port.contentSize.height, y + 12), x = history.frame.minX, top = h - y - 12
        frame.size = NSSize(width: port.contentSize.width, height: h)
        put(history, x, top, w, y)
        put(tail, x, top + tailStart, w, tailHeight)
        put(bracket, x, top, 5, y)
        bracket.segments = segments
        bracket.needsDisplay = true
        if let pen {
            if let point {
                if pen.superview == nil || NSWorkspace.shared.accessibilityDisplayShouldReduceMotion { pen.isHidden = false }
                put(pen, x + point.x, top + point.y, 8, 2)
            } else { pen.removeFromSuperview() }
        }
    }

    func tick(_ now: Int64) -> Bool {
        guard let inputs else { return false }
        if let pen {
            pen.isHidden = !NSWorkspace.shared.accessibilityDisplayShouldReduceMotion && !pen.isHidden
        }
        let old = frame.height
        for block in blocks {
            guard let line = block.line else { continue }
            if line.beat.closedMs != nil && line.beat.deeds.contains(where: { $0.active(pendingIDs: inputs.pending) }) {
                line.step(now, pen: false)
            }
            if line.opened {
                for case let mark as LedgerMark in block.subviews where mark.row.deed.active(pendingIDs: inputs.pending) {
                    mark.needsDisplay = true
                    let status = block.subviews.first { $0.identifier?.rawValue == "status\(mark.row.id)" }
                    let value = mark.row.status(t, pending: inputs.pending, now: now)
                    if let field = status as? NSTextField, field.stringValue != value.string { field.attributedStringValue = value }
                }
            }
        }
        reflow(now: now)
        return frame.height != old
    }

    @discardableResult
    func revealActiveMatch() -> Bool {
        // A passive update can add a sole match without selecting it. Navigation selects it.
        if activeMatch == nil, findCount > 0, let inputs, let feed {
            activeMatch = rebuild(inputs, feed, reveal: true)
            reflow(now: Int64(Date().timeIntervalSince1970 * 1000))
        }
        guard let hit = activeMatch, let port = enclosingScrollView else { return false }
        // A repeated jump can target a row detached by displayRows.
        if !hit.view.isDescendant(of: self), let block = blocks.first(where: { hit.view.isDescendant(of: $0) }) {
            history.addSubview(block)
        }
        let rect = hit.rect
        hit.view.scrollToVisible(rect)
        scroll(NSPoint(x: 0, y: convert(rect, from: hit.view).midY - port.contentSize.height / 2))
        return true
    }

    private func drawText(_ value: NSAttributedString, in row: NSView, x: CGFloat, y: CGFloat, width: CGFloat,
                          limit: CGFloat = .greatestFiniteMagnitude, host: Bool = false) -> NSView {
        let width = max(1, width)
        let size = value.boundingRect(with: NSSize(width: width, height: CGFloat.greatestFiniteMagnitude), options: .usesLineFragmentOrigin)
        let height = min(ceil(size.height), limit)
        var links = false
        value.enumerateAttribute(.link, in: NSRange(location: 0, length: value.length)) { url, _, stop in
            if url != nil { links = true; stop.pointee = true }
        }
        if links || host {
            let text = NSTextView(usingTextLayoutManager: false)
            text.isEditable = false
            text.drawsBackground = false
            text.textContainer?.lineFragmentPadding = 0
            text.linkTextAttributes = [:]
            text.delegate = self
            text.textStorage?.setAttributedString(value)
            text.isVerticallyResizable = false
            return row.put(text, x, y, width, height)
        }
        let field = NSTextField(labelWithAttributedString: value)
        field.isSelectable = true
        field.lineBreakMode = .byWordWrapping
        field.maximumNumberOfLines = 0
        return row.put(field, x - 2, y, width + 4, height)
    }

    private func rebuild(_ next: Inputs, _ feed: TurnFeed, reveal: Bool) -> Match? {
        var input = next
        let w = input.width, t = AppTheme(effectiveAppearance), now = Int64(Date().timeIntervalSince1970 * 1000)
        let sections = feed.sections(input.divider)
        let hostID = feed.liveTurn?.openBeat.flatMap { $0.deeds.isEmpty ? $0.said.last?.id : nil }
        blocks = []
        history.subviews = []
        var items: [FindItem] = [], values: [String: NSAttributedString] = [:]
        for section in sections {
            let part = section.part, id = part.key
            func add(_ key: String, _ value: NSAttributedString, ledger: Seq? = nil) {
                values[key] = value
                if !input.query.isEmpty { items.append(FindItem(key, value.string, turnID: section.turn, ledgerID: ledger)) }
            }
            switch part {
            case .user(let m, let standing):
                let quote = splitLeadingQuote(m.text), color = standing == .waiting ? t.mid : t.ink
                if standing == .waiting { add(id + ".tag", styled("queued", TypeStyle(12, 16, 550), t.mid)) }
                if standing == .taken { add(id + ".tag", styled("read during the turn above", TypeStyle(12, 16), t.mid)) }
                if let q = quote.quote { add(id + ".quote", styled(q, TypeStyle(12, 16), t.mid)) }
                add(id, styled(quote.body, TypeStyle(14, 22, 550), color))
                for (i, file) in m.files.enumerated() { add("\(id).file\(i)", styled(file.filename, TypeStyle(12, 16, 550), color)) }
            case .line(let beat, let start):
                if input.query.isEmpty && !openLedgers.contains(beat.id) { continue }
                for row in coalesceLedgerRows(beat.deeds) {
                    let key = String(row.id)
                    add("verb" + key, styled(row.deed.verb, TypeStyle(12, 16, 550), t.ink), ledger: beat.id)
                    let mono = TypeStyle(11.5, 16, mono: true)
                    let object = styled(row.directory, mono, t.mid)
                    object.append(styled(row.object, mono, t.ink))
                    if !row.intent.isEmpty {
                        let space = styled(" ", TypeStyle(12, 16), t.mid)
                        space.addAttribute(.kern, value: 10 - space.size().width, range: NSRange(location: 0, length: 1))
                        object.append(space)
                        object.append(styled(row.intent, TypeStyle(12, 16), t.mid))
                    }
                    add("object" + key, object, ledger: beat.id)
                    let status = row.status(t, pending: input.pending, now: now)
                    if case .tool(let tool) = row.deed, tool.state == .running { values["status" + key] = status }
                    else { add("status" + key, status, ledger: beat.id) }
                    if let end = row.endMs {
                        let clock = formatElapsed(seconds: Int(max(0, end - start) / 1000))
                        let clockText = styled(clock, TypeStyle(12, 16), t.mid)
                        clockText.setAlignment(.right, range: NSRange(location: 0, length: clockText.length))
                        add("clock" + key, clockText, ledger: beat.id)
                    }
                }
            case .scope(_, let card):
                add(id, styled(scopeTitle(card.label, card.model, fallback: card.scopeID), TypeStyle(13, 20, 550), t.ink))
            case .receipt(_, let label, _): add(id, styled(label, TypeStyle(12, 16), t.mid))
            case .prose, .plan, .error, .exit:
                if case .plan(_, let status) = part { add(id, styled(status, TypeStyle(12, 16), t.mid)) }
                if cache[part.id] == nil {
                    switch part {
                    case .error(_, let message):
                        let value = styled(message, TypeStyle(14, 22), t.bad)
                        let start = (message as NSString).rangeOfCharacter(from: .newlines).location
                        if start != NSNotFound {
                            var attrs = TypeStyle(12, 18, mono: true).attributes
                            attrs[.foregroundColor] = t.mid
                            value.setAttributes(attrs, range: NSRange(location: start, length: value.length - start))
                        }
                        cache[part.id] = [(id, value)]
                    case .exit(_, let exit, _, _): cache[part.id] = [(id, styled(exit.reason, TypeStyle(12, 16), t.mid))]
                    default:
                        let italic = if case .prose(let m, _) = part { m.voice == .thought } else { false }
                        cache[part.id] = markdown(part.id, blocks: feed.blocks[part.id] ?? [], italic: italic, theme: t, links: input.links)
                    }
                }
                for span in cache[part.id]! { add(span.key, span.value) }
            }
        }

        let result = findTaggedMatches(in: items, query: input.query), hits = result.matches
        findCount = hits.count
        let active: FindHit?
        if reveal {
            active = hits.isEmpty ? nil : hits[input.index % hits.count]
        } else if let old = activeMatch, let i = hits.firstIndex(where: { $0.key == old.key && $0.range == old.range }) {
            active = hits[i]
            if i != input.index {
                input.index = i
                controller.setOverlay(.find(query: input.query, activeIndex: i))
            }
        } else { active = nil }
        inputs = input
        var marked: Set<String> = [], target: Match?
        for hit in hits {
            let key = hit.key
            if marked.insert(key).inserted { values[key] = NSMutableAttributedString(attributedString: values[key]!) }
            let text = values[key] as! NSMutableAttributedString
            text.addAttribute(.backgroundColor, value: hit == active ? t.tint2 : t.tint, range: hit.range)
            if hit == active { text.addAttribute(.underlineStyle, value: NSUnderlineStyle.single.rawValue, range: hit.range) }
        }

        for section in sections {
            let part = section.part, id = part.key, block = Block(section, width: w)
            blocks.append(block)
            func text(_ key: String, _ x: CGFloat, _ y: CGFloat, _ width: CGFloat, limit: CGFloat = .greatestFiniteMagnitude,
                      in parent: NSView? = nil, single: Bool = false, host: Bool = false) -> CGFloat {
                guard let value = values[key] else { return 0 }
                let hit = active.flatMap { $0.key == key ? $0 : nil }
                let drawn = drawText(value, in: parent ?? block, x: x, y: y, width: width,
                                     limit: !single && marked.contains(key) ? .greatestFiniteMagnitude : limit, host: host || hit != nil)
                drawn.identifier = .init(key)
                if single {
                    if let field = drawn as? NSTextField {
                        field.maximumNumberOfLines = 1
                        field.lineBreakMode = .byTruncatingTail
                    } else if let view = drawn as? NSTextView {
                        view.textContainer?.maximumNumberOfLines = 1
                        view.textContainer?.lineBreakMode = .byTruncatingTail
                    }
                }
                if let hit, let view = drawn as? NSTextView {
                    history.addSubview(block)
                    target = Match(hit: hit, view: view)
                }
                return drawn.frame.height
            }
            func more(_ key: String, _ label: String, at y: CGFloat) {
                guard !marked.contains(key) || expanded.contains(key) else { return }
                block.button(expanded.contains(key) ? "show less" : label,
                             w - 164, y, 150, 16, size: 12, color: t.mid) { [unowned self] _ in
                    if !expanded.insert(key).inserted { expanded.remove(key) }
                    self.feed = nil
                    controller.render()
                }
            }

            var y: CGFloat = 0
            if section.divider {
                block.label("new since you were here", 14, 0, 148, 16, 12, 400, t.mid).identifier = .init("divider")
                block.box(162, 8, w - 176, 1, t.faint)
                y = 28
            }
            switch part {
            case .prose, .plan:
                if case .plan = part { _ = text(id, 14, y, w - 28); y += 28 }
                let parts = feed.blocks[part.id] ?? []
                for (i, piece) in parts.enumerated() {
                    let key = "\(part.id).\(i)"
                    if i > 0 { y += piece.gap(after: parts[i - 1]) }
                    let last = i == parts.count - 1, host = last && hostID == part.id
                    let elapsed: Int? = if last, case .prose(_, let seconds) = part { seconds } else { nil }
                    let width = w - 28 - (elapsed != nil && !piece.grounded ? 56 : 0)
                    switch piece {
                    case .heading, .leadIn, .paragraph: y += text(key, 14, y, width, host: host)
                    case .listItem(let depth, let marker, _):
                        let dx = CGFloat(depth * 18) + (marker == "–" ? 0 : 22)
                        block.label(marker, 14 + dx - (marker == "–" ? 13 : 22), y, 22, 22, 14, 400, marker == "–" ? t.mid : t.ink)
                        y += text(key, 14 + dx, y, width - dx, host: host)
                    case .quote, .code:
                        let ground = block.box(0, y, w, 0, t.tint)
                        y += 10
                        if case .code(let language, _, let count) = piece {
                            let narration = if case .prose = part { section.working } else { false }
                            let full = narration || expanded.contains(key) || marked.contains(key)
                            let height = CGFloat(full ? count : min(16, count)) * 20
                            let strip = block.put(NSScrollView(), 14, y, width, height)
                            strip.drawsBackground = false
                            let body = Panel(frame: NSRect(x: 0, y: 0, width: ceil(values[key]?.size().width ?? 0) + 4, height: height))
                            strip.documentView = body
                            _ = text(key, 0, 0, body.bounds.width, limit: height, in: body, host: host)
                            block.label(language, w - 110, y - 2, 96, 14, 11, 400, t.mid, align: .right)
                            y += height
                            if !narration && piece.hiddenLineCount > 0 { more(key, "show \(piece.hiddenLineCount) more lines", at: y); y += 16 }
                        } else { y += text(key, 14, y, width, host: host) }
                        y += 10
                        ground.frame.size.height = y - ground.frame.minY
                    case .table(let table):
                        var lengths = table.columns.map(\.header.count)
                        for row in table.rows { for c in row.indices { lengths[c] = max(lengths[c], row[c].count) } }
                        let weights = lengths.map { CGFloat(max(6, min(32, $0))) }, total = weights.reduce(0, +)
                        for r in -1..<table.rows.count {
                            let header = r == -1
                            var x: CGFloat = 14, h: CGFloat = 0
                            if !header { y += 5 }
                            let columns = header ? table.columns.indices : table.rows[r].indices
                            for c in columns {
                                let cw = width * weights[c] / total
                                h = max(h, text("\(key).\(r).\(c)", x, y, cw - min(16, cw / 3),
                                                host: host && r == table.rows.count - 1 && c == columns.last))
                                x += cw
                            }
                            y += h + 5
                            block.box(14, y, width, header ? t.bw : 1, header ? t.ink : t.faint)
                            y += header ? t.bw : 1
                        }
                    }
                    if let elapsed {
                        if piece.grounded { y += 16 }
                        block.label(formatElapsed(seconds: elapsed), w - 66, y - 16, 52, 16, 12, 400, t.mid, align: .right)
                    }
                }

            case .user(let m, let standing):
                let inset: CGFloat = w < 600 ? 48 : 96, width = w - inset - 28
                let waiting = standing == .waiting
                let bubble = block.box(inset, y, w - inset, 0, waiting ? .clear : t.tint2,
                                       border: waiting ? t.mid : t.ink, line: waiting ? 1 : t.bw)
                y += 10
                if standing != .idle { _ = text(id + ".tag", inset + 14, y, width); y += 20 }
                if values[id + ".quote"] != nil {
                    block.label("re", inset + 12, y, 18, 16, 12)
                    let height = text(id + ".quote", inset + 34, y, width - 20, limit: 16, single: active?.key != id + ".quote")
                    y += max(16, height) + 4
                }
                if let value = values[id], value.length > 0 {
                    let full = expanded.contains(id) || marked.contains(id)
                    let height = text(id, inset + 14, y, width, limit: full ? .greatestFiniteMagnitude : 132)
                    y += height
                    if height >= 132, value.boundingRect(with: NSSize(width: width, height: 176), options: .usesLineFragmentOrigin).height > 132 {
                        y += 6
                        more(id, "show \(m.text.split(whereSeparator: \.isWhitespace).count) words", at: y)
                        y += 16
                    }
                }
                if !m.files.isEmpty {
                    if !m.text.isEmpty { y += 6 }
                    let strip = block.put(NSScrollView(), inset + 14, y, width, 22), body = Panel()
                    strip.documentView = body
                    strip.drawsBackground = false
                    for (i, file) in m.files.enumerated() {
                        let key = "\(id).file\(i)", name = ceil(values[key]?.size().width ?? 0) + 4
                        let chip = body.box(body.frame.width, 0, name + 88, 22, t.paper)
                        _ = text(key, 8, 3, name, in: chip)
                        chip.label(file.sizeBytes.formatted(.byteCount(style: .file)).lowercased(), 14 + name, 0, 68, 22, 12, 400, t.mid)
                        body.frame.size = NSSize(width: chip.frame.maxX + 6, height: 22)
                    }
                    y += 22
                }
                y += 10
                bubble.frame.size.height = y - bubble.frame.minY

            case .line(let beat, _):
                let manual = openLedgers.contains(beat.id)
                let opened = manual || active?.ledgerID == beat.id
                let line = DeedLineView(beat, width: w - 28, now: now, pending: input.pending,
                                        opened: opened, found: result.ledgerHits[beat.id] ?? 0) { [unowned self, beatID = beat.id] in
                    if manual { openLedgers.remove(beatID) }
                    else if !opened { openLedgers.insert(beatID) }
                    else { return }
                    self.feed = nil
                    controller.render()
                }
                block.addSubview(line)
                line.frame.origin.y = y
                y += line.frame.height
                if opened {
                    y += 2
                    for row in coalesceLedgerRows(beat.deeds) {
                        y += 3
                        let key = String(row.id)
                        block.put(LedgerMark(row, pending: input.pending), 14, y, 40, 16)
                        _ = text("verb" + key, 54, y, 48, limit: 16, single: true)
                        let height = text("object" + key, 102, y, w - 296)
                        _ = text("status" + key, w - 194, y, 140, limit: 16, single: true)
                        _ = text("clock" + key, w - 54, y, 40, limit: 16, single: true)
                        y += max(16, height) + 3
                    }
                    y += 4
                }
            case .scope(_, let card):
                let button = block.button("", 0, y, w, 28, fill: t.tint) { [unowned self] _ in controller.inspectScope(card.scopeID) }
                _ = text(id, 14, 4, w - 128, limit: 20, in: button)
                button.label("\(card.status)  →", w - 110, 0, 96, 28, 12, 400, card.status == .failed ? t.bad : t.mid, align: .right)
                y += 28
            case .receipt(_, _, let seconds):
                _ = text(id, 14, y, w - 86, limit: 16)
                block.label(formatElapsed(seconds: seconds), w - 66, y, 52, 16, 12, 400, t.mid, align: .right)
                y += 16
            case .error:
                let x: CGFloat = section.working ? 32 : 14
                block.box(section.working ? 14 : 0, y + 5, 12, 12, .clear, border: t.bad)
                    .label("!", 0, 0, 12, 12, 10, 700, t.bad, align: .center)
                y += max(22, text(id, x, y, w - x - 14))
            case .exit(_, _, let at, let last):
                let failed = last && input.failed
                let date = Date(timeIntervalSince1970: Double(at) / 1000)
                let stamp = date.formatted(.dateTime.hour(.twoDigits(amPM: .omitted)).minute(.twoDigits))
                block.label((failed ? "failed " : "ended ") + stamp, 14, y, 78, 16, 12, 400, failed ? t.bad : t.mid)
                let wake = last && input.wakeable
                if wake { block.label("send a message to wake it", w - 174, y, 160, 16, 12, 400, t.mid, align: .right) }
                y += max(16, text(id, 92, y, w - (wake ? 274 : 106), limit: 16))
            }
            block.frame.size.height = y
        }
        return target
    }
}
