import Foundation
@testable import SkidCore
import Testing

struct ActionHelpersTests {
    private func failure(_ error: Error, _ action: ActionKind = .send, host: String = "desk",
                         nativeID: String = "thread", sessions: [String: Skid_V1_Session] = [:]) -> ActionFailure {
        describeError(error, action: action, hostID: host, provider: .codex, profileKey: "work",
                      nativeID: nativeID, sessions: sessions)
    }

    @Test func refusals() {
        let messages: [(Skid_V1_RefusalCode, String)] = [
            (.hostOffline, "desk is offline. nothing was sent."),
            (.writerInUse, "conversation is already open in another session."),
            (.sessionClosing, "this session is closing. nothing was sent."),
            (.sessionEnded, "this session has ended."),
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

    @Test func writerIdentityIncludesClosingOwner() {
        let refusal = SkidError.refusal(.writerInUse, "")
        var session = Skid_V1_Session.with {
            $0.sessionID = "s"; $0.hostID = "desk"; $0.provider = .codex; $0.profileKey = "work"; $0.nativeID = "thread"
        }
        for phase: Skid_V1_SessionPhase in [.starting, .working, .closing, .ended, .failed] {
            session.phase = phase
            let owner = failure(refusal, .start, sessions: ["s": session]).conflictingSessionID
            #expect(owner == (phase == .ended || phase == .failed ? nil : "s"))
        }
        session.phase = .idle
        var otherProvider = session
        otherProvider.provider = .claude
        var otherProfile = session
        otherProfile.profileKey = "home"
        #expect(failure(refusal, .start, sessions: ["s": otherProvider]).conflictingSessionID == nil)
        #expect(failure(refusal, .start, sessions: ["s": otherProfile]).conflictingSessionID == nil)
        #expect(failure(refusal, .start, host: "elsewhere", sessions: ["s": session]).conflictingSessionID == nil)
        #expect(failure(refusal, .start, nativeID: "other", sessions: ["s": session]).conflictingSessionID == nil)
        session.nativeID = ""
        #expect(failure(refusal, .start, nativeID: "", sessions: ["s": session]).conflictingSessionID == nil)
    }

    @Test func permissionLabels() {
        func label(_ text: String, _ kind: Skid_V1_PermissionOptionKind = .unspecified) -> String {
            permissionOptionLabel(.with { $0.label = text; $0.optionKind = kind })
        }
        for (raw, human) in [("accept", "allow"), ("acceptForSession", "allow for session"),
                             ("decline", "deny"), ("cancel", "cancel"), ("read this file", "read this file")] {
            #expect(label(raw) == human)
        }
        let exec = #"{"acceptWithExecpolicyAmendment":{"execpolicy_amendment":["git","status"]}}"#
        let net = #"{"applyNetworkPolicyAmendment":{"network_policy_amendment":{"action":"deny","host":"example.test","port":443,"enabled":true,"note":null}}}"#
        #expect(label(exec) == "always allow git status")
        #expect(label(net) == "always deny example.test")
        for raw in ["{}", " {bad", "[1]", " \n"] { #expect(label(raw, .rejectAlways) == "always deny") }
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

    @Test func descendantsAndResume() {
        func session(_ id: String, _ parent: String, _ phase: Skid_V1_SessionPhase) -> Skid_V1_Session {
            .with { $0.sessionID = id; $0.parentID = parent; $0.phase = phase; $0.nativeID = "thread"; $0.cwd = "/source" }
        }
        var root = session("root", "", .idle)
        let family = [root, session("child", "root", .ended), session("grandchild", "child", .closing),
                      session("working", "root", .working), session("other", "", .working)]
        let sessions = Dictionary(uniqueKeysWithValues: family.map { ($0.sessionID, $0) })
        #expect(liveDescendantCount(of: "root", in: sessions) == 2)
        #expect(liveDescendantCount(of: "working", in: sessions) == 0)
        for phase: Skid_V1_SessionPhase in [.idle, .closing, .ended, .failed] {
            root.phase = phase
            #expect(root.canResume == (phase == .ended || phase == .failed))
        }
        root.nativeID = ""
        #expect(!root.canResume)
        #expect(root.resumeCWD == "/source")
        root.worktreePath = "/tree"
        #expect(root.resumeCWD == "/tree")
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
