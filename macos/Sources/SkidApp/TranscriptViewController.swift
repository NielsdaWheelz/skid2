import AppKit
import SkidCore

@MainActor final class TranscriptViewController {
    private final class Preview: Scroll { override func hitTest(_ point: NSPoint) -> NSView? { nil } }
    let view = Panel()
    private unowned let controller: AppController
    private let scroll = Scroll(), preview = Preview()
    private let page, sample: Page
    private var scopedFeed: (id: RawUTF8, revision: Int, feed: FeedProjection)?
    private var visitID: Int?, previewID: String?, previewDirty = false
    private var previewTask: Task<Void, Never>?, partialTask: Task<Void, Never>?
    private var more: Press?
    private(set) var isNearBottom = true
    private(set) var pendingPlacement = false
    var findCount: Int { page.findCount }
    var scrollY: CGFloat { scroll.contentView.bounds.minY }

    init(_ controller: AppController) {
        self.controller = controller
        page = Page(controller)
        sample = Page(controller)
        for (port, doc) in [(scroll, page), (preview, sample)] {
            view.addSubview(port)
            port.documentView = doc
        }
    }

    func reset() {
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
        partialTask = Task {
            try? await Task.sleep(for: .seconds(1.0 / 30))
            guard !Task.isCancelled else { return }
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
        let divider = scope == nil ? store.unreadDividerIndex : nil
        let feed: FeedProjection
        if let scope {
            let id = RawUTF8(scope.id), revision = store.selectedEventsRevision
            if let cached = scopedFeed, cached.id == id, cached.revision == revision {
                feed = cached.feed
            } else {
                feed = buildFeed(orderedEvents: store.selectedEvents, scopeID: scope.id,
                                 reusing: scopedFeed?.id == id ? scopedFeed?.feed : nil)
                scopedFeed = (id, revision, feed)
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
                if let divider {
                    page.scroll(NSPoint(x: 0, y: page.rowY(divider) - scroll.contentSize.height / 3))
                } else { page.scroll(NSPoint(x: 0, y: page.bounds.maxY)) }
                pendingPlacement = false
            } else if store.visitUnreadAnchor == nil { page.scroll(NSPoint(x: 0, y: page.bounds.maxY)) }
        } else if autoFollow && (page.bounds.height != oldHeight || scroll.contentSize.height < oldViewport) {
            page.scroll(NSPoint(x: 0, y: page.bounds.maxY))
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
                previewTask = Task {
                    do {
                        let result = try await store.client.getEvents(.with { $0.sessionID = id; $0.beforeSeq = .max })
                        guard !Task.isCancelled else { return }
                        sample.update(buildFeed(orderedEvents: result.events), store.sessions[id], controller.layout)
                    } catch { if !Task.isCancelled { controller.statusNotice = error.localizedDescription } }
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
    }

    func jumpToTail() {
        if controller.inspectedScope == nil { pendingPlacement = false }
        page.scroll(NSPoint(x: 0, y: page.bounds.maxY))
    }
    func jumpToPlan(_ id: Int64) {
        if let i = page.feed?.items.firstIndex(where: { $0.id == id }) {
            if controller.inspectedScope == nil { pendingPlacement = false }
            page.scroll(NSPoint(x: 0, y: page.rowY(i) - scroll.contentSize.height / 2))
        }
    }
}

private extension FeedItem {
    var user: Bool { if case .message(let m) = content { m.role == .user } else { false } }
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

// Keys address rendered spans in reading order. Search and layout share the same styled strings.
@MainActor private struct Row {
    var spans: [(key: String, value: NSAttributedString)] = []

    init(_ item: FeedItem, _ t: AppTheme, _ links: Set<String>) {
        func add(_ key: String, _ source: String, _ style: TypeStyle, _ color: NSColor) -> NSMutableAttributedString {
            var attrs = style.attributes
            attrs[.foregroundColor] = color
            let value = NSMutableAttributedString(string: source, attributes: attrs)
            spans.append((key, value))
            return value
        }
        func prose(_ key: String, _ source: String, size: CGFloat = 14, weight: Int = 400,
                   alignment: MarkdownTableColumn.Alignment = .left) {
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
                let style = code ? TypeStyle(12.5, height, mono: true) : TypeStyle(size, height, bold, italic: intent.contains(.emphasized))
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
            spans.append((key, result))
        }
        let id = String(item.id)
        for (i, block) in item.blocks.enumerated() {
            let key = "\(id).\(i)"
            switch block {
            case .heading(let title): prose(key, title, size: 16, weight: 700)
            case .leadIn(let title): prose(key, title, weight: 700)
            case .paragraph(let text), .quote(let text), .listItem(_, _, let text): prose(key, text)
            case .code(_, let text, _): _ = add(key, text, TypeStyle(12.5, 20, mono: true), t.ink)
            case .table(let table):
                for (c, col) in table.columns.enumerated() { prose("\(key).-1.\(c)", col.header, size: 12, alignment: col.alignment) }
                for (r, row) in table.rows.enumerated() {
                    for (c, cell) in row.enumerated() { prose("\(key).\(r).\(c)", cell, size: 13, alignment: table.columns[c].alignment) }
                }
            }
        }
        switch item.content {
        case .message(let m):
            if item.blocks.isEmpty { _ = add(id, m.text, TypeStyle(14, 22, item.user ? 550 : 400), t.ink) }
            for (i, file) in m.attachments.enumerated() { _ = add("\(id).file\(i)", file.filename, TypeStyle(12, 16, 550), t.ink) }
        case .work(let run):
            for entry in run.entries {
                switch entry {
                case .thought(let seq, let text): _ = add("thought\(seq)", text, TypeStyle(13, 20), t.mid)
                case .step(let step):
                    _ = add("tool\(step.id)", step.toolName.isEmpty ? "tool" : step.toolName, TypeStyle(13, 20, 550), t.ink)
                    _ = add("arg\(step.id)", step.summary, TypeStyle(12.5, 20, mono: true), t.ink)
                }
            }
        case .scopeCard(let card):
            _ = add(id, scopeTitle(card.label, card.model, fallback: card.scopeID), TypeStyle(13, 20, 550), t.ink)
        case .receipt(let receipt):
            let label = [receipt.status, receipt.toolName, receipt.summary].filter { !$0.isEmpty }.joined(separator: " · ")
            let text = add(id, label, TypeStyle(12, 16), t.mid), n = receipt.summary.utf16.count
            if !receipt.toolName.isEmpty && n > 0 {
                text.addAttribute(.font, value: TypeStyle(12, 16, mono: true).font, range: NSRange(location: text.length - n, length: n))
            }
        case .error(let message):
            let text = add(id, message, TypeStyle(14, 22), t.bad)
            let start = (message as NSString).rangeOfCharacter(from: .newlines).location
            if start != NSNotFound {
                var attrs = TypeStyle(12, 18, mono: true).attributes
                attrs[.foregroundColor] = t.mid
                text.setAttributes(attrs, range: NSRange(location: start, length: text.length - start))
            }
        case .exit(let exit, _): _ = add(id, exit.reason, TypeStyle(12, 16), t.mid)
        default: break
        }
    }
}

private final class Page: Panel, NSTextViewDelegate {
    private struct Inputs: Equatable {
        let theme: AppTheme, links: Set<String>, width: CGFloat, divider: Int?
        let pendingTools: Set<RawUTF8>, failed: Bool, wakeable: Bool, query: String
        var index: Int
    }
    enum Anchor {
        case match(String, NSRange, CGFloat, CGFloat?)
        case row(NSUserInterfaceItemIdentifier, CGFloat)
    }

    @MainActor private struct Match {
        let key: String, view: NSTextView, range: NSRange
        var rect: NSRect {
            let manager = view.layoutManager!
            let glyphs = manager.glyphRange(forCharacterRange: range, actualCharacterRange: nil)
            return manager.boundingRect(forGlyphRange: glyphs, in: view.textContainer!)
        }
    }

    private var activeMatch: Match?
    private let history = Panel(), tail = Panel()
    private var blocks: [Panel] = []
    private var lastWorkExpanded = false
    func displayRows() {
        let clip = convert(visibleRect, to: history)
        let visible = blocks.filter { $0.frame.intersects(clip) }
        if visible != history.subviews { history.subviews = visible }
    }
    private var inputs: Inputs?, rows: [Int64: Row] = [:]
    private var open: [Int64: Bool] = [:], expanded: Set<String> = []
    private(set) var feed: FeedProjection?
    private(set) var findCount = 0
    private unowned let controller: AppController
    init(_ controller: AppController) {
        self.controller = controller
        super.init(frame: .zero)
        subviews = [history, tail]
    }
    required init?(coder: NSCoder) { nil }
    func rowY(_ index: Int) -> CGFloat { history.frame.minY + blocks[index].frame.minY }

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

    private func restore(_ anchors: [Anchor], in port: NSScrollView) {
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
        rows.removeAll()
        inputs = nil
        open.removeAll()
        expanded.removeAll()
        blocks = []
        lastWorkExpanded = false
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
    func update(_ feed: FeedProjection, _ session: Skid_V1_Session?, _ l: PageShellLayout,
                _ divider: Int? = nil, _ partials: [Skid_V1_MessageRole: String]? = nil, anchors: [Anchor] = []) -> Bool {
        guard let port = enclosingScrollView, let store = controller.store else { return false }
        let query: String, index: Int
        if partials != nil, !controller.showDiff, case .find(let q, let i) = controller.overlay { (query, index) = (q, i) }
        else { (query, index) = ("", 0) }
        let pendingTools = Set((session?.pendingInteractions ?? []).compactMap { card -> RawUTF8? in
            guard case .permission(let p) = card.kind, !p.toolCallID.isEmpty else { return nil }
            return RawUTF8(p.toolCallID)
        })
        let next = Inputs(theme: t, links: Set(store.sessions.keys), width: l.blockW, divider: divider,
                          pendingTools: pendingTools, failed: session?.phase == .failed,
                          wakeable: session.map { $0.isTerminal && isWakeCandidate($0, hosts: store.hosts) } == true,
                          query: query, index: index)
        let reveal = inputs?.query != query || inputs?.index != index
        if self.feed !== feed || inputs != next {
            if inputs?.theme != t || inputs?.links != next.links { rows.removeAll() }
            activeMatch = rebuild(next, feed, preserving: reveal ? nil : anchors.first)
            self.feed = feed
        }
        tail.subviews = []
        let w = l.blockW, last = feed.items.last
        var gap: CGFloat = last == nil ? 0 : last?.user == true ? 20 : 12, y: CGFloat = 0
        if let thought = partials?[.thought] {
            let key = -(last?.id ?? 0)
            let visible: Bool
            if case .work(let run) = last?.content, run.isLive {
                visible = lastWorkExpanded
            } else {
                visible = open[key] ?? true
                band(in: tail, y: gap, width: w, id: key, title: "thinking", status: "running", visible: visible)
                y = gap + 28
                gap = 12
            }
            if visible {
                tail.box(0, y, w, 24, t.tint)
                tail.label("thought", 14, y, 56, 24, 13, 400, t.mid)
                tail.label(thought, 70, y, w - 106, 24, 13, 400, t.mid).identifier = .init("thought")
                tail.box(w - 22, y + 17, 8, 2, t.good)
                y += 24
            }
        }
        if let words = partials?[.assistant] {
            let live = NSMutableAttributedString(string: words, attributes: TypeStyle(14, 22).attributes)
            live.addAttribute(.foregroundColor, value: t.ink, range: NSRange(location: 0, length: live.length))
            live.append(NSAttributedString(string: "_", attributes: [.font: TypeStyle(14, 22, 700).font, .foregroundColor: t.good]))
            y += gap
            let text = drawText(live, in: tail, x: 14, y: y, width: w - 28)
            text.identifier = .init("assistant")
            y += text.frame.height
        }
        let height = max(port.contentSize.height, history.frame.height + y + 12)
        frame.size = NSSize(width: port.contentSize.width, height: height)
        let x = l.blockX - l.L, bottom = height - 12 - y
        put(history, x, bottom - history.frame.height, w, history.frame.height)
        put(tail, x, bottom, w, y)
        if partials == nil { scroll(NSPoint(x: 0, y: height)); displayRows() }
        if reveal, revealActiveMatch() { return true }
        restore(anchors, in: port)
        return false
    }

    @discardableResult
    func revealActiveMatch() -> Bool {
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

    private func band(in row: Panel, y: CGFloat, width: CGFloat, id: Int64, title: String, status: String, visible: Bool) {
        let b = row.button("", 0, y, width, 28, fill: t.tint) { [unowned self] _ in
            open[id] = !visible
            feed = nil
            controller.render()
        }
        b.label(title, 14, 0, width - 180, 28, 12, 400, t.mid).font = TypeStyle(12, 16, pnum: true).font
        b.label(status + (visible ? " · hide" : " · show"), width - 166, 0, 152, 28, 12, 400, t.mid, align: .right)
    }

    private func drawText(_ value: NSAttributedString, in row: NSView, x: CGFloat, y: CGFloat, width: CGFloat,
                          limit: CGFloat = .greatestFiniteMagnitude, active: NSRange? = nil) -> NSView {
        let width = max(1, width)
        let size = value.boundingRect(with: NSSize(width: width, height: CGFloat.greatestFiniteMagnitude), options: .usesLineFragmentOrigin)
        let height = min(ceil(size.height), limit)
        var links = false
        value.enumerateAttribute(.link, in: NSRange(location: 0, length: value.length)) { url, _, stop in
            if url != nil { links = true; stop.pointee = true }
        }
        if links || active != nil {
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

    private func rebuild(_ input: Inputs, _ feed: FeedProjection, preserving anchor: Anchor?) -> Match? {
        var input = input
        let w = input.width, t = input.theme
        blocks = []
        lastWorkExpanded = false
        history.subviews = []
        var spans: [(key: String, value: NSAttributedString)] = []
        for item in feed.items {
            // Older pages can supply a receipt's prompt. Later pages can finish a step.
            if self.feed !== feed {
                switch item.content { case .work, .receipt, .scopeCard: rows[item.id] = nil; default: break }
            }
            let row = rows[item.id] ?? Row(item, t, input.links)
            rows[item.id] = row
            spans += row.spans
        }
        let hits = findPageMatches(in: spans.map { .prose($0.value.string) }, query: input.query).matches
        findCount = hits.count
        if case let .match(key, range, _, _) = anchor,
           let i = hits.firstIndex(where: { spans[$0.inputIndex].key == key && $0.range == range }), i != input.index {
            input.index = i
            controller.setOverlay(.find(query: input.query, activeIndex: i))
        }
        inputs = input
        let active = hits.isEmpty ? nil : hits[input.index % hits.count]
        var values = Dictionary(uniqueKeysWithValues: spans), target: Match?
        var marked: Set<String> = []
        for hit in hits {
            let key = spans[hit.inputIndex].key
            if marked.insert(key).inserted { values[key] = NSMutableAttributedString(attributedString: spans[hit.inputIndex].value) }
            let text = values[key] as? NSMutableAttributedString
            text?.addAttribute(.backgroundColor, value: hit == active ? t.tint2 : t.tint, range: hit.range)
            if hit == active { text?.addAttribute(.underlineStyle, value: NSUnderlineStyle.single.rawValue, range: hit.range) }
        }
        var top: CGFloat = 0
        for (index, item) in feed.items.enumerated() {
            let id = String(item.id), block = Panel(frame: NSRect(x: 0, y: top, width: w, height: 0))
            block.identifier = .init(id)
            blocks.append(block)
            func text(_ key: String, _ x: CGFloat, _ y: CGFloat, _ width: CGFloat, limit: CGFloat = .greatestFiniteMagnitude,
                      in parent: NSView? = nil) -> CGFloat {
                guard let value = values[key] else { return 0 }
                let range = active.flatMap { spans[$0.inputIndex].key == key ? $0.range : nil }
                let drawn = drawText(value, in: parent ?? block, x: x, y: y, width: width,
                                     limit: marked.contains(key) ? .greatestFiniteMagnitude : limit, active: range)
                if let range, let v = drawn as? NSTextView {
                    history.addSubview(block)
                    target = Match(key: key, view: v, range: range)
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
            if index > 0 { top += item.user || feed.items[index - 1].user ? 20 : 12 }
            var y: CGFloat = 0
            if index == input.divider {
                block.label("new since you were here", 14, 0, 148, 16, 12, 400, t.mid)
                block.box(162, 8, w - 176, 1, t.faint)
                y = 28
            }
            block.frame.origin.y = top
            if case .plan(_, let status) = item.content {
                block.label(status, 14, y, w - 28, 16, 12, 400, t.mid)
                y += 28
            }
            for (i, part) in item.blocks.enumerated() {
                let key = "\(id).\(i)"
                if i > 0 { y += part.gap(after: item.blocks[i - 1]) }
                let elapsed = i == item.blocks.count - 1 ? item.elapsedSeconds : nil
                let width = w - 28 - (elapsed != nil && !part.grounded ? 56 : 0)
                switch part {
                case .heading, .leadIn, .paragraph: y += text(key, 14, y, width)
                case .listItem(let depth, let marker, _):
                    let dx = CGFloat(depth * 18) + (marker == "–" ? 0 : 22)
                    block.label(marker, 14 + dx - (marker == "–" ? 13 : 22), y, 22, 22, 14, 400, marker == "–" ? t.mid : t.ink)
                    y += text(key, 14 + dx, y, width - dx)
                case .quote, .code:
                    let ground = block.box(0, y, w, 0, t.tint)
                    y += 10
                    if case .code(let language, _, let count) = part {
                        let height = CGFloat(expanded.contains(key) || marked.contains(key) ? count : min(16, count)) * 20
                        let strip = block.put(NSScrollView(), 14, y, width, height)
                        strip.drawsBackground = false
                        let body = Panel(frame: NSRect(x: 0, y: 0, width: ceil(values[key]?.size().width ?? 0) + 4, height: height))
                        strip.documentView = body
                        _ = text(key, 0, 0, body.bounds.width, limit: height, in: body)
                        block.label(language, w - 110, y - 2, 96, 14, 11, 400, t.mid, align: .right)
                        y += height
                        if part.hiddenLineCount > 0 { more(key, "show \(part.hiddenLineCount) more lines", at: y); y += 16 }
                    } else { y += text(key, 14, y, width) }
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
                        for c in header ? table.columns.indices : table.rows[r].indices {
                            let cw = width * weights[c] / total
                            h = max(h, text("\(key).\(r).\(c)", x, y, cw - min(16, cw / 3)))
                            x += cw
                        }
                        y += h + 5
                        block.box(14, y, width, header ? t.bw : 1, header ? t.ink : t.faint)
                        y += header ? t.bw : 1
                    }
                }
                if let elapsed {
                    if part.grounded { y += 16 }
                    block.label(formatElapsed(seconds: elapsed), w - 66, y - 16, 52, 16, 12, 400, t.mid, align: .right)
                }
            }
            switch item.content {
            case .message(let m):
                let inset: CGFloat = item.user ? (w < 600 ? 48 : 96) : 0
                let bubble = item.user ? block.box(inset, y, w - inset, 0, t.tint2, border: t.ink, line: t.bw) : nil
                let width = w - inset - 28
                if item.user { y += 10 }
                if item.blocks.isEmpty, !m.text.isEmpty {
                    let full = !item.user || expanded.contains(id) || marked.contains(id)
                    let height = text(id, inset + 14, y, width, limit: full ? .greatestFiniteMagnitude : 132)
                    y += height
                    if item.user, height >= 132, let value = values[id],
                       value.boundingRect(with: NSSize(width: width, height: 176), options: .usesLineFragmentOrigin).height > 132 {
                        y += 6
                        more(id, "show \(m.text.split(whereSeparator: \.isWhitespace).count) words", at: y)
                        y += 16
                    }
                }
                if !m.attachments.isEmpty {
                    if !m.text.isEmpty { y += item.user ? 6 : 12 }
                    let strip = block.put(NSScrollView(), inset + 14, y, width, 22), body = Panel()
                    strip.documentView = body
                    strip.drawsBackground = false
                    for (i, file) in m.attachments.enumerated() {
                        let key = "\(id).file\(i)", name = ceil(values[key]?.size().width ?? 0) + 4
                        let chip = body.box(body.frame.width, 0, name + 88, 22, t.paper)
                        _ = text(key, 8, 3, name, in: chip)
                        chip.label(file.sizeBytes.formatted(.byteCount(style: .file)).lowercased(), 14 + name, 0, 68, 22, 12, 400, t.mid)
                        body.frame.size = NSSize(width: chip.frame.maxX + 6, height: 22)
                    }
                    y += 22
                }
                if let bubble { y += 10; bubble.frame.size.height = y - bubble.frame.minY }
            case .work(let run):
                let isStepWaiting: (ToolStep) -> Bool = { $0.state == .running && $0.itemID.map(input.pendingTools.contains) == true }
                let waiting = run.entries.contains { entry in
                    if case .step(let step) = entry { isStepWaiting(step) } else { false }
                }
                let visible = rows[item.id]?.spans.contains { marked.contains($0.key) } == true || (open[run.id] ?? (waiting || run.isLive))
                if index == feed.items.count - 1 { lastWorkExpanded = visible }
                let status = waiting ? "waiting for you" : run.isLive ? "running" : run.isStopped ? "stopped" : formatElapsed(seconds: run.elapsedSeconds ?? 0)
                let n = run.stepCount, counts = run.toolCounts.map { "\($0.name) \($0.count)" }
                let summary = n == 0 ? "thinking" : (["\(n) \(n == 1 ? "step" : "steps")"] + counts).joined(separator: " · ")
                band(in: block, y: y, width: w, id: run.id, title: summary, status: status, visible: visible)
                if !visible && run.failedCount > 0 { block.label("\(run.failedCount) failed", w - 230, y, 64, 28, 11, 550, t.bad) }
                y += 28
                if visible {
                    let ground = block.box(0, y, w, 0, t.tint)
                    for entry in run.entries {
                        switch entry {
                        case .thought(let seq, _):
                            block.label("thought", 14, y, 56, 24, 13, 400, t.mid)
                            y += max(24, text("thought\(seq)", 70, y + 2, w - 84, limit: 20) + 4)
                        case .step(let step):
                            let tool = text("tool\(step.id)", 14, y + 2, 56, limit: 20)
                            let arg = text("arg\(step.id)", 70, y + 2, w - 164, limit: 20)
                            let tag: String
                            switch step.state {
                            case .running where isStepWaiting(step): tag = "allow?"
                            case .running: tag = ""; block.box(w - 22, y + 17, 8, 2, t.good)
                            case .failed: tag = "failed"
                            case .stopped: tag = "– stopped"
                            case .completed:
                                tag = formatElapsed(seconds: step.elapsedSeconds ?? 0)
                                block.icon(.tick, w - 32 - ceil(tag.size(withAttributes: TypeStyle(12, 16).attributes).width), y + 6)
                            }
                            block.label(tag, w - 88, y, 74, 24, 12, 400, step.state == .failed ? t.bad : t.mid, align: .right)
                            y += max(24, max(tool, arg) + 4)
                        }
                    }
                    y += 4
                    ground.frame.size.height = y - ground.frame.minY
                }
            case .scopeCard(let card):
                let button = block.button("", 0, y, w, 28, fill: t.tint) { [unowned self] _ in controller.inspectScope(card.scopeID) }
                _ = text(id, 14, 4, w - 128, limit: 20, in: button)
                button.label("\(card.status)  →", w - 110, 0, 96, 28, 12, 400, card.status == .failed ? t.bad : t.mid, align: .right)
                y += 28
            case .receipt: y += text(id, 14, y, w - 28, limit: 16)
            case .error:
                block.box(0, y + 5, 12, 12, .clear, border: t.bad).label("!", 0, 0, 12, 12, 10, 700, t.bad, align: .center)
                y += text(id, 14, y, w - 28)
            case .exit(_, let at):
                let last = index == feed.items.count - 1, failed = last && input.failed
                let date = Date(timeIntervalSince1970: Double(at) / 1000)
                let stamp = date.formatted(.dateTime.hour(.twoDigits(amPM: .omitted)).minute(.twoDigits))
                block.label((failed ? "failed " : "ended ") + stamp, 14, y, 78, 16, 12, 400, failed ? t.bad : t.mid)
                let wake = last && input.wakeable
                if wake { block.label("send a message to wake it", w - 174, y, 160, 16, 12, 400, t.mid, align: .right) }
                y += max(16, text(id, 92, y, w - (wake ? 274 : 106), limit: 16))
            case .turnFooter:
                block.label(formatElapsed(seconds: item.elapsedSeconds ?? 0), 14, y, w - 28, 16, 12, 400, t.mid, align: .right)
                y += 16
            case .plan: break
            }
            block.frame.size.height = y
            top += y
        }
        history.frame.size.height = top
        return target
    }
}
