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

private func reply(_ seq: Int64, id: String = "a", text: String = "words") -> Skid_V1_SessionEvent {
    .with { $0.sessionID = id; $0.seq = seq; $0.message.role = .assistant; $0.message.text = text }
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

@Test @MainActor func remoteSettleRemovesUnpinnedFailedRootAndSuppressesDuplicateUpserts() {
    var changes: [String] = []
    let store = offlineStore { event in
        if case .sessionsChanged(let old?, false) = event { changes.append(old.sessionID) }
    }
    store.receive(.sessionUpsert(row()))
    let failed = Skid_V1_Session.with { $0.sessionID = "b"; $0.phase = .failed; $0.attentionSeq = 11 }
    store.receive(.sessionUpsert(failed))
    store.selectSession("a")
    #expect(buildSessionList(sessions: store.sessions).rollups["b"]?.membership == .live)
    // Identical upsert is suppressed by sameSession (I10).
    store.receive(.sessionUpsert(failed))
    #expect(changes.isEmpty)
    store.receive(.sessionUpsert(.with { $0.sessionID = "b"; $0.phase = .failed; $0.attentionSeq = 11; $0.ackSeq = 11 }))
    #expect(changes == ["a"] && buildSessionList(sessions: store.sessions).rollups["b"]?.membership == .settled)
}

@Test @MainActor func scopedEventsAreSynchronousAfterMutation() {
    weak var observed: SkidStore?
    var events: [String] = []
    let store = offlineStore { event in
        guard let s = observed else { return }
        switch event {
        case .userMessage: events.append("user")
        case .connectionChanged: events.append("conn:\(s.connection == .connected)")
        case .hostsOrQuotasChanged(let host): events.append("\(host?.hostID ?? "hq"):\(s.accounts.first?.profileKey ?? "")")
        case .sessionsChanged(_, let snap): events.append("sess:\(snap)")
        case .selectedDocumentChanged:
            events.append("doc:\(s.selectedEvents.last?.message.text ?? s.selectedSessionID ?? "nil")")
        case .selectedPartialsChanged: events.append("partial:\(s.selectedPartials[.assistant] ?? "")")
        case .notice: events.append("notice")
        }
    }
    observed = store
    store.receive(.sessionUpsert(row()))
    store.receive(.usageReplaced(.with { $0.accounts = [.with { $0.profileKey = "quota" }] }))
    store.receive(.hostUpdated(.with { $0.hostID = "host" }))
    store.selectSession("a")
    store.receive(.event(.with { $0.sessionID = "a"; $0.seq = 1; $0.message.text = "reply" }))
    store.receive(.event(partialReply))
    #expect(events == ["sess:false", "hq:quota", "host:quota", "doc:a", "doc:reply", "partial:partial"])
    store.selectSession(nil)
}

@Test @MainActor func streamAuthoritySyncBufferingAndVisits() {
    let store = offlineStore()
    let a = "é", b = "e\u{301}"
    store.receive(.sessionUpsert(row(attention: 8, ack: 2)))
    store.receive(.sessionUpsert(row("b")))
    store.receive(.hostUpdated(.with { $0.hostID = a; $0.online = true }))
    store.receive(.hostUpdated(.with { $0.hostID = b }))
    #expect(store.hosts.count == 2 && store.hosts[RawUTF8(a)]?.online == true && store.hosts[RawUTF8(b)]?.online == false)
    for id in ["a", "b", "a", "a"] { store.selectSession(id) }
    #expect(store.visitID == 3 && store.selectedSession?.hasUnackedAttention == true)
    store.receive(.event(.with { $0.sessionID = "b"; $0.seq = 11; $0.error.message = "failed" }))
    #expect(store.selectedEvents.isEmpty && store.streamSeq == 11)
    store.receive(.event(.with { $0.sessionID = "a"; $0.seq = 12; $0.message.role = .assistant; $0.message.text = "reply" }))
    store.receive(.event(partialReply))
    #expect(store.streamSeq == 12 && !store.feed.rows.isEmpty && !store.selectedPartials.isEmpty)
    store.receive(.event(.with { $0.sessionID = "unknown"; $0.seq = 13; $0.message.role = .assistant }))
    #expect(store.streamSeq == 13 && store.sessions["unknown"] == nil)
    let prevGen = store.partialGeneration
    store.receive(.snapshot(.with { $0.sessions = [row("b")]; $0.latestSeq = 20 }))
    #expect(store.partialGeneration == prevGen + 1)
    #expect(store.selectedSessionID == nil && store.visitID == 4 && store.streamSeq == 20)
    #expect(store.feed.rows.isEmpty && store.selectedEvents.isEmpty && store.selectedPartials.isEmpty)
    #expect(store.selectedDocument == nil)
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
    #expect(store.firstPartialClearSeq(for: .assistant, after: 3) == 8)
    #expect(store.feed.partialOutcome(clearBoundarySeq: store.firstPartialClearSeq(for: .assistant, after: 3)) == .cleared)
}

@Test @MainActor func commentaryAndPartialsSurviveToolCompletionAndTrackClearSeqs() {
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
    let clearAt6 = store.firstPartialClearSeq(for: .assistant, after: 5)
    #expect(clearAt6 == 6 && store.feed.partialOutcome(clearBoundarySeq: clearAt6) == .replaced(6))
    // Whitespace durable message clears partial with .cleared (blocks[seq] == nil).
    store.receive(.event(partialReply))
    store.receive(.event(reply(7, text: "   ")))
    #expect(store.selectedPartials.isEmpty)
    let clearAt7 = store.firstPartialClearSeq(for: .assistant, after: 6)
    #expect(clearAt7 == 7 && store.feed.partialOutcome(clearBoundarySeq: clearAt7) == .cleared)
    store.receive(.event(.with { $0.sessionID = "a"; $0.seq = 8; $0.turnID = "t"; $0.turnLifecycle.started = false }))
    #expect(store.feed.turns.last?.end.seq == 8)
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
    try await waitUntil { store.connection == .connected && store.accounts.count == 3 && store.accounts.allSatisfy(\.hasReading) }
    #expect(store.accounts.map(\.profileKey) == ["codex", "claude", "agy"])
    #expect(store.accounts.last?.reading.week.usedMilliPercent == 100_000)
    #expect(store.hosts[RawUTF8("host")]?.profiles.count == 3)
    try await post(stack.hub_url, "sign-out")
    try await waitUntil { store.hosts[RawUTF8("host")]?.profiles.contains { $0.key == "agy" && !$0.unavailableReason.isEmpty } == true }
    #expect(store.accounts.map(\.profileKey) == ["codex", "claude", "agy"] && store.accounts.last?.hasReading == false)

    func rename(_ title: String) async throws {
        _ = try await client.renameSession(.with { $0.sessionID = id; $0.manualTitle = title })
    }

    // 1. Initial .tail sync fetches ONLY 1 reverse page (limit = 2) and buffers live events until commit.
    try await post(stack.hub_url, "hold-get-events")
    store.selectSession(id, initialPlacement: .tail)
    let heldBody = try await post(stack.hub_url, "held")
    let q0 = try Skid_V1_GetEventsRequest(serializedBytes: heldBody)
    #expect(q0.sessionID == id && q0.limit == 2 && q0.beforeSeq == last + 1 && q0.afterSeq == 0)
    try await rename("during sync")
    try await waitUntil { store.streamSeq == last + 1 }
    // Live event stays buffered while .sync is active (I9/I10).
    #expect(store.isSyncing && store.selectedEvents.isEmpty && store.selectedDocument?.hasOlder == nil)
    try await post(stack.hub_url, "release-get-events")
    try await waitUntil { store.selectedDocument?.hasOlder == true && !store.isSyncing }
    #expect(store.selectedEvents.map(\.seq) == original.suffix(2).map(\.seq) + [last + 1])

    // 2. Demand-only loadOlder(forVisit:) prepends 1 page per call until exhausted; stale visit returns false.
    let visit = store.visitID
    #expect(await store.loadOlder(forVisit: visit - 1) == false)
    while store.selectedDocument?.hasOlder == true {
        #expect(await store.loadOlder(forVisit: visit) == true)
    }
    #expect(store.selectedDocument?.hasOlder == false)
    #expect(await store.loadOlder(forVisit: visit) == false)
    #expect(store.selectedEvents.dropLast().elementsEqual(original))
    #expect(store.selectedSession?.attentionSeq == attention && store.selectedSession?.ackSeq == 0)
    #expect(notices.isEmpty)

    // 3. Initial .attention sync pulls older pages until matching turn_lifecycle start in one commit.
    store.selectSession(nil)
    store.selectSession(id, initialPlacement: .attention(seq: attention))
    try await waitUntil { store.selectedDocument?.hasOlder != nil && !store.isSyncing }
    #expect(store.selectedEvents.contains {
        if case .turnLifecycle(let t) = $0.payload { t.started && $0.scopeID.isEmpty } else { false }
    })
    // Load any remaining prefix before reconnect test.
    while store.selectedDocument?.hasOlder == true {
        _ = await store.loadOlder(forVisit: store.visitID)
    }

    // 4. Reconnect gap catch-up fetches ALL gap pages in (oldLast, newWatermark] and appends in one commit.
    let oldLast = try #require(store.selectedEvents.last?.seq)
    let genBeforeDrop = store.partialGeneration
    try await post(stack.hub_url, "drop")
    try await waitUntil { if case .reconnecting = store.connection { true } else { false } }
    #expect(store.partialGeneration == genBeforeDrop) // Only .snapshot increments partialGeneration.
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
    let gapEvents = history.filter { $0.seq > oldLast }
    var before = try #require(gapEvents.last?.seq) + 1
    for end in stride(from: gapEvents.count, to: 0, by: -2) {
        let body = try await post(stack.hub_url, "held")
        let q = try Skid_V1_GetEventsRequest(serializedBytes: body)
        #expect(q.sessionID == id && q.limit == 2 && q.beforeSeq == before && q.afterSeq == oldLast)
        if end > 2 {
            before = gapEvents[end - 2].seq
            try await post(stack.hub_url, "hold-get-events")
        }
        try await post(stack.hub_url, "release-get-events")
    }
    try await waitUntil { !store.isSyncing && store.connection == .connected }
    #expect(store.partialGeneration == genBeforeDrop + 1)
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
        case .selectedPartialsChanged: partials.append(observed?.selectedPartials[.assistant] ?? "")
        case .selectedDocumentChanged:
            selected = observed?.selectedSessionID
            if selected == stack.session_id && observed?.selectedDocument?.hasOlder != nil { observed?.selectSession(id) }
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
    try await waitUntil { store.selectedDocument?.hasOlder != nil && !store.isSyncing }
    let input = UUID().uuidString.lowercased()
    _ = try await client.sendMessage(.with {
        $0.sessionID = id; $0.text = "run echo hello and reply ok"; $0.inputID = input; $0.steerTurnID = ""
    })
    try await waitUntil { store.selectedSession?.isWaiting == true }
    let ask = try #require(store.selectedSession?.answerableCard)
    let text = "i’ll run `echo hello`."
    #expect(partials.first == "i" && partials.last == text && store.selectedPartials[.assistant] == text)
    let taken = try await client.getInput(.with { $0.sessionID = id; $0.inputID = input })
    #expect(taken.state == .taken && store.selectedSession?.activeTurnID == taken.turnID && notices == [.interactionOpened(ask)])
    #expect(store.selectedEvents.allSatisfy { !$0.message.partial })

    // Hold the seed's initial page across a visit switch; cancelled task never mutates or clears successor.
    try await post(stack.hub_url, "hold-get-events")
    store.selectSession(stack.session_id)
    #expect(selected == stack.session_id && store.selectedPartials.isEmpty)
    _ = try await post(stack.hub_url, "held")
    guard case .sync(let stale, _) = store.selectedDocument?.activeLoad else { Issue.record("missing sync"); return }
    store.selectSession(id)
    #expect(selected == id)
    try await post(stack.hub_url, "release-get-events")
    await stale.value
    try await waitUntil { store.selectedDocument?.hasOlder != nil && !store.isSyncing }
    #expect(store.selectedEvents.allSatisfy { $0.sessionID == id })
    _ = try await client.answerInteraction(.with {
        $0.sessionID = id; $0.providerRequestID = ask.providerRequestID; $0.answer.kind = .permissionOptionID("decline")
    })
    try await waitUntil { store.selectedSession?.phase == .idle && store.selectedSession?.answerableCard == nil }
    #expect(store.selectedPartials.isEmpty && store.selectedSession?.hasUnackedAttention == true)
    // Finishing the seed's initial sync reenters selectSession from selectedDocumentChanged.
    store.selectSession(stack.session_id)
    try await waitUntil { store.selectedSessionID == id && store.selectedDocument?.hasOlder != nil && !store.isSyncing }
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
        $0.inputID = UUID().uuidString.lowercased(); $0.initialPrompt = "run echo hello and reply ok"
    }).session.sessionID
    try await waitUntil { store.sessions[id]?.isWaiting == true }
    store.selectSession(id)
    try await waitUntil { store.selectedDocument?.hasOlder != nil && !store.isSyncing }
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
    let input = UUID().uuidString.lowercased()
    _ = try await client.sendMessage(.with {
        $0.sessionID = id; $0.text = "reply with one word ok"; $0.model = first.model; $0.inputID = input; $0.steerTurnID = ""
    })
    try await waitUntil { store.selectedSession?.phase == .idle && store.selectedEvents.contains {
        $0.incarnation == exit && $0.message.role == .assistant && $0.message.text == "ok"
    } }
    let taken = try #require(store.selectedEvents.first { $0.message.inputID == input })
    #expect(!taken.turnID.isEmpty && store.selectedEvents.contains { $0.turnID == taken.turnID && $0.message.text == "ok" })
    #expect(store.selectedSession?.nativeID == first.nativeID && store.selectedSession?.incarnation == exit)
    #expect(store.selectedSession?.contextUsed == 20259 && store.selectedSession?.contextSize == 1_000_000)
    #expect(store.selectedSession?.hasUnackedAttention == true)
}

