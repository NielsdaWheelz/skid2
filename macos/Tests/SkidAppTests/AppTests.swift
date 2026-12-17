import AppKit
@testable import SkidApp
import SkidCore
import Testing

private let factory = ProcessInfo.processInfo.environment["SKID_TEST_FACTORY_URL"]

private extension NSView {
    var visibleViews: [NSView] { isHidden ? [] : [self] + subviews.flatMap(\.visibleViews) }
    var labels: [String] { visibleViews.compactMap { ($0 as? NSTextField)?.stringValue } }
}

private struct Stack: Decodable {
    let hub_url: URL
    let repo_dir, session_id: String
}

@Test(.enabled(if: factory != nil), .timeLimit(.minutes(1)))
@MainActor func liveAppKit() async throws {
    var request = URLRequest(url: try #require(factory.flatMap(URL.init(string:))).appending(path: "stack"))
    request.httpMethod = "POST"
    let (data, _) = try await URLSession.shared.data(for: request)
    let stack = try JSONDecoder().decode(Stack.self, from: data)

    try #require(NSApplication.shared.setActivationPolicy(.accessory))
    try await exercise(AppController(windowActive: { _ in true }), stack)
}

@MainActor private func exercise(_ controller: AppController, _ stack: Stack) async throws {
    let window = controller.mainWindow, page = window.transcript.view, manifest = window.manifest.view
    window.setContentSize(.init(width: 1280, height: 800))
    controller.connect(stack.hub_url, save: false)
    defer { controller.disconnect(); window.close() }
    controller.windowDidBecomeKey(Notification(name: NSWindow.didBecomeKeyNotification, object: window))
    let store = try #require(controller.store)
    try #require(controller.isMainWindowKey && !window.isVisible && window.root.bounds.size == CGSize(width: 1280, height: 800))

    func wait(_ ready: () -> Bool, sourceLocation: SourceLocation = #_sourceLocation) async throws {
        let deadline = ContinuousClock.now + .seconds(10)
        while !ready() {
            try #require(ContinuousClock.now < deadline, "timed out, \(String(describing: controller.statusNotice))", sourceLocation: sourceLocation)
            try await Task.sleep(for: .milliseconds(10))
        }
    }
    func command(_ cmd: SkidCommand) throws {
        try #require(controller.canRunCommand(cmd) == true)
        controller.run(cmd)
    }
    func edit(_ target: FocusTarget, _ text: String) throws {
        let field = try #require(controller.fields[target])
        field.stringValue = text
        controller.controlTextDidChange(Notification(name: NSControl.textDidChangeNotification, object: field))
    }
    func key(_ code: UInt16, _ chars: String) throws {
        let event = try #require(NSEvent.keyEvent(with: .keyDown, location: .zero, modifierFlags: [], timestamp: 0,
            windowNumber: window.windowNumber, context: nil, characters: chars, charactersIgnoringModifiers: chars,
            isARepeat: false, keyCode: code))
        try #require(controller.key(event))
    }
    func start(_ profile: String, parent: String = "") async throws -> String {
        let id = try await store.client.startSession(.with {
            $0.hostID = "host"; $0.profileKey = profile; $0.cwd = stack.repo_dir; $0.parentID = parent
        }).session.sessionID
        try await wait { store.sessions[id]?.phase == .idle }
        controller.selectSession(id)
        try await wait { store.history == .complete }
        controller.activeBuffer.edit(text: profile == "agy" ? "review" : "run echo hello and reply ok")
        try #require(controller.canSendNow)
        controller.send()
        try await wait { controller.activeCard != nil && controller.activeBuffer.text.isEmpty }
        return id
    }

    try await wait { store.connection == .connected }
    controller.selectSession(stack.session_id)
    try await wait { store.history == .complete && store.selectedSession?.unread == false }
    #expect(!window.transcript.pendingPlacement && window.transcript.isNearBottom)
    #expect(store.selectedSession?.readSeq == store.selectedEvents.last?.seq)

    let claude = try await start("claude")
    let permission = try #require(controller.activeCard?.interaction.permission)
    #expect(permission.toolName == "bash" && permission.toolCallID == "id-11")
    #expect(store.selectedEvents.contains { $0.itemID == permission.toolCallID && $0.toolCall.status == .inProgress })
    #expect(page.labels.contains("bash") && page.labels.contains("allow?"))
    try command(.first)
    try await wait { controller.activeCard?.interaction.question.items.first?.id == "choose" }
    #expect(!page.labels.contains("allow?"))
    #expect(store.selectedEvents.contains { $0.itemID == permission.toolCallID && $0.toolCall.status == .completed })
    #expect(!controller.canRunCommand(.answer))
    controller.focus = .question(itemIndex: 0, optionIndex: 0)
    controller.render()
    try key(49, " ")
    try edit(.question(itemIndex: 0, optionIndex: nil), "other")
    try command(.answer)
    try await wait { controller.activeCard?.interaction.planExit.planMarkdown == "draft" }
    try command(.answer)
    try await wait { controller.selectedSession?.phase == .idle && controller.activeCard == nil }
    let session = try #require(controller.selectedSession)
    #expect(session.contextUsed == 19956 && session.contextSize == 1_000_000)
    let gauge = try #require(manifest.visibleViews.first { ($0 as? NSTextField)?.stringValue == session.contextLabel })
    #expect(gauge.superview?.subviews.contains { $0.frame.size == CGSize(width: 60, height: 6) && $0.subviews.first?.frame.width == 1 } == true)
    try command(.rename)
    try edit(.title, "alpha review")
    controller.commitRename()
    try await wait { controller.selectedSession?.title == "alpha review" }
    let snapshot = try await store.client.getSnapshot(.init())
    #expect(snapshot.sessions.first { $0.sessionID == claude }?.title == "alpha review")

    let agy = try await start("agy", parent: claude)
    #expect(store.selectedPartials[.thought] == "hmm" && page.labels.contains("hmm"))
    try command(.first)
    try await wait { controller.activeCard?.interaction.question.items.first?.id == "color" }
    #expect(store.selectedPartials[.assistant] == "ok" && page.labels.contains("ok_"))
    #expect(store.selectedEvents.contains { $0.message.role == .thought && $0.message.text == "hmm" })
    #expect(store.selectedEvents.contains { $0.toolCall.toolName == "bash" && $0.toolCall.status == .completed })

    let codex = try await start("codex")
    let options = try #require(controller.activeCard?.interaction.permission.options)
    #expect(options.map(\.optionID) == ["turn", "strict", "session", "decline"])
    let partial = "i’ll run `echo hello`."
    #expect(store.selectedPartials[.assistant] == partial && page.labels.contains(partial + "_"))
    try command(.fourth)
    try await wait { controller.selectedSession?.phase == .idle && controller.activeCard == nil }
    #expect(store.selectedPartials.isEmpty && page.labels.contains("i’ll run echo hello."))
    #expect(store.selectedEvents.contains { $0.message.role == .assistant && $0.message.text == partial })
    #expect(store.selectedEvents.contains { $0.interactionResolved.disposition == .declined })

    try command(.jump)
    try #require(store.selectedSessionID == agy && controller.returnOrigin == .session(codex))
    try #require(controller.activeCard?.interaction.question.items.first?.id == "color")
    try await wait { store.history == .complete }
    #expect(!controller.canRunCommand(.answer))
    for (i, text) in ["ochre", "7", "true", "1.5"].enumerated() {
        try edit(.question(itemIndex: i, optionIndex: nil), text)
    }
    try command(.answer)
    try await wait { store.sessions[agy]?.phase == .idle && store.sessions[agy]?.pendingCard == nil }
    try await wait { store.selectedSessionID == codex && store.history == .complete }
    let history = try await store.client.getEvents(.with { $0.sessionID = agy })
    #expect(history.events.contains { $0.message.role == .assistant && $0.message.text == "ok" })

    try command(.finder)
    try edit(.finder, "alpha")
    try #require(controller.listedIDs == [claude])
    try key(125, "\u{f701}")
    try await wait { controller.previewID == claude && page.labels.contains("draft") }
    try #require(!controller.isTranscriptVisible)
    // Switch from the populated preview to loaded history, excluding network and window-server presentation.
    let elapsed = ContinuousClock().measure {
        controller.dismissOverlay()
        controller.render()
        window.root.layoutSubtreeIfNeeded()
        window.root.displayIfNeeded()
    }
    try #require(controller.isTranscriptVisible && !store.feed.items.isEmpty && page.labels.contains("i’ll run echo hello."))
    #expect(elapsed < .milliseconds(400))
    print("offscreen session switch through layout and draw took \(elapsed)")
    try command(.finder)
    try edit(.finder, "alpha")
    try key(125, "\u{f701}")
    controller.commitFinder()
    try await wait { store.selectedSessionID == claude && store.history == .complete }
    #expect(controller.overlay == .none && controller.isTranscriptVisible)
    try command(.find)
    try edit(.title, "echo")
    let count = controller.findCount
    try #require(count >= 2)
    try command(.next)
    #expect(window.strip.labels.contains("2 of \(count)"))
    try command(.previous)
    #expect(window.strip.labels.contains("1 of \(count)"))
    controller.dismissOverlay()

    try await wait { if case .loaded = controller.activeDiff.listing { true } else { false } }
    guard case .loaded(let listing) = controller.activeDiff.listing else { Issue.record(); return }
    #expect(listing.repoRoot == stack.repo_dir && manifest.labels.contains("3 files"))
    #expect(manifest.labels.contains("file") && manifest.labels.contains("staged") && manifest.labels.contains("untracked"))
    #expect(Dictionary(uniqueKeysWithValues: listing.files.map { ($0.path.raw, $0.badge) }) ==
        ["file": .modified, "staged": .added, "untracked": .untracked])
    controller.openDiff(RawUTF8("file"))
    try await wait { if case .loaded = controller.activeDiff.openFile?.load { true } else { false } }
    #expect(controller.showDiff && window.diff.view.visibleViews.contains { ($0 as? NSTextView)?.string.contains("base\nmodified\n") == true })
    controller.exitDiff()
    try command(.close)
    try #require(controller.overlay == .armedClose(includeChildren: true) && controller.selectedSession?.isOpen == true)
    try command(.close)
    try await wait { store.sessions[claude]?.phase == .ended && store.sessions[agy]?.phase == .ended }
    #expect(store.sessions[codex]?.isOpen == true && controller.overlay == .none)
}
