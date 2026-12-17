import Foundation
import Observation
@testable import SkidCore
import Testing

@MainActor private func waitUntil(_ condition: () -> Bool) async throws {
    let (changes, signal) = AsyncStream<Void>.makeStream(bufferingPolicy: .bufferingNewest(1))
    defer { signal.finish() }
    var iterator = changes.makeAsyncIterator()
    while !withObservationTracking(condition, onChange: { signal.yield(()) }) {
        guard await iterator.next() != nil else { throw CancellationError() }
    }
}

@MainActor private func offlineStore(onEvent: @escaping @MainActor (SkidStoreEvent) -> Void = { _ in }) -> SkidStore {
    SkidStore(client: SkidClient(baseURL: URL(fileURLWithPath: "/")), onEvent: onEvent)
}

private func row(_ id: String = "a", read: Int64 = 0, unread: Bool = false) -> Skid_V1_Session {
    .with { $0.sessionID = id; $0.phase = .idle; $0.readSeq = read; $0.unread = unread }
}

private func reply(_ seq: Int64, id: String = "a") -> Skid_V1_SessionEvent {
    .with { $0.sessionID = id; $0.seq = seq; $0.message.role = .assistant }
}

private let partialReply = Skid_V1_SessionEvent.with {
    $0.sessionID = "a"; $0.message.partial = true; $0.message.role = .assistant; $0.message.text = "partial"
}

@Test @MainActor func liveNarrationFollowsRootTurnsAcrossSessions() {
    let store = offlineStore()
    var b = row("b")
    b.phase = .working
    store.receive(.sessionUpsert(row()))
    store.receive(.sessionUpsert(b))
    store.selectSession("a")
    func say(_ seq: Int64, _ id: String, _ role: Skid_V1_MessageRole, _ text: String, scope: String = "") {
        store.receive(.event(.with {
            $0.seq = seq; $0.sessionID = id; $0.scopeID = scope; $0.message.role = role; $0.message.text = text
        }))
    }
    say(1, "a", .thought, "first")
    say(2, "b", .assistant, "elsewhere")
    #expect(store.liveNarration["a"] == LiveNarration(text: "first", isThought: true))
    #expect(store.liveNarration["b"] == LiveNarration(text: "elsewhere", isThought: false))
    say(3, "a", .assistant, "answer")
    say(4, "b", .thought, " new\nidea ")
    store.receive(.event(partialReply))
    say(5, "b", .user, "interrupt")
    say(6, "a", .thought, " \n\t")
    say(7, "a", .assistant, "child", scope: "native")
    say(8, "b", .thought, "child", scope: "native")
    b.phase = .awaitingInteraction
    store.receive(.sessionUpsert(b))
    b.phase = .working
    store.receive(.sessionUpsert(b))
    #expect(store.liveNarration == ["a": LiveNarration(text: "answer", isThought: false),
                                    "b": LiveNarration(text: " new\nidea ", isThought: true)])

    store.receive(.event(.with { $0.seq = 9; $0.sessionID = "b"; $0.turnID = "t"; $0.turnLifecycle.started = true }))
    #expect(store.liveNarration["b"] == nil && store.liveNarration["a"] != nil)
    say(10, "b", .thought, "current")
    store.receive(.event(.with { $0.seq = 11; $0.sessionID = "b"; $0.turnID = "old"; $0.turnLifecycle.started = false }))
    store.receive(.event(.with { $0.seq = 12; $0.sessionID = "b"; $0.scopeID = "s"; $0.turnLifecycle.started = true }))
    store.receive(.event(.with { $0.seq = 13; $0.sessionID = "b"; $0.turnID = "t"; $0.scopeID = "s"; $0.turnLifecycle.started = false }))
    #expect(store.liveNarration["b"]?.text == "current")
    store.receive(.event(.with { $0.seq = 14; $0.sessionID = "b"; $0.turnID = "t"; $0.turnLifecycle.started = false }))
    #expect(store.liveNarration["b"] == nil && store.liveNarration["a"] != nil)
    store.receive(.event(.with { $0.seq = 15; $0.sessionID = "a"; $0.sessionExited.ok = true }))
    #expect(store.liveNarration.isEmpty)
    store.selectSession(nil)
    say(16, "b", .assistant, "landed")
    store.receive(.event(.with { $0.seq = 17; $0.sessionID = "b"; $0.turnLifecycle.started = false }))
    #expect(store.liveNarration["b"]?.text == "landed")
    store.receive(.event(.with { $0.seq = 18; $0.sessionID = "b"; $0.turnLifecycle.started = true }))
    #expect(store.liveNarration.isEmpty)
    say(19, "b", .thought, "before reconnect")
    store.receive(.snapshot(.with { $0.sessions = [b]; $0.latestSeq = 19 }))
    #expect(store.liveNarration.isEmpty)
}

