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
                if let form = model.newSession {
                    NewSessionView(model: model, store: store, form: form).id(ObjectIdentifier(form))
                } else if let session = model.selectedSession {
                    VStack(spacing: 0) {
                        TranscriptView(model: model, store: store, sessionID: session.sessionID)
                        Divider()
                        InteractionDock(model: model, session: session).frame(maxWidth: 700)
                        ComposerBar(model: model, store: store, session: session)
                    }.id(session.sessionID)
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
    let model: AppModel
    let store: SkidStore
    let sessionID: String
    private var events: [Skid_V1_SessionEvent] { store.selectedEvents }
    private var items: [FeedItem] { store.selectedFeedItems }
    @ViewState private var visibleLimit = 300
    @ViewState private var isNearBottom = true
    @ViewState private var expandedWorkRuns: Set<Int64> = []
    @ViewState private var expandedSteps: Set<Int64> = []
    @ViewState private var isFindPresented = false
    @ViewState private var findQuery = ""
    @ViewState private var scrollTrigger = 0
    @ViewState private var results: [SearchMatch] = []
    @ViewState private var searchedQuery = ""
    @ViewState private var activeIndex = 0
    @FocusState private var findFocused: Bool

    private var activeMatch: SearchMatch? {
        searchedQuery == findQuery && results.indices.contains(activeIndex) ? results[activeIndex] : nil
    }

    private func move(_ delta: Int) {
        guard activeMatch != nil else { return }
        activeIndex = (activeIndex + delta + results.count) % results.count
        scrollTrigger += 1
    }

    private func dismissFind() {
        isFindPresented = false
        findQuery = ""
    }

    private var findBar: some View {
        let count = results.isEmpty ? "0 matches" : "\(activeIndex + 1) of \(results.count)"
        return HStack {
            TextField("find in session", text: $findQuery).textFieldStyle(.roundedBorder)
                .focused($findFocused).onAppear { findFocused = true }.onSubmit { move(1) }
            Text(searchedQuery == findQuery ? count : "…")
                .monospacedDigit().foregroundStyle(.secondary)
            Group {
                Button("‹") { move(-1) }.accessibilityLabel("previous match")
                Button("›") { move(1) }.accessibilityLabel("next match")
            }.disabled(activeMatch == nil)
            Button("×", action: dismissFind).accessibilityLabel("close find")
        }.controlSize(.small).padding(6)
    }

    var body: some View {
        let query = findQuery
        VStack(spacing: 0) {
            if isFindPresented { findBar; Divider() }
            ScrollViewReader { proxy in transcript(proxy: proxy) }
        }
        .onChange(of: model.findCommand.id) {
            if let delta = model.findCommand.delta { move(delta) }
            else {
                isFindPresented = true
                findFocused = true
            }
        }
        .task(id: query.isEmpty ? "" : "\(query)\0\(store.eventsVersion)") {
            let hits: [SearchMatch] = query.isEmpty ? [] : await findMatches(in: items, query: query)
            guard !Task.isCancelled, query == findQuery else { return }
            let previous = activeMatch
            activeIndex = previous.flatMap { hits.firstIndex(of: $0) } ?? 0
            results = hits
            searchedQuery = query
            if hits.indices.contains(activeIndex), hits[activeIndex] != previous { scrollTrigger += 1 }
        }
        .onExitCommand(perform: isFindPresented ? { dismissFind() } : nil)
    }

    private func transcript(proxy: ScrollViewProxy) -> some View {
        let query = findQuery
        let match = activeMatch
        let visible = items.suffix(visibleLimit)
        let unreadID = store.selectedInitialReadSeq.flatMap { seq -> Int64? in
            guard (events.first?.seq ?? .max) <= seq || !store.isLoadingHistory else { return nil }
            return items.first { $0.id > seq }?.id
        }
        let session = store.sessions[sessionID]
        let turn = events.last {
            switch $0.payload {
            case .turnLifecycle, .sessionExited: $0.incarnation == session?.incarnation
            default: false
            }
        }
        let followTail = { if isNearBottom && query.isEmpty { proxy.scrollTo("bottom", anchor: .bottom) } }
        return ScrollView {
            LazyVStack(alignment: .leading, spacing: 12) {
                if store.isLoadingHistory { Text("loading earlier messages…").font(.caption).foregroundStyle(.secondary) }
                if items.count > visibleLimit {
                    Button("show earlier") { visibleLimit += 300 }.buttonStyle(.plain).foregroundStyle(.secondary)
                }
                ForEach(visible) { item in
                    VStack(alignment: .leading, spacing: 12) {
                        if item.id == unreadID {
                            HStack {
                                Rectangle().frame(height: 1)
                                Text("new since you were here").fixedSize()
                                Rectangle().frame(height: 1)
                            }
                            .font(.caption).foregroundStyle(.secondary)
                        }
                        FeedRow(item: item, model: model, query: query, active: match?.itemID == item.id ? match : nil,
                                expandedWorkRuns: $expandedWorkRuns, expandedSteps: $expandedSteps)
                    }.id(item.id)
                }
                ForEach(session?.pendingInteractions ?? [], id: \.providerRequestID) { prompt in
                    if case .planExit(let plan) = prompt.kind, !plan.planMarkdown.isEmpty,
                       !items.contains(where: { $0.planRequestID == prompt.providerRequestID }) {
                        MarkdownView(text: plan.planMarkdown)
                    }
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
        .onScrollGeometryChange(for: ScrollGeometry.self, of: { $0 }) { old, new in
            let grew = new.contentSize.height > old.contentSize.height
            if new.contentSize.height - new.visibleRect.maxY <= 24 { isNearBottom = true }
            else if !grew || new.visibleRect.maxY < old.visibleRect.maxY - 1 { isNearBottom = false }
            if grew { followTail() }
        }
        .onChange(of: events.last?.seq) { followTail() }
        .task(id: scrollTrigger) {
            guard let hit = match else { return }
            if let first = visible.first, hit.itemID < first.id, let index = items.firstIndex(where: { $0.id == hit.itemID }) {
                visibleLimit = items.count - index
            }
            if hit.workRowID != nil { expandedWorkRuns.insert(hit.itemID) }
            if let step = hit.stepID { expandedSteps.insert(step) }
            await Task.yield()
            guard !Task.isCancelled, activeMatch == hit else { return }
            proxy.scrollTo(hit.itemID, anchor: .center)
            // Materialize the lazy parent before addressing a row in its disclosure.
            if let target = hit.workRowID {
                await Task.yield()
                guard !Task.isCancelled, activeMatch == hit else { return }
                proxy.scrollTo(target, anchor: .center)
            }
        }
    }
}

private struct FeedRow: View {
    let item: FeedItem
    let model: AppModel
    let query: String
    let active: SearchMatch?
    @Binding var expandedWorkRuns: Set<Int64>
    @Binding var expandedSteps: Set<Int64>

    private func highlight(_ source: AttributedString, _ key: String) -> Text {
        guard !query.isEmpty else { return Text(source) }
        var attr = source
        var start = attr.startIndex
        var occurrence = 0
        while start < attr.endIndex, let hit = attr[start...].range(of: query, options: .caseInsensitive), !hit.isEmpty {
            let selected = active?.segmentKey == key && active?.occurrence == occurrence
            attr[hit].backgroundColor = Color.accentColor.opacity(selected ? 0.35 : 0.16)
            start = hit.upperBound
            occurrence += 1
        }
        return Text(attr)
    }

    private func plain(_ text: String, _ key: String = "body") -> Text {
        if query.isEmpty { return Text(verbatim: text) }
        return highlight(AttributedString(text), key)
    }

    var body: some View {
        VStack(alignment: .leading, spacing: 4) {
            content
            if let seconds = item.elapsedSeconds { Text(formatElapsed(seconds: seconds)).font(.caption).foregroundStyle(.secondary) }
        }
    }

    @ViewBuilder private var content: some View {
        switch item.content {
        case .message(let message):
            let body = VStack(alignment: .leading, spacing: 4) {
                if !message.text.isEmpty {
                    if message.role == .assistant { MarkdownView(text: message.text, highlight: highlight) }
                    else { plain(message.text) }
                }
                if !message.attachments.isEmpty {
                    plain(message.attachmentLabel, "att").font(.caption).foregroundStyle(.secondary)
                }
            }.textSelection(.enabled)
            if message.role == .user {
                body.padding(10).background(.primary.opacity(0.05), in: RoundedRectangle(cornerRadius: 10))
            } else {
                body.foregroundStyle(message.role == .assistant ? .primary : .secondary)
            }
        case .plan(let markdown, let status):
            Text(status).font(.caption).foregroundStyle(.secondary)
            MarkdownView(text: markdown, highlight: highlight)
        case .work(let run):
            DisclosureGroup(isExpanded: $expandedWorkRuns[contains: run.id]) {
                VStack(alignment: .leading, spacing: 8) {
                    ForEach(Array(run.thoughts.enumerated()), id: \.offset) { index, thought in
                        plain(thought, "t\(index)").italic().textSelection(.enabled).id("t\(run.id).\(index)")
                    }
                    ForEach(run.steps) { step in
                        let key = "s\(step.id)"
                        DisclosureGroup(isExpanded: $expandedSteps[contains: step.id]) {
                            VStack(alignment: .leading, spacing: 4) {
                                if !step.inputJSON.isEmpty { Text("input"); plain(step.inputJSON, key + ".in") }
                                if !step.outputJSON.isEmpty { Text("output"); plain(step.outputJSON, key + ".out") }
                            }.textSelection(.enabled)
                        } label: {
                            plain(step.displayLabel, key + ".label").lineLimit(query.isEmpty ? 1 : nil)
                        }.id(key)
                    }
                }.font(.system(size: 12, design: .monospaced)).frame(maxWidth: .infinity, alignment: .leading)
            } label: {
                Text(run.summary).lineLimit(1)
            }.tint(.secondary).foregroundStyle(.secondary)
        case .childReport(let ref):
            let label = plain(ref.displayLabel)
            if model.store?.sessions[ref.sessionID] != nil {
                Button { model.selectSession(ref.sessionID) } label: { label }.buttonStyle(.link).tint(.primary)
            } else { label.foregroundStyle(.secondary) }
        case .receipt(let text): plain(text).lineLimit(query.isEmpty ? 1 : nil).font(.caption).foregroundStyle(.secondary)
        case .error(let text): plain(text).foregroundStyle(.red).textSelection(.enabled)
        case .exit(let exit):
            plain(exit.displayLabel).font(.caption).foregroundStyle(exit.ok ? Color.secondary : .red)
        case .turnFooter: EmptyView()
        }
    }
}

private struct MarkdownView: View {
    let text: String
    var highlight: (AttributedString, String) -> Text = { text, _ in Text(text) }
    var body: some View {
        VStack(alignment: .leading, spacing: 8) {
            ForEach(Array(parseMarkdownBlocks(text).enumerated()), id: \.offset) { index, block in
                let label = highlight(block.rendered, "b\(index)")
                switch block.kind {
                case .heading(let level): label.font(.system(size: CGFloat(23 - level), weight: .semibold))
                case .paragraph: label
                case .listItem(let marker): HStack(alignment: .firstTextBaseline) { Text(marker); label }
                case .quote:
                    label.padding(.leading, 9).foregroundStyle(.secondary)
                        .overlay(alignment: .leading) { Rectangle().fill(.quaternary).frame(width: 2) }
                case .code:
                    ScrollView(.horizontal) { label.font(.system(size: 12, design: .monospaced)).padding(8) }
                        .background(.primary.opacity(0.05), in: RoundedRectangle(cornerRadius: 5))
                }
            }
        }.textSelection(.enabled)
    }
}

extension Set {
    subscript(contains member: Element) -> Bool {
        get { contains(member) }
        set { if newValue { insert(member) } else { remove(member) } }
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
                    Section("parent") { Button(parent.displayTitle) { model.selectSession(parent.sessionID) } }
                }
                let children = store.children(of: id)
                if !children.isEmpty {
                    Section("children") {
                        ForEach(children, id: \.sessionID) { child in Button(child.displayTitle) { model.selectSession(child.sessionID) } }
                    }
                }
            }.formStyle(.grouped)
        } else { Text("select a session").foregroundStyle(.secondary) }
    }
}
