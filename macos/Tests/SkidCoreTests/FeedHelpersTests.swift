import SkidCore
import Testing

struct FeedHelpersTests {
    private func session(_ id: String, _ phase: Skid_V1_SessionPhase, parent: String = "", born: Int64 = 0,
                         updated: Int64 = 0, unread: Bool = false) -> Skid_V1_Session {
        .with {
            $0.sessionID = id
            $0.phase = phase
            $0.parentID = parent
            $0.createdAtUnixMs = born
            $0.updatedAtUnixMs = updated
            $0.unread = unread
        }
    }

    @Test func sendEligibility() {
        for phase: Skid_V1_SessionPhase in [.starting, .idle, .working, .awaitingInteraction, .closing, .ended, .failed] {
            var s = session("s", phase)
            #expect(s.canSendMessage == [.idle, .working, .awaitingInteraction].contains(phase))
            s.nativeID = "thread"
            #expect(s.canSendMessage == (phase != .starting && phase != .closing))
        }
    }

    @Test func motionlessTree() throws {
        var sessions = [
            session("p", .working, born: 1), session("r", .idle, born: 1, updated: 99),
            session("live", .idle, parent: "p"), session("unread", .ended, parent: "p", unread: true),
            session("read", .failed, parent: "p"), session("picked", .ended, parent: "p"),
            session("deep", .working, parent: "live"), session("lost", .idle, parent: "missing", born: 2),
            session("adopt", .working, parent: "done", born: 3), session("done", .ended, updated: 100),
            session("z", .failed, updated: 100), session("older", .ended, updated: 50),
        ]
        func tree(_ expanded: Set<String> = [], selected: String? = nil) -> SessionTree {
            buildSessionTree(sessions: sessions.reversed(), selectedID: selected, expandedFinishedParents: expanded)
        }
        let projection = tree()
        let prefix = ["p", "live", "deep", "unread", "finished:p"]
        let suffix = ["r", "lost", "adopt"]
        try #require(projection.rows.map(\.id) == prefix + suffix)
        guard case .finishedToggle("p", 1, 2, false) = projection.rows[4] else { Issue.record("expected two folded children"); return }
        let depths = projection.rows.compactMap { row -> Int? in
            if case .session(let node) = row { node.depth } else { nil }
        }
        #expect(depths == [0, 1, 2, 1, 0, 0, 0])
        #expect(tree(selected: "picked").rows.map(\.id) == prefix + ["picked"] + suffix)
        for selection in ["live", "picked"] {
            let expanded = tree(["p"], selected: selection)
            try #require(expanded.rows.map(\.id) == prefix + ["picked", "read"] + suffix)
            guard case .finishedToggle("p", 1, 2, true) = expanded.rows[4] else { Issue.record("finished count changed"); return }
        }
        #expect(projection.settledRootSessions.map(\.sessionID) == ["done", "z", "older"])
        sessions[0].updatedAtUnixMs = 999
        sessions[2].updatedAtUnixMs = 1000
        #expect(tree().rows.map(\.id) == projection.rows.map(\.id))
    }

    @Test func searchAndDifferences() {
        var s = session("id", .ended)
        s.title = "ledger"; s.hostID = "laptop"; s.profileKey = "personal"
        s.provider = .claude; s.cwd = "/src/cocoa"; s.worktreePath = "/branches/feature"
        for needle in ["DGER", "TOP", "SONAL", "LAUDE", "COCOA", "ATURE", " "] {
            #expect(sessionMatchesQuery(s, query: needle))
        }
        #expect(!sessionMatchesQuery(s, query: "codex"))
        var child = s
        #expect(childDifferenceSubtitle(child: child, parent: s).isEmpty)
        child.provider = .agy
        #expect(childDifferenceSubtitle(child: child, parent: s) == "agy")
        child.hostID = "remote"
        #expect(childDifferenceSubtitle(child: child, parent: s) == "remote · agy")
        child.provider = .claude
        #expect(childDifferenceSubtitle(child: child, parent: s) == "remote")
    }

    private func event(_ seq: Int64, _ payload: Skid_V1_SessionEvent.OneOf_Payload, item: String = "") -> Skid_V1_SessionEvent {
        .with {
            $0.seq = seq
            $0.itemID = item
            $0.tsUnixMs = seq * 1000
            $0.payload = payload
        }
    }

    private func tool(_ status: Skid_V1_ToolCallStatus, _ detail: String, name: String = "", summary: String = "")
        -> Skid_V1_SessionEvent.OneOf_Payload {
        .toolCall(.with { $0.status = status; $0.detailJson = detail; $0.toolName = name; $0.summary = summary })
    }

