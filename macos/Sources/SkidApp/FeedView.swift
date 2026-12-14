import SkidCore
import SwiftUI

struct FeedView: View {
    @Bindable var model: AppModel
    var body: some View {
        VStack(spacing: 0) {
            if let store = model.store {
                if case .reconnecting(let reason) = store.connection {
                    Text("reconnecting · \(reason)").font(.caption).foregroundStyle(.secondary)
                        .lineLimit(1).padding(6).frame(maxWidth: .infinity)
                    Divider()
                }
                if let id = store.selectedSessionID {
                    TranscriptView(store: store, sessionID: id).id(id)
                } else {
                    Text("select a session").foregroundStyle(.secondary).frame(maxWidth: .infinity, maxHeight: .infinity)
                }
            } else {
                VStack(alignment: .leading, spacing: 10) {
                    TextField("https://dev-server.your-tailnet.ts.net:7341", text: $model.hubURL)
                        .textFieldStyle(.roundedBorder).onSubmit { model.connect(urlString: model.hubURL) }
                    Text("skid talks to one hub over tailscale.").font(.caption).foregroundStyle(.secondary)
                    if model.invalidURL { Text("enter a full http or https hub url.").font(.caption) }
                    Button("Connect") { model.connect(urlString: model.hubURL) }.keyboardShortcut(.defaultAction)
                }.frame(width: 340).frame(maxWidth: .infinity, maxHeight: .infinity)
            }
        }.background(Color(nsColor: .textBackgroundColor))
    }
}

private struct TranscriptView: View {
    private struct ScrollState: Equatable {
        let nearBottom: Bool
        let height: CGFloat
        let maxY: CGFloat
    }

    let store: SkidStore
    let sessionID: String
    @ViewState private var visibleLimit = 300
    @ViewState private var isNearBottom = true

    var body: some View {
        let events = store.selectedEvents
        let items = buildFeedItems(events: events)
        let visible = items.suffix(visibleLimit)
        let unreadID = store.selectedInitialReadSeq.flatMap { seq -> Int64? in
            guard (events.first?.seq ?? .max) <= seq || !store.isLoadingHistory else { return nil }
            return items.first { $0.id > seq }?.id
        }
        let turn = events.last { if case .turnLifecycle = $0.payload { true } else { false } }
        ScrollViewReader { proxy in
            let followTail = { if isNearBottom { proxy.scrollTo("bottom", anchor: .bottom) } }
            ScrollView {
                LazyVStack(alignment: .leading, spacing: 12) {
                    if store.isLoadingHistory { Text("loading earlier messages…").font(.caption).foregroundStyle(.secondary) }
                    if items.count > visibleLimit {
                        Button("show earlier") { visibleLimit += 300 }.buttonStyle(.plain).foregroundStyle(.secondary)
                    }
                    ForEach(visible) { item in
                        if item.id == unreadID {
                            HStack {
                                Rectangle().frame(height: 1)
                                Text("new since you were here").fixedSize()
                                Rectangle().frame(height: 1)
                            }
                                .font(.caption).foregroundStyle(.secondary)
                        }
                        FeedRow(item: item, store: store)
                    }
                    LiveTailView(store: store, sessionID: sessionID, startMs: turn?.turnLifecycle.started == true ? turn?.tsUnixMs : nil,
                                 followTail: followTail)
                    Color.clear.frame(height: 1).id("bottom")
                }
                .font(.system(size: 14)).frame(maxWidth: 680, alignment: .leading)
                .padding().frame(maxWidth: .infinity)
            }
            .defaultScrollAnchor(.bottom, for: .initialOffset)
            .defaultScrollAnchor(.top, for: .sizeChanges)
            .onScrollGeometryChange(for: ScrollState.self) { g in
                ScrollState(nearBottom: g.contentSize.height - g.visibleRect.maxY <= 24,
                            height: g.contentSize.height, maxY: g.visibleRect.maxY)
            } action: { old, new in
                if new.nearBottom {
                    if !isNearBottom { isNearBottom = true }
                } else if new.height <= old.height || new.maxY < old.maxY - 1 {
                    if isNearBottom { isNearBottom = false }
                }
                if isNearBottom && new.height > old.height { proxy.scrollTo("bottom", anchor: .bottom) }
            }
            .onChange(of: events.last?.seq) { followTail() }
        }
    }
}

private struct FeedRow: View {
    let item: FeedItem
    let store: SkidStore
    var body: some View {
        if case .turnFooter = item.content, item.elapsedSeconds == nil {
            EmptyView()
        } else {
            VStack(alignment: .leading, spacing: 4) {
                content
                if let seconds = item.elapsedSeconds { Text(formatElapsed(seconds: seconds)).font(.caption).foregroundStyle(.secondary) }
            }
        }
    }