@Test @MainActor func scopedEventsAdvanceHistoryWithoutRootReduction() {
    var docCount = 0, partialCount = 0, notices: [SkidNotice.Kind] = []
    let store = offlineStore {
        switch $0 {
        case .selectedDocumentChanged: docCount += 1
        case .selectedPartialsChanged: partialCount += 1
        case .notice(let n): notices.append(n.kind)
        default: break
        }
    }
    var parent = row()
    parent.activeTurnID = "root"
    store.receive(.sessionUpsert(parent))
    store.selectSession("a")
    var partial = reply(0)
    partial.message.partial = true
    partial.message.text = "root"
    store.receive(.event(partial))
    docCount = 0; partialCount = 0
    partial.scopeID = "s"
    partial.message.text = "native"
    store.receive(.event(partial))
    #expect(docCount == 0 && partialCount == 0 && store.selectedEvents.isEmpty)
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
    #expect(docCount == 6 && partialCount == 0 && store.streamSeq == 6)
    let opening = Skid_V1_SessionEvent.with { $0.seq = 7; $0.sessionID = "a"; $0.scopeID = "s"; $0.scopeLifecycle.status = .running }
    store.receive(.event(opening))
    #expect(store.feed.scopeCard(id: "s")?.status == .running && store.selectedEvents.last?.seq == 7 && docCount == 7)
    store.receive(.event(opening))
    #expect(docCount == 7)
    store.receive(.event(.with { $0.seq = 8; $0.sessionID = "b"; $0.scopeID = "s"; $0.error.message = "other" }))
    #expect(store.streamSeq == 8 && store.selectedEvents.count == 7 && docCount == 7)
    #expect(store.selectedSession == parent && store.selectedPartials == [.assistant: "root"] && notices.isEmpty)
    store.selectSession(nil)
}

