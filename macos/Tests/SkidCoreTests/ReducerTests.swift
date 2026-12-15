import Foundation
import SwiftUI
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

@Test func reusableCwd() {
    var session = Skid_V1_Session.with { $0.phase = .starting }
    #expect(!session.hasReusableCwd)
    session.cwd = "/repo"
    #expect(session.hasReusableCwd)
    session.phase = .failed
    #expect(!session.hasReusableCwd)
    session.phase = .ended
    #expect(!session.hasReusableCwd)
    session.nativeID = "thread"
    #expect(session.hasReusableCwd)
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
    let hits = await findMatches(in: rows, query: "hit")
    #expect(hits.matches.map(\.itemID) == [1, 1, 1, 3, 3, 3])
    #expect(hits.matches.map(\.segment) == [.block(0), .block(0), .block(2), .thought(0), .step(4, .input), .step(4, .output)])
    #expect(hits.matches.map(\.range) == [0, 4, 0, 0, 0, 0].map { NSRange(location: $0, length: 3) })
    #expect(await findMatches(in: rows, query: "hidden").matches.isEmpty)
}

@Test func highlightRepeatedMatches() async throws {
    let text = String(repeating: "Hit ", count: 65_536)
    let rows = buildFeedItems(events: [event(1, .message(.with { $0.role = .assistant; $0.text = text }))])
    let start = ContinuousClock.now
    let hits = await findMatches(in: rows, query: "hit")
    let styled = hits.highlights(for: 1, active: hits.matches.last)[.block(0)]
    let elapsed = start.duration(to: .now)
    #expect(elapsed < .milliseconds(400))
    #expect(hits.matches.count == 65_536)
    #expect(hits.matches.last?.range == NSRange(location: 262_140, length: 3))
    let runs = try #require(styled).runs
    #expect(runs.first?.swiftUI.backgroundColor == Color.accentColor.opacity(0.16))
    #expect(runs.dropLast().last?.swiftUI.backgroundColor == Color.accentColor.opacity(0.35))
}

@Test func replaceOnlyRetiredEffort() {
    let profile = Skid_V1_ProfileInfo.with { $0.models = [.with { $0.id = "m"; $0.efforts = ["low"] }] }
    #expect(modelSelection(in: profile, current: "m", currentEffort: "high", model: "", effort: "").overrides.effort == "low")
    #expect(modelSelection(in: profile, current: "m", currentEffort: "low", model: "", effort: "").overrides.effort.isEmpty)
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
    store.acceptStarted(.with { $0.sessionID = "c"; $0.phase = .starting; $0.incarnation = 25 })
    store.acceptStarted(.with { $0.sessionID = "c"; $0.phase = .idle; $0.incarnation = 0 })
    #expect(store.sessions["c"]?.incarnation == 25 && store.sessions["c"]?.phase == .starting)
    store.selectSession(nil)
}

@Test func localMachineIdentity() {
    let hosts: [String: Skid_V1_HostInfo] = ["mac": .with { $0.machineID = "uuid" }, "old": .init()]
    #expect(isLocalHost("mac", hosts: hosts, localMachineID: "uuid", localHostName: "different"))
    #expect(!isLocalHost("mac", hosts: hosts, localMachineID: "other", localHostName: "mac.local"))
    #expect(!isLocalHost("mac", hosts: hosts, localMachineID: "", localHostName: "mac"))
    #expect(isLocalHost("old", hosts: hosts, localMachineID: "uuid", localHostName: "Old.local."))
    #expect(isLocalHost("MAC.local.", hosts: [:], localMachineID: "", localHostName: "mac."))
    #expect(!isLocalHost("mac.example", hosts: [:], localMachineID: "", localHostName: "mac"))
    #expect(!isLocalHost("", hosts: [:], localMachineID: "", localHostName: ""))
}

@Test func remoteSSHDirectory() {
    #expect(shellQuote("a'\u{0301}b") == "'a'\\''\u{0301}b'")
    let dir = #"/-a b/'quoted'\"$HOME"/é"#
    let command = remoteSSHCommand(dir: dir)
    #expect(command == #"sh -c 'd=$(printf %s "$1" | base64 -d) && cd -- "$d"; exec "${SHELL:-sh}" -l' _ "# + Data(dir.utf8).base64EncodedString())
    for invalid in ["", "relative", "/a\0b", "/a\rb", "/a\nb"] {
        #expect(remoteSSHCommand(dir: invalid).isEmpty)
    }
    for invalid in ["", " host", "host ", "a\0b", "a\rb", "a\nb"] {
        #expect(!validSSHHost(invalid))
    }
}

@Test func remoteJetBrainsProject() throws {
    let host = "dev+alias", dir = "/src/c++/a & b"
    let url = try #require(jetbrainsRemoteURL(host: host, projectDir: dir, productCode: "IU"))
    #expect(url.absoluteString.hasPrefix("jetbrains://gateway/ssh/environment?"))
    #expect(url.absoluteString.contains("c%2B%2B"))
    let items = try #require(URLComponents(url: url, resolvingAgainstBaseURL: false)?.queryItems)
    #expect(items == [URLQueryItem(name: "h", value: host), URLQueryItem(name: "launchIde", value: "true"),
                      URLQueryItem(name: "ideHint", value: "IU"), URLQueryItem(name: "projectHint", value: dir)])
    for code in ["IC", "PC", "AI", "", nil] {
        let remote = try #require(jetbrainsRemoteURL(host: host, projectDir: dir, productCode: code))
        #expect(!remote.absoluteString.contains("ideHint"))
    }
    #expect(jetbrainsRemoteURL(host: "bad\nhost", projectDir: dir, productCode: nil) == nil)
    #expect(jetbrainsRemoteURL(host: host, projectDir: "relative", productCode: nil) == nil)
}
