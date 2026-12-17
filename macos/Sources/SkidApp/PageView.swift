import SkidCore
import SwiftUI

private func inline(_ source: String) -> AttributedString {
    (try? AttributedString(markdown: source, options: .init(interpretedSyntax: .inlineOnlyPreservingWhitespace)))
        ?? AttributedString(source)
}

private struct TranscriptFind {
    struct Target: Equatable {
        let item: Int64
        let key: String
        let range: NSRange
    }
    let query: String
    let matches: [PageSearchHit]
    let addresses: [(item: Int64, key: String)]
    let matchedRunIDs: Set<Int64>
    let matchedClampIDs: Set<String>
    let markdown: [String: AttributedString]
    let ranges: [String: [NSRange]]
    var active = 0

    var count: Int { matches.count }
    var current: Target? {
        guard !matches.isEmpty else { return nil }
        let hit = matches[active % matches.count]
        let address = addresses[hit.inputIndex]
        return Target(item: address.item, key: address.key, range: hit.range)
    }

    init(_ query: String, in index: TranscriptIndex) {
        self.query = query
        addresses = index.addresses
        markdown = index.markdown
        let result = findPageMatches(in: index.inputs, query: query)
        matches = result.matches
        matchedRunIDs = result.matchedRunIDs
        matchedClampIDs = result.matchedClampIDs
        var grouped: [String: [NSRange]] = [:]
        for hit in result.matches { grouped[index.addresses[hit.inputIndex].key, default: []].append(hit.range) }
        ranges = grouped
    }
}

struct TranscriptIndex {
    let feed: FeedProjection
    fileprivate var inputs: [PageSearchInput] = []
    fileprivate var addresses: [(item: Int64, key: String)] = []
    fileprivate var markdown: [String: AttributedString] = [:]
    private var found: TranscriptFind?

    fileprivate mutating func find(_ query: String, active: Int) -> TranscriptFind? {
        if found?.query != query { found = TranscriptFind(query, in: self) }
        found?.active = active
        return found
    }

    init(_ feed: FeedProjection) {
        self.feed = feed
        for item in feed.items {
            let id = String(item.id)
            func add(_ key: String, _ input: PageSearchInput) {
                addresses.append((item.id, key))
                inputs.append(input)
            }
            func prose(_ key: String, _ source: String) {
                let value = inline(source)
                markdown[key] = value
                add(key, .prose(String(value.characters)))
            }
            for (i, block) in item.blocks.enumerated() {
                let key = "\(id).\(i)"
                switch block {
                case .code(_, let text, _): add(key, .prose(text, clampID: key))
                case .table(let table):
                    for (c, column) in table.columns.enumerated() { prose("\(key).h.\(c)", column.header) }
                    for (r, row) in table.rows.enumerated() {
                        for (c, cell) in row.enumerated() { prose("\(key).\(r).\(c)", cell) }
                    }
                case .heading(let s), .leadIn(let s), .paragraph(let s), .listItem(_, _, let s), .quote(let s): prose(key, s)
                }
            }
            switch item.content {
            case .work(let run):
                for entry in run.entries {
                    switch entry {
                    case .thought(let seq, let text): add("thought\(seq)", .work(text, runID: run.id))
                    case .step(let step):
                        add("tool\(step.id)", .work(step.toolName, runID: run.id))
                        add("arg\(step.id)", .work(step.summary, runID: run.id))
                    }
                }
            case .message(let message):
                if item.blocks.isEmpty { add(id, .prose(message.text, clampID: id)) }
                for (i, file) in message.attachments.enumerated() { add("\(id).file\(i)", .prose(file.filename)) }
            case .childReport(let ref): add(id, .prose(ref.displayLabel))
            case .receipt(let receipt): add(id, .prose(receipt.label))
            case .error(let text): add(id, .prose(text))
            case .exit(let exit, _): add(id, .prose(exit.reason))
            case .plan, .turnFooter: break
            }
        }
    }
}

extension AppModel {
    fileprivate var transcriptFind: TranscriptFind? {
        guard !showDiff, case .find(let query, let index) = overlay, !query.isEmpty, let store else { return nil }
        let feed = store.feed
        if transcriptIndex?.feed !== feed { transcriptIndex = TranscriptIndex(feed) }
        return transcriptIndex?.find(query, active: index)
    }