    @Test func toolFoldingAndTurnDuration() throws {
        let events = [
            event(1, .turnLifecycle(.with { $0.started = true })),
            event(2, tool(.inProgress, "{\"path\":\"a\"}", name: "Read", summary: "a"), item: "x"),
            event(3, .message(.with { $0.role = .thought; $0.text = "checking" })),
            event(4, tool(.completed, "{\"result\":1}", name: "changed"), item: "x"),
            event(5, tool(.completed, "separate", name: "Bash")), event(6, tool(.failed, "another", name: "Read")),
            event(7, .message(.with { $0.role = .assistant; $0.text = "done" })),
            event(8, .message(.with { $0.role = .assistant; $0.partial = true })),
            event(9, .turnLifecycle(.init())),
        ]
        let items = buildFeedItems(events: events.reversed())
        #expect(items.map(\.id) == [2, 7])
        guard case .work(let run) = items.first?.content else { Issue.record("expected work run"); return }
        let step = try #require(run.steps.first)
        #expect(run.id == 2 && run.steps.count == 3 && !run.isRunning)
        #expect(run.thoughts == ["checking"])
        #expect(run.summary == "3 steps · Read 2 · Bash 1 · 1 failed")
        #expect(step.status == .completed && step.toolName == "Read" && step.summary == "a")
        #expect(step.inputJSON == "{\"path\":\"a\"}" && step.outputJSON == "{\"result\":1}")
        #expect(items.last?.elapsedSeconds == 8)
        let live = buildFeedItems(events: Array(events.prefix(3)) + [
            event(4, tool(.pending, "", name: "Edit", summary: "b")), event(5, tool(.completed, "", name: "Bash")),
        ])
        guard case .work(let pending) = live.last?.content else { Issue.record("expected pending run"); return }
        #expect(pending.isRunning)
        #expect(pending.summary == "3 steps · running Edit b")
    }

    @Test func exitBreaksUnfinishedTurnAndInteraction() throws {
        let items = buildFeedItems(events: [
            event(1, .turnLifecycle(.with { $0.started = true })),
            event(2, .interactionOpened(.with { $0.providerRequestID = "q"; $0.question = .init() })),
            event(3, .sessionExited(.with { $0.reason = "disconnected" })),
            event(4, .interactionResolved(.with { $0.providerRequestID = "q"; $0.disposition = .cancelled })),
            event(5, .turnLifecycle(.init())),
        ])
        try #require(items.map(\.id) == [2, 3, 4])
        guard case .receipt("question") = items[0].content, case .receipt("cancelled") = items[2].content else {
            Issue.record("a later run changed an earlier request"); return
        }
    }

    @Test func thoughtOnlySummary() {
        let thought = event(1, .message(.with { $0.role = .thought; $0.text = "checking" }))
        let live = buildFeedItems(events: [thought])
        let settled = buildFeedItems(events: [thought, event(2, .turnLifecycle(.init()))])
        guard case .work(let running) = live.first?.content, case .work(let finished) = settled.first?.content else {
            Issue.record("expected thought runs"); return
        }
        #expect(running.summary == "thinking …")
        #expect(finished.summary == "thinking")
    }

    @Test func reports() throws {
        let items = buildFeedItems(events: ["session abc (fix ) this) failed", "session def (ok) ended", "session abc (oops) broken"]
            .enumerated().map { i, text in event(Int64(i + 1), .message(.with { $0.role = .childReport; $0.text = text })) })
        try #require(items.count == 3)
        guard case .childReport(let failed) = items[0].content, case .childReport(let ended) = items[1].content,
              case .message(let fallback) = items[2].content else { Issue.record("incorrect report parsing"); return }
        #expect(failed.sessionID == "abc" && failed.title == "fix ) this" && failed.phase == .failed)
        #expect(ended.phase == .ended && fallback.text == "session abc (oops) broken")
    }

    @Test func receiptsAcrossToolUpdates() throws {
        let permission = Skid_V1_Interaction.with {
            $0.providerRequestID = "p"
            $0.permission.toolName = "Bash"
            $0.permission.summary = "list files"
        }
        let items = buildFeedItems(events: [
            event(1, tool(.pending, "stub"), item: "a"), event(2, .interactionOpened(permission)),
            event(3, .interactionOpened(.with { $0.providerRequestID = "q"; $0.question = .init() })),
            event(4, .interactionResolved(.with { $0.providerRequestID = "p"; $0.disposition = .accepted })),
            event(5, tool(.inProgress, "input"), item: "a"), event(6, tool(.inProgress, ""), item: "a"),
            event(7, tool(.failed, "output", name: "Bash", summary: "list"), item: "a"),
        ])
        try #require(items.map(\.id) == [1, 2, 3])
        guard case .work(let run) = items[0].content, case .receipt(let settled) = items[1].content,
              case .receipt(let pending) = items[2].content else { Issue.record("expected two receipts"); return }
        #expect(run.steps.first?.inputJSON == "input" && run.steps.first?.outputJSON == "output")
        #expect(run.steps.first?.summary == "list" && run.steps.first?.status == .failed)
        #expect(run.summary == "1 step · Bash 1 · 1 failed")
        #expect(settled == "allowed · Bash · list files")
        #expect(pending == "question")
    }
}
