import AppKit
import CoreText
import SkidCore

private final class SessionTable: NSTableView, NSTableViewDataSource, NSTableViewDelegate {
    unowned let app: AppController
    private var rows: [SessionListRow] { app.sessionList.rows }
    override var acceptsFirstResponder: Bool { false }

    init(_ app: AppController) {
        self.app = app
        super.init(frame: .zero)
        style = .plain
        backgroundColor = .clear
        headerView = nil
        intercellSpacing = .zero
        let column = NSTableColumn(identifier: .init("sessions"))
        column.width = 272
        addTableColumn(column)
        dataSource = self
        delegate = self
        addTrackingArea(NSTrackingArea(rect: .zero, options: [.inVisibleRect, .mouseMoved, .mouseEnteredAndExited, .activeInKeyWindow], owner: self))
    }
    required init?(coder: NSCoder) { nil }
    func numberOfRows(in tableView: NSTableView) -> Int { rows.count }
    func tableView(_ tableView: NSTableView, objectValueFor tableColumn: NSTableColumn?, row: Int) -> Any? { rows[row] }
    func tableView(_ tableView: NSTableView, heightOfRow row: Int) -> CGFloat {
        switch rows[row] {
        case .session(let id, _, _): 28 + 24 * CGFloat(app.store?.sessions[id]?.activeScopes.count ?? 0)
        case .settledToggle: 44
        default: 28
        }
    }

    private func pill(_ index: Int, depth: Int, row: NSRect) -> NSRect {
        let x = min(CGFloat(30 + 12 * depth), 156)
        return NSRect(x: x, y: row.minY + CGFloat(28 + 24 * index), width: 256 - x, height: 20)
    }

    private var hoveredRow = -1
    func resetHover() { hoveredRow = -1 }
    private func updateHover(_ next: Int) {
        guard next != hoveredRow else { return }
        let old = hoveredRow
        hoveredRow = next
        for i in [old, next] where rows.indices.contains(i) { setNeedsDisplay(rect(ofRow: i)) }
    }
    override func mouseMoved(with event: NSEvent) { updateHover(row(at: convert(event.locationInWindow, from: nil))) }
    override func mouseExited(with event: NSEvent) { updateHover(-1) }
    override func mouseDown(with event: NSEvent) {
        let point = convert(event.locationInWindow, from: nil)
        let index = row(at: point)
        guard index >= 0 else { return }
        switch rows[index] {
        case .session(let id, let depth, _):
            let rect = rect(ofRow: index)
            let scopes = app.store?.sessions[id]?.activeScopes ?? []
            for (i, scope) in scopes.enumerated() where pill(i, depth: depth, row: rect).contains(point) {
                if id != app.store?.selectedSessionID { app.selectSession(id) }
                return app.inspectScope(scope.scopeID)
            }
            return app.selectSession(id)
        case .blankDraft: return app.blankDraft()
        case .finishedToggle(let id, _, _, let expanded):
            if expanded { app.expandedFinishedParents.remove(id) } else { app.expandedFinishedParents.insert(id) }
        case .settledToggle: app.showSettled.toggle()
        }
        app.rebuildList()
        app.render()
    }

    private func ancestors(_ index: Int) -> [String] {
        guard rows.indices.contains(index) else { return [] }
        var id: String, depth: Int
        switch rows[index] {
        case .session(let child, let d, _): id = app.store?.sessions[child]?.parentID ?? ""; depth = d
        case .finishedToggle(let parent, let d, _, _): id = parent; depth = d
        default: return []
        }
        var path: [String] = []
        for _ in 0..<depth { path.append(id); id = app.store?.sessions[id]?.parentID ?? "" }
        return path.reversed()
    }