    var findCount: Int {
        guard case .find(let query, _) = overlay, !query.isEmpty else { return 0 }
        if case .loaded(let patch) = activeDiff.openFile?.load { return patch.findMatches(query: query).count }
        return transcriptFind?.count ?? 0
    }
}

private struct CurrentMatch: TextAttribute {}

private struct MatchOutline: TextRenderer {
    let ink: Color
    func draw(layout: Text.Layout, in context: inout GraphicsContext) {
        for line in layout {
            var rect = CGRect.null
            for run in line {
                if run[CurrentMatch.self] != nil { rect = rect.union(run.typographicBounds.rect) }
                context.draw(run)
            }
            if !rect.isNull { context.stroke(Path(rect.insetBy(dx: -0.5, dy: -0.5)), with: .color(ink), lineWidth: 1) }
        }
    }
}

private extension FeedItem {
    var isUser: Bool {
        if case .message(let m) = content { m.role == .user } else { false }
    }
    var liveWork: WorkRun? {
        if case .work(let run) = content, run.isLive { run } else { nil }
    }
}

private extension Receipt {
    var label: String { [status, toolName, summary].filter { !$0.isEmpty }.joined(separator: " · ") }
}

struct PreviewPageView: View {
    let sessionID: String
    let store: SkidStore
    let layout: PageShellLayout
    @Environment(AppModel.self) private var model
    @ViewState private var previewFeed: FeedProjection?

    var body: some View {
        GeometryReader { viewport in
            if let previewFeed {
                ScrollView {
                    Transcript(items: previewFeed.items, session: store.sessions[sessionID], layout: layout,
                               store: nil, divider: nil, find: nil, workRunExpanded: .constant([:]),
                               expandedClamps: .constant([]), proxy: nil)
                        .frame(minHeight: viewport.size.height, alignment: .bottom)
                }.defaultScrollAnchor(.bottom)
            }
        }.task {
            do {
                let page = try await store.client.getEvents(.with {
                    $0.sessionID = sessionID
                    $0.beforeSeq = .max
                })
                previewFeed = buildFeed(orderedEvents: page.events)
            } catch {
                if !Task.isCancelled { model.statusNotice = error.localizedDescription }
            }
        }
    }
}

struct PageView: View {
    let store: SkidStore
    let layout: PageShellLayout
    let proxy: ScrollViewProxy
    @Environment(AppModel.self) private var model
    @Environment(\.pageTheme) private var t
    @ViewState private var workRunExpanded: [Int64: Bool] = [:]
    @ViewState private var expandedClamps: Set<String> = []
    @ViewState private var isNearBottom = true

    @ViewState private var scrolledToDivider = false

    private var searching: Bool { if case .find = model.overlay { true } else { false } }
    private var pendingDivider: Bool { !scrolledToDivider && store.unreadDividerIndex != nil }
    private var readKey: MarkReadKey {
        store.markReadKey(isTranscriptVisible: model.isTranscriptVisible, isNearBottom: isNearBottom,
                          pendingScrollToDivider: pendingDivider)
    }

    private struct Tail: Equatable {
        let height, viewport, visibleBottom: CGFloat
        let isNearBottom, paused, pendingDivider: Bool

        init(height: CGFloat, viewport: CGFloat, visibleBottom: CGFloat, paused: Bool, pendingDivider: Bool) {
            self.height = height
            self.viewport = viewport
            self.visibleBottom = visibleBottom
            isNearBottom = height - visibleBottom <= 24
            self.paused = paused
            self.pendingDivider = pendingDivider
        }
    }

    private func jump() { proxy.scrollTo("tail", anchor: .bottom) }

