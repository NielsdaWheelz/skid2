import Foundation
@testable import SkidCore
import Testing

func event(_ seq: Int64, _ payload: Skid_V1_SessionEvent.OneOf_Payload, item: String = "", scope: String = "", turn: String = "t") -> Skid_V1_SessionEvent {
    .with { $0.seq = seq; $0.turnID = turn; $0.tsUnixMs = seq * 1000; $0.payload = payload; $0.itemID = item; $0.scopeID = scope }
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

@Test func recallOnlySentWords() {
    let feed = fold(events: [
        event(1, .message(.with { $0.role = .user; $0.text = "first" })),
        event(2, .message(.with { $0.role = .assistant; $0.text = "response" })),
        event(3, .message(.with { $0.role = .user })),
        event(4, .message(.with { $0.role = .user; $0.text = "second" })),
    ])
    #expect(feed.prompts.map(\.seq) == [1, 4])
    #expect(feed.prompts.map(\.text) == ["first", "second"])
}

@Test func waitingCycleAndClosingDescendants() {
    var parent = Skid_V1_Session.with { $0.sessionID = "a"; $0.phase = .awaitingInteraction; $0.pendingInteractions = [.with { $0.isBlocking = true }] }
    let child = Skid_V1_Session.with { $0.sessionID = "b"; $0.parentID = "a"; $0.phase = .ended }
    let ask = Skid_V1_Session.with { $0.sessionID = "c"; $0.parentID = "b"; $0.phase = .awaitingInteraction; $0.pendingInteractions = [.with { $0.isBlocking = true }] }
    let sessions = ["a": parent, "b": child, "c": ask]
    let list = buildSessionList(sessions: sessions)
    #expect(list.rollups["a"]?.liveManaged == 1 && list.rollups["c"]?.liveManaged == 0)
    #expect(list.waitingSessionOrder == ["a", "c"])
    parent.phase = .closing
    #expect(parent.answerableCard == nil)
    let closingTree = buildSessionList(sessions: ["a": parent, "b": child, "c": ask])
    #expect(closingTree.waitingSessionOrder == ["c"])
    #expect(closingTree.rollups["a"]?.membership == .stub && closingTree.rollups["b"]?.membership == .stub)
    #expect(buildSessionList(sessions: ["a": parent, "c": ask]).waitingSessionOrder.isEmpty)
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

extension TurnFeed {
    var turns: [Turn] { rows.compactMap { if case .turn(let t) = $0 { t } else { nil } } }
    fileprivate var loose: [(Speech, Standing)] {
        rows.compactMap { if case .loose(let m, let s) = $0 { (m, s) } else { nil } }
    }
}

extension Turn {
    var beats: [Beat] { work.compactMap { if case .beat(let b) = $0 { b } else { nil } } }
}

private extension Beat {
    var tools: [Tool] { deeds.compactMap { if case .tool(let t) = $0 { t } else { nil } } }
    var asks: [Ask] { deeds.compactMap { if case .ask(let a) = $0 { a } else { nil } } }
}

func start(_ s: Seq = 1, _ id: String = "t") -> Skid_V1_SessionEvent {
    event(s, .turnLifecycle(.with { $0.started = true }), turn: id)
}
func end(_ s: Seq, _ id: String = "t", stopped: Bool = false, took: [String] = []) -> Skid_V1_SessionEvent {
    event(s, .turnLifecycle(.with { $0.stopped = stopped; $0.took = took }), turn: id)
}
func say(_ s: Seq, _ role: Skid_V1_MessageRole = .thought, _ text: String = "words", id: String = "t") -> Skid_V1_SessionEvent {
    event(s, .message(.with { $0.role = role; $0.text = text }), turn: id)
}
private func user(_ s: Seq, _ id: String = "t") -> Skid_V1_SessionEvent { say(s, .user, "u\(s)", id: id) }
func call(_ s: Seq, _ item: String = "", _ status: Skid_V1_ToolCallStatus = .inProgress, id: String = "t") -> Skid_V1_SessionEvent {
    event(s, .toolCall(.with { $0.status = status; $0.toolName = "read" }), item: item, turn: id)
}
func ask(_ s: Seq, _ item: String = "c", req: String = "q") -> Skid_V1_SessionEvent {
    event(s, .interactionOpened(.with {
        $0.providerRequestID = req; $0.permission.toolCallID = item; $0.permission.summary = "file"
    }))
}
func resolve(_ s: Seq, _ status: Skid_V1_InteractionDisposition = .accepted, req: String = "q") -> Skid_V1_SessionEvent {
    event(s, .interactionResolved(.with { $0.providerRequestID = req; $0.disposition = status }))
}

@Test func narrationAndDeeds() throws {
    let feed = fold(events: [start(), say(2), call(3), call(4), say(5, .thought, ""), call(6), say(7),
                             call(8), call(9), say(10, .assistant), say(11, .assistant, ""), end(12)])
    let turn = try #require(feed.turns.first)
    #expect(turn.beats.map { $0.deeds.map(\.id) } == [[3, 4, 6], [8, 9]])
    #expect(turn.beats.map { $0.said.map(\.id) } == [[2], [7]])
    #expect(turn.answer.map(\.id) == [10] && turn.end == .done(seq: 12, ms: 12000))
    #expect(Set(feed.blocks.keys) == [2, 7, 10])
    let headless = fold(events: [start(), call(2), call(3), say(4), say(5), call(6), say(7, .assistant, ""), end(8)])
    let beats = try #require(headless.turns.first?.beats)
    #expect(beats.map { $0.said.map(\.id) } == [[], [4, 5]])
    #expect(beats.map { $0.deeds.count } == [2, 1] && headless.turns.first?.answer.isEmpty == true)
}

@Test func whitespaceDoesNotReplaceAReceiptOrOpenAPlan() throws {
    let blank = [say(2, .thought, "\n\n"), say(3, .assistant, "   ")]
    #expect(fold(events: blank).rows.isEmpty)
    let feed = fold(events: [start()] + blank + [end(4)])
    let turn = try #require(feed.turns.first)
    #expect(feed.blocks.isEmpty && turn.work.isEmpty && turn.answer.isEmpty)
    let ms = try #require(turn.end.ms)
    #expect(formatElapsed(seconds: Int((ms - turn.startMs) / 1000)) == "0:03")
    let plan = event(2, .interactionOpened(.with { $0.providerRequestID = "p"; $0.planExit.planMarkdown = " \n " }))
    let prompt = fold(events: [start(), plan])
    #expect(prompt.blocks.isEmpty && prompt.turns.first?.openBeat?.asks.first?.id == 2)
}

@Test func speechIsProvisionalUntilDone() throws {
    let events = [start(), say(2, .assistant), call(3), say(4), say(5, .assistant)]
    let live = try #require(fold(events: events).turns.first)
    #expect(live.provisionalAnswer.map(\.id) == [5] && live.answer.isEmpty && live.prompt.isEmpty)
    for stopped in [true, false] {
        let turn = try #require(fold(events: events + [end(6, stopped: stopped)]).turns.first)
        #expect(turn.beats.first?.said.first?.voice == .said && turn.beats.first?.tools.first?.state == .stopped)
        #expect(turn.end == (stopped ? .stopped(seq: 6, ms: 6000) : .done(seq: 6, ms: 6000)))
        #expect(turn.beats.last?.said.map(\.id) == (stopped ? [4, 5] : [4]))
        #expect(turn.answer.map(\.id) == (stopped ? [] : [5]))
    }
}

@Test func answerIsTheEntireTrailingSpeechRun() throws {
    let events = [start(), say(2, .assistant, "intro"), call(3), say(4, .assistant, "A"), say(5, .thought, "T"),
                  say(6, .assistant, "**B**"), say(7, .assistant, "C")]
    let live = try #require(fold(events: events + [user(8, "queued")]).liveTurn)
    #expect(live.provisionalAnswer.map(\.id) == [6, 7] && live.answer.isEmpty)
    let feed = fold(events: events + [end(8)])
    let done = try #require(feed.turns.first)
    #expect(feed.liveTurn == nil && done.provisionalAnswer.isEmpty)
    #expect(done.beats.map { $0.said.map(\.id) } == [[2], [4, 5]])
    #expect(done.answer.map(\.id) == [6, 7] && done.answerMarkdown == "**B**\n\nC")
    #expect(done.saidMarkdown == "intro\n\nA\n\n**B**\n\nC" && live.saidMarkdown == done.saidMarkdown)
    let cut = try #require(fold(events: events + [start(8, "next")]).turns.first)
    #expect(cut.answer.isEmpty && cut.saidMarkdown == done.saidMarkdown)
}

@Test func lateToolUsesItsOriginalBeatAndFreezesWhitespace() throws {
    let events = [start(), call(2, "é"), call(3, "e\u{301}", .completed), call(5, "third", .completed), say(8)]
    let before = try #require(fold(events: events).turns.first?.beats.first)
    var complete = call(9, "é", .completed)
    complete.toolCall.summary = "late"
    complete.toolCall.intent = "why"
    let after = try #require(fold(events: events + [complete, call(10, "é", .failed)]).turns.first?.beats.first)
    #expect(after.tools.map(\.id) == [2, 3, 5] && after.tools.map(\.gapMs) == [0, 0, 2000])
    #expect(after.tools.first?.state == .done && after.tools.first?.endMs == 9000)
    #expect(after.tools.first?.object == "late" && after.tools.first?.intent == "why")
    #expect(after.tools.first?.runningAtBeatClose == true && after.trailingWhiteMs == 3000)
    #expect(layoutStrip(beat: before, maxWidth: 400, nowMs: 8000).marks.map(\.rect) ==
            layoutStrip(beat: after, maxWidth: 400, nowMs: 10000).marks.map(\.rect))
}

@Test func staleIDsAndImplicitBoundaries() throws {
    let finished = [start(), end(2), call(3, "t", .completed), call(4, "", .completed, id: ""), end(5)]
    #expect(fold(events: finished).rows.count == 1)
    let feed = fold(events: finished + [start(6, "new"), call(7, "t", .failed), say(8), end(9), end(10, "")])
    #expect(feed.turns.last?.end.isLive == true && feed.turns.last?.work.map(\.id) == [8])
    #expect(fold(events: finished + [say(6)]).turns.last?.implicit == true)
    let orphan = [call(1, "x"), say(2), say(3, .thought, "")]
    #expect(fold(events: orphan, activeTurnID: "t").turns.first?.end == .live)
    #expect(fold(events: orphan + [end(4)]).turns.first?.end == .done(seq: 4, ms: 4000))
    let cut = try #require(fold(events: orphan + [start(5)]).turns.first)
    #expect(cut.end == .cut(seq: 3, ms: 2000) && cut.beats.first?.tools.first?.endMs == 2000)
    let anonymous = say(1, id: "")
    #expect(fold(events: [anonymous]).turns.first?.end == .cut(seq: 1, ms: 1000))
    #expect(fold(events: [anonymous, end(2)]).turns.first?.end == .done(seq: 2, ms: 2000))
    let intact = fold(events: [start(1, "t1"), say(2, .assistant, "ok", id: "t1"), start(3, ""), end(4, "t1")])
    #expect(intact.turns.map(\.end) == [.done(seq: 4, ms: 4000)] && intact.turns.first?.turnID == RawUTF8("t1"))
    #expect(intact.turns.first?.answerMarkdown == "ok")
    #expect(fold(events: [start(), start(2, "u")]).turns.map(\.end) == [.cut(seq: 1, ms: 2000), .live])
}

@Test func promptRacesAndSteers() throws {
    #expect(fold(events: [user(1)]).loose.first?.1 == .idle)
    for events in [[user(1), start(2)], [start(), user(2)], [start(), call(2), user(3)], [start(), end(2), user(3)]] {
        let feed = fold(events: events)
        #expect(feed.turns.first?.prompt.count == 1 && feed.loose.isEmpty)
    }
    let events = [start(), user(2), say(3), user(4), end(5), user(6)]
    let feed = fold(events: events)
    let turn = try #require(feed.turns.first)
    #expect(turn.prompt.map(\.id) == [2] && turn.beats.first?.closedMs == 4000)
    guard case .interjection(let m) = turn.work.last else { Issue.record(); return }
    #expect(m.id == 4 && feed.loose.first?.0.id == 6 && feed.loose.first?.1 == .idle)
    #expect(fold(events: [say(1), user(2)]).turns.first?.work.map(\.id) == [1, 2])
    let duplicate = fold(events: [start(), end(2), start(3), user(4)])
    #expect(duplicate.turns.map { $0.prompt.map(\.id) } == [[4], []])
    let reused = fold(events: [start(1, "t1"), user(2, "t1"), end(3, "t1"), user(4, "t1"), start(5, "t1")])
    #expect(reused.turns.map { $0.prompt.map(\.id) } == [[2], []])
    #expect(reused.loose.map(\.0.id) == [4] && reused.loose.first?.1 == .idle)
    var files = user(2, "")
    files.message.text = ""
    files.message.attachments = [.with { $0.filename = "pic" }]
    let attached = fold(events: [start(), files, say(3), user(4, "")])
    #expect(attached.turns.first?.prompt.first?.files.first?.filename == "pic")
    #expect(attached.turns.first?.work.map(\.id) == [3, 4] && attached.prompts.map(\.seq) == [4])
    let adopted = [user(1, ""), start(2)]
    #expect(fold(events: adopted + [user(3)]).turns.first?.prompt.map(\.id) == [1, 3])
    #expect(fold(events: adopted + [say(3), user(4)]).turns.first?.work.map(\.id) == [3, 4])
}

@Test func queueGiveUpReclaimAndTook() {
    let queued = [start(), user(2, "7"), user(3, "8")]
    #expect(fold(events: queued).loose.map(\.1) == [.waiting, .waiting])
    let between = queued + [end(4)]
    #expect(fold(events: between).loose.map(\.1) == [.idle, .idle])
    let first = fold(events: between + [start(5, "7")])
    #expect(first.turns.last?.prompt.first?.id == 2 && first.loose.map(\.1) == [.waiting])
    for events in [between + [start(5, "8")], [start(), user(2, "7"), end(3), start(4, "8"), user(5, "8")]] {
        let feed = fold(events: events)
        guard case .loose(let m, .idle) = feed.rows[1] else { Issue.record(); return }
        #expect(m.id == 2 && feed.turns.last?.prompt.count == 1)
        let reclaimed = fold(events: events + [start(6, "7")])
        #expect(reclaimed.loose.isEmpty && reclaimed.turns.last?.prompt.first?.id == 2)
        let took = fold(events: events + [end(6, "8", took: ["7"])])
        #expect(took.loose.map(\.1) == [.taken])
    }
    let taken = fold(events: queued + [end(4, took: ["8", "7", "9", ""]), start(5, "other"), user(6, "9")])
    #expect(taken.loose.map(\.0.id) == [2, 3, 6] && taken.loose.map(\.1) == [.taken, .taken, .taken])
    guard case .turn = taken.rows.last else { Issue.record(); return }
    let exit = fold(events: queued + [event(4, .sessionExited(.init())), start(5, "7")])
    #expect(exit.turns.last?.prompt.isEmpty == true && exit.loose.map(\.1) == [.idle, .idle])
    guard case .exit = exit.rows[3] else { Issue.record(); return }
}

@Test func disclosureFollowsTheToolThroughBackfillAndAcceptance() throws {
    let calls = [call(3, "c"), call(4, "c")]
    let original = try #require(fold(events: [calls[1]], activeTurnID: "t").liveTurn?.openBeat)
    #expect(original.disclosureIDs == [4])
    let earlier = try #require(fold(events: [start()] + calls).liveTurn?.openBeat)
    #expect(earlier.tools.first?.aliasIDs == [4] && earlier.disclosureIDs == [3, 4])
    for events in [[start(), ask(2)] + calls, [start()] + calls + [ask(5)]] {
        let held = try #require(fold(events: events).liveTurn?.openBeat)
        let ask = try #require(held.asks.first)
        #expect(held.tools.isEmpty && ask.held?.id == 3 && ask.held?.aliasIDs == [4])
        #expect(held.disclosureIDs == [ask.id, 3, 4])
        let accepted = try #require(fold(events: events + [say(6), resolve(7), call(8, "c", .completed)]).liveTurn)
        #expect(accepted.beats.first?.asks.first?.held == nil)
        #expect(accepted.beats.map(\.disclosureIDs) == [[ask.id], [3, 4, 8], []])
    }
}

@Test func permissionsJoinInEitherOrder() throws {
    for events in [[call(2, "c"), ask(3)], [ask(2), call(3, "c")]] {
        let pending = [start()] + events
        let beat = try #require(fold(events: pending).turns.first?.openBeat)
        #expect(beat.deeds.count == 1 && beat.asks.first?.status == .open)
        let allowed = fold(events: pending + [resolve(4), call(6, "c", .completed)])
        let done = try #require(allowed.turns.first?.openBeat)
        #expect(done.asks.first?.status == .accepted && done.asks.first?.held == nil && done.tools.first?.startMs == 4000)
        #expect(done.tools.first?.endMs == 6000 && done.tools.first?.gapMs == 0)
        let denied = fold(events: pending + [resolve(4, .declined), call(6, "c", .failed)])
        #expect(denied.turns.first?.openBeat?.deeds.count == 1 && denied.turns.first?.openBeat?.asks.first?.status == .declined)
    }
    for events in [[ask(2), resolve(3), call(4, "c", .completed)], [ask(2), call(3, "c", .completed), resolve(4)]] {
        let tool = try #require(fold(events: [start()] + events).turns.first?.openBeat?.tools.first)
        #expect(tool.startMs == 3000 && tool.endMs == (events[1].toolCall.status == .completed ? 3000 : 4000))
    }
    let late = fold(events: [start(), ask(2), resolve(3), call(4, "c"), call(5, "c", .stopped)])
    #expect(late.turns.first?.openBeat?.tools.first?.startMs == 4000 && late.turns.first?.openBeat?.tools.first?.state == .stopped)
    let separate = fold(events: [start(), call(2, "c"), say(3), ask(4), resolve(5, .declined), call(6, "c", .completed)])
    #expect(separate.turns.first?.beats.first?.tools.first?.state == .done && separate.turns.first?.beats.last?.asks.count == 1)
}

@Test func duplicateRequestKeepsFirstJoinUntilResolution() throws {
    let plan = event(4, .interactionOpened(.with { $0.providerRequestID = "q"; $0.planExit.planMarkdown = "plan" }))
    for duplicate in [ask(4, "c2"), plan] {
        let events = [start(), ask(2, "c1"), say(3), duplicate, call(5, "c1"), call(6, "c2")]
        let pending = try #require(fold(events: events).turns.first)
        #expect(pending.beats.flatMap(\.tools).map(\.id) == [6])
        let turn = try #require(fold(events: events + [resolve(7), ask(8, "c3"), resolve(9, .declined)]).turns.first)
        #expect(turn.beats.first?.asks.first?.status == .accepted)
        #expect(turn.beats.flatMap(\.tools).map(\.id) == [5, 6])
        #expect(turn.beats.last?.asks.last?.status == .declined)
    }
}

@Test func settlementReleasesAcceptedPermissionWithoutTool() {
    var next = ask(6), denied = resolve(7, .declined)
    next.turnID = "b"
    denied.turnID = "b"
    let feed = fold(events: [start(), ask(2), resolve(3), end(4), start(5, "b"), next, denied])
    #expect(feed.turns.compactMap { $0.beats.first?.asks.first?.status } == [.accepted, .declined])
    let late = fold(events: [start(), ask(2), end(3), resolve(4)])
    #expect(late.turns.first?.beats.first?.asks.first?.status == .accepted)
}

@Test func closedPermissionAndLateResolution() throws {
    let pending = [start(), call(2, "c"), ask(3), say(4)]
    let before = try #require(fold(events: pending + [end(5)]).turns.first?.beats.first)
    #expect(before.asks.first?.status == .open && before.asks.first?.runningAtBeatClose == true)
    for events in [pending + [resolve(5), call(6, "c", .completed)], [start(), ask(3), say(4), resolve(5), call(6, "c")],
                   pending + [end(5), resolve(6)]] {
        let turn = try #require(fold(events: events).turns.first)
        try #require(turn.beats.count == 3)
        let extra = turn.beats[1], tool = try #require(extra.tools.first)
        #expect(turn.beats.first?.asks.first?.status == .accepted && turn.beats.last?.id == 4)
        #expect(turn.beats.first?.asks.first?.held == nil)
        #expect(extra.said.isEmpty && extra.closedMs == tool.startMs && tool.runningAtBeatClose && extra.trailingWhiteMs == 0)
        if !turn.end.isLive { #expect(tool.state == .stopped && tool.endMs == 5000 && tool.startMs == 5000) }
    }
    let exit = fold(events: pending + [event(5, .sessionExited(.init())), resolve(6)])
    #expect(exit.turns.first?.end == .cut(seq: 4, ms: 5000) && exit.turns.first?.beats.first?.asks.first?.status == .expired)
    #expect(fold(events: [resolve(1)]).rows.isEmpty)
}

@Test func duplicatePlansUseFirstUnresolvedOwner() throws {
    let plan = Skid_V1_Interaction.with { $0.providerRequestID = "p"; $0.planExit.planMarkdown = "draft" }
    let events = [start(), event(2, .interactionOpened(plan)), event(3, .interactionOpened(plan)),
                  end(4), start(5, "next"), event(6, .interactionOpened(plan), turn: "next")]
    let owner = try #require(fold(events: events).latestOpenPlan(requestID: "p"))
    #expect(owner.id == 2 && !owner.isLast)
    let resolved = events + [resolve(7, req: "p")]
    let feed = fold(events: resolved)
    guard case .plan(2, _, "approved") = feed.turns.first?.work.first else { Issue.record(); return }
    #expect(feed.latestOpenPlan(requestID: "p") == nil)
    let reopened = fold(events: resolved + [event(8, .interactionOpened(plan), turn: "next")])
    #expect(reopened.latestOpenPlan(requestID: "p")?.id == 8)
}

@Test func planRequestCanBeReusedAfterExitOrIncarnationChange() {
    let plan = Skid_V1_Interaction.with { $0.providerRequestID = "p"; $0.planExit.planMarkdown = "draft" }
    let first = [start(), event(2, .interactionOpened(plan))]
    let exited = first + [event(3, .sessionExited(.init()))]
    #expect(fold(events: exited).latestOpenPlan(requestID: "p") == nil)
    var next = event(4, .interactionOpened(plan))
    next.incarnation = 3
    for history in [first, exited] {
        let feed = fold(events: history + [next])
        #expect(feed.latestOpenPlan(requestID: "p")?.id == 4)
        guard case .plan(2, let key, "plan") = feed.turns.first?.work.first else { Issue.record(); return }
        #expect(key.raw.isEmpty)
    }
}

@Test func plansAndQuestionsUseOpeningSequence() throws {
    let md = "# **hit** [hit](https://hidden)\n- silent\n~~~go\nhit\n~~~"
    let plan = Skid_V1_Interaction.with { $0.providerRequestID = "p"; $0.planExit.planMarkdown = md }
    let events = [start(), say(2, .thought, md), ask(3, "", req: "é"),
                  event(4, .interactionOpened(.with { $0.providerRequestID = "e\u{301}"; $0.question.items = [.with { $0.prompt = "choose" }] })),
                  event(5, .interactionOpened(.with { $0.providerRequestID = "empty"; $0.planExit = .init() })),
                  event(6, .interactionOpened(plan)), resolve(7, .answered, req: "e\u{301}"), resolve(8, req: "é"),
                  resolve(9, .cancelled, req: "empty"), resolve(10, req: "p"), event(11, .interactionOpened(plan))]
    let old = fold(events: events)
    let feed = fold(events: events + [say(12, .assistant, md)], reusing: old)
    let turn = try #require(feed.turns.first)
    let asks = try #require(turn.beats.first?.asks)
    #expect(asks.map(\.status) == [.accepted, .answered, .cancelled] && asks[1].label == "choose")
    #expect(turn.work.map(\.id) == [2, 6, 11, 12] && feed.latestOpenPlan(requestID: "p")?.id == 11)
    guard case .plan(6, _, "approved") = turn.work[1] else { Issue.record(); return }
    let heading = RenderedText(text: "hit hit", runs: [
        InlineRun(range: NSRange(location: 0, length: 3), intent: .stronglyEmphasized, link: nil),
        InlineRun(range: NSRange(location: 4, length: 3), intent: [], link: URL(string: "https://hidden")),
    ])
    #expect(feed.blocks[6] == [.heading(heading), .listItem(depth: 0, marker: "–", text: .init(text: "silent", runs: [])),
                               .code(language: "go", text: "hit")])
    for id: Seq in [2, 6, 11] {
        #expect(feed.blocks[id] == feed.blocks[12])
        let reused = old.blocks[id]!.withUnsafeBufferPointer { a in feed.blocks[id]!.withUnsafeBufferPointer { a.baseAddress == $0.baseAddress } }
        #expect(reused)
    }
}
@Test(arguments: [true, false]) func scopedTurnsAndExit(ok: Bool) throws {
    let life = Skid_V1_ScopeLifecycleEvent.with { $0.status = .running; $0.label = "probe"; $0.model = "small" }
    let events = [event(1, .scopeLifecycle(life), scope: "a"), start(2), call(3, "x"),
                  event(4, .scopeLifecycle(life), scope: "s"),
                  event(5, .message(.with { $0.role = .assistant; $0.text = "# native" }), scope: "s"),
                  event(6, .toolCall(.with { $0.status = .inProgress }), item: "x", scope: "s"),
                  event(7, .scopeLifecycle(.with { $0.label = "renamed"; $0.status = .running }), scope: "s"),
                  event(8, .error(.init()), scope: "a"), event(9, .interactionOpened(.init()), scope: "a")]
    let feed = fold(events: events)
    #expect(feed.rows.count == 2 && feed.turns.first?.work.map(\.id) == [3, 4])
    #expect(feed.scopeCard(id: "s")?.label == "renamed" && feed.scopeCard(id: "a")?.model == "small")
    #expect(feed.turns.first?.beats.first?.closedMs == 4000 && feed.blocks.isEmpty)
    let scoped = fold(events: events, activeTurnID: "t", scopeID: "s")
    #expect(scoped.blocks[5] == [.heading(.init(text: "native", runs: []))] && scoped.turns.first?.openBeat?.tools.first?.state == .running)
    let closed = events + [event(10, .scopeLifecycle(.with { $0.status = .completed }), scope: "s")]
    #expect(fold(events: closed).scopeCard(id: "s")?.status == .completed)
    let reopened = closed + [event(11, .scopeLifecycle(life), scope: "s"),
                             event(12, .toolCall(.with { $0.status = .inProgress }), item: "x", scope: "s")]
    #expect(fold(events: reopened).scopeCard(id: "s")?.status == .running)
    let resumed = fold(events: reopened, activeTurnID: "t", scopeID: "s")
    #expect(resumed.turns.map(\.id) == [5, 12] && resumed.turns.last?.openBeat?.tools.first?.id == 12)
    let ended = fold(events: closed, scopeID: "s", reusing: scoped)
    #expect(ended.turns.first?.beats.first?.tools.first?.endMs == 10000)
    let exit = events + [event(10, .sessionExited(.with { $0.ok = ok }))]
    let root = fold(events: exit)
    for key in ["a", "s"] { #expect(root.scopeCard(id: key)?.status == (ok ? .cancelled : .failed)) }
    #expect(root.lastExit?.0.ok == ok && root.turns.first?.beats.first?.tools.first?.state == .stopped)
    let inspector = fold(events: exit, scopeID: "s")
    #expect(inspector.rows.count == 1 && inspector.turns.first?.beats.first?.tools.first?.endMs == 10000)
}

@Test func reopenedScopeRejectsEarlierTurnsToolUpdate() {
    let running = Skid_V1_ScopeLifecycleEvent.with { $0.status = .running }
    let events = [
        event(1, .scopeLifecycle(running), scope: "s", turn: "a"),
        event(2, .toolCall(.with { $0.status = .inProgress }), item: "x", scope: "s", turn: "a"),
        event(3, .scopeLifecycle(.with { $0.status = .running; $0.label = "renamed" }), scope: "s", turn: "a"),
        event(4, .scopeLifecycle(.with { $0.status = .completed }), scope: "s", turn: "a"),
        event(5, .scopeLifecycle(running), scope: "s", turn: "b"),
        event(6, .toolCall(.with { $0.status = .inProgress }), item: "x", scope: "s", turn: "b"),
        event(7, .toolCall(.with { $0.status = .failed }), item: "x", scope: "s", turn: "a"),
    ]
    let feed = fold(events: events, activeTurnID: "b", scopeID: "s")
    #expect(feed.turns.map(\.id) == [2, 6] && feed.turns.last?.openBeat?.tools.first?.state == .running)
}

@Test func fencePrecedesEvenScopedMetadata() throws {
    var events = [start(), user(2, "u"), ask(3), event(4, .scopeLifecycle(.with { $0.status = .running }), scope: "s"),
                  event(5, .usageUpdated(.init()), scope: "s"), resolve(6), start(7, "u"), call(8, "c")]
    for i in 4..<events.count { events[i].incarnation = 99 }
    let feed = fold(events: events)
    #expect(feed.turns.map(\.end) == [.cut(seq: 4, ms: 4000), .live] && feed.scopeCard(id: "s")?.status == .cancelled)
    #expect(feed.turns.first?.beats.first?.asks.first?.status == .open && feed.loose.first?.1 == .idle)
    #expect(feed.turns.last?.prompt.isEmpty == true && feed.turns.last?.openBeat?.tools.count == 1)
}

@Test func exitExpiresOnlyAsksSinceTheObservedIncarnationBoundary() {
    var events = [start(), ask(2), event(3, .sessionExited(.init()))]
    for i in events.indices { events[i].incarnation = 5 }
    #expect(fold(events: events).turns.first?.beats.first?.asks.first?.status == .expired)

    var next = [start(4), ask(5), event(6, .sessionExited(.init()))]
    for i in next.indices { next[i].incarnation = 1 }
    let jumped = fold(events: [start(2), ask(3)] + next)
    #expect(jumped.turns.compactMap { $0.beats.first?.asks.first?.status } == [.open, .expired])
}

@Test func lateReceiptDoesNotFenceNewerIncarnation() {
    var events = [event(1, .sessionExited(.init())), start(2), ask(3), user(4), resolve(5), end(6)]
    for i in [1, 2, 4, 5] { events[i].incarnation = 1 }
    let feed = fold(events: events + [event(7, .error(.init()))])
    #expect(feed.turns.map(\.end) == [.done(seq: 6, ms: 6000)])
    #expect(feed.turns.first?.prompt.isEmpty == true && feed.turns.first?.beats.first?.asks.first?.status == .accepted)
    #expect(feed.prompts.map(\.text) == ["u4"] && feed.loose.map(\.0.id) == [4] && feed.loose.first?.1 == .idle)
    events[4].payload = .sessionExited(.init())
    #expect(fold(events: events).turns.first?.beats.first?.asks.first?.status == .expired)
}

private func tool(_ name: String, _ object: String = "", _ state: ToolState = .done, _ end: Int64 = 1000,
                  start: Int64 = 0, gap: Int64 = 0, intent: String = "", frozen: Bool = false) -> Deed {
    .tool(Tool(id: start + 1, name: name, object: object, intent: intent, state: state,
               startMs: start, endMs: state == .running ? nil : end, gapMs: gap, runningAtBeatClose: frozen))
}

@Test func verbsDurationsAndQuotes() {
    #expect(["READ", "grep", "glob", "bash", "edit", "web", "agent", "read_file", "other"].map(Verb.from(toolName:)) ==
            [.read, .search, .search, .run, .edit, .fetch, .spawn, .call, .call])
    #expect([-1, 0, 1.5, 31, 59.5, 64].map(formatDuration(seconds:)) == ["1s", "1s", "2s", "31s", "1m00s", "1m04s"])
    #expect(splitLeadingQuote("> a\n> b\n\nbody") == ("a b", "body"))
    #expect(splitLeadingQuote("plain\n> q") == (nil, "plain\n> q"))
    #expect(splitLeadingQuote("> q") == ("q", ""))
}

