import SkidCore
import SwiftUI

struct FeedView: View {
    let model: AppModel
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
                    HubConnection(model: model, draft: model.hubURL).textFieldStyle(.roundedBorder)
                    Text("skid talks to one hub over tailscale.").font(.caption).foregroundStyle(.secondary)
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
    @ViewState private var revealed: (id: Int, match: SearchMatch?) = (0, nil)
    @ViewState private var results: (version: UInt64, data: SearchResults)?
    @ViewState private var activeIndex = 0
    @FocusState private var findFocused: Bool

    private var activeSearch: SearchResults? {
        guard let results, results.data.query == findQuery, results.version == store.eventsVersion else { return nil }
        return results.data
    }
    private var matches: [SearchMatch] { activeSearch?.matches ?? [] }
    private var activeMatch: SearchMatch? { matches.indices.contains(activeIndex) ? matches[activeIndex] : nil }

    private func move(_ delta: Int) {
        guard activeMatch != nil else { return }
        activeIndex = (activeIndex + delta + matches.count) % matches.count
        reveal(matches[activeIndex])
    }

    private func reveal(_ hit: SearchMatch) {
        if let index = items.firstIndex(where: { $0.id == hit.itemID }) {
            visibleLimit = max(visibleLimit, items.count - index + 50)
        }
        if hit.workRowID != nil { expandedWorkRuns.insert(hit.itemID) }
        if case .step(let id, _) = hit.segment { expandedSteps.insert(id) }
        revealed = (revealed.id + 1, hit)
    }

    private func dismissFind() {
        isFindPresented = false
        findQuery = ""
        revealed.match = nil
    }

    private var findBar: some View {
        let count = matches.isEmpty ? "0 matches" : "\(activeIndex + 1) of \(matches.count)"
        return HStack {
            TextField("find in session", text: $findQuery).textFieldStyle(.roundedBorder)
                .focusedValue(\.editingTranscript, true).focused($findFocused).onAppear { findFocused = true }.onSubmit { move(1) }
            Text(findQuery.isEmpty || activeSearch != nil ? count : "…")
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
            guard !query.isEmpty else { results = nil; revealed.match = nil; return }
            let version = store.eventsVersion
            let hits = await findMatches(in: items, query: query)
            guard !Task.isCancelled, query == findQuery, version == store.eventsVersion else { return }
            let previous = results.flatMap { $0.data.query == query && $0.data.matches.indices.contains(activeIndex) ? $0.data.matches[activeIndex] : nil }
            activeIndex = previous.flatMap { hits.matches.firstIndex(of: $0) } ?? 0
            results = (version, hits)
            if let hit = activeMatch, hit != previous { reveal(hit) }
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
        let search = activeSearch
        let jump = revealed.id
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
                        FeedRow(item: item, model: model, highlights: search?.highlights(for: item.id, active: match) ?? [:],
                                expandedWorkRuns: $expandedWorkRuns, expandedSteps: $expandedSteps)
                    }.id(item.id)
                    .onChange(of: item.id == revealed.match?.itemID ? revealed.id : nil, initial: true) {
                        guard let target = revealed.match, item.id == target.itemID, let row = target.workRowID else { return }
                        let targetID = revealed.id
                        // The lazy parent now exists and its disclosure has been expanded.
                        DispatchQueue.main.async {
                            guard revealed.id == targetID, revealed.match == target else { return }
                            proxy.scrollTo(row, anchor: .center)
                            revealed.match = nil
                        }
                    }
                }
                LiveTailView(store: store, sessionID: sessionID, followTail: followTail)
                Color.clear.frame(height: 1).id("bottom")
            }
            .font(.system(size: 14)).frame(maxWidth: 680, alignment: .leading)
            .padding().frame(maxWidth: .infinity)
            // Read the jump after layout, when the new suffix is part of the lazy stack.
            .onGeometryChange(for: Int.self) { _ in jump } action: { _ in
                guard let target = revealed.match else { return }
                proxy.scrollTo(target.itemID, anchor: .center)
                if target.workRowID == nil { revealed.match = nil }
            }
        }
        .defaultScrollAnchor(.bottom, for: .initialOffset)
        .defaultScrollAnchor(.top, for: .sizeChanges)
        .onScrollGeometryChange(for: ScrollGeometry.self, of: { $0 }) { old, new in
            let grew = new.contentSize.height > old.contentSize.height
            if new.contentSize.height - new.visibleRect.maxY <= 24 { isNearBottom = true }
            else if !grew || new.visibleRect.maxY < old.visibleRect.maxY - 1 { isNearBottom = false }
        }
        .onChange(of: expandedWorkRuns.count + expandedSteps.count) { old, new in
            if new > old { isNearBottom = false }
        }
        .onChange(of: events.last(where: \.affectsFeed)?.seq) { followTail() }
    }
}

