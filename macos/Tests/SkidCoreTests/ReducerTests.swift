import Foundation
@testable import SkidCore
import Testing

private func event(_ seq: Int64, _ payload: Skid_V1_SessionEvent.OneOf_Payload, item: String = "", scope: String = "") -> Skid_V1_SessionEvent {
    .with { $0.seq = seq; $0.turnID = "t"; $0.tsUnixMs = seq * 1000; $0.payload = payload; $0.itemID = item; $0.scopeID = scope }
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

@Test func localMachineIdentity() {
    let hosts: [RawUTF8: Skid_V1_HostInfo] = [RawUTF8("mac"): .with { $0.machineID = "uuid" }, RawUTF8("old"): .init()]
    #expect(isLocalHost("mac", hosts: hosts, localMachineID: "uuid", localHostName: "different"))
    #expect(!isLocalHost("mac", hosts: hosts, localMachineID: "other", localHostName: "mac.local"))
    #expect(!isLocalHost("mac", hosts: hosts, localMachineID: "", localHostName: "mac"))
    #expect(isLocalHost("old", hosts: hosts, localMachineID: "uuid", localHostName: "Old.local."))
    #expect(isLocalHost("MAC.local.", hosts: [:], localMachineID: "", localHostName: "mac."))
    #expect(!isLocalHost("mac.example", hosts: [:], localMachineID: "", localHostName: "mac"))
    #expect(!isLocalHost("", hosts: [:], localMachineID: "", localHostName: ""))
}

@Test func remoteSSHDirectoryQuoting() {
    #expect(shellQuote("a'\u{0301}b") == "'a'\\''\u{0301}b'")
    let dir = #"/-a b/'quoted'\"$HOME"/é"#
    let command = remoteSSHDirectory(dir: dir)
    #expect(command == #"sh -c 'd=$(printf %s "$1" | base64 -d) && cd -- "$d"; exec "${SHELL:-sh}" -l' _ "# + Data(dir.utf8).base64EncodedString())
    for invalid in ["", "relative", "/a\0b", "/a\rb", "/a\nb"] {
        #expect(remoteSSHDirectory(dir: invalid).isEmpty)
    }
    for invalid in ["", " host", "host ", "a\0b", "a\rb", "a\nb"] {
        #expect(!validSSHHost(invalid))
    }
}

@Test func remoteJetBrainsProjectURL() throws {
    let host = "dev+alias", dir = "/src/c++/a & b"
    let url = try #require(remoteJetBrainsProject(host: host, projectDir: dir, productCode: "IU"))
    #expect(url.absoluteString.hasPrefix("jetbrains://gateway/ssh/environment?"))
    #expect(url.absoluteString.contains("c%2B%2B"))
    let items = try #require(URLComponents(url: url, resolvingAgainstBaseURL: false)?.queryItems)
    #expect(items == [URLQueryItem(name: "h", value: host), URLQueryItem(name: "launchIde", value: "true"),
                      URLQueryItem(name: "ideHint", value: "IU"), URLQueryItem(name: "projectHint", value: dir)])
    for code in ["IC", "PC", "AI", "", nil] {
        let remote = try #require(remoteJetBrainsProject(host: host, projectDir: dir, productCode: code))
        #expect(!remote.absoluteString.contains("ideHint"))
    }
    #expect(remoteJetBrainsProject(host: "bad\nhost", projectDir: dir, productCode: nil) == nil)
    #expect(remoteJetBrainsProject(host: host, projectDir: "relative", productCode: nil) == nil)
}

