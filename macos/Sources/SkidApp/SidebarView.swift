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
            if let store {
                Divider()
                VStack(alignment: .leading, spacing: 6) {
                    HostsRow(hosts: store.hosts.values.sorted { $0.hostID < $1.hostID })
                    if !store.quotas.isEmpty {
                        TimelineView(.everyMinute) { clock in
                            ForEach(store.quotas, id: \.profileKey) { quota in
                                QuotaRow(quota: quota, nowMs: Int64(clock.date.timeIntervalSince1970 * 1_000))
                            }
                        }
                    }
                }.font(.caption).padding(.horizontal, 14).padding(.vertical, 8)
            }
        }
    }
}

private struct HostsRow: View {
    let hosts: [Skid_V1_HostInfo]
    @ViewState private var showing = false
    var body: some View {
        Button { showing = true } label: {
            Text(hosts.isEmpty ? "no hosts" : hosts.map { $0.hostID + ($0.online ? "" : " (offline)") }.joined(separator: " · "))
                .lineLimit(1).frame(maxWidth: .infinity, alignment: .leading).contentShape(Rectangle())
        }.buttonStyle(.plain).foregroundStyle(.secondary).popover(isPresented: $showing) {
            ViewThatFits(in: .vertical) {
                details
                ScrollView { details }.frame(height: 400)
            }.frame(width: 280).frame(maxHeight: 400)
        }
    }

    private var details: some View {
        VStack(alignment: .leading, spacing: 8) {
            if hosts.isEmpty { Text("no hosts") }
            ForEach(hosts, id: \.hostID) { host in
                HStack { Text(host.hostID).bold(); Spacer(); Text(host.online ? "online" : "offline") }
                ForEach(host.profiles, id: \.key) { profile in
                    VStack(alignment: .leading, spacing: 2) {
                        Text(profile.label.isEmpty ? profile.key : profile.label)
                        if !profile.unavailableReason.isEmpty { Text(profile.unavailableReason).foregroundStyle(.secondary) }
                    }.padding(.leading, 8)
                }
            }
        }.frame(maxWidth: .infinity, alignment: .leading).padding()
    }
}

private struct QuotaRow: View {
    let quota: Skid_V1_ProfileQuota
    let nowMs: Int64
    @ViewState private var showing = false
    var body: some View {
        let tightest = quota.tightest
        Button { showing = true } label: {
            reading(quota.displayLabel, meter: tightest, showRefill: tightest?.tone != .neutral)
                .contentShape(Rectangle())
        }.buttonStyle(.plain).popover(isPresented: $showing) {
            VStack(alignment: .leading, spacing: 6) {
                Text(quota.displayLabel).bold()
                if tightest == nil { Text("usage unavailable").foregroundStyle(.secondary) }
                ForEach(quota.meters, id: \.id) { meter in
                    reading(meterTitle(meter), meter: meter, showRefill: true)
                    if meter.hasUsablePercent { Text("usable balance reflects the 2×7d cap").foregroundStyle(.secondary) }
                }
                if let url = httpURL(quota.manageURL) { Link("manage ↗", destination: url) }
            }.frame(maxWidth: .infinity, alignment: .leading).padding().frame(width: 260)
        }
    }

    private func reading(_ label: String, meter: Skid_V1_QuotaMeter?, showRefill: Bool) -> some View {
        let color: Color = switch meter?.tone ?? .neutral {
        case .neutral: .secondary
        case .low: .primary
        case .empty: .red
        }
        return HStack(spacing: 4) {
            Text(label)
            Spacer(minLength: 0)
            if let percent = meter?.percent {
                ProgressView(value: min(100, max(0, percent)), total: 100).progressViewStyle(.linear)
                    .controlSize(.mini).tint(color).frame(width: 32).accessibilityHidden(true)
            }
            Text(meter?.value ?? "usage unavailable").monospacedDigit().fixedSize()
            if showRefill, case .atUnixMs(let ms) = meter?.refill.kind, ms > nowMs {
                Text(formatRefill(unixMs: ms, nowMs: nowMs)).fixedSize()
            }
        }.lineLimit(1).foregroundStyle(color)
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
