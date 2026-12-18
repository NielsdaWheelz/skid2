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

private func row(_ id: String = "a", attention: Int64 = 0, ack: Int64 = 0) -> Skid_V1_Session {
    .with { $0.sessionID = id; $0.phase = .idle; $0.attentionSeq = attention; $0.ackSeq = ack }
}

private func reply(_ seq: Int64, id: String = "a") -> Skid_V1_SessionEvent {
    .with { $0.sessionID = id; $0.seq = seq; $0.message.role = .assistant }
}

private let partialReply = Skid_V1_SessionEvent.with {
    $0.sessionID = "a"; $0.message.partial = true; $0.message.role = .assistant; $0.message.text = "partial"
}

@Test @MainActor func hubAuthorityNeverMutatesAttentionOptimistically() {
    let store = offlineStore()
    var child = row("b")
    child.parentID = "a"
    store.receive(.snapshot(.with { $0.sessions = [row(), child]; $0.latestSeq = 1 }))
    store.receive(.event(.with { $0.sessionID = "b"; $0.seq = 2; $0.error.message = "failed" }))
    store.receive(.event(.with { $0.sessionID = "b"; $0.seq = 3; $0.sessionExited.ok = false }))
    #expect(store.sessions["b"]?.attentionSeq == 0 && store.sessions["b"]?.hasUnackedAttention == false)
    store.receive(.sessionUpsert(row("b", attention: 3, ack: 0)))
    #expect(store.sessions["b"]?.hasUnackedAttention == true && store.sessions["b"]?.needsMe == true)
}

@Test @MainActor func remoteSettleRemovesUnpinnedFailedRoot() {
    var changes: [String] = []
    let store = offlineStore { event in
        if case .sessionsChanged(let old?, false) = event { changes.append(old.sessionID) }
    }
    store.receive(.sessionUpsert(row()))
    store.receive(.sessionUpsert(.with { $0.sessionID = "b"; $0.phase = .failed; $0.attentionSeq = 11 }))
    store.selectSession("a")
    #expect(buildSessionList(sessions: store.sessions).rollups["b"]?.membership == .live)
    store.receive(.sessionUpsert(.with { $0.sessionID = "b"; $0.phase = .failed; $0.attentionSeq = 11; $0.ackSeq = 11 }))
    #expect(changes == ["a"] && buildSessionList(sessions: store.sessions).rollups["b"]?.membership == .settled)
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
    store.receive(.snapshot(.with { $0.sessions = [row(attention: 8, ack: 2), row("b")]; $0.latestSeq = 10 }))
    store.receive(.hostUpdated(.with { $0.hostID = a; $0.online = true }))
    store.receive(.hostUpdated(.with { $0.hostID = b }))
    #expect(store.hosts.count == 2 && store.hosts[RawUTF8(a)]?.online == true && store.hosts[RawUTF8(b)]?.online == false)
    for id in ["a", "b", "a", "a"] { store.selectSession(id) }
    #expect(store.visitID == 3 && store.selectedSession?.hasUnackedAttention == true)
    store.receive(.event(.with { $0.sessionID = "b"; $0.seq = 11; $0.error.message = "failed" }))
    #expect(store.selectedEvents.isEmpty)
    store.receive(.event(.with { $0.sessionID = "a"; $0.seq = 12; $0.message.role = .assistant; $0.message.text = "reply" }))
    store.receive(.event(partialReply))
    #expect(store.streamSeq == 12 && !store.feed.rows.isEmpty && !store.selectedPartials.isEmpty)
    store.receive(.event(.with { $0.sessionID = "unknown"; $0.seq = 13; $0.message.role = .assistant }))
    #expect(store.streamSeq == 13 && store.sessions["unknown"] == nil)
    store.receive(.snapshot(.with { $0.sessions = [row("b")]; $0.latestSeq = 20 }))
    #expect(store.selectedSessionID == nil && store.visitID == 4 && store.streamSeq == 20)
    #expect(store.feed.rows.isEmpty && store.selectedEvents.isEmpty && store.selectedPartials.isEmpty)
    #expect(store.history == .incomplete)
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
    store.receive(.event(.with { $0.sessionID = "a"; $0.seq = 8; $0.turnID = start.turnID; $0.turnLifecycle.started = false }))
    #expect(store.selectedSession?.activeTurnID == "" && store.selectedSession?.activeTurnStartedAtUnixMs == 0)
    #expect(store.selectedPartials.isEmpty && notices == [.turnCompleted])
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
    #expect(store.selectedPartials.isEmpty)
    store.receive(.event(.with { $0.sessionID = "a"; $0.seq = 7; $0.turnID = "t"; $0.turnLifecycle.started = false }))
    #expect(store.feed.turns.last?.end.seq == 7)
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

@Test @MainActor func reentrantReconnectSelectsAnotherSession() {
    weak var observed: SkidStore?
    let store = offlineStore { event in
        guard case .sessionsChanged(_, true) = event, let store = observed else { return }
        store.selectSession("b")
    }
    observed = store
    store.receive(.sessionUpsert(row(attention: 9, ack: 0)))
    store.selectSession("a")
    store.receive(.snapshot(.with {
        $0.latestSeq = 8; $0.sessions = [row(attention: 9, ack: 0), row("b", attention: 5, ack: 0)]
    }))
    #expect(store.selectedSessionID == "b")
    store.selectSession(nil)
}

@Test(.enabled(if: factoryURL != nil), .timeLimit(.minutes(1)))
@MainActor func liveStore() async throws {
    let stack = try await LiveStack.make("stack?quota=1")
    let client = SkidClient(baseURL: stack.hub_url), id = stack.session_id
    let original = try await client.getEvents(.with { $0.sessionID = id }).events
    let last = try #require(original.last?.seq)
    let attention = try #require(original.last {
        if case .turnLifecycle(let turn) = $0.payload { !turn.started && $0.scopeID.isEmpty } else { false }
    }?.seq)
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
    #expect(store.selectedSession?.attentionSeq == attention && store.selectedSession?.ackSeq == 0)
    #expect(notices.isEmpty)

    try await post(stack.hub_url, "drop")
    try await waitUntil { if case .reconnecting = store.connection { true } else { false } }
    for title in ["one", "two", "three"] { try await rename(title) }
    _ = try await client.closeSession(.with { $0.sessionID = id; $0.ackThroughSeq = attention })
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
    #expect(store.selectedSession?.ackSeq == attention && store.selectedSession?.hasUnackedAttention == false && notices.isEmpty)
}