    var body: some View {
        let divider = store.unreadDividerIndex
        let find = model.transcriptFind
        let paused = !model.isTranscriptVisible || searching
        let pending = !scrolledToDivider && divider != nil
        let key = readKey
        GeometryReader { viewport in
            ScrollView {
                Transcript(items: store.feed.items, session: model.selectedSession, layout: layout,
                           store: store, divider: divider, find: find, workRunExpanded: $workRunExpanded,
                           expandedClamps: $expandedClamps, proxy: proxy)
                    .frame(minHeight: viewport.size.height, alignment: .bottom)
            }
            .defaultScrollAnchor(.bottom, for: .initialOffset)
            .defaultScrollAnchor(.top, for: .sizeChanges)
            .onScrollGeometryChange(for: Tail.self) { g in
                Tail(height: g.contentSize.height, viewport: g.containerSize.height,
                     visibleBottom: g.visibleRect.maxY, paused: paused, pendingDivider: pending)
            } action: { old, new in
                if !new.paused && new.pendingDivider {
                    isNearBottom = new.height <= new.viewport
                    if !isNearBottom { proxy.scrollTo("unread-divider", anchor: UnitPoint(x: 0.5, y: 1 / 3)) }
                    scrolledToDivider = true
                } else if !new.paused && !old.paused && old.isNearBottom && (new.height > old.height || new.viewport < old.viewport) {
                    jump()
                } else if !(old.pendingDivider && !new.pendingDivider && new.height > new.viewport && new.visibleBottom == old.visibleBottom) {
                    isNearBottom = new.isNearBottom
                }
            }
            .onChange(of: find?.current) { _, target in
                if let target { proxy.scrollTo(target.item, anchor: .center) }
            }
            .onReceive(NotificationCenter.default.publisher(for: .jumpToTail)) { _ in
                if !paused { jump() }
            }
            .task(id: key) { if key.eligible { await markRead(key) } }
            .overlay(alignment: .bottomTrailing) {
                if !isNearBottom {
                    let count = store.unreadBelowCount
                    if count > 0 {
                        MouseDownControl(ground: t.tint, action: { _ in jump() }) {
                            HStack(spacing: 8) {
                                Text("↓ \(count) new").type(12, 16)
                                Text("⌘↓").type(11, 14).foregroundStyle(t.mid)
                            }.padding(.leading, 10).padding(.trailing, 14).frame(height: 24)
                        }.background(t.paper)
                            .padding(.trailing, layout.freeW - layout.blockW - layout.blockX + layout.L)
                    }
                }
            }
        }
    }

    private func markRead(_ key: MarkReadKey) async {
        var delay = Duration.milliseconds(500)
        while !Task.isCancelled, readKey == key, let id = store.selectedSessionID, let tail = store.selectedEvents.last?.seq {
            do {
                _ = try await store.client.markRead(.with { $0.sessionID = id; $0.throughSeq = tail })
                return
            } catch SkidError.refusal { return }
            catch {
                try? await Task.sleep(for: delay)
                delay = min(delay * 2, .seconds(5))
            }
        }
    }
}

private struct Transcript: View {
    let items: [FeedItem]
    let session: Skid_V1_Session?
    let layout: PageShellLayout
    let store: SkidStore?
    let divider: Int?
    let find: TranscriptFind?
    @Binding var workRunExpanded: [Int64: Bool]
    @Binding var expandedClamps: Set<String>
    let proxy: ScrollViewProxy?
    @Environment(\.pageTheme) private var t
    @Environment(AppModel.self) private var model


    var body: some View {
        LazyVStack(alignment: .leading, spacing: 0) {
            rows(0..<(divider ?? items.endIndex))
            if let divider {
                HStack(spacing: 10) {
                    Text("new since you were here").type(12, 16).fixedSize()
                    t.faint.frame(height: 1)
                }.foregroundStyle(t.mid).padding(.horizontal, 14)
                    .id("unread-divider").padding(.top, gap(before: divider))
                rows(divider..<items.endIndex)
            }
            if let store {
                LiveTailView(store: store, last: items.last, workRunExpanded: $workRunExpanded)
                Color.clear.frame(height: 12).id("tail")
            } else { Color.clear.frame(height: 12) }
        }
        .frame(width: layout.blockW, alignment: .leading)
        .padding(.leading, layout.blockX - layout.L)
        .frame(width: layout.freeW, alignment: .leading)
        .foregroundStyle(t.ink).tint(t.ink)
    }

    private func gap(before index: Int) -> CGFloat {
        index == 0 ? 0 : items[index].isUser || items[index - 1].isUser ? 20 : 12
    }