private struct FeedRow: View {
    let item: FeedItem
    let model: AppModel
    let highlights: [SearchSegment: AttributedString]
    @Binding var expandedWorkRuns: Set<Int64>
    @Binding var expandedSteps: Set<Int64>

    private func plain(_ text: String, _ segment: SearchSegment = .body) -> Text {
        if let value = highlights[segment] { return Text(value) }
        return Text(verbatim: text)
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
                    if message.role == .assistant { MarkdownView(text: message.text, highlights: highlights).equatable() }
                    else { plain(message.text) }
                }
                if !message.attachments.isEmpty {
                    plain(message.attachmentLabel, .attachments).font(.caption).foregroundStyle(.secondary)
                }
            }.textSelection(.enabled)
            if message.role == .user {
                body.padding(10).background(.primary.opacity(0.05), in: RoundedRectangle(cornerRadius: 10))
            } else {
                body.foregroundStyle(message.role == .assistant ? .primary : .secondary)
            }
        case .plan(let markdown, let status):
            Text(status).font(.caption).foregroundStyle(.secondary)
            MarkdownView(text: markdown, highlights: highlights).equatable()
        case .work(let run):
            DisclosureGroup(isExpanded: $expandedWorkRuns[contains: run.id]) {
                VStack(alignment: .leading, spacing: 8) {
                    ForEach(Array(run.thoughts.enumerated()), id: \.offset) { index, thought in
                        plain(thought, .thought(index)).italic().textSelection(.enabled).id("t\(run.id).\(index)")
                    }
                    ForEach(run.steps) { step in
                        let key = "s\(step.id)"
                        DisclosureGroup(isExpanded: $expandedSteps[contains: step.id]) {
                            VStack(alignment: .leading, spacing: 4) {
                                if !step.inputJSON.isEmpty { Text("input"); plain(step.inputJSON, .step(step.id, .input)) }
                                if !step.outputJSON.isEmpty { Text("output"); plain(step.outputJSON, .step(step.id, .output)) }
                            }.textSelection(.enabled)
                        } label: {
                            plain(step.displayLabel, .step(step.id, .label)).lineLimit(highlights.isEmpty ? 1 : nil)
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
        case .receipt(let text): plain(text).lineLimit(highlights.isEmpty ? 1 : nil).font(.caption).foregroundStyle(.secondary)
        case .error(let text): plain(text).foregroundStyle(.red).textSelection(.enabled)
        case .exit(let exit):
            plain(exit.displayLabel).font(.caption).foregroundStyle(exit.ok ? Color.secondary : .red)
        case .turnFooter: EmptyView()
        }
    }
}

private struct MarkdownView: View, Equatable {
    let text: String
    let highlights: [SearchSegment: AttributedString]
    var body: some View {
        VStack(alignment: .leading, spacing: 8) {
            ForEach(Array(parseMarkdownBlocks(text).enumerated()), id: \.offset) { index, block in
                let label = Text(highlights[.block(index)] ?? block.rendered)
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
    let followTail: () -> Void
    var body: some View {
        VStack(alignment: .leading, spacing: 6) {
            ForEach(store.orderedPartials, id: \.role) { partial in
                if partial.role == .thought { Text(verbatim: partial.text).italic().lineLimit(1).foregroundStyle(.secondary) }
                else { Text(verbatim: partial.text).textSelection(.enabled) }
            }
            if store.sessions[sessionID]?.phase == .working, let turn = store.openTurn {
                let start = turn.tsUnixMs / 1000
                TimelineView(.periodic(from: Date(timeIntervalSince1970: Double(start)), by: 1)) { tick in
                    Text("working · \(formatElapsed(seconds: Int(tick.date.timeIntervalSince1970) - Int(start)))")
                        .font(.caption.monospacedDigit()).foregroundStyle(.secondary)
                }
            }
        }.onChange(of: store.selectedPartials) { if !store.selectedPartials.isEmpty { followTail() } }
    }
}

struct InspectorPlaceholderView: View {
    let model: AppModel
    var body: some View {
        if let store = model.store, let id = store.selectedSessionID, let session = store.sessions[id] {
            Form {
                LabeledContent("host", value: session.hostID)
                LabeledContent("cwd", value: shortPath(session.cwd)).help(session.cwd)
                if let parent = store.sessions[session.parentID] {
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