@Test func stripShapesGapsWrapAndPen() {
    let a = Ask(id: 9, card: .init(), startMs: 0, endMs: 500000, gapMs: 0)
    let marks = [tool("read"), tool("bash"), tool("edit"), tool("web", "", .failed), tool("agent", "", .running),
                 tool("custom", "", .stopped), Deed.ask(a)].map {
        layoutStrip(beat: Beat(id: 1, deeds: [$0]), maxWidth: 400, nowMs: 9000).marks[0]
    }
    #expect(marks.map(\.tone) == [.mid, .ink, .ink, .bad, .good, .mid, .ink])
    #expect(marks.map(\.rect.height) == [4, 10, 13, 4, 10, 10, 10])
    #expect(marks.map(\.rect.width) == [2, 2, 2, 2, 6, 4, 24])
    #expect(marks.map(\.hollow) == [false, false, false, false, false, true, true])
    #expect(marks[2].rect.maxY == 15 && marks[0].rect.minY == 8)
    let b = Beat(id: 1, deeds: [tool("read"), tool("edit", "", .done, 14000, start: 10000, gap: 9000)],
                 closedMs: 18000, trailingWhiteMs: 4000)
    let strip = layoutStrip(beat: b, maxWidth: 200, nowMs: 90000)
    #expect(strip.marks.map(\.rect.minX) == [0, 8] && strip.width == 16)
    let wrap = layoutStrip(beat: b, maxWidth: 10, nowMs: 0)
    #expect(wrap.height == 32 && wrap.marks.last?.rect.minY == 18 && wrap.marks.last?.rect.minX == 0)
    let pen = layoutStrip(beat: Beat(id: 1, deeds: [tool("bash")]), maxWidth: 20, nowMs: 0, penGapSeconds: 9)
    #expect(pen.penOrigin == CGPoint(x: 8, y: 10) && pen.width == 16)
}

