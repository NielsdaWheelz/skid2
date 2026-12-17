import Foundation
import SkidCore
import Testing

@Test(.enabled(if: ProcessInfo.processInfo.environment["SKID_TEST_HUB_URL"] != nil), .timeLimit(.minutes(1)))
func swiftWire() async throws {
    let env = ProcessInfo.processInfo.environment
    func url(_ key: String) throws -> URL {
        let value = try #require(env[key])
        return try #require(URL(string: value))
    }
    let client = SkidClient(baseURL: try url("SKID_TEST_HUB_URL"))
    let unauthorized = SkidClient(baseURL: try url("SKID_TEST_UNAUTH_HUB_URL"))
    let raw = try url("SKID_TEST_RAW_URL")
    let sessionID = try #require(env["SKID_TEST_SESSION_ID"])
    let snapshot = try await client.getSnapshot(.init())
    #expect(snapshot.sessions.map(\.sessionID) == [sessionID])
    #expect(snapshot.latestSeq == 1)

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

    let live = client.subscribeEvents(.init())
    var iterator = live.makeAsyncIterator()
    let seed = try #require(try await iterator.next())
    #expect(seed.event.sessionID == sessionID && seed.event.seq == 1)
    #expect(seed.event.message.text == "seed")
    let renamed = try await rename(sessionID, "new title")
    #expect(renamed.title == "new title")
    let update = try #require(try await iterator.next())
    #expect(update.event.seq == 2 && update.event.sessionID == sessionID)
    #expect(update.event.titleUpdated.title == renamed.title)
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
    for currentEffort in ["", "retired"] {
        let staged = resolveStagedOverride(in: profile, currentModel: "", currentEffort: currentEffort,
                                           stagedModel: "", stagedEffort: "", canChangeSettings: true)
        let request = Skid_V1_SendMessageRequest.with {
            $0.model = staged.overrides.model
            if let effort = staged.overrides.effort { $0.effort = effort }
        }
        let decoded = try Skid_V1_SendMessageRequest(serializedBytes: request.serializedData())
        #expect(decoded.model.isEmpty && decoded.effort.isEmpty)
        #expect(decoded.hasEffort == !currentEffort.isEmpty)
    }
}