@Test func workRunsKeepChronologyAndByteDistinctTools() throws {
    let a = "é", b = "e\u{301}"
    let feed = buildFeed(orderedEvents: [
        event(1, .turnLifecycle(.with { $0.started = true })),
        event(2, .message(.with { $0.role = .thought; $0.text = "first" })),
        event(3, .toolCall(.with { $0.status = .unspecified; $0.toolName = "bash" }), item: a),
        event(4, .message(.with { $0.role = .thought; $0.text = "next" })),
        event(5, .toolCall(.with { $0.status = .inProgress; $0.toolName = "read" }), item: b),
        event(6, .interactionOpened(.with { $0.providerRequestID = "q"; $0.question = .init() })),
        event(7, .toolCall(.with { $0.status = .failed; $0.summary = "file" }), item: b),
        event(8, .toolCall(.with { $0.status = .completed; $0.toolName = "bash" })),
        event(9, .message(.with { $0.role = .assistant; $0.text = "done" })),
        event(10, .toolCall(.with { $0.status = .completed; $0.summary = "go test" }), item: a),
        event(11, .turnLifecycle(.init())),
        event(12, .toolCall(.with { $0.status = .unspecified }), item: a),
        event(13, .sessionExited(.init())),
        event(14, .interactionResolved(.with { $0.providerRequestID = "q"; $0.disposition = .cancelled })),
    ])
    try #require(feed.items.map(\.id) == [2, 9, 12, 13, 14])
    guard case .work(let run) = feed.items[0].content, case .work(let stopped) = feed.items[2].content,
          case .receipt(let receipt) = feed.items[4].content else { Issue.record("unexpected projection"); return }
    #expect(run.entries.map(\.id) == [2, 3, 4, 5, 8])
    #expect(run.stepCount == 3 && run.failedCount == 1 && run.elapsedSeconds == 8)
    #expect(run.toolCounts.map(\.name) == ["bash", "read"] && run.toolCounts.map(\.count) == [2, 1])
    guard case .step(let bash) = run.entries[1], case .step(let read) = run.entries[3],
          case .step(let later) = stopped.entries.first else { Issue.record("missing step"); return }
    #expect(bash.summary == "go test" && bash.state == .completed && bash.elapsedSeconds == 7)
    #expect(read.summary == "file" && read.state == .failed && read.elapsedSeconds == 2)
    #expect(!run.isLive && !run.isStopped && feed.items[1].elapsedSeconds == 10)
    #expect(later.state == .stopped && later.elapsedSeconds == 1 && stopped.isStopped && !stopped.isLive)
    #expect(receipt.status == "cancelled" && receipt.summary.isEmpty)
}

@Test func stoppedToolFinishesWorkBeforeTurnEnd() {
    let feed = buildFeed(orderedEvents: [
        event(1, .toolCall(.with { $0.status = .inProgress }), item: "call"),
        event(3, .toolCall(.with { $0.status = .stopped }), item: "call"),
    ])
    guard case .work(let run) = feed.items.first?.content, case .step(let step) = run.entries.first else {
        Issue.record("missing stopped step")
        return
    }
    #expect(step.state == .stopped && step.finishedAtMs == 3000)
    #expect(run.isStopped && !run.isLive && run.failedCount == 0 && run.elapsedSeconds == 2)
}

@Test func pendingAndInProgressStopOnTurnEndOrExit() {
    let events = [
        event(1, .turnLifecycle(.with { $0.started = true })),
        event(2, .toolCall(.with { $0.status = .unspecified }), item: "p"),
        event(3, .toolCall(.with { $0.status = .inProgress })),
    ]
    guard case .work(let live) = buildFeed(orderedEvents: events).items.first?.content else { Issue.record(); return }
    #expect(live.isLive && live.elapsedSeconds == nil)
    for end in [event(4, .turnLifecycle(.init())), event(4, .sessionExited(.init()))] {
        guard case .work(let done) = buildFeed(orderedEvents: events + [end]).items.first?.content else { Issue.record(); return }
        #expect(done.isStopped && done.elapsedSeconds == 2 && done.failedCount == 0)
        for entry in done.entries {
            guard case .step(let step) = entry else { Issue.record(); return }
            #expect(step.state == .stopped && step.finishedAtMs == 4000)
        }
    }
    var skew = event(4, .turnLifecycle(.init()))
    skew.tsUnixMs = 100
    let items = buildFeed(orderedEvents: events + [skew]).items
    guard case .work(let run) = items.first?.content, case .step(let step) = run.entries.first else { Issue.record(); return }
    #expect(step.elapsedSeconds == 0 && run.elapsedSeconds == 0 && items.last?.elapsedSeconds == 0)
}

