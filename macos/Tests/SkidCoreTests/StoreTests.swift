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

@Test(.enabled(if: ProcessInfo.processInfo.environment["SKID_TEST_STORE_HUB_URL"] != nil), .timeLimit(.minutes(1)))
@MainActor func liveStore() async throws {
    let address = try #require(ProcessInfo.processInfo.environment["SKID_TEST_STORE_HUB_URL"])
    let url = try #require(URL(string: address))
    var notices: [SkidNotice] = []
    weak var visible: SkidStore?
    let store = SkidStore(client: SkidClient(baseURL: url), pageSize: 4, reconnectDelay: .zero) { event in
        switch event {
        case .notice(let notice): notices.append(notice)
        case .sessionsChanged(_, true): visible?.recordDisplayedTail()
        default: break
        }
    }
    visible = store

    // Like the window task, acknowledge only the selected session's complete, visible tail.
    func markRead(_ seq: Int64) async throws {
        try await waitUntil {
            store.connection == .connected && store.history == .complete && store.selectedSession?.unread == true
        }
        let id = try #require(store.selectedSessionID)
        let tail = try #require(store.selectedEvents.last?.seq)
        try #require(tail == seq)
        _ = try await store.client.markRead(.with { $0.sessionID = id; $0.throughSeq = tail })
        try await waitUntil { store.sessions[id]?.readSeq == seq && store.sessions[id]?.unread == false }
    }

    @discardableResult
    func post(_ path: String, _ body: Data = Data()) async throws -> Data {
        var req = URLRequest(url: url.appending(path: path), timeoutInterval: 5)
        req.httpMethod = "POST"
        req.httpBody = body
        req.setValue("application/proto", forHTTPHeaderField: "Content-Type")
        let (data, response) = try await URLSession.shared.data(for: req)
        try #require((response as? HTTPURLResponse)?.statusCode == 200, "failed \(path): \(String(decoding: data, as: UTF8.self))")
        return data
    }

    func report(_ events: Skid_V1_SessionEvent...) async throws {
        let req = Skid_V1_ReportEventsRequest.with {
            $0.hostID = "laptop"
            $0.workerBootID = "boot"
            $0.events = events
        }
        let data = try await post("skid.v1.WorkerService/ReportEvents", req.serializedData())
        let response = try Skid_V1_ReportEventsResponse(serializedBytes: data)
        try #require(response.fencedSessionIds.isEmpty)
    }

    func event(_ seq: Int64, _ payload: Skid_V1_SessionEvent.OneOf_Payload, id: String = "a", item: String = "") -> Skid_V1_SessionEvent {
        .with {
            $0.sessionID = id
            $0.workerSeq = seq
            $0.itemID = item
            $0.payload = payload
        }
    }

    func message(_ seq: Int64, _ text: String, item: String, role: Skid_V1_MessageRole = .assistant) -> Skid_V1_SessionEvent {
        event(seq, .message(.with {
            $0.text = text
            $0.role = role
            $0.partial = seq == 0
        }), item: item)
    }

    let run = Task { await store.run() }
    defer { run.cancel() }
    try await waitUntil { store.connection == .connected && store.sessions.count == 2 }
    #expect(store.hosts[RawUTF8("laptop")]?.online == true)
    try await waitUntil { store.quotas.map(\.profileKey) == ["local", "retired"] }
    #expect(store.quotas.allSatisfy { $0.hasRemainingPercent && $0.remainingPercent == 0 })
    var profile = try #require(store.hosts[RawUTF8("laptop")]?.profiles.first)
    #expect(profile.models.isEmpty)
    profile.models = [.with {
        $0.id = "model-a"
        $0.label = "Model A"
        $0.efforts = ["low", "medium"]
        $0.isDefault = true
        $0.defaultEffort = "medium"
    }]
    var retired = try #require(store.hosts[RawUTF8("laptop")]?.profiles.last)
    retired.unavailableReason = "signed out"
    let catalog = Skid_V1_UpdateProfilesRequest.with {
        $0.hostID = "laptop"
        $0.workerBootID = "boot"
        $0.catalogRevision = 1
        $0.profiles = [profile, retired]
    }
    try await post("skid.v1.WorkerService/UpdateProfiles", catalog.serializedData())
    try await waitUntil { store.hosts[RawUTF8("laptop")]?.profiles == [profile, retired] }
    #expect(store.quotas.map(\.profileKey) == ["local"])
    #expect(store.sessions["a"]?.unread == true)
    #expect(store.sessions["a"]?.readSeq == 0)
    store.selectSession("a")
    #expect(store.selectedInitialReadSeq == nil)
    try await markRead(15)
    #expect(store.selectedEvents.map(\.seq) == Array(1...15))
    #expect(store.feed.items.map(\.id) == Array(1...15))
    #expect(store.sessions["a"]?.readSeq == 15)
    #expect(notices.isEmpty)

    try await report(message(0, "hel", item: "u1"), message(0, "lo", item: "u2"))
    try await waitUntil { store.selectedPartials[.assistant] == "hello" }
    try await report(message(0, "thinking", item: "t0", role: .thought))
    try await waitUntil { store.selectedPartials[.thought] == "thinking" }
    #expect(store.selectedPartials == [.thought: "thinking", .assistant: "hello"])
    #expect(store.streamSeq == 17)
    store.recordDisplayedTail()
    try await report(message(18, "hello", item: "u3"))
    try await waitUntil {
        store.selectedPartials[.assistant] == nil && store.selectedEvents.last?.message.text == "hello" && store.sessions["a"]?.unread == true
    }
    #expect(store.selectedPartials[.thought] == "thinking")
    #expect(store.feed.items.last?.id == 18)
    store.captureUnreadBoundary()
    try await markRead(18)
    #expect(store.selectedInitialReadSeq == 15)
    store.recordDisplayedTail()
    store.captureUnreadBoundary()
    #expect(store.selectedInitialReadSeq == 15)
    try await report(message(0, "hmm", item: "t1", role: .thought))
    try await waitUntil { store.selectedPartials[.thought] == "thinkinghmm" }
    try await report(event(19, .turnLifecycle(.with { $0.started = false })))
    try await waitUntil { store.selectedPartials.isEmpty && store.selectedEvents.last?.seq == 19 }
    #expect(notices == [SkidNotice(seq: 19, sessionID: "a", sessionTitle: "session a", kind: .turnCompleted)])
    notices.removeAll()

    // Commit inside a proven disconnect, while A can still accept worker events.
    try await post("drop")
    try await waitUntil { if case .reconnecting = store.connection { true } else { false } }
    try await report(message(20, "missed", item: "missed"))
    try await post("resume")
    try await markRead(20)
    #expect(store.hosts[RawUTF8("laptop")]?.profiles.first == profile)
    #expect(store.selectedEvents.last?.message.text == "missed")
    #expect(notices.isEmpty)
    try await post("arm")
    run.cancel()
    await run.value

    // Leave A selected across a second disconnect. A separate subscriber sees the live notices.
    let listener = SkidStore(client: store.client) { event in
        if case .notice(let notice) = event { notices.append(notice) }
    }
    let listening = Task { await listener.run() }
    defer { listening.cancel() }
    try await waitUntil { listener.connection == .connected }
    try await report(event(21, .error(.with { $0.message = "missed-error" })), event(22, .error(.with { $0.message = "after reconnect" })))

    let opened = Skid_V1_Interaction.with {
        $0.sessionID = "a"
        $0.providerRequestID = "question"
        $0.isBlocking = true
        $0.question = .init()
    }
    try await report(event(23, .interactionOpened(opened)), event(24, .error(.with { $0.message = "live error" })),
                     event(25, .sessionExited(.with { $0.ok = true; $0.reason = "done" })))
    try await waitUntil { listener.sessions["a"]?.phase == .ended }
    _ = try await store.client.closeSession(.with { $0.sessionID = "b" })
    try await waitUntil { listener.sessions["b"]?.phase == .closing }
    try await report(event(3, .sessionExited(.with { $0.reason = "stopped" }), id: "b"))
    try await waitUntil { listener.sessions["b"]?.phase == .ended }
    #expect(notices == [
        SkidNotice(seq: 21, sessionID: "a", sessionTitle: "session a", kind: .error("missed-error")),
        SkidNotice(seq: 22, sessionID: "a", sessionTitle: "session a", kind: .error("after reconnect")),
        SkidNotice(seq: 23, sessionID: "a", sessionTitle: "session a", kind: .interactionOpened(opened)),
        SkidNotice(seq: 24, sessionID: "a", sessionTitle: "session a", kind: .error("live error")),
        SkidNotice(seq: 25, sessionID: "a", sessionTitle: "session a", kind: .sessionExited(ok: true, reason: "done")),
        SkidNotice(seq: 26, sessionID: "b", sessionTitle: "session b", kind: .sessionExited(ok: false, reason: "stopped")),
    ])

    listening.cancel()
    await listening.value
    notices.removeAll()

    // Snapshot 26 walks A's gap backwards, never acknowledging B's exit.
    let resumed = Task { await store.run() }
    defer { resumed.cancel() }
    try await markRead(25)
    #expect(store.selectedInitialReadSeq == 15)
    #expect(store.selectedEvents.map(\.seq) == Array(1...15) + Array(18...25))
    #expect(store.feed.items.map(\.id) == Array(1...15) + [18, 20, 21, 22, 24, 25])
    #expect(notices.isEmpty)

    _ = try await store.client.markRead(.with { $0.sessionID = "b"; $0.throughSeq = 16 })
    try await waitUntil { store.sessions["b"]?.readSeq == 16 && store.sessions["b"]?.unread == true }
    store.selectSession("b")
    #expect(store.selectedInitialReadSeq == nil)
    store.selectSession("a")
    try await post("older-a")
    guard case .loading = store.history else { Issue.record("older page should still be held"); return }
    #expect(store.selectedEvents.map(\.seq) == [22, 23, 24, 25])
    #expect(store.feed.items.map(\.id) == [22, 24, 25])
    store.selectSession("b")
    try await waitUntil { store.history == .complete }
    #expect(store.selectedInitialReadSeq == 16)
    #expect(store.selectedEvents.map(\.sessionID) == ["b", "b", "b"])
    #expect(store.selectedEvents.map(\.seq) == [16, 17, 26])
    #expect(store.feed.items.map(\.id) == [17, 26])

    let dormant = try #require(store.sessions["b"])
    try #require(dormant.canSendMessage && dormant.incarnation == 26)
    let response = try await store.client.sendMessage(.with { $0.sessionID = "b"; $0.text = "continue" })
    #expect(response.turnID == "wake")
    try await waitUntil { store.sessions["b"]?.phase == .idle }
    var reply = event(4, .message(.with { $0.role = .assistant; $0.text = "back" }), id: "b")
    reply.incarnation = dormant.incarnation
    try await report(reply)
    try await waitUntil { store.selectedEvents.last?.message.text == "back" }
    #expect(store.selectedSessionID == "b" && store.sessions.count == 2)
    #expect(store.sessions["b"]?.nativeID == "thread-b")
    #expect(store.selectedEvents.map(\.seq) == [16, 17, 26, 27, 28])
    #expect(store.feed.items.map(\.id) == [17, 26, 27, 28])
    let messages = store.feed.items.compactMap { item -> Skid_V1_MessageEvent? in
        if case .message(let message) = item.content { message } else { nil }
    }
    #expect(messages.map(\.role) == [.assistant, .user, .assistant])
    #expect(messages.map(\.text) == ["2", "continue", "back"])
    var turn = event(5, .turnLifecycle(.with { $0.started = true }), id: "b")
    turn.incarnation = dormant.incarnation
    turn.turnID = "t1"
    turn.tsUnixMs = 1234
    var usage = event(6, .usageUpdated(.with { $0.contextUsed = 12; $0.contextSize = 80 }), id: "b")
    usage.incarnation = dormant.incarnation
    try await report(turn, usage)
    try await waitUntil { store.openTurn?.turnID == "t1" && store.sessions["b"]?.phase == .working }
    let current = try #require(store.sessions["b"])
    #expect(current.activeTurnID == "t1" && current.activeTurnStartedAtUnixMs == 1234)
    #expect(current.contextUsed == 12 && current.contextSize == 80)
    resumed.cancel()
    await resumed.value
}