    private func rows(_ range: Range<Int>) -> some View {
        ForEach(Array(items[range].enumerated()), id: \.element.id) { offset, item in
            let index = range.lowerBound + offset
            VStack(alignment: .leading, spacing: 12) { row(item) }
                .frame(maxWidth: .infinity, alignment: .leading)
                .padding(.top, index == divider ? 12 : gap(before: index))
        }
    }

    private func marked(_ value: AttributedString, _ key: String) -> Text {
        guard let ranges = find?.ranges[key] else { return Text(value) }
        let active = find?.current
        var styled = value
        for range in ranges {
            if let hit = Range(range, in: styled) { styled[hit].backgroundColor = t.tint }
        }
        guard let active, active.key == key, let hit = Range(active.range, in: styled) else { return Text(styled) }
        styled[hit].backgroundColor = t.tint2
        let current = Text(AttributedString(styled[hit])).customAttribute(CurrentMatch())
        return Text("\(Text(AttributedString(styled[..<hit.lowerBound])))\(current)\(Text(AttributedString(styled[hit.upperBound...])))")
    }

    @ViewBuilder private func text(_ value: AttributedString, _ key: String, horizontal: ScrollViewProxy? = nil) -> some View {
        let label = marked(value, key)
        if let active = find?.current, active.key == key {
            label.textRenderer(MatchOutline(ink: t.ink))
                .overlayPreferenceValue(Text.LayoutKey.self) { layouts in
                    if let layout = layouts.first,
                       let line = layout.layout.first(where: { $0.contains { $0[CurrentMatch.self] != nil } }) {
                        let bounds = line.filter { $0[CurrentMatch.self] != nil }
                            .reduce(CGRect.null) { $0.union($1.typographicBounds.rect) }
                        GeometryReader { geo in
                            let origin = geo[layout.origin]
                            VStack(spacing: 0) {
                                Color.clear.frame(width: max(1, bounds.width), height: 1)
                                    .id(active.key)
                                    .onGeometryChange(for: TranscriptFind.Target.self) { _ in active } action: { _ in
                                        proxy?.scrollTo(active.key, anchor: .center)
                                        horizontal?.scrollTo(active.key, anchor: .center)
                                    }
                            }
                            .padding(.top, origin.y + bounds.midY)
                            .padding(.leading, origin.x + bounds.minX)
                        }.allowsHitTesting(false)
                    }
                }
        } else { label }
    }