@Test @MainActor func refoldOnActiveIDIncarnationAndSuppressDuringSync() {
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
    store.receive(.sessionUpsert(session))
    #expect(store.feed.turns.first?.end.isLive == false)
    session.activeTurnID = "é"
    store.receive(.sessionUpsert(session))
    #expect(store.feed.turns.first?.end.isLive == true)
    // Snapshot starts .sync; refold is suppressed while .sync is active (I10).
    let beforeSyncFeed = store.feed
    session.activeTurnID = ""
    store.receive(.snapshot(.with { $0.sessions = [session]; $0.latestSeq = 1 }))
    #expect(store.isSyncing && store.feed === beforeSyncFeed && store.selectedDocument?.syncedActiveTurnID == "é")
    store.selectSession(nil)
    // Incarnation jump cuts open turn with prevSeq.
    let store2 = offlineStore()
    var s2 = row("b")
    s2.activeTurnID = "é"
    store2.receive(.sessionUpsert(s2))
    store2.selectSession("b")
    store2.receive(.event(.with { $0.seq = 1; $0.sessionID = "b"; $0.turnID = "é"; $0.message.role = .thought; $0.message.text = "x" }))
    store2.receive(.event(.with { $0.sessionID = "b"; $0.seq = 2; $0.incarnation = 1; $0.usageUpdated.contextUsed = 2 }))
    #expect(store2.feed.turns.first?.end == .cut(seq: 1, ms: 0))
    store2.selectSession(nil)
}