    override func drawRow(_ row: Int, clipRect: NSRect) {
        guard let store = app.store else { return }
        let t = t, rect = rect(ofRow: row), chain = ancestors(row)
        let y = if case .settledToggle = rows[row] { rect.maxY - 28 } else { rect.minY }
        let x = CGFloat(14 + chain.count * 12)
        func fill(_ rect: NSRect, _ color: NSColor) { color.setFill(); rect.fill() }
        func word(_ text: String, _ left: CGFloat, _ width: CGFloat, _ size: CGFloat, _ weight: Int, _ color: NSColor,
                  _ matches: [NSRange] = [], center: CGFloat? = nil) {
            let style = NSMutableParagraphStyle()
            style.lineBreakMode = .byTruncatingTail
            let value = NSMutableAttributedString(string: text, attributes: [
                .font: TypeStyle(size, 20, weight).font, .foregroundColor: color, .paragraphStyle: style
            ])
            for hit in matches { value.addAttribute(.backgroundColor, value: t.tint2Side, range: hit) }
            let h = ceil(value.size().height)
            value.draw(in: NSRect(x: left, y: (center ?? (y + 14)) - h / 2, width: max(0, width), height: h))
        }
        var end: CGFloat = 256
        func trailing(_ text: String, size: CGFloat = 12, tag: NSColor? = nil) {
            let weight = tag == nil ? 400 : 550
            let width = min(110, ceil(text.size(withAttributes: [.font: TypeStyle(size, 16, weight).font]).width))
            let inset: CGFloat = tag == nil ? 0 : 6
            end -= width + 2 * inset
            if let tag {
                let badge = NSRect(x: end, y: y + 4, width: width + 12, height: 20)
                if tag == t.bad { tag.setFill(); badge.frame(withWidth: 1) } else { fill(badge, tag) }
            }
            word(text, end + inset, width, size, weight, tag == nil ? t.mid : tag == t.bad ? t.bad : t.paper)
            end -= 8
        }
        let selected: Bool, highlighted: Bool
        switch rows[row] {
        case .session(let id, _, _): selected = store.selectedSessionID == id; highlighted = app.highlightedID == id
        case .blankDraft: selected = store.selectedSessionID == nil; highlighted = false
        default: selected = false; highlighted = false
        }
        if highlighted || (!selected && row == hoveredRow) { fill(rect, t.tint2Side) }
        else if selected { fill(rect, t.paper) }
        if selected {
            for edge in [y, rect.maxY - t.bw] { fill(NSRect(x: 0, y: edge, width: 272, height: t.bw), t.ink) }
        }
        let prev = ancestors(row - 1), next = ancestors(row + 1)
        for (i, owner) in chain.enumerated() {
            let a: CGFloat = prev.indices.contains(i) && prev[i] == owner ? 0 : 4
            let b: CGFloat = next.indices.contains(i) && next[i] == owner ? 0 : 4
            fill(NSRect(x: CGFloat(17 + 12 * i), y: y + a, width: 1, height: rect.height - a - b), t.faint)
        }
        let mark = NSRect(x: x, y: y + 11, width: 6, height: 6)
        let working = NSRect(x: x, y: y + 19, width: 8, height: 2)
        switch rows[row] {
        case .session(let id, let depth, let matches):
            guard let s = store.sessions[id] else { return }
            let online = store.hosts[RawUTF8(s.hostID)]?.online == true
            let membership = app.sessionList.rollups[id]?.membership ?? .settled
            let live = membership == .live, stub = membership == .stub, failed = s.phase == .failed && live
            if failed { word("!", x, 8, 13, 700, t.bad) }
            else if s.phase == .working || s.phase == .starting { fill(working, t.good) }
            else if s.hasUnackedAttention { fill(mark, t.ink) }
            if s.isWaiting { trailing(waitingWord(for: s.answerableCard), size: 11, tag: t.ink) }
            else if failed { trailing("failed", size: 11, tag: t.bad) }
            else if !online { trailing("offline") }
            else if !app.isLocal(s.hostID) { trailing(s.hostID) }
            else if s.isTerminal && isWakeCandidate(s, hosts: store.hosts) { trailing("wakeable") }
            if depth == 0, let family = app.sessionList.rollups[id] {
                let counts = [(family.liveManaged, "m"), (family.liveNative, "n"), (family.waiting, "?"), (family.failed, "!")]
                let summary = counts.compactMap { $0.0 > 0 ? "\($0.0)\($0.1)" : nil }.joined(separator: " ")
                if !summary.isEmpty { trailing(summary, size: 11) }
            }
            let title = if selected, case .rename(let text, _) = app.overlay { text } else { s.displayTitle }
            word(title, x + 16, end - x - 16, 13, selected || s.hasUnackedAttention ? 550 : 400,
                 stub ? t.mid.withAlphaComponent(0.7) : online && live ? t.ink : t.mid, matches)
            for (i, scope) in s.activeScopes.enumerated() {
                let box = pill(i, depth: depth, row: rect)
                t.tint.setFill()
                NSBezierPath(roundedRect: box, xRadius: 10, yRadius: 10).fill()
                word(scopeTitle(scope.label, scope.model, fallback: scope.scopeID), box.minX + 9, box.width - 18,
                     12, 400, t.ink, center: box.midY)
            }
        case .blankDraft:
            let starting = app.newDraft.buffer.delivery == .sending
            let active = starting || !app.newDraft.buffer.text.trimmingCharacters(in: .whitespacesAndNewlines).isEmpty
            if starting { fill(working, t.good) }
            else { Glyph.blank.draw(in: mark, color: t.mid); trailing("⌘N", size: 11) }
            word(app.draftTitle, 30, end - 30, 13, selected && active ? 550 : 400, active ? t.ink : t.mid)
        case .finishedToggle(_, _, let count, let expanded), .settledToggle(let count, let expanded):
            if chain.isEmpty { fill(NSRect(x: 14, y: y - 8, width: 242, height: 1), t.faint) }
            trailing(expanded ? "hide" : "show")
            word("\(count) " + (chain.isEmpty ? "settled" : "finished"), x + 16, end - x - 16, 12, 400, t.mid)
        }
    }
}

