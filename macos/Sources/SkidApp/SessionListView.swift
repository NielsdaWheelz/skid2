import SkidCore
import SwiftUI

private extension SessionListRow {
    var id: String {
        switch self {
        case .session(let id, _, _): id
        case .blankDraft: "draft"
        case .finishedToggle(let parent, _, _, _): "finished:\(parent)"
        case .settledToggle: "settled"
        }
    }
}

struct SessionListView: View {
    @Environment(AppModel.self) private var model
    @Environment(\.pageTheme) private var t
    let store: SkidStore

    var body: some View {
        VStack(spacing: 0) {
            if let query = model.finderQuery {
                HStack(spacing: 8) {
                    InlineField(text: Binding(get: { query }, set: model.editFinder), prompt: "find session",
                                target: .finder, style: TypeStyle(13, 20), submit: model.commitFinder)
                    MouseDownControl(action: { _ in model.dismissOverlay() }) { Text("esc").type(11, 14).foregroundStyle(t.mid) }
                }
                .padding(.leading, 16).padding(.trailing, 8 + t.bw).frame(height: 28)
                .background(t.paper).border(t.ink, width: t.bw)
                .padding(.leading, 14).padding(.trailing, 16).padding(.vertical, 8)
                .rule(.trailing, t.ink, t.bw)
            }
            let projection = model.tree
            GeometryReader { box in
                ScrollViewReader { proxy in
                    ScrollView {
                        LazyVStack(spacing: 0) {
                            if projection.rows.isEmpty {
                                Text("no session matches").type(13, 20).foregroundStyle(t.mid)
                                    .frame(maxWidth: .infinity, alignment: .leading).padding(.leading, 30).frame(height: 28)
                            }
                            ForEach(Array(projection.rows.enumerated()), id: \.element.id) { index, entry in
                                let chain = ancestors(of: entry)
                                let prev = index > 0 ? ancestors(of: projection.rows[index - 1]) : []
                                let next = index + 1 < projection.rows.count ? ancestors(of: projection.rows[index + 1]) : []
                                row(entry, live: projection.liveIDs, ancestors: chain, prev: prev, next: next)
                            }
                        }
                        .overlay {
                            GeometryReader { content in
                                let y = -content.frame(in: .named("sessions")).minY
                                pins(projection, top: y, bottom: y + box.size.height, proxy: proxy)
                                    .frame(width: box.size.width, height: box.size.height).offset(y: y)
                            }
                        }
                    }
                    .coordinateSpace(name: "sessions")
                    .onChange(of: model.previewID ?? store.selectedSessionID, initial: true) {
                        proxy.scrollTo(model.previewID ?? store.selectedSessionID ?? "draft")
                    }
                }
            }.background(alignment: .trailing) { t.ink.frame(width: t.bw) }
            footer.rule(.trailing, t.ink, t.bw)
        }
        .background(t.tint)
    }

    private func pins(_ tree: SessionListProjection, top: CGFloat, bottom: CGFloat, proxy: ScrollViewProxy) -> some View {
        let asks = tree.rows.enumerated().compactMap { index, row -> (Int, String)? in
            guard case .session(let id, _, _) = row, store.sessions[id]?.pendingCard != nil else { return nil }
            return (index, id)
        }
        let above = asks.filter { CGFloat($0.0 + 1) * 28 <= top }
        let below = asks.filter { CGFloat($0.0) * 28 >= bottom }
        return VStack(alignment: .trailing, spacing: 0) {
            if let id = above.last?.1 {
                MouseDownControl(ground: t.ink, action: { _ in proxy.scrollTo(id, anchor: .top) }) { InkTag("↑ \(above.count) waiting") }
            }
            Spacer()
            if let id = below.first?.1 {
                MouseDownControl(ground: t.ink, action: { _ in proxy.scrollTo(id, anchor: .bottom) }) { InkTag("↓ \(below.count) waiting") }
            }
        }.padding(.trailing, 16).frame(maxWidth: .infinity, alignment: .trailing)
    }

