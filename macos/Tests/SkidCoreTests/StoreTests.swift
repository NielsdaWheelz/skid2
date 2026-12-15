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
    let store = SkidStore(client: SkidClient(baseURL: url), pageSize: 4, reconnectDelay: .zero)
    store.isForeground = true
    var notices: [SkidNotice] = []
    store.onNotice = { notices.append($0) }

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
    #expect(store.hosts["laptop"]?.online == true)
    try await waitUntil { store.quotas.map(\.profileKey) == ["local", "retired"] }
    var profile = try #require(store.hosts["laptop"]?.profiles.first)
    #expect(profile.models.isEmpty)
    profile.models = [.with {
        $0.id = "model-a"
        $0.label = "Model A"
        $0.efforts = ["low", "medium"]
        $0.isDefault = true
        $0.defaultEffort = "medium"
    }]
    var retired = try #require(store.hosts["laptop"]?.profiles.last)
    retired.unavailableReason = "signed out"
    let catalog = Skid_V1_UpdateProfilesRequest.with {
        $0.hostID = "laptop"
        $0.workerBootID = "boot"
        $0.catalogRevision = 1
        $0.profiles = [profile, retired]
    }
    try await post("skid.v1.WorkerService/UpdateProfiles", catalog.serializedData())
    try await waitUntil { store.hosts["laptop"]?.profiles == [profile, retired] }
    #expect(store.quotas.map(\.profileKey) == ["local"])
    #expect(store.sessions["a"]?.unread == true)
    #expect(store.sessions["a"]?.readSeq == 0)
    store.selectSession("a")
    #expect(store.selectedInitialReadSeq == nil)
    try await waitUntil { !store.isLoadingHistory && store.selectedEvents.count == 15 && store.sessions["a"]?.unread == false }
    #expect(store.selectedEvents.map(\.seq) == Array(1...15))
    #expect(store.selectedFeedItems.map(\.id) == Array(1...15))
    #expect(store.sessions["a"]?.readSeq == 17)
    #expect(notices.isEmpty)

    try await report(message(0, "hel", item: "u1"), message(0, "lo", item: "u2"))
    try await waitUntil { store.selectedPartials[.assistant] == "hello" }
    try await report(message(0, "thinking", item: "t0", role: .thought))
    try await waitUntil { store.selectedPartials[.thought] == "thinking" }
    #expect(store.orderedPartials.map(\.role) == [.thought, .assistant])
    #expect(store.orderedPartials.map(\.text) == ["thinking", "hello"])
    store.isForeground = false
    try await report(message(18, "hello", item: "u3"))
    try await waitUntil {
        store.selectedPartials[.assistant] == nil && store.selectedEvents.last?.message.text == "hello" && store.sessions["a"]?.unread == true
    }
    #expect(store.selectedPartials[.thought] == "thinking")
    #expect(store.selectedFeedItems.last?.id == 18)
    store.isForeground = true
    try await waitUntil { store.sessions["a"]?.unread == false }
    #expect(store.selectedInitialReadSeq == 17)
    store.isForeground = false
    store.isForeground = true
    #expect(store.selectedInitialReadSeq == nil)
    try await report(message(0, "hmm", item: "t1", role: .thought))
    try await waitUntil { store.selectedPartials[.thought] == "thinkinghmm" }
    try await report(event(19, .turnLifecycle(.with { $0.started = false })))
    try await waitUntil { store.selectedPartials.isEmpty && store.selectedEvents.last?.seq == 19 }
    #expect(store.liveCompletionCount == 1)
    #expect(notices == [SkidNotice(seq: 19, sessionID: "a", sessionTitle: "session a", kind: .turnCompleted)])
    notices.removeAll()

    // Commit inside a proven disconnect, while A can still accept worker events.
    try await post("drop")
    try await waitUntil { if case .reconnecting = store.connection { true } else { false } }
    try await report(message(20, "missed", item: "missed"))
    try await post("resume")
    try await waitUntil { store.selectedEvents.last?.seq == 20 && store.sessions["a"]?.readSeq == 20 }
    #expect(store.hosts["laptop"]?.profiles.first == profile)
    #expect(store.selectedEvents.last?.message.text == "missed")
    #expect(notices.isEmpty)
    try await post("arm")
    run.cancel()
    await run.value

    // Leave A selected across a second disconnect. A separate subscriber sees the live notices.
    let listener = SkidStore(client: store.client)
    listener.onNotice = { notices.append($0) }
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
    ])

    listening.cancel()
    await listening.value
    notices.removeAll()

    // Snapshot 26 needs pages 21…24 and 25. Check the sent watermark at the
    // loading → complete transition, before a final acknowledgement can mask an early one.
    store.onSessionsChanged = { [unowned store] _ in
        withObservationTracking {
            _ = store.isLoadingHistory
        } onChange: {
            MainActor.assumeIsolated {
                #expect(store.lastMarkReadSent == 0)
                #expect(store.selectedEvents.last?.seq == 25)
            }
        }
    }
    let resumed = Task { await store.run() }
    defer { resumed.cancel() }
    try await waitUntil { store.sessions["a"]?.readSeq == 26 && !store.isLoadingHistory }
    store.onSessionsChanged = nil
    #expect(store.selectedEvents.map(\.seq) == Array(1...15) + Array(18...25))
    #expect(store.liveCompletionCount == 1) // exit 25 arrived via history
    #expect(store.selectedFeedItems.map(\.id) == Array(1...15) + [18, 20, 21, 22, 23, 24, 25])
    #expect(notices.isEmpty)

    _ = try await store.client.markRead(.with { $0.sessionID = "b"; $0.throughSeq = 16 })
    try await waitUntil { store.sessions["b"]?.readSeq == 16 && store.sessions["b"]?.unread == true }
    store.selectSession("b")
    #expect(store.selectedInitialReadSeq == 16)
    store.selectSession("a")
    try await post("older-a")
    #expect(store.isLoadingHistory)
    #expect(store.selectedEvents.map(\.seq) == [22, 23, 24, 25])
    #expect(store.selectedFeedItems.map(\.id) == [22, 23, 24, 25])
    store.selectSession("b")
    try await waitUntil { !store.isLoadingHistory }
    #expect(store.selectedEvents.map(\.sessionID) == ["b", "b", "b"])
    #expect(store.selectedEvents.map(\.seq) == [16, 17, 26])
    #expect(store.liveCompletionCount == 0)
    #expect(store.selectedFeedItems.map(\.id) == [17, 26])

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
    #expect(store.selectedFeedItems.map(\.id) == [17, 26, 27, 28])
    let messages = store.selectedFeedItems.compactMap { item -> Skid_V1_MessageEvent? in
        if case .message(let message) = item.content { message } else { nil }
    }
    #expect(messages.map(\.role) == [.assistant, .user, .assistant])
    #expect(messages.map(\.text) == ["2", "continue", "back"])
    var turn = event(5, .turnLifecycle(.with { $0.started = true }), id: "b")
    turn.incarnation = dormant.incarnation
    turn.turnID = "t1"
    try await report(turn)
    try await waitUntil { store.openTurn?.turnID == "t1" }
    #expect(store.liveCompletionCount == 0)
    resumed.cancel()
    await resumed.value
}

