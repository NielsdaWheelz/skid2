import Foundation
@testable import SkidCore
import Testing

struct ActionHelpersTests {
    @Test func concreteModelDefaultsAndEffortTransitions() {
        var profile = Skid_V1_ProfileInfo()
        #expect(profile.defaultModel == nil)
        let simple = Skid_V1_ModelInfo.with { $0.id = "simple" }
        var deep = Skid_V1_ModelInfo.with {
            $0.id = "deep"; $0.efforts = ["low", "medium", "high"]; $0.defaultEffort = "medium"; $0.isDefault = true
        }
        profile.models = [simple, deep]
        #expect(profile.defaultModel?.id == "deep")
        #expect(profile.defaultModel?.preferredEffort() == "medium")
        #expect(deep.preferredEffort(keeping: "high") == "high")
        #expect(deep.preferredEffort(keeping: "max") == "medium")
        #expect(simple.preferredEffort(keeping: "high").isEmpty)
        deep.isDefault = false
        deep.defaultEffort = "retired"
        profile.models = [simple, deep]
        #expect(profile.defaultModel == simple)
        #expect(deep.preferredEffort() == "low")
        deep.defaultEffort = ""
        #expect(deep.preferredEffort() == "high")
        deep.efforts = ["none", "medium"]
        #expect(deep.preferredEffort() == "medium")
        deep.efforts = ["low", "max"]
        #expect(deep.preferredEffort() == "low")
    }

    @Test func modelOverridesUseOnlyCurrentCatalogCapabilities() {
        var profile = Skid_V1_ProfileInfo()
        profile.models = [.with { $0.id = "active"; $0.efforts = ["high"] }, .with { $0.id = "simple" }]
        func overrides(_ current: String, model: String = "") -> (model: String, effort: String) {
            modelOverrides(in: profile, current: current, model: model, effort: "high")
        }
        #expect(profile.model("retired") == nil)
        #expect(overrides("retired").effort.isEmpty)
        #expect(overrides("").effort.isEmpty)
        #expect(overrides("retired", model: "active").effort == "high")
        #expect(overrides("active").model.isEmpty)
        #expect(overrides("active").effort == "high")
        #expect(overrides("active", model: "simple").effort.isEmpty)
        profile.models[0].efforts = ["low"]
        #expect(overrides("active").effort.isEmpty)
        #expect(overrides("", model: "active").effort == "low")
        #expect(modelOverrides(in: profile, current: "active", currentEffort: "high", model: "", effort: "").effort == "low")
        #expect(modelOverrides(in: profile, current: "active", currentEffort: "low", model: "", effort: "").effort.isEmpty)
        #expect(modelOverrides(in: profile, current: "active", currentEffort: "high", model: "simple", effort: "").effort.isEmpty)
        profile.models = []
        #expect(overrides("", model: "active").model.isEmpty)
    }

    private func failure(_ error: Error, _ action: ActionKind = .send, host: String = "desk") -> ActionFailure {
        describeError(error, action: action, hostID: host)
    }

    @Test func refusals() {
        let messages: [(Skid_V1_RefusalCode, String)] = [
            (.hostOffline, "desk is offline. nothing was sent."),
            (.sessionClosing, "this session is closing. nothing was sent."),
            (.interactionNotPending, "this request was already settled."),
            (.hasChildren, "this session has live child sessions."),
            (.permissionDenied, "permission denied by hub."),
            (.notFound, "the hub no longer has this session."),
        ]
        for (code, expected) in messages {
            #expect(failure(SkidError.refusal(code, "raw message")).message == expected)
        }
        for code: Skid_V1_RefusalCode in [.invalidArgument, .providerError, .spawnFailed, .internal, .limitExceeded] {
            #expect(failure(SkidError.refusal(code, "invalid state: constraint failed: CHECK sessions (275)")).message == "invalid state")
        }
        #expect(failure(SkidError.refusal(.sessionEnded, "session failed before starting")).message == "session failed before starting")
        #expect(failure(SkidError.refusal(.sessionEnded, "")).message == "this session has ended.")
        #expect(failure(SkidError.refusal(.unauthenticated, "worker identity required")).message == "worker identity required")
        #expect(failure(SkidError.refusal(.unauthenticated, "")).message == "not authenticated with hub.")
        #expect(failure(SkidError.refusal(.limitExceeded, "")).message == "session command queue is full.")
        #expect(failure(SkidError.refusal(.limitExceeded, "tree limit"), .start).message == "tree limit reached (4 levels or 16 live sessions).")
    }