    private func ancestors(of row: SessionListRow) -> [String] {
        var current: String
        var depth: Int
        switch row {
        case .session(let id, let d, _):
            guard d > 0 else { return [] }
            current = store.sessions[id]?.parentID ?? ""
            depth = d
        case .finishedToggle(let parent, let d, _, _):
            guard d > 0 else { return [] }
            current = parent
            depth = d
        case .blankDraft, .settledToggle: return []
        }
        var chain: [String] = []
        chain.reserveCapacity(depth)
        for _ in 0..<depth {
            chain.append(current)
            current = store.sessions[current]?.parentID ?? ""
        }
        return chain.reversed()
    }

    @ViewBuilder private func row(_ row: SessionListRow, live: Set<String>, ancestors: [String], prev: [String], next: [String]) -> some View {
        switch row {
        case .blankDraft:
            let starting = model.newDraft.buffer.delivery == .sending
            let selected = store.selectedSessionID == nil
            let typed = !sanitizeTitleInput(model.newDraft.buffer.text.replacingOccurrences(of: "\n", with: " ")).isEmpty
            let active = starting || typed
            let title = model.draftTitle
            MouseDownControl(ground: selected ? t.paper : nil, hover: t.tint2Side, action: { _ in model.blankDraft() }) {
                HStack(spacing: 0) {
                    Group {
                        if starting { UnderscoreMark().offset(y: 6) }
                        else { Glyph(.blank) }
                    }.frame(width: 16, height: 12, alignment: .leading)
                    Text(verbatim: title).type(13, 20, selected && active ? 550 : 400)
                        .foregroundStyle(active ? t.ink : t.mid)
                        .frame(maxWidth: .infinity, alignment: .leading)
                    if !starting { Text("⌘N").type(11, 14).foregroundStyle(t.mid).fixedSize().padding(.leading, 8) }
                }.padding(.leading, 14).padding(.trailing, 16).frame(height: 28).lineLimit(1)
            }
            .tabRules(selected, t)
        case .session(let id, let depth, let matches):
            if let s = store.sessions[id] {
                let selected = store.selectedSessionID == id
                let online = store.hosts[RawUTF8(s.hostID)]?.online == true
                let failed = live.contains(id) && s.phase == .failed
                let muted = !online || !live.contains(id)
                let ground = selected ? t.paper : model.previewID == id ? t.tint2Side : nil
                MouseDownControl(ground: ground, hover: t.tint2Side, action: { _ in model.selectSession(id) }) {
                    HStack(spacing: 0) {
                        ZStack(alignment: .leading) {
                            if failed { Text("!").type(13, 12, 700).frame(width: 7).foregroundStyle(t.bad) }
                            else if s.phase == .working || s.phase == .starting { UnderscoreMark().offset(y: 6) }
                            else if s.unread { Rectangle().fill(t.ink).frame(width: 6, height: 6) }
                        }.frame(width: 16, height: 12, alignment: .leading)
                        Text(title(s, matches)).type(13, 20, selected || s.unread ? 550 : 400)
                            .foregroundStyle(muted ? t.mid : t.ink)
                            .frame(maxWidth: .infinity, alignment: .leading)
                        Group {
                            if let ask = s.pendingCard { InkTag(waitingWord(for: ask)) }
                            else if failed { BadTag("failed") }
                            else if !online { Text("offline").type(12, 16) }
                            else if !model.isLocal(s.hostID) { Text(verbatim: s.hostID).type(12, 16) }
                            else if s.isTerminal && isWakeCandidate(s, hosts: store.hosts) { Text("wakeable").type(12, 16) }
                        }.foregroundStyle(t.mid).padding(.leading, 8).layoutPriority(1)
                    }
                    .padding(.leading, 14 + 12 * CGFloat(depth)).padding(.trailing, 16)
                    .frame(height: 28).lineLimit(1).guides(selected ? [] : ancestors, prev: prev, next: next, t)
                }
                .tabRules(selected, t)
            }
        case .finishedToggle(let parent, let depth, let count, let expanded):
            fold("\(count) finished", expanded, depth: depth, ancestors: ancestors, prev: prev, next: next) {
                if expanded { model.expandedFinishedParents.remove(parent) }
                else { model.expandedFinishedParents.insert(parent) }
            }
        case .settledToggle(let count, let expanded):
            Rectangle().fill(t.faint).frame(height: 1).padding(.leading, 14).padding(.trailing, 16)
                .padding(.top, 8).padding(.bottom, 7)
            fold("\(count) settled", expanded, depth: 0, ancestors: [], prev: [], next: []) { model.showSettled.toggle() }
        }
    }