// Hold the unary response while the event stream advances on the main actor.
private final class HeldStoreRPC: URLProtocol {
    struct Held: @unchecked Sendable { let call: HeldStoreRPC }
    static let calls = AsyncStream.makeStream(of: Held.self)

    override class func canInit(with request: URLRequest) -> Bool { true }
    override class func canonicalRequest(for request: URLRequest) -> URLRequest { request }
    override func startLoading() { Self.calls.continuation.yield(Held(call: self)) }
    override func stopLoading() {}
}

@Test(.timeLimit(.minutes(1))) @MainActor func omittedClosingDraftsRefreshTogetherUnlessUpserted() async throws {
    let directory = URL.temporaryDirectory.appending(path: UUID().uuidString)
    defer { try? FileManager.default.removeItem(at: directory) }
    let hub = URL(string: "https://store.test")!
    let config = URLSessionConfiguration.ephemeral
    config.protocolClasses = [HeldStoreRPC.self]
    let client = SkidClient(baseURL: hub, configuration: config, openingTimeout: .seconds(1))
    let drafts = DraftStore(directory: directory)
    try drafts.connect(hub)
    let ids = ["child", "newer", "identical", "missing"]
    try drafts.save(Dictionary(uniqueKeysWithValues: ids.map { ($0, SessionComposer(buffer: ComposerBuffer(text: $0))) }))
    let closing = ids.map { id in
        Skid_V1_Session.with { $0.sessionID = id; $0.parentID = "root"; $0.nativeID = id; $0.phase = .closing }
    }
    weak var observed: SkidStore?
    var batches: [Set<String>] = []
    let store = SkidStore(client: client, drafts: drafts) { event in
        if case .sessionsChanged = event, let observed {
            batches.append(Set(observed.sessions.values.filter(\.isTerminal).map(\.sessionID)))
        }
    }
    observed = store
    var root = row("root")
    store.receive(.snapshot(.with { $0.sessions = [root] + closing.dropLast() }))
    store.receive(.snapshot(.init()))
    #expect(store.sessions["child"]?.phase == .closing && store.sessions["root"] == root)
    let hydration = Task { try await store.hydrateDraftSessions() }
    var calls = HeldStoreRPC.calls.stream.makeAsyncIterator()
    let held = await calls.next(isolation: MainActor.shared)
    let rpc = try #require(held?.call)
    try #require(rpc.request.url?.lastPathComponent == "GetSnapshot")
    var newer = closing[1]
    newer.phase = .idle
    newer.incarnation += 1
    store.receive(.sessionUpsert(newer))
    store.receive(.sessionUpsert(closing[2]))
    batches.removeAll()
    var ended = closing
    for i in ended.indices { ended[i].phase = .ended }
    let response = HTTPURLResponse(url: rpc.request.url!, statusCode: 200, httpVersion: nil,
                                   headerFields: ["Content-Type": "application/proto"])!
    rpc.client!.urlProtocol(rpc, didReceive: response, cacheStoragePolicy: .notAllowed)
    root.incarnation += 1
    rpc.client!.urlProtocol(rpc, didLoad: try Skid_V1_GetSnapshotResponse.with {
        $0.sessions = [root, row("unrelated")] + ended
    }.serializedData())
    rpc.client!.urlProtocolDidFinishLoading(rpc)
    try await hydration.value
    try await store.hydrateDraftSessions()
    #expect(batches == [["child", "missing"]])
    #expect(store.sessions == ["root": root, "child": ended[0], "newer": newer, "identical": closing[2], "missing": ended[3]])
    #expect(store.sessions["child"]?.canCompose == true)

    // The next snapshot carries only child. A stale reply must leave it eligible for refresh.
    store.receive(.snapshot(.with { $0.sessions = [closing[0], closing[1]] }))
    var fresh = ended[0]
    fresh.incarnation += 1
    for stale in [true, false] {
        let responder = Task { @MainActor in
            for await held in HeldStoreRPC.calls.stream {
                let call = held.call
                if stale {
                    store.receive(.snapshot(.with { $0.sessions = [root, newer, closing[2], ended[3]] }))
                }
                call.client!.urlProtocol(call, didReceive: response, cacheStoragePolicy: .notAllowed)
                call.client!.urlProtocol(call, didLoad: try Skid_V1_GetSnapshotResponse.with {
                    $0.sessions = stale ? ended : [fresh]
                }.serializedData())
                call.client!.urlProtocolDidFinishLoading(call)
                return
            }
        }
        do {
            defer { responder.cancel() } // A skipped fetch must not leave the responder waiting.
            try await store.hydrateDraftSessions()
        }
        try await responder.value
        #expect(store.sessions == ["root": root, "child": stale ? closing[0] : fresh, "newer": newer,
                                   "identical": closing[2], "missing": ended[3]])
    }
}