@MainActor final class SessionListViewController {
    let view = Panel(), finder = NSTextField()
    private let table: SessionTable, scroll = Scroll(), list = Panel()
    private var revealedID: String?
    let footer = UsageFooterView()
    private(set) var tickTimer: Timer?

    init(_ controller: AppController) {
        table = SessionTable(controller)
        view.addSubview(footer)
        scroll.documentView = table
        scroll.onScroll = { [weak self] in self?.pins() }
    }

    func reload() { table.resetHover(); table.reloadData() }

    func hideFooter() {
        tickTimer?.invalidate()
        tickTimer = nil
        footer.track(nil)
    }

    func refreshClock() {
        guard table.app.mainWindow.showSidebar, let store = table.app.store else { hideFooter(); return }
        renderFooter(store)
    }

    private func renderFooter(_ store: SkidStore) {
        let now = Int64(Date().timeIntervalSince1970 * 1000)
        let notices = store.hosts.isEmpty ? ["no hosts are connected"] : offlineHostIDs(store.hosts).map { $0 + " offline" }
        footer.render(.init(accounts: store.accounts, notices: notices, nowUnixMs: now), height: view.bounds.height)
        guard table.app.mainWindow.windowRenderable else { hideFooter(); return }
        tickTimer?.invalidate()
        tickTimer = nil
        guard !store.accounts.isEmpty else { return }
        let next = nextUsageTickMs(accounts: store.accounts, nowUnixMs: now)
        let timer = Timer(fire: Date(timeIntervalSince1970: Double(next) / 1000), interval: 0, repeats: false) { [weak self] _ in
            MainActor.assumeIsolated { self?.refreshClock() }
        }
        tickTimer = timer
        RunLoop.main.add(timer, forMode: .common)
    }

    func render(_ store: SkidStore) {
        let app = table.app, t = view.t, h = view.bounds.height
        view.subviews = view.subviews.filter { $0 === finder || $0 === list || $0 === footer }
        view.paint(t.tint)
        let rule = view.box(272 - t.bw, 0, t.bw, h, t.ink)
        view.addSubview(rule, positioned: .below, relativeTo: nil)
        var top: CGFloat = 0
        finder.isHidden = app.finderQuery == nil
        if let query = app.finderQuery {
            let box = view.box(14, 8, 242, 28, t.paper, border: t.ink, line: t.bw)
            view.addSubview(box, positioned: .below, relativeTo: nil)
            view.put(finder, 30, 12, 184, 20)
            app.bind(finder, .finder, query, prompt: "find session", style: TypeStyle(13, 20))
            view.button("esc", 220, 8, 32, 28, size: 11, color: t.mid) { _ in app.dismissOverlay() }
            top = 44
        }
        renderFooter(store)
        view.put(list, 0, top, 272, max(0, footer.frame.minY - top))
        list.put(scroll, 0, 0, 272, list.bounds.height)
        let target = app.highlightedID ?? store.selectedSessionID ?? ""
        if target != revealedID { reveal(target) }
        else { table.needsDisplay = true }
        pins()
    }

    func reveal(_ target: String) {
        revealedID = target
        table.needsDisplay = true
        if let i = table.app.sessionList.rows.firstIndex(where: {
            switch $0 { case .session(let id, _, _): id == target; case .blankDraft: target.isEmpty; default: false }
        }) { table.scrollRowToVisible(i) }
    }