@Test @MainActor func liveUnreadRespectsScopeAndParent() {
    let store = offlineStore()
    var child = row("b", read: 1)
    child.parentID = "a"
    store.receive(.snapshot(.with { $0.sessions = [row(read: 1), child]; $0.latestSeq = 1 }))
    store.receive(.event(reply(2, id: "b")))
    #expect(store.sessions["b"]?.unread == false)
    store.receive(.event(.with { $0.sessionID = "b"; $0.seq = 3; $0.sessionExited.ok = true }))
    #expect(store.sessions["b"]?.unread == false)
    store.receive(.event(.with { $0.sessionID = "a"; $0.seq = 4; $0.scopeID = "s"; $0.message.role = .assistant }))
    #expect(store.sessions["a"]?.unread == false)

    store.receive(.event(.with { $0.sessionID = "b"; $0.seq = 5; $0.error.message = "failed" }))
    #expect(store.sessions["b"]?.unread == true)
    store.receive(.readUpdated(.with { $0.sessionID = "b"; $0.readSeq = 5 }))
    store.receive(.event(.with { $0.sessionID = "b"; $0.seq = 6; $0.interactionOpened.permission = .init() }))
    #expect(store.sessions["b"]?.unread == true)
    store.receive(.readUpdated(.with { $0.sessionID = "b"; $0.readSeq = 6 }))
    store.receive(.event(.with { $0.sessionID = "b"; $0.seq = 7; $0.sessionExited.ok = false }))
    #expect(store.sessions["b"]?.unread == true)
}

@Test @MainActor func remoteReadRemovesUnpinnedFailedRoot() {
    var changes: [String] = []
    let store = offlineStore { event in
        if case .sessionsChanged(let old?, false) = event { changes.append(old.sessionID) }
    }
    store.receive(.sessionUpsert(row()))
    store.receive(.sessionUpsert(.with { $0.sessionID = "b"; $0.phase = .failed; $0.unread = true }))
    store.selectSession("a")
    #expect(buildSessionList(sessions: store.sessions).liveIDs.contains("b"))
    store.receive(.readUpdated(.with { $0.sessionID = "b"; $0.readSeq = 11 }))
    #expect(changes == ["a"] && !buildSessionList(sessions: store.sessions).liveIDs.contains("b"))
    store.receive(.readUpdated(.with { $0.sessionID = "b"; $0.readSeq = 12 }))
    #expect(changes == ["a"])
}

@Test @MainActor func stateChangesAreSynchronousAfterMutation() {
    weak var observed: SkidStore?
    var changes: [String] = []
    let store = offlineStore { event in
        guard case .stateChanged(let partial) = event, let s = observed else { return }
        if partial { changes.append(s.selectedPartials[.assistant] ?? "") }
        else if let event = s.selectedEvents.last { changes.append(event.message.text) }
        else if let id = s.selectedSessionID { changes.append(id) }
        else if let quota = s.quotas.first { changes.append(quota.profileKey) }
        else if s.connection == .connected { changes.append("connected") }
    }
    observed = store
    store.receive(.snapshot(.with { $0.sessions = [row()] }))
    #expect(changes == ["connected"])
    store.receive(.quotaUpdated(.with { $0.profileKey = "quota" }))
    #expect(changes.last == "quota")
    store.selectSession("a")
    #expect(changes.last == "a")
    store.receive(.event(.with { $0.sessionID = "a"; $0.seq = 1; $0.message.text = "reply" }))
    #expect(changes.last == "reply")
    store.receive(.event(partialReply))
    #expect(changes == ["connected", "quota", "a", "reply", "partial"])
    store.selectSession(nil)
}

@Test @MainActor func streamAuthorityAndVisits() {
    let store = offlineStore()
    let a = "é", b = "e\u{301}"
    store.receive(.snapshot(.with { $0.sessions = [row(read: 2, unread: true), row("b")]; $0.latestSeq = 10 }))
    store.receive(.hostUpdated(.with { $0.hostID = a; $0.online = true }))
    store.receive(.hostUpdated(.with { $0.hostID = b }))
    #expect(store.hosts.count == 2 && store.hosts[RawUTF8(a)]?.online == true && store.hosts[RawUTF8(b)]?.online == false)
    for id in ["a", "b", "a", "a"] { store.selectSession(id) }
    #expect(store.visitID == 3 && store.visitUnreadAnchor == 2)
    store.receive(.event(.with { $0.sessionID = "b"; $0.seq = 11; $0.error.message = "failed" }))
    #expect(store.sessions["b"]?.unread == true && store.selectedEvents.isEmpty)
    store.receive(.event(.with { $0.sessionID = "a"; $0.seq = 12; $0.message.role = .assistant; $0.message.text = "reply" }))
    store.receive(.event(partialReply))
    #expect(store.streamSeq == 12 && !store.feed.rows.isEmpty && !store.selectedPartials.isEmpty)
    store.receive(.event(.with { $0.sessionID = "unknown"; $0.seq = 13; $0.message.role = .assistant }))
    #expect(store.streamSeq == 13 && store.sessions["unknown"] == nil)
    store.receive(.snapshot(.with { $0.sessions = [row("b")]; $0.latestSeq = 20 }))
    #expect(store.selectedSessionID == nil && store.visitID == 4 && store.streamSeq == 20)
    #expect(store.feed.rows.isEmpty && store.selectedEvents.isEmpty && store.selectedPartials.isEmpty)
    #expect(store.history == .incomplete && store.visitUnreadAnchor == nil)
}

