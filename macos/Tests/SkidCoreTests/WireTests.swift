import Foundation
@testable import SkidCore
import Testing

let factoryURL = ProcessInfo.processInfo.environment["SKID_TEST_FACTORY_URL"].flatMap(URL.init(string:))

@discardableResult func post(_ url: URL, _ path: String) async throws -> Data {
    var request = URLRequest(url: try #require(URL(string: path, relativeTo: url)), timeoutInterval: 15)
    request.httpMethod = "POST"
    let (data, response) = try await URLSession.shared.data(for: request)
    try #require((response as? HTTPURLResponse)?.statusCode == 200, "failed \(path)")
    return data
}

struct LiveStack: Decodable {
    let hub_url: URL
    let unauth_url, raw_url: URL?
    let repo_dir, session_id: String

    static func make(_ path: String = "stack") async throws -> Self {
        let data = try await post(#require(factoryURL), path)
        return try JSONDecoder().decode(Self.self, from: data)
    }
}

private func rawServer() async throws -> URL {
    struct Endpoint: Decodable { let raw_url: URL }
    return try JSONDecoder().decode(Endpoint.self, from: await post(#require(factoryURL), "raw")).raw_url
}

@Test(.enabled(if: factoryURL != nil), .timeLimit(.minutes(1)))
func swiftWire() async throws {
    let stack = try await LiveStack.make("stack?unauth=1")
    let client = SkidClient(baseURL: stack.hub_url)
    let unauthorized = SkidClient(baseURL: try #require(stack.unauth_url))
    let raw = try #require(stack.raw_url), sessionID = stack.session_id
    let snapshot = try await client.getSnapshot(.init())
    #expect(snapshot.sessions.map(\.sessionID) == [sessionID])
    #expect(snapshot.sessions.first?.contextUsed == 18682)
    let history = try await client.getEvents(.with { $0.sessionID = sessionID })
    #expect(history.events.last?.seq == snapshot.latestSeq)
    #expect(history.events.contains { $0.message.text == "ok" })

    func rename(_ id: String, _ title: String) async throws -> Skid_V1_RenameSessionResponse {
        try await client.renameSession(.with {
            $0.sessionID = id
            $0.manualTitle = title
        })
    }
    await #expect(throws: SkidError.refusal(.notFound, "not found")) { try await rename("missing", "title") }
    await #expect(throws: SkidError.refusal(.invalidArgument, "invalid title")) { try await rename(sessionID, "\n") }
    let denied = SkidError.refusal(.unauthenticated, "unknown tailnet peer")
    await #expect(throws: denied) { try await unauthorized.getSnapshot(.init()) }
    await #expect(throws: denied) {
        var iterator = unauthorized.subscribeEvents(.init()).makeAsyncIterator()
        return try await iterator.next()
    }

    let live = client.subscribeEvents(.with { $0.afterSeq = snapshot.latestSeq - 1 })
    var iterator = live.makeAsyncIterator()
    // Catalog and quota frames may precede replay or interleave with live events.
    func nextEvent() async throws -> Skid_V1_SessionEvent {
        while true {
            let frame = try #require(try await iterator.next())
            if case .event(let event) = frame.update { return event }
        }
    }
    #expect(try await nextEvent() == history.events.last)
    let renamed = try await rename(sessionID, "new title")
    #expect(renamed.title == "new title")
    let update = try await nextEvent()
    #expect(update.seq == snapshot.latestSeq + 1 && update.sessionID == sessionID)
    #expect(update.titleUpdated.title == renamed.title)
    let consumer = Task { while try await iterator.next() != nil {} }
    consumer.cancel()
    try await consumer.value
    defer { withExtendedLifetime((live, client)) {} }

    // The Go fixture serves this response only after it observes the live request's cancellation.
    let chunked = SkidClient(baseURL: raw.appending(path: "chunked", directoryHint: .isDirectory))
    var chunks = chunked.subscribeEvents(.init()).makeAsyncIterator()
    let message = try #require(try await chunks.next())
    #expect(message.event.message.text == "seed")
    #expect(try await chunks.next() == nil)

    await #expect(throws: SkidError.refusal(.invalidArgument, "negative sequence")) {
        var iterator = client.subscribeEvents(.with { $0.afterSeq = -1 }).makeAsyncIterator()
        return try await iterator.next()
    }
    let truncated = SkidClient(baseURL: raw.appending(path: "truncated"))
    var incomplete = truncated.subscribeEvents(.init()).makeAsyncIterator()
    let prefix = try #require(try await incomplete.next())
    #expect(prefix == message)
    await #expect(throws: SkidError.protocolError("unexpected end of stream")) { try await incomplete.next() }

    let forbidden = SkidClient(baseURL: raw.appending(path: "forbidden"))
    let forbiddenError = SkidError.http(status: 403, message: "browser origin forbidden")
    await #expect(throws: forbiddenError) { try await forbidden.getSnapshot(.init()) }
    await #expect(throws: forbiddenError) {
        var iterator = forbidden.subscribeEvents(.init()).makeAsyncIterator()
        return try await iterator.next()
    }
}

@Test(.enabled(if: factoryURL != nil), .timeLimit(.minutes(1)),
      arguments: ["headers", "partial", "end-stall", "live-end-stall", "snapshot-end-stall", "error", "live-error", "opened"])
func openingWatchdog(_ mode: String) async throws {
    let raw = try await rawServer()
    let client = SkidClient(baseURL: raw.appending(path: mode), configuration: .ephemeral, openingTimeout: .milliseconds(500))
    var request = Skid_V1_SubscribeEventsRequest()
    if !mode.hasPrefix("live-") { request.snapshot = .init() }
    var iterator = client.subscribeEvents(request).makeAsyncIterator()
    if mode == "opened" {
        #expect(try await iterator.next() != nil)
    } else {
        if mode == "snapshot-end-stall" { #expect(try await iterator.next()?.update == .snapshot(.init())) }
        await #expect(throws: URLError(.timedOut)) { try await iterator.next() }
        try await post(raw, "stopped")
    }
    #expect(try await iterator.next() == nil)
}

@Test(.enabled(if: factoryURL != nil), .timeLimit(.minutes(1)), arguments: ["live-end-stall", "snapshot-end-stall", "trailing"])
func endStreamReleasesTransport(_ mode: String) async throws {
    let raw = try await rawServer()
    let client = SkidClient(baseURL: raw.appending(path: mode))
    var frames = client.subscribeEvents(.with { if mode == "snapshot-end-stall" { $0.snapshot = .init() } }).makeAsyncIterator()
    if mode == "snapshot-end-stall" { #expect(try await frames.next()?.update == .snapshot(.init())) }
    let consumer = Task { try await frames.next() }
    defer { consumer.cancel() }
    try await post(raw, "sent")
    if mode == "trailing" {
        await #expect(throws: SkidError.protocolError("trailing bytes after EndStream")) { try await consumer.value }
    } else {
        consumer.cancel()
        #expect(try await consumer.value == nil)
    }
    try await post(raw, "stopped")
}

@Test
func sendEffortPresence() throws {
    let request = Skid_V1_SendMessageRequest.with { $0.model = "model" }
    let inherited = try Skid_V1_SendMessageRequest(serializedBytes: request.serializedData())
    #expect(!inherited.hasEffort)
    var clear = request
    clear.effort = ""
    let decoded = try Skid_V1_SendMessageRequest(serializedBytes: clear.serializedData())
    #expect(decoded.hasEffort)
    #expect(decoded.effort == "")
    #expect(decoded.model == "model")
}

@Test func stagedRetiredEffortPresence() throws {
    let profile = Skid_V1_ProfileInfo.with { $0.models = [.with { $0.id = "model"; $0.isDefault = true }] }
    for effort: String? in [nil, ""] {
        let staged = resolveStagedOverride(in: profile, currentModel: "", currentEffort: "retired",
                                           stagedModel: "", stagedEffort: effort)
        let request = Skid_V1_SendMessageRequest.with {
            $0.model = staged.overrides.model
            if let effort = staged.overrides.effort { $0.effort = effort }
        }
        let decoded = try Skid_V1_SendMessageRequest(serializedBytes: request.serializedData())
        #expect(decoded.model.isEmpty && decoded.effort.isEmpty)
        #expect(decoded.hasEffort == (effort != nil))
    }
}

@Test(.enabled(if: factoryURL != nil), .timeLimit(.minutes(1)), arguments: [false, true])
func cancellationSoak(_ nextIsUnary: Bool) async throws {
    let stack = try await LiveStack.make()
    let client = SkidClient(baseURL: stack.hub_url)
    for _ in 0..<20 {
        var frames = client.subscribeEvents(.with { $0.snapshot = .init() }).makeAsyncIterator()
        let first = try #require(try await frames.next())
        try #require(first.snapshot.sessions.first?.sessionID == stack.session_id)
        let consumer = Task { while try await frames.next() != nil {} }
        consumer.cancel()
        try await consumer.value
        if nextIsUnary {
            let fresh = try await client.getSnapshot(.init())
            #expect(fresh.sessions.first?.sessionID == stack.session_id)
        } else {
            await #expect(throws: SkidError.refusal(.invalidArgument, "negative sequence")) {
                var rejected = client.subscribeEvents(.with { $0.afterSeq = -1 }).makeAsyncIterator()
                return try await rejected.next()
            }
        }
    }
}