@Test(.enabled(if: factoryURL != nil), .timeLimit(.minutes(1)))
@MainActor func streamingAndOlderPageRace() async throws {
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
    let turn = try await client.sendMessage(.with { $0.sessionID = id; $0.text = "run echo hello and reply ok" })
    try await waitUntil { store.selectedSession?.isWaiting == true }
    let ask = try #require(store.selectedSession?.answerableCard)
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
    #expect(selected == id)
    try await post(stack.hub_url, "release-get-events")
    await stale.value
    try await waitUntil { store.history == .complete }
    #expect(store.selectedEvents.allSatisfy { $0.sessionID == id })
    _ = try await client.answerInteraction(.with {
        $0.sessionID = id; $0.providerRequestID = ask.providerRequestID; $0.answer.kind = .permissionOptionID("decline")
    })
    try await waitUntil { store.selectedSession?.phase == .idle && store.selectedSession?.answerableCard == nil }
    #expect(store.selectedPartials.isEmpty && store.selectedSession?.hasUnackedAttention == true)
    // Finishing the seed's history reenters selectSession from stateChanged.
    store.selectSession(stack.session_id)
    try await waitUntil { store.selectedSessionID == id && store.history == .complete }
    #expect(selected == id && store.selectedEvents.allSatisfy { $0.sessionID == id })
    let att = try #require(store.selectedSession?.attentionSeq)
    _ = try await client.closeSession(.with { $0.sessionID = id; $0.ackThroughSeq = att })
    try await waitUntil { store.selectedSession?.phase == .ended }
    #expect(store.selectedSession?.hasUnackedAttention == false)
    #expect(notices == [.interactionOpened(ask), .error("permission declined"), .turnCompleted, .sessionExited(ok: true, reason: "exit 0")])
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
    try await waitUntil { store.sessions[id]?.isWaiting == true }
    store.selectSession(id)
    try await waitUntil { store.history == .complete }
    let card = try #require(store.selectedSession?.answerableCard)
    let beat = try #require(store.feed.turns.last?.beats.last)
    guard case .ask(let ask) = beat.deeds.first else { Issue.record(); return }
    #expect(beat.deeds.count == 1 && ask.card == card && ask.status == .open)
    #expect(ask.card.permission.toolName == "bash" && ask.isPending([RawUTF8(card.providerRequestID)]))
    func answer(_ kind: Skid_V1_InteractionAnswer.OneOf_Kind) async throws {
        let pending = try #require(store.selectedSession?.answerableCard)
        _ = try await client.answerInteraction(.with {
            $0.sessionID = id; $0.providerRequestID = pending.providerRequestID; $0.answer.kind = kind
        })
    }
    try await answer(.permissionOptionID("allow_once"))
    try await waitUntil { store.selectedSession?.answerableCard?.question.items.first?.id == "choose" }
    try await answer(.questionAnswers(.with { $0.answers["choose"] = .with { $0.values = ["one", "other"] } }))
    try await waitUntil { store.selectedSession?.answerableCard?.planExit.planMarkdown == "draft" }
    try await answer(.approvePlan(true))
    try await waitUntil { store.selectedSession?.phase == .idle && store.selectedSession?.contextSize == 1_000_000 }
    let first = try #require(store.selectedSession)
    #expect(first.contextUsed == 19956 && first.pendingInteractions.isEmpty && first.hasUnackedAttention)
    #expect(store.selectedEvents.contains { $0.itemID == card.permission.toolCallID && $0.toolCall.status == .completed })
    _ = try await client.closeSession(.with { $0.sessionID = id; $0.ackThroughSeq = first.attentionSeq })
    try await waitUntil { store.selectedSession?.phase == .ended }
    #expect(store.selectedSession?.hasUnackedAttention == false)
    let exit = try #require(store.selectedEvents.last?.seq)
    #expect(store.selectedSession?.incarnation == exit && store.selectedSession?.contextUsed == first.contextUsed)
    let wake = try await client.sendMessage(.with { $0.sessionID = id; $0.text = "reply with one word ok"; $0.model = "haiku" })
    try await waitUntil { store.selectedSession?.phase == .idle && store.selectedEvents.contains {
        $0.turnID == wake.turnID && $0.incarnation == exit && $0.message.role == .assistant && $0.message.text == "ok"
    } }
    #expect(store.selectedSession?.nativeID == first.nativeID && store.selectedSession?.incarnation == exit)
    #expect(store.selectedSession?.contextUsed == 20259 && store.selectedSession?.contextSize == 1_000_000)
    #expect(store.selectedSession?.hasUnackedAttention == true)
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
}