@Test @MainActor func feedIgnoresReplayMetadataAndStaleTurnCompletion() {
    var notices: [SkidNotice.Kind] = []
    let store = offlineStore { if case .notice(let n) = $0 { notices.append(n.kind) } }
    store.receive(.sessionUpsert(row()))
    store.selectSession("a")
    let start = Skid_V1_SessionEvent.with {
        $0.sessionID = "a"; $0.seq = 1; $0.turnID = "é"; $0.turnLifecycle.started = true; $0.tsUnixMs = 1234
    }
    store.receive(.event(start))
    let projection = store.feed
    store.mergeSelectedEvents([start, .with { $0.sessionID = "a"; $0.seq = 2; $0.usageUpdated.contextUsed = 42 }])
    store.mergeSelectedEvents([start])
    #expect(store.feed === projection)
    store.receive(.event(.with { $0.sessionID = "a"; $0.seq = 3; $0.itemID = "X"; $0.toolCall.status = .inProgress }))
    store.receive(.event(partialReply))
    store.receive(.event(.with { $0.sessionID = "a"; $0.seq = 4; $0.turnID = "e\u{301}"; $0.turnLifecycle.started = false }))
    store.receive(.event(.with { $0.sessionID = "a"; $0.seq = 6; $0.turnLifecycle.started = false }))
    store.receive(.event(.with { $0.sessionID = "orphan"; $0.seq = 7; $0.turnLifecycle.started = false }))
    #expect(store.selectedSession?.activeTurnID.utf8.elementsEqual(start.turnID.utf8) == true && notices.isEmpty)
    #expect(store.selectedSession?.activeTurnStartedAtUnixMs == 1234 && store.selectedPartials[.assistant] == "partial")
    guard case .turn(let live) = store.feed.rows.first else { Issue.record(); return }
    #expect(live.end.isLive && live.openBeat?.deeds.count == 1)
    #expect(store.selectedSession?.unread == false && store.feed.attentionSeq == 0)
    store.receive(.event(.with { $0.sessionID = "a"; $0.seq = 8; $0.turnID = start.turnID; $0.turnLifecycle.started = false }))
    #expect(store.selectedSession?.activeTurnID == "" && store.selectedSession?.activeTurnStartedAtUnixMs == 0)
    #expect(store.selectedPartials.isEmpty && notices == [.turnCompleted])
    #expect(store.selectedSession?.unread == true && store.feed.attentionSeq == 8 && store.unreadBelowCount == 1)
}

@Test @MainActor func commentaryAndPartialsSurviveToolCompletion() {
    let store = offlineStore()
    store.receive(.sessionUpsert(row()))
    store.selectSession("a")
    store.receive(.event(.with { $0.sessionID = "a"; $0.seq = 1; $0.turnLifecycle.started = true }))
    store.receive(.event(.with { $0.sessionID = "a"; $0.seq = 2; $0.turnLifecycle.started = false }))
    store.receive(.event(.with { $0.sessionID = "a"; $0.seq = 3; $0.turnID = "t"; $0.turnLifecycle.started = true }))
    store.receive(.event(reply(4)))
    store.receive(.event(partialReply))
    store.receive(.event(.with { $0.sessionID = "a"; $0.seq = 5; $0.toolCall.status = .completed }))
    store.receive(.event(partialReply))
    #expect(store.selectedPartials[.assistant] == "partialpartial")
    store.receive(.event(reply(6)))
    #expect(store.selectedPartials.isEmpty && store.selectedSession?.unread == false && store.feed.attentionSeq == 0)
    store.receive(.event(.with { $0.sessionID = "a"; $0.seq = 7; $0.turnID = "t"; $0.turnLifecycle.started = false }))
    #expect(store.unreadBelowCount == 1 && store.feed.attentionSeq == 7 && store.feed.turns.last?.end.seq == 7)
}

@Test @MainActor func usageComesFromSessionAcrossWake() {
    let store = offlineStore()
    let ended = Skid_V1_Session.with {
        $0.sessionID = "a"; $0.phase = .ended; $0.incarnation = 3; $0.contextUsed = 42; $0.contextSize = 80
    }
    store.receive(.sessionUpsert(ended))
    store.selectSession("a")
    #expect(store.selectedSession?.contextUsed == 42)
    store.receive(.sessionUpsert(.with { $0.sessionID = "a"; $0.phase = .starting; $0.incarnation = 3 }))
    store.receive(.event(.with { $0.sessionID = "a"; $0.seq = 2; $0.usageUpdated.contextUsed = 42; $0.usageUpdated.contextSize = 80 }))
    #expect(store.selectedSession?.contextUsed == 0 && store.selectedSession?.contextSize == 0)
}

@Test @MainActor func splitReadAndMaximumWatermark() {
    let store = offlineStore()
    store.receive(.sessionUpsert(row()))
    store.selectSession("a")
    store.receive(.readUpdated(.with { $0.sessionID = "a"; $0.readSeq = 4; $0.unread = true }))
    store.receive(.event(.with { $0.sessionID = "a"; $0.seq = 4; $0.message.role = .assistant }))
    #expect(store.selectedSession?.unread == true && store.unreadBelowCount == 0)
    store.receive(.readUpdated(.with { $0.sessionID = "a"; $0.readSeq = 4 }))
    #expect(store.selectedSession?.unread == false)
    // Computing the exclusive history bound must not overflow. Deselect
    // synchronously so the new MainActor task never issues an RPC.
    store.receive(.snapshot(.with { $0.latestSeq = .max; $0.sessions = [row(read: 4)] }))
    #expect(store.streamSeq == .max)
    store.selectSession(nil)
}