    @Test func receiptDeadlinesAndTransportLoss() {
        let deadline = SkidError.rpc(code: "deadline_exceeded", message: "context deadline exceeded")
        #expect(failure(deadline, .start).message == "start timed out on desk; session failed.")
        #expect(failure(deadline, .cancel).message == "request timed out.")
        for code: URLError.Code in [.timedOut, .networkConnectionLost] {
            let error = URLError(code)
            #expect(failure(error, .start).message == "start unconfirmed; check the session list before trying again.")
            #expect(failure(error, .close).message == error.localizedDescription)
            for action: ActionKind in [.send, .answer] {
                #expect(failure(deadline, action, host: "").message == "delivery unconfirmed from host; sending again may duplicate it.")
                #expect(failure(error, action).message == "delivery unconfirmed; sending again may duplicate it.")
            }
        }
    }

    @Test func titleScalars() {
        #expect(sanitizeTitleInput("  a\nb\tc\u{0}d\u{85}e\u{2028}f\u{2029}g\u{61c}h\u{202e}i\u{2069}j  ") == "abcdefghij")
        let prefix = String(repeating: "e\u{301}", count: 59)
        #expect(sanitizeTitleInput(prefix + "a\u{200d}more") == prefix + "a")
        #expect(sanitizeTitleInput("x\u{200d}y\u{200d}\u{200d}") == "x\u{200d}y")
        #expect(sanitizeTitleInput(String(repeating: "x", count: 130)).unicodeScalars.count == 120)
    }

    @Test func attachmentLimitsBeforeRead() throws {
        let directory = FileManager.default.temporaryDirectory.appending(path: UUID().uuidString, directoryHint: .isDirectory)
        try FileManager.default.createDirectory(at: directory, withIntermediateDirectories: false)
        defer { try? FileManager.default.removeItem(at: directory) }
        let file = directory.appending(path: "paper.txt")
        let full = loadAttachment(from: file, currentCount: 8, currentBytes: 0)
        #expect(full == .failure(.init(message: "at most 8 attachments per message.")))
        #expect(loadAttachment(from: directory, currentCount: 0, currentBytes: 0) == .failure(.init(message: "choose a regular file.")))
        let data = Data("abc".utf8)
        try data.write(to: file)
        let link = directory.appending(path: "chosen-name")
        try FileManager.default.createSymbolicLink(at: link, withDestinationURL: file)
        let draft = try loadAttachment(from: link, currentCount: 7, currentBytes: maxAttachmentBytes - 3).get()
        #expect(draft.filename == "chosen-name" && draft.data == data && draft.sizeBytes == 3)
        let target = try loadAttachment(from: file, currentCount: 0, currentBytes: 0).get()
        #expect(draft.mimeType == target.mimeType)
        #expect(["text/plain", "application/octet-stream"].contains(target.mimeType))
        try FileManager.default.setAttributes([.posixPermissions: 0], ofItemAtPath: file.path)
        let tooLarge = loadAttachment(from: file, currentCount: 7, currentBytes: maxAttachmentBytes - 2)
        #expect(tooLarge == .failure(.init(message: "attachments exceed 12 mib total.")))
        #expect(makeImageAttachment(pngData: data, currentCount: 8, currentBytes: 0) == full)
        #expect(makeImageAttachment(pngData: data, currentCount: 7, currentBytes: maxAttachmentBytes) == tooLarge)
        let image = try makeImageAttachment(pngData: data, currentCount: 7, currentBytes: maxAttachmentBytes - 3).get()
        #expect(image.filename == "image.png" && image.mimeType == "image/png" && image.sizeBytes == 3)
    }