    private func title(_ s: Skid_V1_Session, _ matches: [NSRange]) -> AttributedString {
        if store.selectedSessionID == s.sessionID, case .rename(let text, _) = model.overlay { return AttributedString(text) }
        var title = AttributedString(s.displayTitle)
        for match in matches {
            if let range = Range(match, in: title) { title[range].backgroundColor = t.tint2Side }
        }
        return title
    }

    private func fold(_ title: String, _ expanded: Bool, depth: Int, ancestors: [String], prev: [String], next: [String], action: @escaping () -> Void) -> some View {
        MouseDownControl(hover: t.tint2Side, action: { _ in action() }) {
            HStack(spacing: 0) {
                Text(verbatim: title)
                Spacer()
                Text(expanded ? "hide" : "show")
            }
            .type(12, 16).foregroundStyle(t.mid).padding(.leading, 30 + CGFloat(depth * 12)).padding(.trailing, 16)
            .frame(height: 28).guides(ancestors, prev: prev, next: next, t)
        }
    }

    private var footer: some View {
        VStack(spacing: 0) {
            if store.hosts.isEmpty { offline("no hosts are connected") }
            ForEach(offlineHostIDs(store.hosts).map(RawUTF8.init), id: \.self) { host in offline("\(host.raw) offline") }
            ForEach(store.quotas.indices, id: \.self) { i in
                let row = QuotaDisplayRow(store.quotas[i])
                let weight = row.isLow ? 550 : 400
                HStack(spacing: 8) {
                    Text(verbatim: row.label).type(12, 16, weight).lineLimit(1)
                    Spacer(minLength: 0)
                    if let percent = row.percent {
                        t.faint.frame(width: 44, height: 6)
                            .overlay(alignment: .leading) { t.mid.frame(width: 44 * min(100, max(0, percent)) / 100, height: 6) }
                        if row.isEmpty {
                            Text("0%").type(11, 14, 550).foregroundStyle(t.bad).padding(.horizontal, 5)
                                .frame(height: 16).border(t.bad, width: 1).frame(width: 32, alignment: .trailing)
                        } else {
                            Text(verbatim: row.value).type(12, 16, weight).lineLimit(1).frame(width: 32, alignment: .trailing)
                        }
                    } else { Text("usage unavailable").type(12, 16).foregroundStyle(t.mid) }
                }.frame(height: 20)
                if row.isLow { RefillClock(row: row) }
            }
        }
        .padding(.leading, 14).padding(.trailing, 16).padding(.top, 8).padding(.bottom, 10)
        .rule(.top, t.ink, t.bw)
    }

    private func offline(_ label: String) -> some View {
        Text(verbatim: label).type(12, 16).foregroundStyle(t.mid).lineLimit(1)
            .frame(maxWidth: .infinity, alignment: .leading).frame(height: 20)
    }
}

private extension View {
    func tabRules(_ selected: Bool, _ t: PageTheme) -> some View {
        rule(.top, selected ? t.ink : .clear, t.bw).rule(.bottom, selected ? t.ink : .clear, t.bw)
    }

    func guides(_ ancestors: [String], prev: [String], next: [String], _ t: PageTheme) -> some View {
        overlay(alignment: .leading) {
            ForEach(ancestors.indices, id: \.self) { level in
                let owner = ancestors[level]
                let joinsAbove = prev.count > level && prev[level] == owner
                let joinsBelow = next.count > level && next[level] == owner
                t.faint.frame(width: 1)
                    .padding(.top, joinsAbove ? 0 : 4)
                    .padding(.bottom, joinsBelow ? 0 : 4)
                    .offset(x: CGFloat(17 + 12 * level))
            }
        }
    }
}