@Test func receiptsRequireResolutionAndKeepOpeningIdentity() throws {
    let a = "é", b = "e\u{301}"
    let permission = event(1, .interactionOpened(.with {
        $0.providerRequestID = a; $0.permission.toolName = "bash"; $0.permission.summary = "go test"
    }))
    let question = event(2, .interactionOpened(.with {
        $0.providerRequestID = b; $0.question.items = [.with { $0.prompt = "choose"; $0.secret = true }]
    }))
    let empty = event(3, .interactionOpened(.with { $0.providerRequestID = "empty"; $0.planExit = .init() }))
    let opens = [permission, question, empty]
    #expect(buildFeed(orderedEvents: opens).items.isEmpty)
    let rows = buildFeed(orderedEvents: opens + [
        event(4, .interactionResolved(.with { $0.providerRequestID = b; $0.disposition = .answered })),
        event(5, .interactionResolved(.with { $0.providerRequestID = a; $0.disposition = .accepted })),
        event(6, .interactionResolved(.with { $0.providerRequestID = "empty"; $0.disposition = .declined })),
    ]).items
    try #require(rows.map(\.id) == [4, 5, 6])
    let receipts = rows.compactMap { if case .receipt(let r) = $0.content { r } else { nil as Receipt? } }
    #expect(receipts.map(\.status) == ["answered", "allowed", "rejected"])
    #expect(receipts.map(\.summary) == ["choose", "go test", ""])
    #expect(receipts.map(\.toolName) == ["", "bash", ""])
}

@Test func planReopensAtItsOwnSequence() throws {
    let md = "# **hit** [hit](https://hidden)\n- silent\n~~~go\nhit\n~~~"
    let first = Skid_V1_Interaction.with { $0.providerRequestID = "p"; $0.planExit.planMarkdown = md }
    var second = first
    second.createdAtUnixMs = 99
    let rows = buildFeed(orderedEvents: [
        event(1, .interactionOpened(first)),
        event(2, .interactionResolved(.with { $0.providerRequestID = "p"; $0.disposition = .accepted })),
        event(3, .interactionOpened(second)),
        event(4, .message(.with { $0.role = .assistant; $0.text = md })),
    ]).items
    try #require(rows.map(\.id) == [1, 3, 4])
    guard case .plan(let old, "approved") = rows[0].content,
          case .plan(let current, "plan") = rows[1].content else { Issue.record(); return }
    #expect(old == first.providerRequestID && current == second.providerRequestID)
    #expect(rows[1].blocks == [.heading("**hit** [hit](https://hidden)"), .listItem(depth: 0, marker: "–", text: "silent"),
                               .code(language: "go", text: "hit", lineCount: 1)])
    #expect(rows[2].blocks == rows[1].blocks)
}

@Test func recallOnlySentWords() {
    let feed = buildFeed(orderedEvents: [
        event(1, .message(.with { $0.role = .user; $0.text = "first" })),
        event(2, .message(.with { $0.role = .assistant; $0.text = "response" })),
        event(3, .message(.with { $0.role = .user })),
        event(4, .message(.with { $0.role = .user; $0.text = "second" })),
    ])
    #expect(feed.prompts.map(\.seq) == [1, 4])
    #expect(feed.prompts.map(\.text) == ["first", "second"])
}