@Test @MainActor func usageAcrossWake() {
    func snapshot(_ phase: Skid_V1_SessionPhase, incarnation: Int64) -> SkidStore {
        let store = offlineStore()
        store.receive(.sessionUpsert(.with { $0.sessionID = "a"; $0.phase = phase; $0.incarnation = incarnation }))
        store.selectSession("a")
        store.mergeSelectedEvents([.with { $0.sessionID = "a"; $0.seq = 2; $0.usageUpdated.contextUsed = 42 }])
        return store
    }
    #expect(snapshot(.idle, incarnation: 0).latestUsage?.contextUsed == 42)
    #expect(snapshot(.ended, incarnation: 3).latestUsage?.contextUsed == 42)
    let store = snapshot(.starting, incarnation: 3)
    #expect(store.latestUsage == nil)
    store.mergeSelectedEvents([.with { $0.sessionID = "a"; $0.seq = 4; $0.incarnation = 3; $0.usageUpdated.contextUsed = 7 }])
    #expect(store.latestUsage?.contextUsed == 7)
}

@Test @MainActor func feedIgnoresReplayMetadataAndStaleTurnCompletion() {
    let store = offlineStore()
    store.receive(.sessionUpsert(.with { $0.sessionID = "a"; $0.phase = .working; $0.incarnation = 4 }))
    store.selectSession("a")
    let start = Skid_V1_SessionEvent.with {
        $0.sessionID = "a"; $0.incarnation = 4; $0.seq = 5; $0.turnID = "current"
        $0.turnLifecycle.started = true; $0.tsUnixMs = 1234
    }
    store.mergeSelectedEvents([start])
    let projection = store.feed
    store.mergeSelectedEvents([start, .with { $0.seq = 6; $0.usageUpdated = .init() }])
    store.mergeSelectedEvents([start])
    #expect(store.feed === projection)
    var tool = start
    tool.seq = 7
    tool.toolCall.status = .inProgress
    tool.itemID = "X"
    store.mergeSelectedEvents([tool])
    var end = start
    end.seq = 8
    end.turnID = "older"
    end.turnLifecycle.started = false
    var notices: [SkidNotice] = []
    let liveStore = offlineStore { if case .notice(let n) = $0 { notices.append(n) } }
    liveStore.receive(.sessionUpsert(.with { $0.sessionID = "a"; $0.phase = .working; $0.incarnation = 4 }))
    liveStore.selectSession("a")
    liveStore.receive(.event(start))
    liveStore.receive(.event(.with {
        $0.sessionID = "a"; $0.incarnation = 4; $0.seq = 6
        $0.message.role = .assistant; $0.message.partial = true; $0.message.text = "streaming"
    }))
    liveStore.receive(.event(end))
    #expect(liveStore.selectedPartials[.assistant] == "streaming")
    #expect(notices.isEmpty)
    store.mergeSelectedEvents([end])
    #expect(store.openTurn == nil)
    #expect(store.feed.openTurn == start)
    guard case .work(let live) = store.feed.items.first?.content else { Issue.record(); return }
    #expect(live.isLive && !live.isStopped)
    tool.seq = 9
    tool.toolCall.status = .completed
    end.seq = 10
    end.turnID = start.turnID
    store.mergeSelectedEvents([tool])
    guard case .work(let done) = store.feed.items.first?.content,
          case .step(let x) = done.entries.first else { Issue.record(); return }
    #expect(done.stepCount == 1 && x.id == 7 && x.state == .completed)
    store.mergeSelectedEvents([end])
    #expect(store.feed.openTurn == nil)
}