    private func pins() {
        list.subviews = [scroll]
        let rows = table.app.sessionList.rows, visible = scroll.documentVisibleRect, t = view.t
        if rows.isEmpty { list.label("no session matches", 30, 0, 226, 28, 13, 400, t.mid) }
        let asks = rows.indices.filter { i in
            if case .session(let id, _, _) = rows[i] { table.app.store?.sessions[id]?.isWaiting == true } else { false }
        }
        for up in [true, false] {
            let outside = asks.filter { up ? table.rect(ofRow: $0).maxY <= visible.minY : table.rect(ofRow: $0).minY >= visible.maxY }
            if let i = up ? outside.last : outside.first {
                let text = (up ? "↑ " : "↓ ") + "\(outside.count) waiting"
                list.button(text, 168, up ? 0 : list.bounds.height - 20, 88, 20, size: 11, weight: 550, color: t.paper, fill: t.ink) { [table] _ in table.scrollRowToVisible(i) }
            }
        }
    }
}

struct FooterHover: Equatable {
    let windowPoint: NSPoint
    var optionHeld: Bool
}

@MainActor private func drawLine(_ text: String, x: CGFloat, baseline: CGFloat, size: CGFloat, weight: Int = 400,
                                 color: NSColor, right: Bool = false, width: CGFloat? = nil, in ctx: CGContext) {
    let attributes: [NSAttributedString.Key: Any] = [.font: TypeStyle(size, 17, weight).font, .foregroundColor: color]
    func line(_ s: String) -> CTLine { CTLineCreateWithAttributedString(NSAttributedString(string: s, attributes: attributes)) }
    var value = line(text)
    if let width, CTLineGetTypographicBounds(value, nil, nil, nil) > width {
        value = CTLineCreateTruncatedLine(value, width, .end, line("…")) ?? value
    }
    ctx.textMatrix = CGAffineTransform(scaleX: 1, y: -1)
    ctx.textPosition = CGPoint(x: x - (right ? CTLineGetTypographicBounds(value, nil, nil, nil) : 0), y: baseline)
    CTLineDraw(value, ctx)
}

final class UsageFooterView: Panel {
    let accountScroll = Scroll()
    var rows: UsageRowsView { accountScroll.documentView as! UsageRowsView }
    private(set) var snapshot = UsageFooterSnapshot(accounts: [], notices: [], nowUnixMs: 0)
    private(set) var hover: FooterHover?

    override init(frame: NSRect) {
        super.init(frame: frame)
        isHidden = true
        addTrackingArea(NSTrackingArea(rect: .zero, options: [.inVisibleRect, .mouseEnteredAndExited, .mouseMoved, .activeInKeyWindow], owner: self))
        addSubview(accountScroll)
        accountScroll.scrollerStyle = .overlay
        accountScroll.documentView = UsageRowsView(self)
        accountScroll.onScroll = { [weak self] in self?.track(self?.hover) }
    }
    required init?(coder: NSCoder) { nil }

    func render(_ next: UsageFooterSnapshot, height: CGFloat) {
        snapshot = next
        let m = usageFooterMetrics(noticeCount: next.notices.count, accountCount: next.rows.count)
        let width = 272 - t.bw, h = CGFloat(m.totalHeight)
        isHidden = h == 0
        frame = NSRect(x: 0, y: height - h, width: 272, height: h)
        accountScroll.frame = NSRect(x: 0, y: CGFloat(m.noticesBottom + 6), width: width, height: CGFloat(m.viewportHeight))
        rows.frame.size = NSSize(width: width, height: CGFloat(m.documentHeight))
        rows.updateAccessibility()
        needsDisplay = true
        track(hover)
    }

    var hoveredRow: Int? {
        guard let point = hover?.windowPoint, accountScroll.bounds.contains(accountScroll.convert(point, from: nil)) else { return nil }
        let i = Int(floor(rows.convert(point, from: nil).y / 17))
        return snapshot.rows.indices.contains(i) ? i : nil
    }

    var ledgerMode: UsageLedgerMode {
        resolveUsageLedger(rowCount: snapshot.rows.count, hoveredRow: hoveredRow, optionHeld: hover?.optionHeld == true)
    }

    func track(_ sample: FooterHover?) {
        hover = sample.flatMap { bounds.contains(convert($0.windowPoint, from: nil)) ? $0 : nil }
        rows.needsDisplay = true
        (window as? MainWindowController)?.ledgerOverlay.place()
    }