@Test func waitingCycleAndClosingDescendants() {
    var parent = Skid_V1_Session.with { $0.sessionID = "a"; $0.phase = .working; $0.pendingInteractions = [.init()] }
    let child = Skid_V1_Session.with { $0.sessionID = "b"; $0.parentID = "a"; $0.phase = .ended }
    let ask = Skid_V1_Session.with { $0.sessionID = "c"; $0.parentID = "b"; $0.phase = .idle; $0.pendingInteractions = [.init()] }
    let sessions = ["a": parent, "b": child, "c": ask]
    let list = buildSessionList(sessions: sessions)
    #expect(list.rollups["a"]?.liveManaged == 1 && list.rollups["c"]?.liveManaged == 0)
    #expect(list.waitingSessionOrder == ["a", "c"])
    parent.phase = .closing
    #expect(parent.pendingCard == nil)
    #expect(buildSessionList(sessions: ["a": parent, "c": ask]).waitingSessionOrder == ["c"])
    let draft = jumpToWaiting(selectedSessionID: nil, nextID: "a", returnOrigin: .session("a"))
    #expect(draft == .draft(originID: "a"))
    #expect(reconcileReturnOrigin(draft, selectedSessionID: "c", sessions: ["c": ask]) == .draft(originID: nil))
    #expect(reconcileReturnOrigin(draft, selectedSessionID: nil, sessions: sessions) == nil)
    #expect(jumpToWaiting(selectedSessionID: "c", nextID: "a", returnOrigin: .session("a")) == nil)
}

@Test func emptyStagingInheritsRetiredEffort() {
    let profile = Skid_V1_ProfileInfo.with { $0.models = [.with { $0.id = "m"; $0.efforts = ["low"] }] }
    let result = resolveStagedOverride(in: profile, currentModel: "m", currentEffort: "high",
                                       stagedModel: "", stagedEffort: "", canChangeSettings: true)
    #expect(result.effort == "high" && !result.hasUserChanges && result.overrides.model.isEmpty && result.overrides.effort == nil)
}

@Test func waitingToolRequiresExactNonemptyID() throws {
    let feed = buildFeed(orderedEvents: [
        event(1, .toolCall(.with { $0.status = .inProgress })),
        event(2, .toolCall(.with { $0.status = .inProgress }), item: "first"),
        event(3, .toolCall(.with { $0.status = .inProgress }), item: "second"),
        event(4, .toolCall(.with { $0.status = .completed }), item: "done"),
    ])
    guard case .work(let run) = feed.items.first?.content else { Issue.record(); return }
    let steps = run.entries.compactMap { if case .step(let step) = $0 { step } else { nil as ToolStep? } }
    #expect(steps.map(\.itemID) == [nil, RawUTF8("first"), RawUTF8("second"), RawUTF8("done")])
    let empty = Skid_V1_Interaction.with { $0.permission = .init() }
    #expect(steps.filter { $0.isWaiting(in: [empty]) }.isEmpty)
    let first = Skid_V1_Interaction.with { $0.permission.toolCallID = "first" }
    let second = Skid_V1_Interaction.with { $0.permission.toolCallID = "second" }
    let done = Skid_V1_Interaction.with { $0.permission.toolCallID = "done" }
    // Completed steps never match, while multiple concurrent running tools can each match their own permission.
    #expect(steps.filter { $0.isWaiting(in: [first, second, done]) }.map(\.id) == [2, 3])
}

@Test func incrementalFeedReusesParsedMessageAndPlanBlocks() {
    let events = [
        event(2, .message(.with { $0.role = .assistant; $0.text = "# history\n\n- one" })),
        event(3, .interactionOpened(.with { $0.providerRequestID = "p"; $0.planExit.planMarkdown = "# plan" })),
    ]
    let previous = buildFeed(orderedEvents: events)
    let resolution = event(4, .interactionResolved(.with { $0.providerRequestID = "p"; $0.disposition = .accepted }))
    let tool = event(5, .toolCall(.with { $0.status = .inProgress }), item: "tool")
    let current = buildFeed(orderedEvents: events + [resolution, tool], reusing: previous)
    #expect(current.items.map(\.id) == [2, 3, 5])
    for (old, new) in zip(previous.items, current.items) {
        #expect(!old.blocks.isEmpty && old.blocks == new.blocks)
        let sharesStorage = old.blocks.withUnsafeBufferPointer { oldBuffer in
            new.blocks.withUnsafeBufferPointer { $0.baseAddress == oldBuffer.baseAddress }
        }
        #expect(sharesStorage)
    }
    guard case .plan("p", "approved") = current.items[1].content else { Issue.record(); return }
}