@Test @MainActor func reentrantReconnectWithReadAheadOfWatermark() {
    weak var observed: SkidStore?
    let store = offlineStore { event in
        guard case .sessionsChanged(_, true) = event, let store = observed else { return }
        store.onTranscriptBecameVisible()
        #expect(store.visitUnreadAnchor == 9 && store.unreadDividerTarget == nil)
        store.selectSession("b")
    }
    observed = store
    store.receive(.sessionUpsert(row(read: 9)))
    store.selectSession("a")
    store.receive(.snapshot(.with {
        $0.latestSeq = 8; $0.sessions = [row(read: 9, unread: true), row("b", read: 5, unread: true)]
    }))
    #expect(store.selectedSessionID == "b" && store.visitUnreadAnchor == 5)
    store.selectSession(nil)
}

@Test(.enabled(if: factoryURL != nil), .timeLimit(.minutes(1)))
@MainActor func liveStore() async throws {
    let stack = try await LiveStack.make("stack?quota=1")
    let client = SkidClient(baseURL: stack.hub_url), id = stack.session_id
    let original = try await client.getEvents(.with { $0.sessionID = id }).events
    let last = try #require(original.last?.seq)
    let cursor = try #require(original.last { $0.message.role == .assistant }?.seq)
    _ = try await client.markRead(.with { $0.sessionID = id; $0.throughSeq = cursor })
    var notices: [SkidNotice] = []
    let store = SkidStore(client: client, pageSize: 2, reconnectDelay: .zero) {
        if case .notice(let n) = $0 { notices.append(n) }
    }
    let run = Task { await store.run() }
    defer { run.cancel() }
    try await waitUntil { store.connection == .connected && store.quotas.count == 3 }
    #expect(store.quotas.map(\.profileKey) == ["agy", "claude", "codex"])
    #expect(store.quotas.first?.hasRemainingPercent == true && store.quotas.first?.remainingPercent == 0)
    #expect(store.hosts[RawUTF8("host")]?.profiles.count == 3)
    try await post(stack.hub_url, "sign-out")
    try await waitUntil { store.hosts[RawUTF8("host")]?.profiles.contains { $0.key == "agy" && !$0.unavailableReason.isEmpty } == true }
    #expect(store.quotas.map(\.profileKey) == ["claude", "codex"])

    func tracePages(_ events: [Skid_V1_SessionEvent], after: Int64 = 0) async throws {
        var before = try #require(events.last?.seq) + 1
        for end in stride(from: events.count, to: 0, by: -2) {
            let body = try await post(stack.hub_url, "held")
            let q = try Skid_V1_GetEventsRequest(serializedBytes: body)
            #expect(q.sessionID == id && q.limit == 2 && q.beforeSeq == before && q.afterSeq == after)
            if after == 0 {
                #expect(store.visitUnreadAnchor == cursor && store.unreadDividerTarget == nil)
                if end == events.count {
                    try await rename("during backfill")
                    try await waitUntil { store.selectedEvents.last?.titleUpdated.title == "during backfill" }
                }
                #expect(store.selectedEvents.map(\.seq) == events[end...].map(\.seq) + [last + 1])
            }
            if end > 2 {
                before = events[end - 2].seq
                try await post(stack.hub_url, "hold-get-events")
            }
            try await post(stack.hub_url, "release-get-events")
        }
    }
    func rename(_ title: String) async throws {
        _ = try await client.renameSession(.with { $0.sessionID = id; $0.manualTitle = title })
    }
    try await post(stack.hub_url, "hold-get-events")
    store.selectSession(id)
    try await tracePages(original)
    try await waitUntil { store.history == .complete }
    #expect(store.selectedEvents.dropLast().elementsEqual(original))
    let divider = try #require(store.unreadDividerTarget)
    // The answer was read before its turn ended.
    let turn = try #require(store.feed.turns.last)
    #expect(divider == .answer(turnID: turn.id) && turn.answer?.id == cursor && turn.end.seq == last)
    #expect(store.unreadBelowCount == 1)
    #expect(notices.isEmpty)

    try await post(stack.hub_url, "drop")
    try await waitUntil { if case .reconnecting = store.connection { true } else { false } }
    for title in ["one", "two", "three"] { try await rename(title) }
    _ = try await client.closeSession(.with { $0.sessionID = id })
    let request = Skid_V1_GetEventsRequest.with { $0.sessionID = id }
    var history: [Skid_V1_SessionEvent]
    while true {
        history = try await client.getEvents(request).events
        if case .sessionExited = history.last?.payload { break }
        try await Task.sleep(for: .milliseconds(10))
    }
    try await post(stack.hub_url, "hold-get-events")
    try await post(stack.hub_url, "resume")
    try await tracePages(history.filter { $0.seq > last + 1 }, after: last + 1)
    try await waitUntil { store.history == .complete && store.connection == .connected }
    #expect(store.selectedEvents == history && store.selectedSession?.phase == .ended)
    #expect(store.visitUnreadAnchor == cursor && store.unreadDividerTarget == divider && notices.isEmpty)
}