@Test func stripBoundsLongCallsAndTrailingSilence() {
    for beat in [Beat(id: 1, deeds: [tool("bash", "", .done, 90_000_000)]),
                 Beat(id: 1, deeds: [tool("read")], closedMs: 90_001_000, trailingWhiteMs: 90_000_000)] {
        let layout = layoutStrip(beat: beat, maxWidth: 120, nowMs: 90_001_000)
        #expect(layout.width == 120 && layout.marks.allSatisfy { $0.rect.maxX <= 120 })
    }
}

@Test func expiredAskStopsGrowingWithoutResizingClosedBeats() {
    let deed = Deed.ask(Ask(id: 1, card: ask(1).interactionOpened, startMs: 0, gapMs: 0))
    let open = Beat(id: 1, deeds: [deed]), closed = Beat(id: 1, deeds: [deed], closedMs: 9000)
    for now: Int64 in [16000, 90000] {
        for ledger in [false, true] {
            let mark = layoutStrip(beat: open, maxWidth: 40, nowMs: now, trueDuration: ledger).marks[0]
            #expect(mark.hollow && mark.rect.width == 4)
            let pending = layoutStrip(beat: open, maxWidth: 40, nowMs: now, pendingIDs: [RawUTF8("q")], trueDuration: ledger)
            #expect(pending.width > 4)
        }
        #expect(layoutStrip(beat: closed, maxWidth: 40, nowMs: now).width == 6)
        #expect(layoutStrip(beat: closed, maxWidth: 40, nowMs: now, trueDuration: true).width == 4)
    }
}