    @ViewBuilder private func row(_ item: FeedItem) -> some View {
        let key = String(item.id)
        switch item.content {
        case .message(let message) where item.isUser:
            let inset: CGFloat = layout.blockW < 600 ? 48 : 96
            VStack(alignment: .leading, spacing: 6) {
                if !message.text.isEmpty {
                    let source = AttributedString(message.text)
                    let expanded = expanded(key)
                    text(source, key).type(14, 22, 550).textSelection(.enabled)
                        .lineLimit(expanded ? nil : 6)
                    if overSixLines(message.text, width: layout.blockW - 28 - inset) {
                        more(key, "show \(message.text.split(whereSeparator: \.isWhitespace).count) words")
                    }
                }
                attachments(message, key)
            }
            .frame(maxWidth: .infinity, alignment: .leading).padding(.horizontal, 14).padding(.vertical, 10)
            .background(t.tint2).border(t.ink, width: t.bw).padding(.leading, inset)
        case .message(let message):
            if item.blocks.isEmpty {
                text(AttributedString(message.text), key).type(14, 22).padding(.horizontal, 14).textSelection(.enabled)
            } else { markdown(item) }
            attachments(message, key).padding(.horizontal, 14)
        case .plan(_, let status):
            Text(status).type(12, 16).foregroundStyle(t.mid).padding(.horizontal, 14)
            markdown(item)
        case .work(let run):
            let tail = item.id == items.last?.id
            let waiting = run.entries.contains { entry in
                if case .step(let step) = entry { step.isWaiting(in: session?.pendingInteractions ?? []) } else { false }
            }
            let count = run.stepCount
            let counts = run.toolCounts.map { "\($0.name) \($0.count)" }
            let summary = count == 0 ? "thinking" : (["\(count) \(count == 1 ? "step" : "steps")"] + counts).joined(separator: " · ")
            let status = waiting ? "waiting for you" : run.isLive ? "running" : run.isStopped ? "stopped" : formatElapsed(seconds: run.elapsedSeconds!)
            let open = find?.matchedRunIDs.contains(run.id) == true || (workRunExpanded[run.id] ?? (waiting || run.isLive))
            WorkBand(summary: summary, status: status, failed: run.failedCount, open: open,
                     toggle: { workRunExpanded[run.id] = !open }) {
                ForEach(run.entries) { entry in
                    ledger(entry)
                }
                if tail, run.isLive, let store { LiveThought(store: store) }
            }
        case .childReport(let ref):
            let label = text(AttributedString(ref.displayLabel), key).type(13, 18)
            if model.store?.sessions[ref.sessionID] != nil {
                MouseDownControl(ground: t.tint, action: { _ in model.selectSession(ref.sessionID) }) {
                    label.padding(.horizontal, 6).padding(.vertical, 2)
                }.padding(.leading, 8)
            } else { label.foregroundStyle(t.mid).padding(.horizontal, 14) }
        case .receipt(let receipt):
            text(receiptLabel(receipt), key).type(12, 16).foregroundStyle(t.mid).lineLimit(find?.ranges[key] == nil ? 1 : nil)
                .padding(.horizontal, 14).textSelection(.enabled)
        case .error(let message):
            text(errorLabel(message), key).type(14, 22).foregroundStyle(t.bad).textSelection(.enabled)
                .padding(.horizontal, 14)
                .overlay(alignment: .topLeading) {
                    Text("!").type(10, 10, 700).frame(width: 12, height: 12)
                        .border(t.bad, width: 1).foregroundStyle(t.bad).offset(x: -2, y: 5)
                }
        case .exit(let exit, let atMs):
            let last = items.last?.id == item.id
            let failed = last && session?.phase == .failed
            let date = Date(timeIntervalSince1970: Double(atMs) / 1000)
            let time = Calendar.current.dateComponents([.hour, .minute], from: date)
            HStack(spacing: 10) {
                if failed { BadTag("failed") }
                HStack(spacing: 0) {
                    Text(verbatim: (failed ? "" : "ended ") + String(format: "%02d:%02d", time.hour!, time.minute!)).fixedSize()
                    if !exit.reason.isEmpty {
                        Text(" · ")
                        text(AttributedString(exit.reason), key)
                    }
                }.type(12, 16).lineLimit(find?.ranges[key] == nil ? 1 : nil)
                t.faint.frame(height: 1)
                if last, let session, session.isTerminal, isWakeCandidate(session, hosts: model.store?.hosts ?? [:]) {
                    Text("send a message to wake it").type(12, 16).fixedSize()
                }
            }.foregroundStyle(t.mid).padding(.horizontal, 14)
        case .turnFooter:
            if let seconds = item.elapsedSeconds {
                elapsed(seconds).frame(maxWidth: .infinity, alignment: .trailing).padding(.horizontal, 14)
            }
        }
    }

    private func receiptLabel(_ receipt: Receipt) -> AttributedString {
        var label = AttributedString(receipt.label)
        if !receipt.toolName.isEmpty, !receipt.summary.isEmpty {
            let end = label.endIndex
            label[label.characters.index(end, offsetBy: -receipt.summary.count)...].font = TypeStyle(12, 16, mono: true).swift
        }
        return label
    }

    private func errorLabel(_ message: String) -> AttributedString {
        var label = AttributedString(message)
        if let newline = label.characters.firstIndex(where: \.isNewline) {
            label[newline...].font = TypeStyle(12, 18, mono: true).swift
            label[newline...].foregroundColor = t.mid
        }
        return label
    }

    private func elapsed(_ seconds: Int) -> some View {
        Text(formatElapsed(seconds: seconds)).type(12, 16).foregroundStyle(t.mid).fixedSize()
    }

    private func overSixLines(_ text: String, width: CGFloat) -> Bool {
        let value = NSAttributedString(string: text, attributes: [.font: TypeStyle(14, 22, 550).font])
        let path = CGPath(rect: CGRect(x: 0, y: 0, width: width, height: 8 * 22), transform: nil)
        let frame = CTFramesetterCreateFrame(CTFramesetterCreateWithAttributedString(value), CFRange(), path, nil)
        return CFArrayGetCount(CTFrameGetLines(frame)) > 6
    }