@Test func defaultModelAndRetiredEffortDoNotStageManifestChanges() {
    let profile = Skid_V1_ProfileInfo.with {
        $0.models = [.with { $0.id = "other" }, .with { $0.id = "default-model"; $0.isDefault = true }]
    }
    func resolve(_ effort: String, canChange: Bool) -> StagedOverride {
        resolveStagedOverride(in: profile, currentModel: "", currentEffort: effort,
                              stagedModel: "", stagedEffort: "", canChangeSettings: canChange)
    }
    let locked = resolve("high", canChange: false)
    #expect(locked.model == "default-model" && locked.effort == "high" && locked.overrides.effort == nil)
    let staged = resolve("high", canChange: true)
    #expect(staged.model == "default-model" && staged.effort == "")
    #expect(staged.overrides.model == "" && staged.overrides.effort == "")
    #expect(!staged.hasUserChanges && !staged.hasModelChange && !staged.hasEffortChange)
    #expect(resolve("", canChange: true).overrides.effort == nil)
}

@Test func scopedFeedSeparatesRunsAndFoldsLifecycleByOpening() throws {
    let open = Skid_V1_ScopeLifecycleEvent.with { $0.label = "probe"; $0.model = "small"; $0.status = .running }
    let events = [
        event(1, .sessionExited(.init())),
        event(2, .toolCall(.with { $0.status = .inProgress }), item: "same"),
        event(3, .scopeLifecycle(open), scope: "s"),
        event(4, .message(.with { $0.role = .assistant; $0.text = "# native" }), scope: "s"),
        event(5, .toolCall(.with { $0.status = .inProgress }), item: "same", scope: "s"),
        event(6, .message(.with { $0.role = .assistant; $0.text = "root" })),
        event(7, .scopeLifecycle(.with { $0.label = "renamed"; $0.status = .running }), scope: "s"),
        event(8, .scopeLifecycle(.with { $0.status = .completed }), scope: "other"),
    ]
    let root = buildFeed(orderedEvents: events)
    try #require(root.items.map(\.id) == [1, 2, 3, 6])
    guard case .scopeCard(let card) = root.items[2].content else { Issue.record(); return }
    #expect(card.scopeID == "s" && card.label == "renamed" && card.status == .running)
    let scoped = buildFeed(orderedEvents: events, scopeID: "s")
    try #require(scoped.items.map(\.id) == [4, 5])
    guard case .work(let work) = scoped.items[1].content else { Issue.record(); return }
    #expect(work.isLive)
    let closed = events + [event(9, .scopeLifecycle(.with { $0.status = .completed }), scope: "s"),
                           event(10, .scopeLifecycle(open), scope: "s")]
    let folded = buildFeed(orderedEvents: closed, reusing: root)
    try #require(folded.items.map(\.id) == [1, 2, 3, 6, 10])
    guard case .scopeCard(let old) = folded.items[2].content, case .scopeCard(let next) = folded.items[4].content,
          case .work(let parent) = folded.items[1].content else { Issue.record(); return }
    #expect(old.status == .completed && parent.isLive)
    #expect(next.status == .running && next.label == "probe" && next.model == "small")
    let scopedEnd = buildFeed(orderedEvents: closed, scopeID: "s", reusing: scoped)
    guard case .work(let stopped) = scopedEnd.items.last?.content else { Issue.record(); return }
    #expect(stopped.isStopped && stopped.finishedAtMs == 9000)
    let reused = scoped.items[0].blocks.withUnsafeBufferPointer { old in
        scopedEnd.items[0].blocks.withUnsafeBufferPointer { $0.baseAddress == old.baseAddress }
    }
    #expect(reused && scopedEnd.items[0].blocks == [.heading("native")])
}