    @Test func descendantsIncludeLiveGrandchildrenOfDormantSessions() {
        func session(_ id: String, _ parent: String, _ phase: Skid_V1_SessionPhase) -> Skid_V1_Session {
            .with { $0.sessionID = id; $0.parentID = parent; $0.phase = phase }
        }
        let family = [session("root", "", .idle), session("child", "root", .ended), session("grandchild", "child", .closing),
                      session("working", "root", .working), session("other", "", .working)]
        let sessions = Dictionary(uniqueKeysWithValues: family.map { ($0.sessionID, $0) })
        #expect(liveDescendantCount(of: "root", in: sessions) == 2)
        #expect(liveDescendantCount(of: "working", in: sessions) == 0)
    }

    @Test @MainActor func attentionSkipsSelfAndLateStartCannotRollBackSession() {
        let store = SkidStore(client: SkidClient(baseURL: URL(fileURLWithPath: "/")))
        var changes = 0
        store.onSessionsChanged = { _ in changes += 1 }
        var session = Skid_V1_Session.with { $0.sessionID = "a"; $0.phase = .awaitingInteraction }
        store.acceptStarted(session)
        session.phase = .starting
        store.acceptStarted(session)
        #expect(store.sessions["a"]?.phase == .awaitingInteraction && changes == 1)
        #expect(store.nextAttentionSessionID() == "a")
        store.selectSession("a")
        #expect(store.nextAttentionSessionID() == nil)
        store.acceptStarted(.with { $0.sessionID = "b"; $0.phase = .working; $0.unread = true })
        #expect(store.nextAttentionSessionID() == "b")
        store.selectSession(nil)
    }

    @Test @MainActor func feedCacheTracksOverlappingHistoryAndSelection() {
        let store = SkidStore(client: SkidClient(baseURL: URL(fileURLWithPath: "/")))
        func page(_ ids: Int64...) -> [Skid_V1_SessionEvent] {
            ids.map { id in .with { $0.seq = id; $0.message.text = String(id) } }
        }
        store.selectSession("a")
        store.mergeSelectedEvents(page(5, 8))
        store.mergeSelectedEvents(page(11))
        store.mergeSelectedEvents(page(2, 3, 5))
        store.mergeSelectedEvents(page(3, 5, 8, 11, 17))
        #expect(store.selectedFeedItems.map(\.id) == [2, 3, 5, 8, 11, 17])
        #expect(store.selectedFeedItems.map(\.id) == store.selectedEvents.map(\.seq))
        store.selectSession(nil)
        #expect(store.selectedFeedItems.isEmpty)
    }

    @Test func planKeepsMarkdownAndSearchAddressThroughResolution() async throws {
        let md = "# **ship**\n- ship again"
        let open = Skid_V1_SessionEvent.with {
            $0.seq = 2; $0.interactionOpened.providerRequestID = "p"; $0.interactionOpened.planExit.planMarkdown = md
        }
        func check(_ events: [Skid_V1_SessionEvent], _ status: String) async throws {
            let rows = buildFeedItems(events: events)
            try #require(rows.map(\.id) == [2])
            guard case .plan(let markdown, let label) = rows[0].content else { Issue.record("lost plan"); return }
            #expect(markdown == md && label == status)
            let matches = await findMatches(in: rows, query: "ship")
            #expect(matches.map(\.itemID) == [2, 2] && matches.map(\.segmentKey) == ["b0", "b1"])
        }
        try await check([open], "plan")
        for (disposition, status): (Skid_V1_InteractionDisposition, String) in [
            (.accepted, "approved"), (.declined, "rejected"), (.cancelled, "cancelled"), (.expired, "expired"),
        ] {
            let resolved = Skid_V1_SessionEvent.with {
                $0.seq = 8; $0.interactionResolved.providerRequestID = "p"; $0.interactionResolved.disposition = disposition
            }
            try await check([resolved, open], status)
        }
    }
}
