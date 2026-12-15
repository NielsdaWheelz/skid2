import Foundation
@testable import SkidCore
import Testing

private func event(_ seq: Int64, _ payload: Skid_V1_SessionEvent.OneOf_Payload, item: String = "") -> Skid_V1_SessionEvent {
    .with { $0.seq = seq; $0.payload = payload; $0.itemID = item }
}

@Test func toolUpdatesFoldAcrossPromptsButStopAtExit() throws {
    let rows = buildFeedItems(events: [
        event(1, .turnLifecycle(.with { $0.started = true })),
        event(2, .toolCall(.with { $0.status = .inProgress; $0.detailJson = "input" }), item: "x"),
        event(3, .interactionOpened(.with { $0.providerRequestID = "q"; $0.question = .init() })),
        event(4, .toolCall(.with { $0.status = .completed; $0.detailJson = "output" }), item: "x"),
        event(5, .sessionExited(.init())),
        event(6, .interactionResolved(.with { $0.providerRequestID = "q"; $0.disposition = .cancelled })),
        event(7, .toolCall(.with { $0.status = .pending }), item: "x"),
        event(8, .turnLifecycle(.init())),
    ])
    try #require(rows.map(\.id) == [2, 3, 5, 6, 7])
    guard case .work(let run) = rows[0].content, case .receipt("question") = rows[1].content,
          case .receipt("cancelled") = rows[3].content else { Issue.record("crossed the exit boundary"); return }
    let step = try #require(run.steps.first)
    #expect(step.inputJSON == "input" && step.outputJSON == "output" && step.status == .completed)
}

@Test func finishedChildrenAndOrphans() {
    func session(_ id: String, _ parent: String, _ phase: Skid_V1_SessionPhase) -> Skid_V1_Session {
        .with { $0.sessionID = id; $0.parentID = parent; $0.phase = phase }
    }
    let sessions = [session("root", "", .working), session("done", "root", .ended), session("failed", "root", .failed),
                    session("z", "done", .idle), session("lost", "missing", .idle), session("live", "root", .working)]
    func rows(_ selected: String? = nil, expanded: Set<String> = []) -> [String] {
        buildSessionTree(sessions: sessions, selectedID: selected, expandedFinishedParents: expanded).rows.map(\.id)
    }
    #expect(rows() == ["lost", "root", "live", "finished:root", "z"])
    #expect(rows("failed") == ["lost", "root", "live", "finished:root", "failed", "z"])
    #expect(rows(expanded: ["root"]) == ["lost", "root", "live", "finished:root", "done", "failed", "z"])
}

@Test func searchAddressesRenderedBlocksAndFoldedSteps() async {
    let md = "# **hit** [hit](https://hidden)\n- silent\n~~~\nhit\n~~~"
    #expect(parseMarkdownBlocks(md).map(\.kind) == [.heading(1), .listItem("•"), .code])
    let rows = buildFeedItems(events: [
        event(1, .interactionOpened(.with { $0.providerRequestID = "p"; $0.planExit.planMarkdown = md })),
        event(2, .interactionResolved(.with { $0.providerRequestID = "p"; $0.disposition = .accepted })),
        event(3, .message(.with { $0.role = .thought; $0.text = "hit" })),
        event(4, .toolCall(.with { $0.status = .pending; $0.detailJson = "hit" }), item: "x"),
        event(5, .toolCall(.with { $0.status = .completed; $0.detailJson = "hit" }), item: "x"),
    ])
    #expect(await findMatches(in: rows, query: "hit") == [
        SearchMatch(itemID: 1, stepID: nil, segmentKey: "b0", occurrence: 0),
        .init(itemID: 1, stepID: nil, segmentKey: "b0", occurrence: 1),
        .init(itemID: 1, stepID: nil, segmentKey: "b2", occurrence: 0),
        .init(itemID: 3, stepID: nil, segmentKey: "t0", occurrence: 0),
        .init(itemID: 3, stepID: 4, segmentKey: "s4.in", occurrence: 0),
        .init(itemID: 3, stepID: 4, segmentKey: "s4.out", occurrence: 0),
    ])
    #expect(await findMatches(in: rows, query: "hidden").isEmpty)
}

@Test func replaceOnlyRetiredEffort() {
    let profile = Skid_V1_ProfileInfo.with { $0.models = [.with { $0.id = "m"; $0.efforts = ["low"] }] }
    #expect(modelOverrides(in: profile, current: "m", currentEffort: "high", model: "", effort: "").effort == "low")
    #expect(modelOverrides(in: profile, current: "m", currentEffort: "low", model: "", effort: "").effort.isEmpty)
}

@Test @MainActor func lateStartPreservesAttention() {
    let store = SkidStore(client: SkidClient(baseURL: URL(fileURLWithPath: "/")))
    store.acceptStarted(.with { $0.sessionID = "a"; $0.phase = .awaitingInteraction })
    store.acceptStarted(.with { $0.sessionID = "a"; $0.phase = .starting })
    #expect(store.nextAttentionSessionID() == "a")
    store.selectSession("a")
    #expect(store.nextAttentionSessionID() == nil)
    store.acceptStarted(.with { $0.sessionID = "b"; $0.phase = .working; $0.unread = true })
    #expect(store.nextAttentionSessionID() == "b")
    store.selectSession(nil)
}