@Test(arguments: [false, true]) @MainActor func lateStartNeverOverwritesStreamRows(streamFirst: Bool) {
    var changes = 0
    let store = offlineStore { if case .sessionsChanged = $0 { changes += 1 } }
    var stale = row()
    stale.phase = .starting
    stale.pendingInputs = [.with { $0.inputID = "input"; $0.state = .queued }]
    var live = stale
    live.phase = .failed
    live.pendingInputs[0].state = .refused
    if streamFirst { store.receive(.sessionUpsert(live)) }
    store.insertIfAbsent(stale)
    #expect(changes == 1)
    #expect(store.sessions["a"] == (streamFirst ? live : stale))
    store.receive(.sessionUpsert(live))
    store.insertIfAbsent(stale)
    #expect(store.sessions["a"] == live && changes == (streamFirst ? 1 : 2))
    live.pendingInputs.removeAll()
    store.receive(.sessionUpsert(live))
    #expect(store.sessions["a"]?.pendingInputs.isEmpty == true)
}

@Test @MainActor func onlyDurableRootUserMessagesProveCustodyAcrossVisitsAndPages() {
    var receipts: [String] = []
    let store = offlineStore {
        if case .userMessage(let session, let id) = $0 { receipts.append(session + "/" + id) }
    }
    store.receive(.sessionUpsert(row()))
    store.selectSession("a")
    var event = reply(1)
    event.message.inputID = "input"
    store.receive(.event(event))
    event.seq = 2; event.message.role = .user; event.scopeID = "scope"
    store.receive(.event(event))
    event.scopeID = ""; event.message.partial = true
    store.receive(.event(event))
    #expect(receipts.isEmpty)
    event.message.partial = false
    store.mergeSelectedEvents([event])
    event.seq = 3; event.message.inputID = "live"
    store.receive(.event(event))
    store.selectSession(nil)
    event.seq = 4; event.message.inputID = "away"
    store.receive(.event(event))
    #expect(receipts == ["a/input", "a/live", "a/away"])
}