@Test func trailingThoughtStaysLiveUntilFlushed() {
    let events: [Skid_V1_SessionEvent] = [.with { $0.seq = 1; $0.toolCall.status = .completed }, reply(2, .thought)]
    guard case .work(let live) = buildFeed(orderedEvents: events).items.first?.content else { Issue.record(); return }
    #expect(live.isLive)
    var message = reply(3)
    message.tsUnixMs = 5000
    guard case .work(let done) = buildFeed(orderedEvents: events + [message]).items.first?.content else { Issue.record(); return }
    #expect(done.finishedAtMs == 5000)
}

@Test func turnStartClosesOrphanedWork() {
    let start = Skid_V1_SessionEvent.with { $0.seq = 2; $0.tsUnixMs = 4000; $0.turnLifecycle.started = true }
    let feed = buildFeed(orderedEvents: [.with { $0.seq = 1; $0.toolCall.status = .unspecified }, start])
    guard case .work(let run) = feed.items.first?.content else { Issue.record(); return }
    #expect(run.isStopped && run.finishedAtMs == 4000 && feed.openTurn == start)
}

@MainActor private func offlineStore(onEvent: @escaping @MainActor (SkidStoreEvent) -> Void = { _ in }) -> SkidStore {
    SkidStore(client: SkidClient(baseURL: URL(fileURLWithPath: "/")), onEvent: onEvent)
}