    override func mouseEntered(with event: NSEvent) { mouseMoved(with: event) }
    override func mouseMoved(with event: NSEvent) {
        track(.init(windowPoint: event.locationInWindow, optionHeld: event.modifierFlags.contains(.option)))
    }
    override func mouseExited(with event: NSEvent) { track(nil) }

    override func draw(_ dirtyRect: NSRect) {
        let ctx = NSGraphicsContext.current!.cgContext, t = t
        ctx.setFillColor(t.tintSolid.cgColor)
        ctx.fill(CGRect(x: 0, y: 0, width: 272 - t.bw, height: bounds.height))
        ctx.setFillColor(t.ink.cgColor)
        ctx.fill(CGRect(x: 0, y: 0, width: 272, height: t.bw))
        for (i, line) in snapshot.notices.enumerated() {
            drawLine(line, x: 14, baseline: CGFloat(22 + 20 * i), size: 12, color: t.mid, width: 242, in: ctx)
        }
    }
}

final class UsageRowsView: Panel {
    static let nameSlotWidth: CGFloat = 49
    private unowned let footer: UsageFooterView

    init(_ footer: UsageFooterView) {
        self.footer = footer
        super.init(frame: .zero)
        setAccessibilityElement(false)
    }
    required init?(coder: NSCoder) { nil }

    func updateAccessibility() {
        let children = accessibilityChildren() as? [NSAccessibilityElement] ?? []
        setAccessibilityChildren(footer.snapshot.rows.enumerated().map { i, row in
            let element = i < children.count ? children[i] : NSAccessibilityElement()
            element.setAccessibilityRole(.staticText)
            element.setAccessibilityParent(self)
            element.setAccessibilityFrameInParentSpace(NSRect(x: 0, y: bounds.height - CGFloat(17 * (i + 1)), width: bounds.width, height: 17))
            element.setAccessibilityLabel(providerName(row.id.provider) + " " + row.label)
            element.setAccessibilityValue(row.ledger.spokenSummary)
            return element
        })
    }

    var selectedAccount: UsageAccountID? {
        let app = (window as? MainWindowController)?.controller
        if let session = app?.selectedSession { return .init(session.provider, session.profileKey) }
        return app?.activeProfile.map { .init($0.provider, $0.key) }
    }

    override func draw(_ dirtyRect: NSRect) {
        let ctx = NSGraphicsContext.current!.cgContext, t = t
        let scale = window?.backingScaleFactor ?? 1
        let hovered = footer.hoveredRow, selected = selectedAccount
        for (i, row) in footer.snapshot.rows.enumerated() {
            let y = CGFloat(17 * i)
            if y + 17 <= dirtyRect.minY || y >= dirtyRect.maxY { continue }
            func fill(_ x: CGFloat, _ dy: CGFloat, _ w: CGFloat, _ h: CGFloat, _ color: NSColor) {
                ctx.setFillColor(color.cgColor)
                ctx.fill(NSRect(x: x, y: y + dy, width: w, height: h))
            }
            let ground = hovered == i ? t.tint2Solid : t.tintSolid
            fill(0, 0, bounds.width, 17, ground)
            drawProviderMark(row.id.provider, at: .init(x: 12, y: y + 1.5), color: t.ink, in: ctx)
            drawLine(row.label, x: 29, baseline: y + 12.5, size: 12, weight: selected == row.id ? 550 : 400,
                     color: t.ink, width: Self.nameSlotWidth, in: ctx)
            let opacity: CGFloat = row.isStale ? 0.45 : 1
            let mid = t.mid.withAlphaComponent(opacity)
            let spent = t.bad.withAlphaComponent(t.tokens.faint * opacity)
            switch row.fiveMark {
            case .none: break
            case .spent: fill(81, 2.5, 4, 12, spent)
            case .fill(let h):
                fill(81, 2.5, 4, 12, t.ink.withAlphaComponent(t.tokens.faint * opacity))
                fill(81, 14.5 - h, 4, h, mid)
            }
            switch row.barArea {
            case .empty: break
            case .blocked(let word):
                drawLine(word, x: 258, baseline: y + 12.5, size: 11, weight: 550,
                         color: t.bad.withAlphaComponent(opacity), right: true, in: ctx)
            case .weekly(let solid, let marker, let fable):
                for k in 0..<7 {
                    let x = CGFloat(24 * k)
                    fill(90 + x, 5.5, 23, 6, t.faint)
                    if solid > x { fill(90 + x, 5.5, min(23, solid - x), 6, mid) }
                }
                switch fable {
                case .none: break
                case .spent: fill(90, 13, 167, 1.5, spent)
                case .ink(let length): fill(90, 13, length, 1.5, t.ink.withAlphaComponent(opacity))
                }
                if let marker {
                    let width = markerWidth(scale: scale)
                    let left = snapLeftEdge(90 + marker - width / 2, scale: scale)
                    fill(left - 1, 2.5, width + 2, 12, ground)
                    fill(left, 2.5, width, 12, t.ink)
                }
            }
        }
    }
}