@Test(.enabled(if: factoryURL != nil), .timeLimit(.minutes(1)))
@MainActor func streamingDockReadAndOlderPageRace() async throws {
    let stack = try await LiveStack.make()
    let client = SkidClient(baseURL: stack.hub_url)
    let id = try await client.startSession(.with {
        $0.hostID = "host"; $0.profileKey = "codex"; $0.cwd = stack.repo_dir
    }).session.sessionID
    weak var observed: SkidStore?
    var selected: String?, partials: [String] = [], notices: [SkidNotice.Kind] = []
    let store = SkidStore(client: client, pageSize: 2) { event in
        switch event {
        case .stateChanged(true): partials.append(observed?.selectedPartials[.assistant] ?? "")
        case .stateChanged(false):
            selected = observed?.selectedSessionID
            if selected == stack.session_id && observed?.history == .complete { observed?.selectSession(id) }
        case .notice(let n): notices.append(n.kind)
        default: break
        }
    }
    observed = store
    let run = Task { await store.run() }
    defer { run.cancel() }
    try await waitUntil { store.sessions[id]?.nativeID == "thread" }
    store.selectSession(id)
    #expect(selected == id)
    try await waitUntil { store.history == .complete }
    let cursor = try #require(store.selectedEvents.last?.seq)
    func read(_ seq: Int64) async throws {
        _ = try await client.markRead(.with { $0.sessionID = id; $0.throughSeq = seq })
        try await waitUntil { store.selectedSession?.readSeq == seq && store.selectedSession?.unread == false }
    }
    func eligible(visible: Bool = true, near: Bool = true, pending: Bool = false) -> Bool {
        store.markReadKey(isTranscriptVisible: visible, isNearBottom: near, pendingScrollToDivider: pending).eligible
    }
    try await read(cursor)
    let turn = try await client.sendMessage(.with { $0.sessionID = id; $0.text = "run echo hello and reply ok" })
    try await waitUntil { store.selectedSession?.pendingCard != nil }
    let ask = try #require(store.selectedSession?.pendingCard)
    let text = "i’ll run `echo hello`."
    #expect(partials.first == "i" && partials.last == text && store.selectedPartials[.assistant] == text)
    #expect(store.selectedSession?.activeTurnID == turn.turnID && notices == [.interactionOpened(ask)])
    #expect(store.selectedEvents.allSatisfy { !$0.message.partial })

    // Hold the seed's second page across a visit change.
    try await post(stack.hub_url, "hold-get-events")
    store.selectSession(stack.session_id)
    #expect(selected == stack.session_id && store.selectedPartials.isEmpty)
    try await post(stack.hub_url, "held")
    try await post(stack.hub_url, "hold-get-events")
    try await post(stack.hub_url, "release-get-events")
    try await post(stack.hub_url, "held")
    try #require(store.selectedEvents.count == 2)
    guard case .loading(let stale) = store.history else { Issue.record("missing older page"); return }
    store.selectSession(id)
    #expect(selected == id && store.visitUnreadAnchor == cursor && !eligible())
    try await post(stack.hub_url, "release-get-events")
    await stale.value
    try await waitUntil { store.history == .complete }
    #expect(store.selectedEvents.allSatisfy { $0.sessionID == id })
    store.onTranscriptBecameVisible()
    #expect(store.unreadBelowCount == 1 && store.visitUnreadAnchor == store.selectedSession?.readSeq)
    #expect(store.unreadDividerTarget != nil)
    #expect(eligible() && !eligible(near: false) && !eligible(visible: false) && !eligible(pending: true))
    let through = try #require(store.selectedEvents.last?.seq)
    try await read(through)
    _ = try await client.answerInteraction(.with {
        $0.sessionID = id; $0.providerRequestID = ask.providerRequestID; $0.answer.kind = .permissionOptionID("decline")
    })
    try await waitUntil { store.selectedSession?.phase == .idle && store.selectedSession?.pendingCard == nil }
    #expect(store.selectedPartials.isEmpty && store.unreadBelowCount == 1)
    store.onTranscriptBecameVisible()
    let index = try #require(store.unreadDividerTarget)
    let message = try #require(store.selectedEvents.first { $0.message.role == .assistant })
    let turnRow = try #require(store.feed.turns.last)
    #expect(message.message.text == text && eligible())
    #expect(index == .work(turnID: turnRow.id, workID: turnRow.work.first?.id ?? 0))
    // Finishing the seed's history reenters selectSession from stateChanged.
    store.selectSession(stack.session_id)
    try await waitUntil { store.selectedSessionID == id && store.history == .complete }
    #expect(selected == id && store.selectedEvents.allSatisfy { $0.sessionID == id })
    let afterRead = try #require(store.unreadDividerTarget)
    #expect(store.visitUnreadAnchor == through && eligible())
    #expect(afterRead == .work(turnID: turnRow.id, workID: message.seq))
    try await read(try #require(store.selectedEvents.last?.seq))
    #expect(store.visitUnreadAnchor == through && store.unreadDividerTarget == afterRead && !eligible())
    _ = try await client.closeSession(.with { $0.sessionID = id })
    try await waitUntil { store.selectedSession?.phase == .ended }
    #expect(notices == [.interactionOpened(ask), .error("permission declined"), .turnCompleted, .sessionExited(ok: true, reason: "exit 0")])
}

@MainActor private func bottomReadUsesHubCursorAndAttention(_ store: SkidStore, _ id: String, _ last: Skid_V1_SessionEvent) {
    let tail = last.seq
    func key() -> MarkReadKey {
        store.markReadKey(isTranscriptVisible: true, isNearBottom: true, pendingScrollToDivider: false)
    }
    store.receive(.readUpdated(.with { $0.sessionID = id; $0.readSeq = tail }))
    #expect(!key().eligible)
    store.receive(.event(.with { $0.sessionID = id; $0.incarnation = last.incarnation; $0.seq = tail + 1; $0.error.message = "one" }))
    store.receive(.event(.with { $0.sessionID = id; $0.incarnation = last.incarnation; $0.seq = tail + 2; $0.error.message = "two" }))
    let atBottom = key()
    #expect(atBottom.eligible && store.unreadBelowCount == 2)
    for seq in (tail + 3)...(tail + 17) {
        store.receive(.event(.with { $0.sessionID = id; $0.incarnation = last.incarnation; $0.seq = seq; $0.toolCall.status = .completed }))
        #expect(key() == atBottom)
    }
    store.receive(.readUpdated(.with { $0.sessionID = id; $0.readSeq = tail + 1; $0.unread = true }))
    #expect(store.unreadBelowCount == 1 && key() != atBottom && key().eligible)
    store.receive(.readUpdated(.with { $0.sessionID = id; $0.readSeq = tail + 17; $0.unread = true }))
    #expect(store.selectedEvents.last?.seq == tail + 17 && store.selectedSession?.unread == true)
    #expect(store.unreadBelowCount == 0 && !key().eligible)
}

@Test(.enabled(if: factoryURL != nil), .timeLimit(.minutes(1)))
@MainActor func claudePermissionUsageAndWake() async throws {
    let stack = try await LiveStack.make()
    let client = SkidClient(baseURL: stack.hub_url)
    let store = SkidStore(client: client) { _ in }
    let run = Task { await store.run() }
    defer { run.cancel() }
    try await waitUntil { store.connection == .connected }
    let id = try await client.startSession(.with {
        $0.hostID = "host"; $0.profileKey = "claude"; $0.cwd = stack.repo_dir
        $0.initialPrompt = "run echo hello and reply ok"
    }).session.sessionID
    try await waitUntil { store.sessions[id]?.pendingCard != nil }
    store.selectSession(id)
    try await waitUntil { store.history == .complete }
    let card = try #require(store.selectedSession?.pendingCard)
    let beat = try #require(store.feed.turns.last?.beats.last)
    guard case .ask(let ask) = beat.deeds.first else { Issue.record(); return }
    #expect(beat.deeds.count == 1 && ask.card == card && ask.status == .open)
    #expect(ask.card.permission.toolName == "bash" && ask.isPending([RawUTF8(card.providerRequestID)]))
    func answer(_ kind: Skid_V1_InteractionAnswer.OneOf_Kind) async throws {
        let pending = try #require(store.selectedSession?.pendingCard)
        _ = try await client.answerInteraction(.with {
            $0.sessionID = id; $0.providerRequestID = pending.providerRequestID; $0.answer.kind = kind
        })
    }
    try await answer(.permissionOptionID("allow_once"))
    try await waitUntil { store.selectedSession?.pendingCard?.question.items.first?.id == "choose" }
    try await answer(.questionAnswers(.with { $0.answers["choose"] = .with { $0.values = ["one", "other"] } }))
    try await waitUntil { store.selectedSession?.pendingCard?.planExit.planMarkdown == "draft" }
    try await answer(.approvePlan(true))
    try await waitUntil { store.selectedSession?.phase == .idle && store.selectedSession?.contextSize == 1_000_000 }
    let first = try #require(store.selectedSession)
    #expect(first.contextUsed == 19956 && first.pendingInteractions.isEmpty)
    #expect(store.selectedEvents.contains { $0.itemID == card.permission.toolCallID && $0.toolCall.status == .completed })
    _ = try await client.closeSession(.with { $0.sessionID = id })
    try await waitUntil { store.selectedSession?.phase == .ended }
    let exit = try #require(store.selectedEvents.last?.seq)
    #expect(store.selectedSession?.incarnation == exit && store.selectedSession?.contextUsed == first.contextUsed)
    let wake = try await client.sendMessage(.with { $0.sessionID = id; $0.text = "reply with one word ok"; $0.model = "haiku" })
    try await waitUntil { store.selectedSession?.phase == .idle && store.selectedEvents.contains {
        $0.turnID == wake.turnID && $0.incarnation == exit && $0.message.role == .assistant && $0.message.text == "ok"
    } }
    #expect(store.selectedSession?.nativeID == first.nativeID && store.selectedSession?.incarnation == exit)
    #expect(store.selectedSession?.contextUsed == 20259 && store.selectedSession?.contextSize == 1_000_000)
    bottomReadUsesHubCursorAndAttention(store, id, try #require(store.selectedEvents.last))
}

@Test @MainActor func scopedEventsAdvanceHistoryWithoutRootReduction() {
    var changes: [Bool] = [], notices: [SkidNotice.Kind] = []
    let store = offlineStore {
        switch $0 {
        case .stateChanged(let partial): changes.append(partial)
        case .notice(let n): notices.append(n.kind)
        default: break
        }
    }
    var parent = row()
    parent.activeTurnID = "root"
    store.receive(.sessionUpsert(parent))
    store.selectSession("a")
    let revision = store.selectedEventsRevision
    var partial = reply(0)
    partial.message.partial = true
    partial.message.text = "root"
    store.receive(.event(partial))
    changes = []
    partial.scopeID = "s"
    partial.message.text = "native"
    store.receive(.event(partial))
    #expect(changes.isEmpty && store.selectedEvents.isEmpty)
    let root = store.feed
    let payloads: [Skid_V1_SessionEvent.OneOf_Payload] = [
        .message(.with { $0.role = .assistant }), .toolCall(.init()), .error(.init()),
        .turnLifecycle(.init()), .interactionOpened(.init()), .sessionExited(.init()),
    ]
    for (i, payload) in payloads.enumerated() {
        store.receive(.event(.with {
            $0.seq = Int64(i + 1); $0.sessionID = "a"; $0.scopeID = "s"; $0.turnID = "root"; $0.payload = payload
        }))
    }
    #expect(store.feed === root && store.selectedEvents.map(\.seq) == Array(1...6))
    #expect(changes == Array(repeating: false, count: 6) && store.streamSeq == 6)
    #expect(store.selectedEventsRevision == revision + 6)
    let opening = Skid_V1_SessionEvent.with { $0.seq = 7; $0.sessionID = "a"; $0.scopeID = "s"; $0.scopeLifecycle.status = .running }
    store.receive(.event(opening))
    #expect(store.feed.scopeCard(id: "s")?.status == .running && store.selectedEvents.last?.seq == 7)
    #expect(store.selectedEventsRevision == revision + 7 && changes.count == 7)
    store.receive(.event(opening))
    #expect(store.selectedEventsRevision == revision + 7 && changes.count == 7)
    store.receive(.event(.with { $0.seq = 8; $0.sessionID = "b"; $0.scopeID = "s"; $0.error.message = "other" }))
    #expect(store.streamSeq == 8 && store.selectedEvents.count == 7 && changes.count == 7)
    #expect(store.selectedSession == parent && store.selectedPartials == [.assistant: "root"] && notices.isEmpty)
    store.selectSession(nil)
    #expect(store.selectedEventsRevision == revision + 7)
}

@MainActor private func selectUnreadReply(
    parent: String = "", onEvent: @escaping @MainActor (SkidStoreEvent) -> Void = { _ in }
) async throws -> (SkidStore, String, Int64) {
    let stack = try await LiveStack.make()
    let client = SkidClient(baseURL: stack.hub_url), id = stack.session_id
    let history = try await client.getEvents(.with { $0.sessionID = id }).events
    let seq = try #require(history.last?.seq)
    let commentary = try #require(history.first { $0.message.role == .assistant }?.seq)
    let store = SkidStore(client: client, onEvent: onEvent)
    var session = row(id, read: commentary - 1, unread: true)
    session.parentID = parent
    store.receive(.snapshot(.with { $0.sessions = [session]; $0.latestSeq = seq }))
    store.selectSession(id)
    return (store, id, seq)
}

@Test(.enabled(if: factoryURL != nil), .timeLimit(.minutes(1)))
@MainActor func migratedRootCommentaryCanBeAcknowledgedWithoutDivider() async throws {
    let stack = try await LiveStack.make()
    let store = SkidStore(client: SkidClient(baseURL: stack.hub_url)) { _ in }
    store.receive(.snapshot(.with { $0.sessions = [row(read: 1, unread: true)]; $0.latestSeq = 2 }))
    store.selectSession("a")
    store.mergeSelectedEvents([reply(2)])
    try await waitUntil { store.history == .complete }
    #expect(store.selectedEvents == [reply(2)] && store.feed.attentionSeq == 0)
    #expect(store.visitUnreadAnchor == nil && store.unreadDividerTarget == nil && store.unreadBelowCount == 0)
    #expect(store.markReadKey(isTranscriptVisible: true, isNearBottom: true, pendingScrollToDivider: false).eligible)
}

@Test(.enabled(if: factoryURL != nil), .timeLimit(.minutes(1)))
@MainActor func childAttentionGovernsReadKeyCountAndDivider() async throws {
    var notices: [SkidNotice.Kind] = []
    let (store, id, seq) = try await selectUnreadReply(parent: "parent") {
        if case .notice(let n) = $0 { notices.append(n.kind) }
    }
    try await waitUntil { store.history == .complete }
    #expect(store.unreadBelowCount == 0 && store.visitUnreadAnchor == nil)
    #expect(!store.markReadKey(isTranscriptVisible: true, isNearBottom: true, pendingScrollToDivider: false).eligible)
    store.receive(.readUpdated(.with { $0.sessionID = id; $0.readSeq = seq }))
    store.receive(.event(.with { $0.seq = seq + 1; $0.sessionID = id; $0.turnID = "c"; $0.turnLifecycle.started = true }))
    store.receive(.event(.with { $0.seq = seq + 2; $0.sessionID = id; $0.turnID = "c"; $0.turnLifecycle.started = false }))
    #expect(notices.last == .turnCompleted && store.selectedSession?.unread == false && store.feed.attentionSeq == 0)
    store.receive(.event(.with { $0.seq = seq + 3; $0.sessionID = id; $0.error.message = "error" }))
    store.onTranscriptBecameVisible()
    let divider = try #require(store.unreadDividerTarget)
    #expect(store.visitUnreadAnchor == seq && divider == .row(seq + 3) && store.unreadBelowCount == 1)
    #expect(store.markReadKey(isTranscriptVisible: true, isNearBottom: true, pendingScrollToDivider: false).eligible)
}

@Test(.enabled(if: factoryURL != nil), .timeLimit(.minutes(1)))
@MainActor func inspectionKeepsScrolledUpParentUnread() async throws {
    let (store, id, seq) = try await selectUnreadReply()
    try await waitUntil { store.history == .complete }
    let visit = store.visitID
    func key(_ y: CGFloat, height: CGFloat, inspecting: Bool) -> MarkReadKey {
        store.markReadKey(isTranscriptVisible: !inspecting, isNearBottom: height - (y + 400) <= 24, pendingScrollToDivider: false)
    }
    let savedY: CGFloat = 200
    let before = key(savedY, height: 1000, inspecting: false)
    #expect(!before.eligible && !key(0, height: 400, inspecting: true).eligible)
    let first = try #require(store.selectedEvents.first { $0.message.role == .assistant })
    let divider = try #require(store.unreadDividerTarget)
    let turn = try #require(store.feed.turns.first)
    let target: DividerTarget = turn.answer?.id == first.seq ? .answer(turnID: turn.id) : .work(turnID: turn.id, workID: first.seq)
    #expect(divider == target && store.unreadBelowCount == 1)
    store.receive(.event(reply(seq + 1, id: id)))
    #expect(key(savedY, height: 1100, inspecting: false) == before)
    #expect(store.visitID == visit && store.visitUnreadAnchor == first.seq - 1 && store.unreadBelowCount == 1)
    #expect(key(700, height: 1100, inspecting: false).eligible)
}

@Test @MainActor func refoldOnActiveIDAndIncarnation() {
    let store = offlineStore()
    var session = row()
    store.receive(.sessionUpsert(session))
    store.selectSession("a")
    store.receive(.event(.with { $0.seq = 1; $0.sessionID = "a"; $0.turnID = "é"; $0.message.role = .thought; $0.message.text = "x" }))
    #expect(store.feed.turns.first?.end.isLive == false)
    session.activeTurnID = "é"
    store.receive(.sessionUpsert(session))
    #expect(store.feed.turns.first?.end.isLive == true)
    session.activeTurnID = "e\u{301}"
    store.receive(.snapshot(.with { $0.sessions = [session] }))
    #expect(store.feed.turns.first?.end.isLive == false)
    session.activeTurnID = "é"
    store.receive(.sessionUpsert(session))
    store.receive(.event(.with { $0.sessionID = "a"; $0.seq = 2; $0.incarnation = 1; $0.usageUpdated.contextUsed = 2 }))
    #expect(store.feed.turns.first?.end == .cut(seq: 1, ms: 0))
    store.selectSession(nil)
}

@Test func steerHintIsClosed() {
    for provider: Skid_V1_Provider in [.codex, .claude, .agy, .unspecified] {
        let session = Skid_V1_Session.with { $0.provider = provider; $0.phase = .working }
        #expect(session.steersActiveTurn == (provider == .codex))
    }
}

@Test @MainActor func staleImplicitEndPreservesActiveTurnPartial() {
    let store = offlineStore()
    var session = row()
    session.activeTurnID = "b"
    store.receive(.sessionUpsert(session))
    store.selectSession("a")
    store.receive(.event(.with { $0.sessionID = "a"; $0.seq = 1; $0.message.role = .thought; $0.message.text = "thinking" }))
    var partial = partialReply
    partial.turnID = "b"
    store.receive(.event(partial))
    store.receive(.event(.with { $0.sessionID = "a"; $0.seq = 2; $0.turnID = "a"; $0.turnLifecycle.started = false }))
    #expect(store.selectedSession?.activeTurnID == "b" && store.selectedPartials[.assistant] == "partial")
}

@Test @MainActor func matchingImplicitEndClearsPartialsWithoutAttention() {
    let store = offlineStore()
    store.receive(.sessionUpsert(row()))
    store.selectSession("a")
    store.receive(.event(.with { $0.sessionID = "a"; $0.seq = 1; $0.message.role = .thought; $0.message.text = "thinking" }))
    store.receive(.event(partialReply))
    store.receive(.event(.with { $0.sessionID = "a"; $0.seq = 2; $0.turnID = "t"; $0.turnLifecycle.started = false }))
    #expect(store.feed.turns.first?.end == .done(seq: 2, ms: 0) && store.selectedPartials.isEmpty)
    #expect(store.feed.attentionSeq == 0 && store.selectedSession?.unread == false)
}