    @ViewBuilder private func attachments(_ message: Skid_V1_MessageEvent, _ key: String) -> some View {
        if !message.attachments.isEmpty {
            ScrollView(.horizontal) {
                HStack(spacing: 6) {
                    ForEach(message.attachments.indices, id: \.self) { i in
                        let file = message.attachments[i]
                        HStack(spacing: 6) {
                            text(AttributedString(file.filename), "\(key).file\(i)").type(12, 16, 550)
                            Text(file.sizeBytes.formatted(.byteCount(style: .file)).lowercased()).type(12, 16).foregroundStyle(t.mid)
                        }.padding(.horizontal, 8).frame(height: 22).background(t.paper)
                    }
                }
            }.scrollIndicators(.hidden).frame(height: 22)
        }
    }

    private func expanded(_ key: String) -> Bool {
        find?.matchedClampIDs.contains(key) == true || expandedClamps.contains(key)
    }

    private func more(_ key: String, _ title: String) -> some View {
        MouseDownControl(action: { _ in
            if !expandedClamps.insert(key).inserted { expandedClamps.remove(key) }
        }) {
            Text(expanded(key) ? "show less" : title).type(12, 16).foregroundStyle(t.mid)
        }.frame(maxWidth: .infinity, alignment: .trailing)
    }

    private func ledger(_ entry: WorkEntry) -> some View {
        HStack(spacing: 0) {
            switch entry {
            case .thought(let seq, let thought):
                Text("thought").type(13, 20).frame(width: 56, alignment: .leading)
                text(AttributedString(thought), "thought\(seq)").type(13, 20)
                    .lineLimit(find?.ranges["thought\(seq)"] == nil ? 1 : nil).textSelection(.enabled)
            case .step(let step):
                text(AttributedString(step.toolName.isEmpty ? "tool" : step.toolName), "tool\(step.id)")
                    .type(13, 20, 550).lineLimit(find?.ranges["tool\(step.id)"] == nil ? 1 : nil)
                    .frame(width: 56, alignment: .leading).foregroundStyle(t.ink)
                text(AttributedString(step.summary), "arg\(step.id)").type(12.5, 20, mono: true)
                    .lineLimit(find?.ranges["arg\(step.id)"] == nil ? 1 : nil).textSelection(.enabled)
                    .foregroundStyle(t.ink).frame(maxWidth: .infinity, alignment: .leading)
                HStack(spacing: 6) {
                    switch step.state {
                    case .running where step.isWaiting(in: session?.pendingInteractions ?? []): Text("allow?").type(12, 16)
                    case .running: UnderscoreMark().padding(.top, 12)
                    case .completed:
                        Glyph(.tick).foregroundStyle(t.ink)
                        if let seconds = step.elapsedSeconds { elapsed(seconds) }
                    case .failed: BadTag("failed")
                    case .stopped: Text("– stopped").type(12, 16)
                    }
                }.fixedSize().padding(.leading, 12)
            }
        }.foregroundStyle(t.mid).frame(minHeight: 24)
    }

    private func sessionID(_ url: URL) -> String? {
        let id = url.lastPathComponent
        return (url.scheme == "skid" || url.scheme == nil) && model.store?.sessions[id] != nil ? id : nil
    }

    private func prose(_ source: String, _ key: String, size: CGFloat = 14, weight: Int = 400) -> some View {
        var value = find?.markdown[key] ?? inline(source)
        for run in value.runs {
            let intent = run.inlinePresentationIntent ?? []
            let range = run.range
            value[range].inlinePresentationIntent = nil
            let code = intent.contains(.code)
            let bold = intent.contains(.stronglyEmphasized) ? 700 : weight
            value[range].font = code ? TypeStyle(12.5, 16, mono: true).swift :
                TypeStyle(size, size, bold, italic: intent.contains(.emphasized)).swift
            if code { value[range].backgroundColor = t.tint }
            if let url = run.link {
                if sessionID(url) != nil { value[range].backgroundColor = t.tint }
                else { value[range].underlineStyle = .single }
            }
        }
        return text(value, key).environment(\.openURL, OpenURLAction { url in
            if let id = sessionID(url) {
                model.selectSession(id)
                return .handled
            }
            return .systemAction
        })
    }