@Test(arguments: [true, false]) func exitSettlesRunningScopesAndTools(ok: Bool) throws {
    let events = [
        event(1, .scopeLifecycle(.with { $0.status = .running }), scope: "s"),
        event(2, .toolCall(.with { $0.status = .inProgress }), scope: "s"),
        event(3, .scopeLifecycle(.with { $0.status = .running }), scope: "t"),
        event(4, .sessionExited(.with { $0.ok = ok })),
    ]
    let root = buildFeed(orderedEvents: events)
    try #require(root.items.map(\.id) == [1, 3, 4])
    for item in root.items.prefix(2) {
        guard case .scopeCard(let card) = item.content else { Issue.record(); return }
        #expect(card.status == (ok ? .cancelled : .failed))
    }
    let scoped = buildFeed(orderedEvents: events, scopeID: "s")
    #expect(scoped.items.map(\.id) == [2])
    guard case .work(let run) = scoped.items.first?.content, case .step(let tool) = run.entries.first else { Issue.record(); return }
    #expect(tool.state == .stopped && tool.finishedAtMs == 4000 && !run.isLive)
}

@Test func attentionMatchesSessionMetrics() {
    let events = [
        event(1, .message(.with { $0.role = .assistant })),
        event(2, .scopeLifecycle(.with { $0.status = .running }), scope: "s"),
        event(3, .interactionOpened(.with { $0.planExit.planMarkdown = "plan" })),
        event(4, .error(.init())), event(5, .sessionExited(.with { $0.ok = true })),
        event(6, .sessionExited(.with { $0.ok = false })),
    ]
    for child in [true, false] {
        let items = buildFeed(orderedEvents: events, isChild: child).items
        let expected: [Int64] = child ? [3, 4, 6] : [3, 4, 5, 6]
        #expect(items.filter { $0.isAttention(isChild: child) }.map(\.id) == expected)
        #expect(events.filter { $0.isAttention(isChild: child) }.map(\.seq) == expected)
    }
}

@Test func attentionSequenceIncludesDockOnlyRequestsAndExcludesScopes() {
    let events = [
        event(1, .error(.init())),
        event(2, .interactionOpened(.with { $0.permission = .init() })),
        event(3, .message(.with { $0.role = .assistant })),
        event(4, .sessionExited(.with { $0.ok = true })),
        event(5, .message(.with { $0.role = .assistant }), scope: "s"),
    ]
    #expect(buildFeed(orderedEvents: events).attentionSeq == 4)
    #expect(buildFeed(orderedEvents: events, isChild: true).attentionSeq == 2)
    #expect(buildFeed(orderedEvents: events, scopeID: "s").attentionSeq == 0)
}

@Test func trailingThoughtStaysLiveUntilFlushed() {
    let events: [Skid_V1_SessionEvent] = [.with { $0.seq = 1; $0.toolCall.status = .completed }, event(2, .message(.with { $0.role = .thought }))]
    guard case .work(let live) = buildFeed(orderedEvents: events).items.first?.content else { Issue.record(); return }
    #expect(live.isLive)
    let message = event(5, .message(.with { $0.role = .assistant }))
    guard case .work(let done) = buildFeed(orderedEvents: events + [message]).items.first?.content else { Issue.record(); return }
    #expect(done.finishedAtMs == 5000)
}

@Test func turnStartClosesOrphanedWork() {
    let start = Skid_V1_SessionEvent.with { $0.seq = 2; $0.tsUnixMs = 4000; $0.turnID = "t"; $0.turnLifecycle.started = true }
    let feed = buildFeed(orderedEvents: [.with { $0.seq = 1; $0.toolCall.status = .unspecified }, start])
    guard case .work(let run) = feed.items.first?.content else { Issue.record(); return }
    #expect(run.isStopped && run.finishedAtMs == 4000)
}