@Test @MainActor func selectedStartupTextBelongsToOneVisit() {
    let store = offlineStore()
    var birth = row()
    birth.phase = .starting
    store.insertIfAbsent(birth)
    store.selectSession("a", startingPromptText: "typed")
    #expect(store.selectedDocument?.startingPromptText == "typed")
    birth.updatedAtUnixMs = 10
    store.receive(.sessionUpsert(birth))
    #expect(store.selectedDocument?.startingPromptText == "typed")
    store.selectSession(nil)
    store.selectSession("a")
    #expect(store.selectedDocument?.startingPromptText == nil)
}

@Test @MainActor func lateTakeDuringClosingSettlesTheFailedTurn() throws {
    let store = offlineStore()
    store.receive(.sessionUpsert(.with { $0.sessionID = "a"; $0.phase = .closing }))
    store.selectSession("a")
    var events = [start(), end(2, failed: true), say(3, .user, "late")]
    events[2].message.inputID = "input"
    for var e in events { e.sessionID = "a"; store.receive(.event(e)) }
    let turn = try #require(store.feed.turns.first)
    #expect(turn.end == .failed(seq: 2, ms: 2000) && turn.prompt.first?.text == "late")
    #expect(store.feed.rows.count == 1)
}

@Test @MainActor func staleImplicitEndPreservesActiveTurnPartialAndNeverMatchesCut() {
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
    // Empty activeTurnID + stale turn_lifecycle whose seq equals EOF .cut(prevSeq) must NOT falsely clear partial!
    let store2 = offlineStore()
    store2.receive(.sessionUpsert(row()))
    store2.selectSession("a")
    store2.receive(.event(.with { $0.sessionID = "a"; $0.seq = 1; $0.turnID = "live"; $0.message.role = .thought; $0.message.text = "t" }))
    store2.receive(.event(partialReply))
    store2.receive(.event(.with { $0.sessionID = "a"; $0.seq = 2; $0.turnID = "wrong"; $0.turnLifecycle.started = false }))
    #expect(store2.feed.turns.first?.end == .cut(seq: 2, ms: 0))
    #expect(store2.selectedPartials[.assistant] == "partial")
    #expect(store2.firstPartialClearSeq(for: .assistant, after: 1) == nil)
}

@Test(arguments: [false, true]) @MainActor func matchingImplicitEndClearsPartialsWithoutAttention(failed: Bool) {
    let store = offlineStore()
    store.receive(.sessionUpsert(row()))
    store.selectSession("a")
    store.receive(.event(.with { $0.sessionID = "a"; $0.seq = 1; $0.message.role = .thought; $0.message.text = "thinking" }))
    store.receive(.event(partialReply))
    store.receive(.event(.with { $0.sessionID = "a"; $0.seq = 2; $0.turnID = "t"; $0.turnLifecycle.failed = failed }))
    let expected = failed ? End.failed(seq: 2, ms: 0) : .done(seq: 2, ms: 0)
    #expect(store.feed.turns.first?.end == expected && store.selectedPartials.isEmpty)
    #expect(store.firstPartialClearSeq(for: .assistant, after: 1) == 2)
}