private func row(_ id: String = "a", read: Int64 = 0, unread: Bool = false) -> Skid_V1_Session {
    .with { $0.sessionID = id; $0.phase = .idle; $0.readSeq = read; $0.unread = unread }
}

private func reply(_ seq: Int64, _ role: Skid_V1_MessageRole = .assistant, id: String = "a") -> Skid_V1_SessionEvent {
    .with { $0.sessionID = id; $0.seq = seq; $0.message.role = role }
}

// Each page is available only at its exact wire cursors. The live event at 9 arrives before page one.
private final class HistoryProtocol: URLProtocol, @unchecked Sendable {
    override class func canInit(with request: URLRequest) -> Bool { true }
    override class func canonicalRequest(for request: URLRequest) -> URLRequest { request }
    override func stopLoading() {}

    override func startLoading() {
        var page = Skid_V1_GetEventsResponse()
        do {
            var body = request.httpBody ?? Data()
            if let stream = request.httpBodyStream {
                stream.open()
                defer { stream.close() }
                var bytes = [UInt8](repeating: 0, count: 64)
                while case let count = stream.read(&bytes, maxLength: bytes.count), count > 0 {
                    body.append(contentsOf: bytes.prefix(count))
                }
            }
            let q = try Skid_V1_GetEventsRequest(serializedBytes: body)
            switch (q.beforeSeq, q.afterSeq) {
            case (9, 0): page.events = [reply(7), reply(8)]; page.hasMore_p = true
            case (7, 0): page.events = [reply(5), reply(6)]
            case (13, 9): page.events = [reply(11)]
            case (Int64.max, 11): page.events = [reply(14)]
            default: Issue.record("unexpected history cursors \(q.beforeSeq), \(q.afterSeq)")
            }
            let response = HTTPURLResponse(url: request.url!, statusCode: 200, httpVersion: nil,
                                          headerFields: ["Content-Type": "application/proto"])!
            client?.urlProtocol(self, didReceive: response, cacheStoragePolicy: .notAllowed)
            client?.urlProtocol(self, didLoad: try page.serializedData())
            client?.urlProtocolDidFinishLoading(self)
        } catch { client?.urlProtocol(self, didFailWithError: error) }
    }
}