    @ViewBuilder private var content: some View {
        switch item.content {
        case .message(let message):
            let body = VStack(alignment: .leading, spacing: 4) {
                if !message.text.isEmpty { Text(verbatim: message.text) }
                if !message.attachments.isEmpty {
                    Text(verbatim: message.attachments.map(\.filename).joined(separator: " · "))
                        .font(.caption).foregroundStyle(.secondary)
                }
            }.textSelection(.enabled)
            if message.role == .user {
                body.padding(10).background(.primary.opacity(0.05), in: RoundedRectangle(cornerRadius: 10))
            } else {
                body.foregroundStyle(message.role == .assistant ? .primary : .secondary)
            }
        case .work(let run):
            DisclosureGroup {
                VStack(alignment: .leading, spacing: 8) {
                    ForEach(Array(run.thoughts.enumerated()), id: \.offset) { _, thought in
                        Text(verbatim: thought).italic().textSelection(.enabled)
                    }
                    ForEach(run.steps) { step in
                        DisclosureGroup {
                            VStack(alignment: .leading, spacing: 4) {
                                if !step.inputJSON.isEmpty { Text("input"); Text(verbatim: step.inputJSON) }
                                if !step.outputJSON.isEmpty { Text("output"); Text(verbatim: step.outputJSON) }
                            }.textSelection(.enabled)
                        } label: {
                            Text(step.label + (step.status == .failed ? " · failed" : "")).lineLimit(1)
                        }
                    }
                }.font(.system(size: 12, design: .monospaced)).frame(maxWidth: .infinity, alignment: .leading)
            } label: {
                Text(run.summary).lineLimit(1)
            }.tint(.secondary).foregroundStyle(.secondary)
        case .childReport(let ref):
            let label = "\(ref.title.isEmpty ? ref.sessionID : ref.title) · \(ref.phase == .failed ? "failed" : "ended")"
            if store.sessions[ref.sessionID] != nil {
                Button(label) { store.selectSession(ref.sessionID) }.buttonStyle(.link).tint(.primary)
            } else { Text(label).foregroundStyle(.secondary) }
        case .receipt(let text): Text(verbatim: text).lineLimit(1).font(.caption).foregroundStyle(.secondary)
        case .error(let text): Text(verbatim: text).foregroundStyle(.red).textSelection(.enabled)
        case .exit(let exit):
            Text(exit.ok ? "ended" : (exit.reason.isEmpty ? "failed" : "failed · \(exit.reason)"))
                .font(.caption).foregroundStyle(exit.ok ? Color.secondary : .red)
        case .turnFooter: EmptyView()
        }
    }
}

private struct LiveTailView: View {
    let store: SkidStore
    let sessionID: String
    let startMs: Int64?
    let followTail: () -> Void
    var body: some View {
        VStack(alignment: .leading, spacing: 6) {
            ForEach(store.orderedPartials, id: \.role) { partial in
                if partial.role == .thought { Text(verbatim: partial.text).italic().lineLimit(1).foregroundStyle(.secondary) }
                else { Text(verbatim: partial.text).textSelection(.enabled) }
            }
            if let session = store.sessions[sessionID], session.phase == .working {
                let start = (startMs ?? session.updatedAtUnixMs) / 1000
                TimelineView(.periodic(from: .now, by: 1)) { tick in
                    Text("working · \(formatElapsed(seconds: Int(tick.date.timeIntervalSince1970) - Int(start)))")
                        .font(.caption.monospacedDigit()).foregroundStyle(.secondary)
                }
            }
        }.onChange(of: store.selectedPartials) { followTail() }
    }
}

struct InspectorPlaceholderView: View {
    let model: AppModel
    var body: some View {
        if let store = model.store, let id = store.selectedSessionID, let session = store.sessions[id] {
            Form {
                LabeledContent("host", value: session.hostID)
                LabeledContent("cwd", value: shortPath(session.cwd)).help(session.cwd)
                if let parent = store.parent(of: id) {
                    Section("parent") { Button(parent.displayTitle) { store.selectSession(parent.sessionID) } }
                }
                let children = store.children(of: id)
                if !children.isEmpty {
                    Section("children") {
                        ForEach(children, id: \.sessionID) { child in Button(child.displayTitle) { store.selectSession(child.sessionID) } }
                    }
                }
            }.formStyle(.grouped)
        } else { Text("select a session").foregroundStyle(.secondary) }
    }
}
