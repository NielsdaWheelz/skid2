import AppKit
import SkidCore

enum StillLine: Equatable {
    case ask(String), narration(LiveNarration)

    var baseHeight: CGFloat {
        switch self { case .ask: 46; case .narration: 64 }
    }
}

private func collapsed(_ text: String) -> String {
    text.split(whereSeparator: \.isWhitespace).joined(separator: " ")
}

final class SessionTable: NSTableView, NSTableViewDataSource, NSTableViewDelegate {
    unowned let app: AppController
    private var rows: [SessionListRow] { app.sessionList.rows }
    private(set) var pointerInside = false
    private var frozen: [String: StillLine]?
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
        addTrackingArea(NSTrackingArea(rect: .zero, options: [.inVisibleRect, .mouseMoved, .mouseEnteredAndExited,
                                                             .activeInKeyWindow, .enabledDuringMouseDrag], owner: self))
    }
    required init?(coder: NSCoder) { nil }

    func stillLine(_ id: String) -> StillLine? {
        guard let store = app.store, id != store.selectedSessionID else { return nil }
        if let frozen { return frozen[id] }
        guard let session = store.sessions[id] else { return nil }
        if let card = session.pendingCard {
            let label = collapsed(card.label)
            return .ask(label.isEmpty ? waitingWord(for: card) : label)
        }
        guard session.phase == .working, let narration = store.liveNarration[id] else { return nil }
        return .narration(narration)
    }

    func numberOfRows(in tableView: NSTableView) -> Int { rows.count }
    func tableView(_ tableView: NSTableView, objectValueFor tableColumn: NSTableColumn?, row: Int) -> Any? { rows[row] }
    func tableView(_ tableView: NSTableView, heightOfRow row: Int) -> CGFloat {
        switch rows[row] {
        case .session(let id, _, _, _): (stillLine(id)?.baseHeight ?? 28) + 24 * CGFloat(app.store?.sessions[id]?.activeScopes.count ?? 0)
        case .settledToggle: 44
        default: 28
        }
    }

    fileprivate func syncHeights() {
        let changed = IndexSet(rows.indices.filter { rect(ofRow: $0).height != tableView(self, heightOfRow: $0) })
        if !changed.isEmpty { noteHeightOfRows(withIndexesChanged: changed) }
        needsDisplay = true
    }

    private func pill(_ index: Int, of count: Int, depth: Int, row: NSRect) -> NSRect {
        let x = min(CGFloat(30 + 12 * depth), 156)
        return NSRect(x: x, y: row.maxY - 24 * CGFloat(count - index), width: 256 - x, height: 20)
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

    private func freeze() {
        var lines: [String: StillLine] = [:]
        for case .session(let id, _, _, _) in rows { lines[id] = stillLine(id) }
        frozen = lines
    }
    func refreshFrozenLines() {
        guard pointerInside else { return }
        frozen = nil
        freeze()
        syncHeights()
    }
    fileprivate func resetPointer() {
        pointerInside = false
        frozen = nil
        resetHover()
    }
    override func viewDidHide() {
        super.viewDidHide()
        resetPointer()
    }
    override func mouseEntered(with event: NSEvent) {
        pointerInside = true
        freeze()
    }
    override func mouseExited(with event: NSEvent) {
        resetPointer()
        syncHeights()
        app.mainWindow.sessions.pins()
    }
    override func mouseDown(with event: NSEvent) {
        let point = convert(event.locationInWindow, from: nil)
        let index = row(at: point)
        guard index >= 0 else { return }
        func selecting(_ action: () -> Void) {
            frozen = nil
            defer { if pointerInside { freeze() } }
            action()
        }
        switch rows[index] {
        case .session(let id, let depth, _, _):
            let rect = rect(ofRow: index)
            let scopes = app.store?.sessions[id]?.activeScopes ?? []
            for (i, scope) in scopes.enumerated() where pill(i, of: scopes.count, depth: depth, row: rect).contains(point) {
                return selecting {
                    if id != app.store?.selectedSessionID { app.selectSession(id) }
                    app.inspectScope(scope.scopeID)
                }
            }
            return selecting { app.selectSession(id) }
        case .blankDraft: return selecting { app.blankDraft() }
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
        case .session(let child, let d, _, _): id = app.store?.sessions[child]?.parentID ?? ""; depth = d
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
        let selected: Bool, preview: Bool
        switch rows[row] {
        case .session(let id, _, _, _): selected = store.selectedSessionID == id; preview = app.previewID == id
        case .blankDraft: selected = store.selectedSessionID == nil; preview = false
        default: selected = false; preview = false
        }
        if selected {
            fill(rect, t.paper)
            for edge in [y, rect.maxY - t.bw] { fill(NSRect(x: 0, y: edge, width: 272, height: t.bw), t.ink) }
        } else if preview || row == hoveredRow { fill(rect, t.tint2Side) }
        let prev = ancestors(row - 1), next = ancestors(row + 1)
        for (i, owner) in chain.enumerated() {
            let a: CGFloat = prev.indices.contains(i) && prev[i] == owner ? 0 : 4
            let b: CGFloat = next.indices.contains(i) && next[i] == owner ? 0 : 4
            fill(NSRect(x: CGFloat(17 + 12 * i), y: y + a, width: 1, height: rect.height - a - b), t.faint)
        }
        let mark = NSRect(x: x, y: y + 11, width: 6, height: 6)
        let working = NSRect(x: x, y: y + 19, width: 8, height: 2)
        switch rows[row] {
        case .session(let id, let depth, let matches, let stub):
            guard let s = store.sessions[id] else { return }
            let online = store.hosts[RawUTF8(s.hostID)]?.online == true
            let live = app.sessionList.liveIDs.contains(id), failed = s.phase == .failed && live
            if failed { word("!", x, 8, 13, 700, t.bad) }
            else if s.phase == .working || s.phase == .starting { fill(working, t.good) }
            else if s.unread { fill(mark, t.ink) }
            if let ask = s.pendingCard { trailing(waitingWord(for: ask), size: 11, tag: t.ink) }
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
            word(title, x + 16, end - x - 16, 13, selected || s.unread ? 550 : 400,
                 stub ? t.mid.withAlphaComponent(0.7) : online && live ? t.ink : t.mid, matches)
            let left = x + 16, width = max(0, 256 - left)
            switch stillLine(id) {
            case .ask(let label):
                var attrs = TypeStyle(11, 14, mono: true).attributes
                (attrs[.paragraphStyle] as? NSMutableParagraphStyle)?.lineBreakMode = .byTruncatingTail
                attrs[.foregroundColor] = t.mid
                label.draw(in: NSRect(x: left, y: y + 28, width: width, height: 14), withAttributes: attrs)
            case .narration(let narration):
                let text = styled(collapsed(narration.text), TypeStyle(12, 16, italic: narration.isThought), t.mid)
                text.draw(with: NSRect(x: left, y: y + 28, width: width, height: 32),
                          options: [.usesLineFragmentOrigin, .truncatesLastVisibleLine])
            case nil: break
            }
            for (i, scope) in s.activeScopes.enumerated() {
                let box = pill(i, of: s.activeScopes.count, depth: depth, row: rect)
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
    let table: SessionTable
    private let scroll = Scroll(), list = Panel()
    private var revealedID: String?
    private var quotaTimer: Timer?

    init(_ controller: AppController) {
        table = SessionTable(controller)
        scroll.documentView = table
        scroll.onScroll = { [weak self] in self?.pins() }
    }

    private func stopTimer() { quotaTimer?.invalidate(); quotaTimer = nil }
    func reset() { stopTimer(); table.resetPointer() }
    func reload() { table.resetHover(); table.reloadData() }

    func render(_ store: SkidStore) {
        if store.quotas.contains(where: { QuotaDisplayRow($0).isLow }) {
            if quotaTimer == nil {
                quotaTimer = Timer.scheduledTimer(withTimeInterval: 60, repeats: true) { [weak self] _ in
                    MainActor.assumeIsolated {
                        if let self, !self.view.isHidden, let store = self.table.app.store { self.render(store) }
                    }
                }
            }
        } else { stopTimer() }
        let app = table.app, t = view.t, h = view.bounds.height
        view.subviews = view.subviews.filter { $0 === finder || $0 === list }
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
        let footer = view.put(Panel(), 0, 0, 272, 0)
        footer.box(0, 0, 272, t.bw, t.ink)
        var y: CGFloat = 8
        for line in store.hosts.isEmpty ? ["no hosts are connected"] : offlineHostIDs(store.hosts).map({ $0 + " offline" }) {
            footer.label(line, 14, y, 242, 20, 12, 400, t.mid)
            y += 20
        }
        for row in store.quotas.map(QuotaDisplayRow.init) {
            let weight = row.isLow ? 550 : 400
            footer.label(row.label, 14, y, row.percent == nil ? 130 : 150, 20, 12, weight)
            if let percent = row.percent {
                footer.box(172, y + 7, 44, 6, t.faint).box(0, 0, 44 * max(0, min(100, percent)) / 100, 6, t.mid)
                if row.isEmpty { footer.box(226, y + 2, 30, 16, .clear, border: t.bad).label("0%", 0, 0, 30, 16, 11, 550, t.bad, align: .center) }
                else { footer.label(row.value, 216, y, 40, 20, 12, weight, align: .right) }
            } else { footer.label(row.value, 144, y, 112, 20, 12, 400, t.mid, align: .right) }
            y += 20
            if let refill = row.refillDuration(nowMs: Int64(Date().timeIntervalSince1970 * 1000)) {
                footer.label("refills in " + refill, 14, y, 242, 16, 12, 400, t.mid, align: .right)
                y += 16
            }
        }
        footer.frame = NSRect(x: 0, y: h - y - 10, width: 272, height: y + 10)
        view.put(list, 0, top, 272, max(0, footer.frame.minY - top))
        list.put(scroll, 0, 0, 272, list.bounds.height)
        table.syncHeights()
        let target = app.previewID ?? store.selectedSessionID ?? ""
        if target != revealedID {
            revealedID = target
            if let i = app.sessionList.rows.firstIndex(where: {
                switch $0 { case .session(let id, _, _, _): id == target; case .blankDraft: target.isEmpty; default: false }
            }) { table.scrollRowToVisible(i) }
        }
        pins()
    }

    fileprivate func pins() {
        list.subviews = [scroll]
        let rows = table.app.sessionList.rows, visible = scroll.documentVisibleRect, t = view.t
        if rows.isEmpty { list.label("no session matches", 30, 0, 226, 28, 13, 400, t.mid) }
        let asks = rows.indices.filter { i in
            if case .session(let id, _, _, _) = rows[i] { table.app.store?.sessions[id]?.pendingCard != nil } else { false }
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