@Test(.timeLimit(.minutes(1))) @MainActor func boundedHistoryRequests() async throws {
    let config = URLSessionConfiguration.ephemeral
    config.protocolClasses = [HistoryProtocol.self]
    let client = SkidClient(baseURL: URL(string: "https://test.invalid")!, configuration: config, openingTimeout: .seconds(1))
    let store = SkidStore(client: client, pageSize: 2) { _ in }
    store.receive(.snapshot(.with { $0.sessions = [row(read: 5, unread: true)]; $0.latestSeq = 8 }))
    store.selectSession("a")
    store.receive(.event(reply(9)))
    try await waitUntil { store.history == .complete }
    try #require(store.selectedEvents.map(\.seq) == [5, 6, 7, 8, 9])
    #expect(store.selectedInitialReadSeq == 5)
    for end: Int64 in [12, .max] {
        store.receive(.snapshot(.with { $0.sessions = [row(read: 9, unread: true)]; $0.latestSeq = end }))
        try await waitUntil { store.history == .complete }
    }
    #expect(store.selectedEvents.map(\.seq) == [5, 6, 7, 8, 9, 11, 14])
    #expect(store.selectedInitialReadSeq == 5 && store.streamSeq == .max)
}

@Test @MainActor func streamAuthorityAndVisits() {
    var old: [String?] = [], updated: [RawUTF8] = []
    let store = offlineStore { event in
        switch event {
        case .sessionsChanged(let selected, _): old.append(selected?.sessionID)
        case .hostUpdated(let host): updated.append(RawUTF8(host.hostID))
        default: break
        }
    }
    let host = Skid_V1_HostInfo.with { $0.hostID = "é"; $0.online = true }
    let other = Skid_V1_HostInfo.with { $0.hostID = "e\u{301}" }
    store.receive(.snapshot(.with { $0.hosts = [host, other]; $0.sessions = [row(), row("b")]; $0.latestSeq = 10 }))
    store.receive(.hostUpdated(host))
    store.receive(.hostUpdated(host))
    store.receive(.hostUpdated(other))
    #expect(updated == [RawUTF8("é"), RawUTF8("é"), RawUTF8(other.hostID)])
    #expect(store.hosts.count == 2 && store.hosts[RawUTF8("e\u{301}")]?.online == false)
    store.selectSession("a")
    store.selectSession("b")
    store.selectSession("a")
    store.selectSession("a")
    #expect(store.visitID == 3 && store.streamSeq == 10)
    store.receive(.event(.with { $0.sessionID = "a"; $0.message.partial = true; $0.message.role = .assistant; $0.message.text = "partial" }))
    #expect(store.streamSeq == 10 && store.selectedSession?.unread == false)
    store.receive(.event(reply(11, id: "b")))
    #expect(store.streamSeq == 11 && store.sessions["b"]?.unread == true && store.selectedEvents.isEmpty)
    store.receive(.event(reply(12)))
    #expect(store.streamSeq == 12 && store.selectedSession?.unread == true)
    store.receive(.event(reply(13, id: "unknown")))
    #expect(store.streamSeq == 13 && store.sessions["unknown"] == nil)
    store.receive(.sessionUpsert(row("b", read: 11)))
    store.receive(.readUpdated(.with { $0.sessionID = "a"; $0.readSeq = 14 }))
    #expect(old == [nil, "a", "a"])
    store.receive(.event(reply(14)))
    #expect(store.selectedSession?.unread == false)
    store.receive(.snapshot(.with { $0.sessions = [row("b")]; $0.latestSeq = 20 }))
    #expect(old == [nil, "a", "a", "a"])
    #expect(store.selectedSessionID == nil && store.visitID == 4 && store.streamSeq == 20)
    #expect(store.feed.items.isEmpty && store.selectedEvents.isEmpty && store.selectedPartials.isEmpty)
    #expect(store.history == .incomplete() && store.readBoundary == .tracking(displayedThrough: 0))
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

@Test @MainActor func onlyTranscriptAttentionFixesDivider() {
    let dock: [Skid_V1_Interaction] = [.with { $0.permission = .init() }, .with { $0.question = .init() }, .with { $0.planExit = .init() }]
    for card in dock {
        let store = offlineStore()
        store.receive(.sessionUpsert(row(read: 5)))
        store.selectSession("a")
        let ask = Skid_V1_SessionEvent.with { $0.seq = 6; $0.sessionID = "a"; $0.interactionOpened = card }
        store.receive(.event(ask))
        #expect(store.selectedSession?.unread == true && !ask.isTranscriptAttention)
        store.captureUnreadBoundary()
        store.receive(.event(reply(7, .user)))
        store.captureUnreadBoundary()
        #expect(store.readBoundary == .tracking(displayedThrough: 0))
        // A visible reply while the dock waits is seen, even before MarkRead returns.
        store.receive(.event(reply(8)))
        store.recordDisplayedTail()
        store.captureUnreadBoundary()
        #expect(store.readBoundary == .tracking(displayedThrough: 8))
        store.receive(.event(reply(9, .childReport)))
        store.captureUnreadBoundary()
        #expect(store.selectedInitialReadSeq == 8)
        store.receive(.readUpdated(.with { $0.sessionID = "a"; $0.readSeq = 9 }))
        store.recordDisplayedTail()
        store.captureUnreadBoundary()
        #expect(store.selectedInitialReadSeq == 8)
    }
    let visible: [Skid_V1_SessionEvent] = [.with { $0.error = .init() }, .with { $0.sessionExited = .init() },
        .with { $0.interactionOpened.planExit.planMarkdown = "# plan" }, reply(1), reply(2, .childReport)]
    #expect(visible.allSatisfy { $0.isAttention && $0.isTranscriptAttention })
    #expect(!reply(3, .thought).isAttention && !reply(4, .user).isAttention)
}

@Test @MainActor func initialBackfillExcludesLiveAttention() {
    let store = offlineStore()
    store.receive(.sessionUpsert(row(read: 4, unread: true)))
    store.selectSession("a")
    #expect(store.history == .incomplete(catchupFloor: 4))
    #expect(store.selectedInitialReadSeq == nil)
    store.receive(.event(reply(9)))
    let dock = Skid_V1_SessionEvent.with { $0.seq = 7; $0.interactionOpened.permission = .init() }
    store.mergeSelectedEvents([dock, reply(8, .user)], catchupFloor: store.history.catchupFloor)
    #expect(store.selectedInitialReadSeq == nil)
    store.mergeSelectedEvents([reply(4), reply(5), reply(6)], catchupFloor: store.history.catchupFloor)
    #expect(store.selectedInitialReadSeq == 4)
    #expect(store.selectedEvents.map(\.seq) == [4, 5, 6, 7, 8, 9])
    store.selectSession(nil)
    #expect(store.history.catchupFloor == nil && store.selectedInitialReadSeq == nil)
}

@Test @MainActor func snapshotReconcilesAnotherReadersAcknowledgement() {
    let store = offlineStore()
    defer { store.selectSession(nil) }
    store.receive(.sessionUpsert(row(read: 2, unread: true)))
    store.selectSession("a")
    store.receive(.snapshot(.with { $0.sessions = [row(read: 6)]; $0.latestSeq = 6 }))
    #expect(store.history.catchupFloor == nil && store.selectedInitialReadSeq == nil)
    store.mergeSelectedEvents([reply(3), reply(6)], catchupFloor: store.history.catchupFloor)
    #expect(store.selectedInitialReadSeq == nil)
    store.receive(.snapshot(.with { $0.sessions = [row(read: 6, unread: true)]; $0.latestSeq = 10 }))
    #expect(store.history.catchupFloor == 6)
    store.receive(.readUpdated(.with { $0.sessionID = "a"; $0.readSeq = 8; $0.unread = true }))
    store.mergeSelectedEvents([reply(7), reply(8), reply(9), reply(10)], catchupFloor: store.history.catchupFloor)
    #expect(store.selectedInitialReadSeq == 8)
    store.receive(.snapshot(.with { $0.sessions = [row(read: 10)]; $0.latestSeq = 10 }))
    #expect(store.history.catchupFloor == nil && store.selectedInitialReadSeq == 8)
}

@Test @MainActor func interruptedReverseWalkLowersDividerBeforeCompletion() async {
    weak var visible: SkidStore?
    let store = offlineStore { event in
        if case .sessionsChanged(_, true) = event { visible?.recordDisplayedTail() }
    }
    visible = store
    defer { store.selectSession(nil) }
    store.receive(.sessionUpsert(row(read: 2)))
    store.selectSession("a")
    store.receive(.event(reply(5)))
    store.receive(.snapshot(.with { $0.sessions = [row(read: 2, unread: true)]; $0.latestSeq = 8 }))
    #expect(store.history.catchupFloor == 5 && store.readBoundary == .tracking(displayedThrough: 5))
    // No page returned yet. A live reply is seen, then the stream reconnects again.
    store.receive(.event(reply(9)))
    store.receive(.snapshot(.with { $0.sessions = [row(read: 2, unread: true)]; $0.latestSeq = 12 }))
    #expect(store.history.catchupFloor == 5 && store.readBoundary == .tracking(displayedThrough: 9))
    store.mergeSelectedEvents([reply(9), reply(10), reply(11), reply(12)], catchupFloor: store.history.catchupFloor)
    #expect(store.selectedInitialReadSeq == 9)
    // A cancelled run must transfer the unfinished floor even after a divider is fixed.
    let run = Task { await store.run() }
    run.cancel()
    await run.value
    #expect(store.history == .incomplete(catchupFloor: 5))
    #expect(store.selectedInitialReadSeq == 9)
    store.receive(.snapshot(.with { $0.sessions = [row(read: 2, unread: true)]; $0.latestSeq = 12 }))
    #expect(store.history.catchupFloor == 5)
    store.mergeSelectedEvents([reply(6), reply(7), reply(8)], catchupFloor: store.history.catchupFloor)
    #expect(store.selectedInitialReadSeq == 5)
    store.receive(.snapshot(.with { $0.sessions = [row(read: 2, unread: true)]; $0.latestSeq = 13 }))
    #expect(store.selectedInitialReadSeq == 5 && store.history.catchupFloor == 5)
}

@Test @MainActor func hideAndReturnDuringCatchup() {
    let store = offlineStore()
    defer { store.selectSession(nil) }
    store.receive(.sessionUpsert(row(read: 5)))
    store.selectSession("a")
    store.receive(.event(reply(6)))
    store.recordDisplayedTail()
    store.receive(.snapshot(.with { $0.sessions = [row(read: 5, unread: true)]; $0.latestSeq = 7 }))
    store.captureUnreadBoundary()
    #expect(store.selectedInitialReadSeq == nil)
    store.receive(.event(reply(8)))
    store.recordDisplayedTail()
    store.receive(.snapshot(.with { $0.sessions = [row(read: 5, unread: true)]; $0.latestSeq = 8 }))
    store.mergeSelectedEvents([reply(7, .user), reply(8)], catchupFloor: store.history.catchupFloor)
    #expect(store.selectedInitialReadSeq == nil)
    #expect(store.readBoundary == .tracking(displayedThrough: 8))
}