    private func markdown(_ item: FeedItem) -> some View {
        VStack(alignment: .leading, spacing: 0) {
            ForEach(item.blocks.indices, id: \.self) { i in
                let block = item.blocks[i]
                let key = "\(item.id).\(i)"
                let elapsed = i == item.blocks.count - 1 ? item.elapsedSeconds : nil
                HStack(alignment: .lastTextBaseline, spacing: 16) {
                    blockView(block, key)
                        .frame(maxWidth: .infinity, alignment: .leading)
                    if let elapsed, !block.grounded { self.elapsed(elapsed).padding(.trailing, 14) }
                }
                .padding(.top, i == 0 ? 0 : block.gap(after: item.blocks[i - 1]))
                if let elapsed, block.grounded {
                    self.elapsed(elapsed).frame(maxWidth: .infinity, alignment: .trailing).padding(.trailing, 14)
                }
            }
        }.textSelection(.enabled)
    }

    @ViewBuilder private func blockView(_ block: PageBlock, _ key: String) -> some View {
        switch block {
        case .heading(let title):
            prose(title, key, size: 16, weight: 700).type(16, 24, 700).padding(.horizontal, 14)
        case .leadIn(let title):
            prose(title, key, weight: 700).type(14, 22, 700).padding(.horizontal, 14)
        case .paragraph(let body):
            prose(body, key).type(14, 22).padding(.horizontal, 14)
        case .quote(let body):
            prose(body, key).type(14, 22).frame(maxWidth: .infinity, alignment: .leading)
                .padding(.horizontal, 14).padding(.vertical, 10).background(t.tint)
        case .listItem(let depth, let marker, let body):
            HStack(alignment: .firstTextBaseline, spacing: 0) {
                if marker != "–" { Text(marker).type(14, 22).frame(width: 22, alignment: .leading) }
                prose(body, key).type(14, 22)
                    .overlay(alignment: .topLeading) {
                        if marker == "–" { Text("–").type(14, 22).foregroundStyle(t.mid).offset(x: -13) }
                    }
            }.padding(.leading, CGFloat(depth) * 18).padding(.horizontal, 14)
        case .code(let language, let body, _):
            VStack(alignment: .leading, spacing: 0) {
                let clamped = block.hiddenLineCount > 0 && !expanded(key)
                let code = clamped ? body.split(separator: "\n", maxSplits: 16, omittingEmptySubsequences: false)
                    .prefix(16).joined(separator: "\n") : body
                ScrollViewReader { horizontal in
                    ScrollView(.horizontal) {
                        text(AttributedString(code), key, horizontal: horizontal).type(12.5, 20, mono: true).fixedSize()
                    }.scrollIndicators(.hidden)
                }
                if block.hiddenLineCount > 0 { more(key, "show \(block.hiddenLineCount) more lines") }
            }
            .padding(.vertical, 10).padding(.horizontal, 14).background(t.tint)
            .overlay(alignment: .topTrailing) {
                if !language.isEmpty {
                    Text(language).type(11, 14).foregroundStyle(t.mid).padding(.trailing, 14).padding(.top, 8)
                }
            }
        case .table(let table):
            tableView(table, key).padding(.horizontal, 14)
        }
    }

    private func tableView(_ table: MarkdownTable, _ key: String) -> some View {
        let width = layout.blockW - 28
        var maxLen = table.columns.map(\.header.count)
        for cells in table.rows {
            for c in cells.indices where c < maxLen.count { maxLen[c] = max(maxLen[c], cells[c].count) }
        }
        let weights = maxLen.map { CGFloat(max(6, min(32, $0))) }
        let total = max(1, weights.reduce(0, +))
        return VStack(spacing: 0) {
            ForEach(-1..<table.rows.count, id: \.self) { row in
                let header = row == -1
                let count = header ? table.columns.count : min(table.rows[row].count, table.columns.count)
                HStack(alignment: header ? .bottom : .top, spacing: 0) {
                    ForEach(0..<count, id: \.self) { c in
                        let column = table.columns[c]
                        let cellWidth = width * weights[c] / total
                        let alignment: TextAlignment = switch column.alignment {
                        case .left: .leading
                        case .center: .center
                        case .right: .trailing
                        }
                        let cell = header ? column.header : table.rows[row][c]
                        let address = header ? "\(key).h.\(c)" : "\(key).\(row).\(c)"
                        prose(cell, address, size: header ? 12 : 13).type(header ? 12 : 13, header ? 16 : 20)
                            .foregroundStyle(header ? t.mid : t.ink)
                            .multilineTextAlignment(alignment)
                            .padding(.trailing, min(16, cellWidth / 3))
                            .frame(width: cellWidth, alignment: alignment == .leading ? .leading : alignment == .trailing ? .trailing : .center)
                    }
                    if count < table.columns.count { Spacer(minLength: 0) }
                }
                .padding(.top, header ? 0 : 5).padding(.bottom, 5)
                Rectangle().fill(header ? t.ink : t.faint).frame(height: header ? t.bw : 1)
            }
        }.frame(width: width)
    }
}