@Test func stripUsesCloseInsteadOfSkewedTerminals() {
    let ask = Ask(id: 1, card: .init(), startMs: 0, endMs: 100, gapMs: 0, runningAtBeatClose: true)
    func widths(_ d: [Deed], full: Bool = false) -> [CGFloat] {
        layoutStrip(beat: Beat(id: 1, deeds: d, closedMs: 10000), maxWidth: 500, nowMs: 80000,
                    trueDuration: full).marks.map(\.rect.width)
    }
    #expect(widths([.ask(ask)]) == [6])
    #expect(widths([tool("edit", "", .stopped, 100, start: 9900, frozen: true)]) == [2])
    let late = tool("bash", "", .done, 900000, frozen: true)
    #expect(widths([late]) == [6] && widths([late], full: true) == [40])
    #expect(widths([late, tool("read", start: 1000)]) == [2, 2])
    #expect(widths([tool("read", "", .done, 50000, start: 1000), tool("read")]) == [14, 2])
    #expect(widths([tool("read", "", .done, 50000)]) == [6])
}

@Test func ledgerAndExceptions() throws {
    let reads = [tool("read", "d/a"), tool("read", "d/b", .done, 9000), tool("read", "d/a", .done, 10000, start: 9900)]
    let row = try #require(coalesceLedgerRows(reads).first)
    #expect(row.directory == "d/" && row.object == "a×2, b" && row.endMs == 10000 && row.deed.endMs == 9000)
    #expect(coalesceLedgerRows(Array(repeating: reads[0], count: 7)).map(\.object) == ["a×6", "a"])
    for other in [tool("read", "d/b", intent: "why"), tool("read", "d/b", frozen: true), tool("read", "d/"),
                  tool("read", "d/b c"), tool("read", "b"), tool("read", "D/b"), tool("edit", "d/b"), tool("read", "d/b", .failed)] {
        #expect(coalesceLedgerRows([reads[0], other, reads[0]]).count == 3)
    }
    #expect(coalesceLedgerRows([tool("read", "é/a"), tool("read", "e\u{301}/b")]).count == 2)
    let combining = coalesceLedgerRows([tool("read", "d/a"), tool("read", "d/\u{301}x")])
    #expect(combining.map(\.object) == ["a, \u{301}x"] && combining.first?.directory == "d/")
    #expect(buildReadoutExceptions([tool("edit", "d/\u{301}x")]) == ["edit \u{301}x"])
    let pending = Deed.ask(Ask(id: 3, card: ask(3).interactionOpened, startMs: 0, gapMs: 0))
    let edits = tool("edit", "d/a, b, d/a, c, e", .done, 10000)
    let slow = tool("bash", "test", .done, 8000)
    let ds = [slow, edits, pending, tool("read", "x", .stopped), tool("bash", "y", .failed)]
    let beat = Beat(id: 1, deeds: ds, closedMs: 10000)
    #expect(beat.readout(pending: [RawUTF8("q")], now: 11000) == .waiting("file", "allow?"))
    #expect(beat.readout(pending: [], now: 11000) == .summary(count: "5", exceptions: [
        "stopped x after 1s", "failed y 1s", "edit a, b, c +1", "+1",
    ]))
    #expect(buildReadoutExceptions(Array(ds.prefix(3))) == ["edit a, b, c +1", "test 8s"])
    let unknown = [tool("probe", "file", .failed), tool("scan", "", .stopped), tool("custom", "arg", .done, 8000)]
    #expect(buildReadoutExceptions(unknown) == ["failed probe file 1s", "stopped scan after 1s", "custom arg 8s"])
    let empty = [tool("read", "", .failed, 2000), tool("bash", "", .stopped, 2000)]
    #expect(buildReadoutExceptions(empty) == ["failed 2s", "stopped after 2s"])
    let files = tool("edit", "d/, a/é, b/é, c/e\u{301}, /")
    #expect(buildReadoutExceptions([files]) == ["edit é, e\u{301}"])
}

