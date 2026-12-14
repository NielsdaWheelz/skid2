import SkidCore
import SwiftUI

struct SidebarView: View {
    @Bindable var model: AppModel
    var body: some View {
        let store = model.store
        let tree = model.tree
        let waiting = store?.sessions.values.count { $0.phase == .awaitingInteraction } ?? 0
        VStack(spacing: 0) {
            if waiting > 0 {
                Button { model.jumpNextAttention() } label: {
                    HStack { Text("\(waiting) waiting"); Spacer(); Text("⌘J") }
                        .padding(.horizontal, 14).padding(.vertical, 7).contentShape(Rectangle())
                }.buttonStyle(.plain).foregroundStyle(.orange)
                Divider()
            }
            List(selection: Binding(get: { store?.selectedSessionID }, set: { store?.selectSession($0) })) {
                ForEach(tree.rows) { row in
                    switch row {
                    case .session(let node):
                        SessionRow(session: node.session, parent: node.parent, store: store)
                            .padding(.leading, CGFloat(node.depth * 14)).tag(node.id)
                    case let .finishedToggle(parentID, depth, count, expanded):
                        Button {
                            if expanded { model.expandedFinishedParents.remove(parentID) }
                            else { model.expandedFinishedParents.insert(parentID) }
                        } label: {
                            Text("\(expanded ? "▾" : "▸") \(count) finished")
                        }.buttonStyle(.plain).font(.caption).foregroundStyle(.secondary)
                            .padding(.leading, CGFloat(depth * 14)).selectionDisabled()
                    }
                }
                if !tree.settledRootSessions.isEmpty {
                    Section("settled", isExpanded: $model.showSettled) {
                        ForEach(tree.settledRootSessions, id: \.sessionID) { session in
                            SessionRow(session: session, parent: nil, store: store).tag(session.sessionID)
                        }
                    }
                }
            }
            .listStyle(.sidebar).tint(.primary)
            .onChange(of: tree.settledRootSessions.first { $0.sessionID == store?.selectedSessionID }?.sessionID, initial: true) {
                if $1 != nil { model.showSettled = true }
            }
        }
    }
}

private struct SessionRow: View {
    let session: Skid_V1_Session
    let parent: Skid_V1_Session?
    let store: SkidStore?
    var body: some View {
        HStack(spacing: 6) {
            Group {
                switch session.phase {
                case .awaitingInteraction: Text("◉").foregroundStyle(.orange)
                case .working: Text("●").foregroundStyle(.secondary)
                case .failed: Text("!").foregroundStyle(.red)
                default: Text("○").foregroundStyle(.tertiary)
                }
            }.frame(width: 12)
            VStack(alignment: .leading, spacing: 2) {
                HStack(spacing: 5) {
                    Text(session.displayTitle)
                        .fontWeight(session.unread ? .semibold : .regular)
                    if session.unread { Circle().fill(.primary).frame(width: 6, height: 6) }
                    if let parent {
                        let difference = childDifferenceSubtitle(child: session, parent: parent)
                        if !difference.isEmpty { Text(difference).font(.caption).foregroundStyle(.secondary) }
                    }
                }
                if parent == nil { Text("\(session.hostID) · \(providerName(session.provider))").font(.caption).foregroundStyle(.secondary) }
            }
            Spacer(minLength: 0)
            if store?.hosts[session.hostID]?.online == false { Text("offline").font(.caption).foregroundStyle(.secondary) }
            if session.phase == .awaitingInteraction {
                Text(waitingWord(for: session.pendingInteractions.first(where: \.isBlocking) ?? session.pendingInteractions.first))
                    .font(.caption).foregroundStyle(.orange)
            }
        }.lineLimit(1)
    }
}

struct QuickSearchView: View {
    let model: AppModel
    @Environment(\.dismiss) private var dismiss
    @FocusState private var focused: Bool
    @ViewState private var query = ""
    @ViewState private var cursor = 0
    var body: some View {
        let matches = (model.store?.sessions.values.filter { sessionMatchesQuery($0, query: query) } ?? [])
            .sorted { ($0.displayTitle.lowercased(), $0.sessionID) < ($1.displayTitle.lowercased(), $1.sessionID) }
        let index = min(cursor, matches.count - 1)
        VStack(alignment: .leading) {
            TextField("find session", text: $query).textFieldStyle(.roundedBorder).focused($focused)
                .onChange(of: query) { cursor = 0 }
                .onSubmit { if index >= 0 { jump(matches[index].sessionID) } }
            ScrollViewReader { proxy in
                ScrollView {
                    LazyVStack(spacing: 1) {
                        ForEach(matches, id: \.sessionID) { session in
                            Button { jump(session.sessionID) } label: {
                                HStack {
                                    Text(session.displayTitle)
                                    Spacer()
                                    Text("\(session.hostID) · \(providerName(session.provider))").foregroundStyle(.secondary)
                                }.padding(6).contentShape(Rectangle())
                            }.buttonStyle(.plain).lineLimit(1)
                                .background(matches[index].sessionID == session.sessionID ? Color.primary.opacity(0.08) : .clear)
                                .id(session.sessionID)
                        }
                    }
                }.onChange(of: index >= 0 ? matches[index].sessionID : nil) { _, id in
                    if let id { proxy.scrollTo(id) }
                }
            }
            if matches.isEmpty { Text("no matching sessions").foregroundStyle(.secondary) }
        }.padding().frame(width: 480, height: 320)
        .onKeyPress(.downArrow) { cursor = max(0, min(index + 1, matches.count - 1)); return .handled }
        .onKeyPress(.upArrow) { cursor = max(0, index - 1); return .handled }
        .onAppear { focused = true }.onExitCommand { dismiss() }
    }
    private func jump(_ id: String) { model.store?.selectSession(id); dismiss() }
}