@Test @MainActor func usageAcrossWake() {
    func snapshot(_ phase: Skid_V1_SessionPhase, incarnation: Int64) -> SkidStore {
        let store = SkidStore(client: SkidClient(baseURL: URL(fileURLWithPath: "/")))
        store.acceptStarted(.with { $0.sessionID = "a"; $0.phase = phase; $0.incarnation = incarnation })
        store.selectSession("a")
        store.mergeSelectedEvents([.with { $0.sessionID = "a"; $0.seq = 2; $0.usageUpdated.inputTokens = 42 }])
        return store
    }
    #expect(snapshot(.idle, incarnation: 0).latestUsage?.inputTokens == 42)
    #expect(snapshot(.ended, incarnation: 3).latestUsage?.inputTokens == 42)
    let store = snapshot(.starting, incarnation: 3)
    #expect(store.latestUsage == nil)
    store.mergeSelectedEvents([.with { $0.sessionID = "a"; $0.seq = 4; $0.incarnation = 3; $0.usageUpdated.inputTokens = 7 }])
    #expect(store.latestUsage?.inputTokens == 7)
}

@Test @MainActor func startReceiptUpgradesStarting() {
    let store = SkidStore(client: SkidClient(baseURL: URL(fileURLWithPath: "/")))
    store.acceptStarted(.with { $0.sessionID = "a"; $0.phase = .starting })
    store.acceptStarted(.with { $0.sessionID = "a"; $0.phase = .idle })
    #expect(store.sessions["a"]?.phase == .idle)
}

@Test @MainActor func feedIgnoresReplayMetadataAndStaleTurnCompletion() {
    let store = SkidStore(client: SkidClient(baseURL: URL(fileURLWithPath: "/")))
    store.acceptStarted(.with { $0.sessionID = "a"; $0.phase = .working; $0.incarnation = 4 })
    store.selectSession("a")
    let start = Skid_V1_SessionEvent.with {
        $0.sessionID = "a"; $0.incarnation = 4; $0.seq = 5; $0.turnID = "current"
        $0.turnLifecycle.started = true; $0.tsUnixMs = 1234
    }
    store.mergeSelectedEvents([start])
    let version = store.eventsVersion
    store.mergeSelectedEvents([start, .with { $0.seq = 6; $0.usageUpdated = .init() }])
    store.mergeSelectedEvents([start])
    #expect(store.eventsVersion == version)
    var end = start
    end.seq = 7
    end.turnID = "older"
    end.turnLifecycle.started = false
    store.mergeSelectedEvents([end])
    #expect(store.openTurn == nil)
    #expect(buildFeed(orderedEvents: store.selectedEvents).openTurn == start)
    end.seq = 8
    end.turnID = start.turnID
    store.mergeSelectedEvents([end])
    #expect(buildFeed(orderedEvents: store.selectedEvents).openTurn == nil)
}
