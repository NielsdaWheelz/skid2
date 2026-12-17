import AppKit
@testable import SkidApp
@testable import SkidCore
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

    controller.selectSession(codex)
    try await wait { store.history == .complete && store.selectedSession?.unread == false }
    try await viewportChanges(controller, store, codex)
}

@MainActor private func viewportChanges(_ controller: AppController, _ store: SkidStore, _ id: String) async throws {
    let transcript = controller.mainWindow.transcript
    let port = try #require(transcript.view.visibleViews.compactMap { $0 as? Scroll }.first)
    let page = try #require(port.documentView)
    let base = try #require(store.selectedEvents.last?.seq) + 100
    func message(_ index: Int, _ text: String) -> Skid_V1_SessionEvent {
        .with { $0.sessionID = id; $0.seq = base + Int64(index); $0.message.role = .assistant; $0.message.text = text }
    }
    let code = "```\n" + String(repeating: "x", count: 160) + " needle " + String(repeating: "x", count: 80) + "\n```"
    store.mergeSelectedEvents((0..<60).map { message($0, $0 == 30 ? code : "line \($0)") })
    controller.render()
    transcript.jumpToTail()

    var delta = message(0, "answer\ncontinued")
    delta.seq = 0
    delta.message.partial = true
    store.receive(.event(delta))
    // Isolate the scheduled paint from unrelated live window updates.
    let probe = TranscriptViewController(controller)
    probe.view.frame = transcript.view.bounds
    probe.partialsChanged()
    probe.render(store, controller.layout)
    try #require(probe.view.labels.contains("answer\ncontinued_"))
    controller.render()
    let height = page.bounds.height
    page.scroll(NSPoint(x: 0, y: height - port.contentSize.height - 24))
    try #require(transcript.isNearBottom && page.labels.contains("answer\ncontinued_"))
    store.receive(.event(message(60, "answer")))
    #expect(page.bounds.height < height && page.bounds.maxY == port.documentVisibleRect.maxY)
    #expect(transcript.isNearBottom && page.labels.contains("answer"))
    try await Task.sleep(for: .milliseconds(80))
    #expect(probe.view.labels.contains("answer\ncontinued_"))

    func offset(_ view: NSView) -> CGFloat { page.convert(view.bounds, from: view).minY - port.documentVisibleRect.minY }
    func line() throws -> NSTextField {
        try #require(page.visibleViews.compactMap { $0 as? NSTextField }.first { $0.stringValue == "line 40" })
    }
    page.scroll(NSPoint(x: 0, y: page.bounds.height - 980))
    try #require(!transcript.isNearBottom && !transcript.pendingPlacement)
    let y = try offset(line())
    store.mergeSelectedEvents([message(-1, "older page")])
    controller.render()
    #expect(try offset(line()) == y)

    var showsNew: Bool {
        transcript.view.visibleViews.contains { ($0 as? NSButton)?.attributedTitle.string.hasPrefix("↓ 1 new") == true }
    }
    store.mergeSelectedEvents([.with { $0.sessionID = id; $0.seq = base + 61; $0.error.message = "failed" }])
    store.receive(.readUpdated(.with { $0.sessionID = id; $0.readSeq = base; $0.unread = true }))
    try #require(showsNew && store.visitUnreadAnchor == nil && !transcript.pendingPlacement)
    controller.setOverlay(.find(query: "needle", activeIndex: 0))
    controller.render()
    #expect(!showsNew && !transcript.isNearBottom && store.unreadBelowCount == 1)
    transcript.becameVisible(store)
    #expect(store.visitUnreadAnchor == base && !transcript.pendingPlacement)
    func hit() throws -> NSTextView {
        try #require(page.visibleViews.compactMap { $0 as? NSTextView }.first { $0.string.contains("needle") })
    }
    let match = try hit()
    let strip = try #require(match.enclosingScrollView)
    let x = strip.documentVisibleRect.minX, hitY = offset(match)
    try #require(strip !== port && x > 0 && hitY > 0)
    store.mergeSelectedEvents([message(-2, "earlier needle")])
    controller.render()
    let restored = try hit()
    #expect(controller.overlay == .find(query: "needle", activeIndex: 1))
    #expect(offset(restored) == hitY && restored.enclosingScrollView?.documentVisibleRect.minX == x)

    let original = controller.mainWindow.root.bounds.size
    let small = NSSize(width: 1100, height: 480)
    page.scroll(NSPoint(x: 0, y: page.convert(restored.bounds, from: restored).minY - small.height - 10))
    try #require(offset(restored) > small.height && !restored.visibleRect.isEmpty)
    controller.mainWindow.setContentSize(small)
    let resized = try hit()
    let manager = try #require(resized.layoutManager)
    let glyphs = manager.glyphRange(forCharacterRange: (resized.string as NSString).range(of: "needle"), actualCharacterRange: nil)
    let rect = manager.boundingRect(forGlyphRange: glyphs, in: try #require(resized.textContainer))
    #expect(resized.visibleRect.contains(rect))
    controller.mainWindow.setContentSize(original)

    // Keep the glyphs inside the page viewport but just beyond the code strip.
    let codeHit = try hit()
    let nested = try #require(codeHit.enclosingScrollView)
    let body = try #require(nested.documentView)
    body.scroll(NSPoint(x: body.convert(rect, from: codeHit).minX - nested.contentSize.width - 4, y: 0))
    let offscreenX = nested.documentVisibleRect.minX
    try #require(page.convert(rect, from: codeHit).intersects(port.documentVisibleRect))
    try #require(!body.convert(rect, from: codeHit).intersects(nested.documentVisibleRect))
    controller.render()
    #expect(nested.documentVisibleRect.minX == offscreenX)

    page.scroll(NSPoint(x: 0, y: page.bounds.height - 980))
    let manual = try offset(line())
    store.mergeSelectedEvents([message(-3, "oldest page")])
    controller.render()
    #expect(try offset(line()) == manual)

    // Stay on the main actor so each new visit's history load remains pending.
    func pendingVisit() {
        controller.selectSession(nil)
        controller.selectSession(id)
    }
    pendingVisit()
    store.mergeSelectedEvents((0..<60).map { message($0, "line \($0)") })
    controller.render()
    try #require(transcript.pendingPlacement && page.bounds.height > port.contentSize.height)
    page.scroll(NSPoint(x: 0, y: 100))
    #expect(!transcript.pendingPlacement)

    let plan = Skid_V1_SessionEvent.with {
        $0.sessionID = id; $0.seq = base; $0.interactionOpened.planExit.planMarkdown = "plan"
    }
    pendingVisit()
    store.mergeSelectedEvents([plan])
    controller.render()
    try #require(transcript.pendingPlacement)
    port.onScroll = nil // Explicit navigation must work without a scroll callback.
    transcript.jumpToPlan(plan.seq)
    #expect(!transcript.pendingPlacement)

    pendingVisit()
    func scoped(_ i: Int) -> Skid_V1_SessionEvent {
        var event = message(i, "line \(i)")
        event.scopeID = "s"
        return event
    }
    var scopedPlan = plan
    scopedPlan.scopeID = "s"
    store.mergeSelectedEvents([scopedPlan] + (1..<60).map(scoped))
    controller.inspectScope("s")
    try #require(transcript.pendingPlacement && transcript.isNearBottom)
    transcript.jumpToPlan(scopedPlan.seq)
    #expect(transcript.pendingPlacement && !transcript.isNearBottom)
    transcript.jumpToTail()
    store.receive(.event(scoped(60)))
    #expect(port.documentVisibleRect.maxY == page.bounds.maxY)
    page.scroll(NSPoint(x: 0, y: page.bounds.height - 980))
    let scopedY = try offset(line())
    store.mergeSelectedEvents([scoped(-1)])
    controller.render()
    #expect(try offset(line()) == scopedY)
    controller.exitScope()
    try #require(transcript.pendingPlacement)

    // Find was opened before the first root page supplied its sole match.
    controller.setOverlay(.find(query: "needle", activeIndex: 0))
    controller.render()
    store.mergeSelectedEvents((100..<160).map { message($0, $0 == 130 ? code : "line \($0)") })
    controller.render()
    try #require(controller.findCount == 1 && transcript.pendingPlacement)
    controller.moveMatch(1)
    #expect(!transcript.pendingPlacement)
    #expect(try hit().visibleRect.contains(rect))
    page.scroll(.zero)
    controller.moveMatch(-1)
    #expect(try hit().visibleRect.contains(rect))
    controller.selectSession(nil)
}