@Test func anonymousIDsNeverMatchButExitExpiresOpenAsks() throws {
    let pending = [start(), ask(2, "", req: ""), resolve(3, req: "")]
    let live = try #require(fold(events: pending).turns.first?.openBeat?.asks.first)
    #expect(live.status == .open && !live.isPending([RawUTF8("")]))
    let ended = fold(events: pending + [event(4, .sessionExited(.init()))])
    let expired = try #require(ended.turns.first?.beats.first?.asks.first)
    #expect(expired.status == .expired && expired.endMs == nil)
}

@Test func cutSeqIsUniquePrependInvariantAndTracksLastEventSeq() {
    #expect(fold(events: []).lastEventSeq == 0)
    // Cut followed by incarnation jump on next event produces strictly increasing unique .cut seqs.
    var incJump = start(4, "t2")
    incJump.incarnation = 2
    let jumped = fold(events: [start(1, "t1"), start(2, "t2"), say(3, .assistant, "mid", id: "t2"), incJump, event(5, .usageUpdated(.init()))])
    #expect(jumped.lastEventSeq == 5)
    #expect(jumped.turns.map(\.end.seq) == [1, 3, nil])
    // Prepending an off-page scope-open preserves .cut seq of an on-page scope-close.
    let scopeOpen = event(1, .scopeLifecycle(.with { $0.status = .running }), scope: "s")
    let scopeMsg = event(2, .message(.with { $0.role = .assistant; $0.text = "hi" }), scope: "s")
    let scopeClose = event(3, .scopeLifecycle(.with { $0.status = .completed }), scope: "s")
    let suffix = fold(events: [scopeMsg, scopeClose], scopeID: "s")
    let full = fold(events: [scopeOpen, scopeMsg, scopeClose], scopeID: "s")
    #expect(suffix.turns.first?.end == .cut(seq: 2, ms: 3000) && full.turns.first?.end == suffix.turns.first?.end)
}

@Test func partialOutcomeUsesBlocksAndStreamReset() {
    let feed = fold(events: [start(1), say(2, .assistant, "durable"), say(3, .assistant, "   "), end(4)])
    #expect(feed.partialOutcome(clearBoundarySeq: nil, streamReset: false) == .surviving)
    #expect(feed.partialOutcome(clearBoundarySeq: nil, streamReset: true) == .cleared)
    #expect(feed.partialOutcome(clearBoundarySeq: 2, streamReset: true) == .replaced(2))
    #expect(feed.partialOutcome(clearBoundarySeq: 3, streamReset: false) == .cleared) // whitespace durable msg
    #expect(feed.partialOutcome(clearBoundarySeq: 4, streamReset: false) == .cleared) // turn_lifecycle end
}