private extension PageBlock {
    var grounded: Bool {
        switch self {
        case .table, .quote, .code: true
        default: false
        }
    }

    func gap(after other: PageBlock) -> CGFloat {
        switch (other, self) {
        case (.leadIn, _), (.listItem, .listItem): 0
        case (.code, _), (.quote, _), (.table, _), (_, .code), (_, .quote), (_, .table): 12
        default: 8
        }
    }
}

private struct WorkBand<Ledger: View>: View {
    let summary, status: String
    let failed: Int
    let open: Bool
    let toggle: () -> Void
    @ViewBuilder let ledger: () -> Ledger
    @Environment(\.pageTheme) private var t

    var body: some View {
        VStack(spacing: 0) {
            MouseDownControl(ground: t.tint, action: { _ in toggle() }) {
                HStack(spacing: 6) {
                    Text(summary).type(12, 16, pnum: true)
                    if failed > 0 && !open { BadTag("\(failed) failed") }
                    Spacer(minLength: 10)
                    Text("\(status) · \(open ? "hide" : "show")").type(12, 16).fixedSize()
                }.lineLimit(1).foregroundStyle(t.mid).padding(.horizontal, 14).frame(height: 28)
            }
            if open {
                VStack(alignment: .leading, spacing: 0) { ledger() }
                    .frame(maxWidth: .infinity, alignment: .leading)
                    .padding(.horizontal, 14).padding(.bottom, 4).background(t.tint)
            }
        }
    }
}

private struct LiveThought: View {
    let store: SkidStore
    @Environment(\.pageTheme) private var t
    var body: some View {
        if let thought = store.selectedPartials[.thought] {
            HStack(spacing: 0) {
                Text("thought").type(13, 20).frame(width: 56, alignment: .leading)
                Text(verbatim: thought).type(13, 20).lineLimit(1).frame(maxWidth: .infinity, alignment: .leading)
                UnderscoreMark().padding(.leading, 12).padding(.top, 12)
            }.foregroundStyle(t.mid).frame(height: 24)
        }
    }
}

private struct LiveTailView: View {
    let store: SkidStore
    let last: FeedItem?
    @Binding var workRunExpanded: [Int64: Bool]

    var body: some View {
        let gap: CGFloat = last == nil ? 0 : last?.isUser == true ? 20 : 12
        let thinking = last?.liveWork == nil && store.selectedPartials[.thought] != nil
        if thinking {
            let key = -(last?.id ?? 0)
            let open = workRunExpanded[key] ?? true
            WorkBand(summary: "thinking", status: "running", failed: 0, open: open, toggle: { workRunExpanded[key] = !open }) {
                LiveThought(store: store)
            }.padding(.top, gap)
        }
        if let words = store.selectedPartials[.assistant] {
            let slot = Image(size: CGSize(width: 10, height: 2)) { _ in }
            Text("\(words)\(slot)").type(14, 22).textSelection(.enabled)
                .overlayPreferenceValue(Text.LayoutKey.self) { layouts in
                    if let anchor = layouts.first, let line = anchor.layout.last {
                        GeometryReader { geo in
                            UnderscoreMark().offset(x: geo[anchor.origin].x + line.typographicBounds.rect.maxX - 8,
                                                    y: geo[anchor.origin].y + line.origin.y)
                        }.allowsHitTesting(false)
                    }
                }
                .padding(.horizontal, 14).padding(.top, thinking ? 12 : gap)
        }
    }
}