final class UsageLedgerView: Panel {
    private unowned let footer: UsageFooterView

    init(_ footer: UsageFooterView) {
        self.footer = footer
        super.init(frame: .zero)
        isHidden = true
    }
    required init?(coder: NSCoder) { nil }
    override func hitTest(_ point: NSPoint) -> NSView? { nil }

    func place() {
        let scroll = footer.accountScroll
        let top, bottom: CGFloat
        switch footer.ledgerMode {
        case .none: isHidden = true; return
        case .all:
            top = footer.convert(.init(x: 0, y: scroll.frame.minY - 6), to: superview).y
            bottom = footer.convert(footer.bounds, to: superview).maxY
        case .single(let i):
            let clip = scroll.convert(scroll.bounds, to: superview)
            let y = footer.rows.convert(.init(x: 0, y: CGFloat(17 * i)), to: superview).y
            top = max(y, clip.minY)
            bottom = min(y + 17, clip.maxY)
        }
        isHidden = false
        frame = NSRect(x: 272 - t.bw, y: top - 14, width: 364 + t.bw, height: bottom - top + 14)
        needsDisplay = true
    }

    override func draw(_ dirtyRect: NSRect) {
        let ctx = NSGraphicsContext.current!.cgContext, t = t
        let scroll = footer.accountScroll
        let clip = convert(scroll.bounds, from: scroll)
        let top = max(14, clip.minY), bottom = min(bounds.height, clip.maxY)
        let columns: [(CGFloat, Bool)] = [(318,true), (330,false), (404,false), (506,true), (552,true), (562,false), (626,true)]
        ctx.setFillColor(t.tintSolid.cgColor)
        ctx.fill([NSRect(x: t.bw, y: 0, width: 364, height: 14),
                  NSRect(x: 0, y: 14, width: bounds.width, height: bounds.height - 14)])
        ctx.saveGState()
        ctx.clip(to: NSRect(x: 0, y: top, width: bounds.width, height: bottom - top))
        func drawRow(_ i: Int, highlighted: Bool) {
            let y = convert(NSPoint(x: 0, y: CGFloat(17 * i)), from: footer.rows).y
            guard y + 17 > top, y < bottom else { return }
            if highlighted {
                ctx.setFillColor(t.tint2Solid.cgColor)
                ctx.fill(NSRect(x: 0, y: y, width: bounds.width, height: 17))
            }
            for (cell, (x, right)) in zip(footer.snapshot.rows[i].ledger.cells, columns) {
                let color = switch cell.tone { case .ink: t.ink; case .mid: t.mid; case .bad: t.bad }
                drawLine(cell.text, x: x - frame.minX, baseline: y + 12.5, size: 11, weight: cell.bold ? 550 : 400,
                         color: color, right: right, in: ctx)
            }
        }
        switch footer.ledgerMode {
        case .none: break
        case .single(let i):
            drawRow(i, highlighted: true)
            ctx.setFillColor(t.ink.cgColor)
            ctx.fill(NSRect(x: t.bw, y: bounds.height - t.bw, width: 364, height: t.bw))
        case .all(let hovered):
            for i in footer.snapshot.rows.indices { drawRow(i, highlighted: i == hovered) }
        }
        ctx.restoreGState()
        for (title, (x, right)) in zip(UsageLedgerRow.headings, columns) {
            drawLine(title, x: x - frame.minX, baseline: 10.5, size: 10, color: t.mid, right: right, in: ctx)
        }
        ctx.setFillColor(t.ink.cgColor)
        ctx.fill([NSRect(x: t.bw, y: 0, width: 364, height: t.bw),
                  NSRect(x: 364, y: 0, width: t.bw, height: bounds.height)])
    }
}
