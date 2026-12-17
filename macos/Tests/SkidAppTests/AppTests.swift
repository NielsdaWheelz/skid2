import AppKit
@testable import SkidApp
@testable import SkidCore
import Testing

private let factory = ProcessInfo.processInfo.environment["SKID_TEST_FACTORY_URL"]

private extension NSView {
    var visibleViews: [NSView] { isHidden ? [] : [self] + subviews.flatMap(\.visibleViews) }
    var labels: [String] { visibleViews.compactMap { ($0 as? NSTextField)?.stringValue ?? ($0 as? NSTextView)?.string } }
    var lines: [DeedLineView] { visibleViews.compactMap { $0 as? DeedLineView } }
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
    defer {
        controller.disconnect()
        #expect(!window.sessions.table.pointerInside && window.sessions.table.stillLine("c") == nil)
        window.close()
    }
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
    try command(.contents)
    try await wait { store.history == .complete }
    #expect(controller.inContents && !controller.isTranscriptVisible && store.selectedSession?.unread == true)
    #expect(!store.markReadKey(isTranscriptVisible: controller.isTranscriptVisible, isNearBottom: true,
                               pendingScrollToDivider: false).eligible)
    try command(.contents)
    try await wait { store.history == .complete && store.selectedSession?.unread == false }
    #expect(!window.transcript.pendingPlacement && window.transcript.isNearBottom)
    #expect(store.selectedSession?.readSeq == store.selectedEvents.last?.seq)

    let claude = try await start("claude")
    let permission = try #require(controller.activeCard?.interaction.permission)
    #expect(permission.toolName == "bash" && permission.toolCallID == "id-11")
    #expect(store.selectedEvents.contains { $0.itemID == permission.toolCallID && $0.toolCall.status == .inProgress })
    #expect(page.lines.count == 1 && page.lines.first?.beat.deeds.count == 1 && page.labels.contains("allow?"))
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
    #expect(store.selectedPartials[.assistant] == "ok" && page.labels.contains("ok"))
    #expect(store.selectedEvents.contains { $0.message.role == .thought && $0.message.text == "hmm" })
    #expect(store.selectedEvents.contains { $0.toolCall.toolName == "bash" && $0.toolCall.status == .completed })

    let thought = try #require(store.feed.turns.last?.beats.first { !$0.said.isEmpty })
    func reply(_ source: ReplyRef, body: String, canChange: Bool) async throws {
        try #require(controller.selectedSession?.canChangeSettings == canChange)
        controller.setReplyRef(source)
        controller.activeBuffer.edit(text: body)
        controller.send()
        try #require(controller.activeBuffer.delivery == .sending && controller.activeBuffer.text == body)
        #expect(!controller.setReplyRef(nil) && !controller.setReplyRef(thought.reply))
        #expect(controller.activeReplyRef == source)
        try await wait { controller.activeBuffer.delivery != .sending }
        #expect(controller.activeBuffer.text.isEmpty && controller.activeReplyRef == nil)
        #expect((controller.sessionDrafts[agy] == nil) == canChange)
    }
    try await reply(thought.reply, body: "queued reply", canChange: false)

    let codex = try await start("codex")
    let options = try #require(controller.activeCard?.interaction.permission.options)
    #expect(options.map(\.optionID) == ["turn", "strict", "session", "decline"])
    let partial = "i’ll run `echo hello`."
    #expect(store.selectedPartials[.assistant] == partial && page.labels.contains(partial))
    let pen = try #require(page.visibleViews.first { $0 is PenView })
    #expect(pen.frame.size == NSSize(width: 8, height: 2))
    #expect(page.visibleViews.compactMap { $0 as? BracketView }.first?.segments.last?.settled == false)
    try command(.fourth)
    try await wait { controller.selectedSession?.phase == .idle && controller.activeCard == nil }
    #expect(store.selectedPartials.isEmpty && page.labels.contains("i’ll run echo hello."))
    #expect(!page.visibleViews.contains { $0 is PenView })
    #expect(page.visibleViews.compactMap { $0 as? BracketView }.first?.segments.last?.settled == true)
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
    controller.selectSession(agy)
    try await wait { store.history == .complete && store.feed.turns.count == 2 && store.feed.turns.last?.end.isLive == false }
    try await reply(ReplyRef(beatID: thought.id, text: "first\n\nnext", isThought: true), body: "idle reply", canChange: true)
    try await wait { store.feed.turns.count == 3 && store.feed.turns.last?.end.isLive == false }
    let history = try await store.client.getEvents(.with { $0.sessionID = agy })
    #expect(history.events.contains { $0.message.role == .assistant && $0.message.text == "ok" })
    #expect(history.events.filter { $0.message.role == .user }.map(\.message.text) ==
            ["review", "> hmm\n\nqueued reply", "> first\n> \n> next\n\nidle reply"])
    controller.selectSession(codex)
    try await wait { store.history == .complete }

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
    try #require(controller.isTranscriptVisible && !store.feed.rows.isEmpty && page.labels.contains("i’ll run echo hello."))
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
    try gloss(controller, store, codex)
    try pageControls(controller, store, codex)
    try pageChrome(controller, store, codex)
    try foldedNavigation(controller, store, codex)
    try stillLines(controller, store)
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
    try #require(probe.view.labels.contains("answer\ncontinued"))
    controller.render()
    let height = page.bounds.height
    page.scroll(NSPoint(x: 0, y: height - port.contentSize.height - 24))
    try #require(transcript.isNearBottom && page.labels.contains("answer\ncontinued"))
    store.receive(.event(message(60, "answer")))
    #expect(page.bounds.height < height && page.bounds.maxY == port.documentVisibleRect.maxY)
    #expect(transcript.isNearBottom && page.labels.contains("answer"))
    try await Task.sleep(for: .milliseconds(80))
    #expect(probe.view.labels.contains("answer\ncontinued"))
    controller.run(.contents)
    probe.render(store, controller.layout)
    let row = try #require(probe.view.visibleViews.first { $0 is StripLine })
    probe.partialsChanged()
    try await Task.sleep(for: .milliseconds(80))
    #expect(row.isDescendant(of: probe.view))
    controller.run(.contents)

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

    // A turn cursor skips the divider even when the first unread row is outside the work.
    controller.dismissOverlay()
    let start = Skid_V1_SessionEvent.with {
        $0.sessionID = id; $0.seq = base - 3; $0.turnID = "divider"; $0.turnLifecycle.started = true
    }
    var prompt = message(-2, "prompt")
    prompt.turnID = start.turnID
    prompt.message.role = .user
    let end = Skid_V1_SessionEvent.with {
        $0.sessionID = id; $0.seq = base + 61; $0.turnID = start.turnID; $0.turnLifecycle = .init()
    }
    for answers in [[message(1, "answer")], []] {
        store.mergeSelectedEvents([start, prompt] + answers + [end])
        controller.render()
        transcript.moveCursor(-1, byTurn: true)
        let bracket = try #require(page.visibleViews.compactMap { $0 as? BracketView }.first)
        let row = try #require(page.visibleViews.first { $0.identifier?.rawValue == "divider" }?.superview)
        let top = bracket.convert(row.bounds, from: row).minY
        #expect(bracket.subviews.count == 2)
        #expect(bracket.subviews.first?.frame.maxY == top)
        #expect(bracket.subviews.last?.frame.minY == top + 28)
        _ = transcript.clearCursor()
    }

    let read = Skid_V1_SessionEvent.with {
        $0.sessionID = id; $0.seq = base + 1; $0.turnID = start.turnID; $0.toolCall.toolName = "read"; $0.toolCall.status = .completed
    }
    var narration = message(2, "unread narration")
    narration.message.role = .thought
    store.mergeSelectedEvents([start, prompt, read, narration, end])
    controller.render()
    transcript.moveCursor(-1, byTurn: false)
    func dividerRows() -> [String] {
        page.visibleViews.filter { $0.identifier?.rawValue == "divider" }.compactMap { $0.superview?.identifier?.rawValue }
    }
    #expect(dividerRows() == ["line\(read.seq)"])
    transcript.disclose(right: false, byTurn: true)
    #expect(dividerRows() == [String(narration.seq)])
    transcript.disclose(right: false, byTurn: true)
    #expect(dividerRows() == ["merged\(start.seq)"])

    // Stay on the main actor so each new visit's history load remains pending.
    func pendingVisit() {
        controller.selectSession(nil)
        controller.selectSession(id)
    }
    // Streaming in Contents moves the first turn from bottom-aligned to the top of a long page.
    pendingVisit()
    var live = start
    live.seq = end.seq + 1
    live.turnID = "streaming"
    store.mergeSelectedEvents([start, prompt, message(1, "short answer"), end, live])
    controller.render()
    let first = try #require(page.visibleViews.first { $0.identifier?.rawValue == String(prompt.seq) })
    try #require(page.bounds.height == port.contentSize.height && offset(first) > 200)
    controller.run(.contents)
    try controller.press(126, .command)
    delta.message.text = String(repeating: "streaming\n", count: 70)
    store.receive(.event(delta))
    try #require(controller.inContents && page.bounds.height == port.contentSize.height)
    try controller.press(36)
    try #require(!controller.inContents && !transcript.pendingPlacement && page.bounds.height > 1500)
    #expect(transcript.scrollY == 0)
    #expect(offset(first) == 0)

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

@MainActor private func gloss(_ c: AppController, _ store: SkidStore, _ id: String) throws {
    let transcript = c.mainWindow.transcript, page = transcript.view
    c.selectSession(id)
    defer { c.selectSession(nil) }
    let base: Seq = 100000
    func event(_ n: Seq, _ payload: Skid_V1_SessionEvent.OneOf_Payload) -> Skid_V1_SessionEvent {
        .with { $0.seq = base + n; $0.sessionID = id; $0.turnID = "t"; $0.tsUnixMs = n * 1000; $0.payload = payload }
    }
    func words(_ n: Seq, _ text: String) -> Skid_V1_SessionEvent {
        event(n, .message(.with { $0.role = .thought; $0.text = text }))
    }
    func read(_ n: Seq, _ text: String) -> Skid_V1_SessionEvent {
        event(n, .toolCall(.with { $0.toolName = "read"; $0.summary = text; $0.status = .completed }))
    }
    func click(_ line: DeedLineView) throws {
        let down = try #require(NSEvent.mouseEvent(with: .leftMouseDown, location: .zero, modifierFlags: [], timestamp: 0,
            windowNumber: c.mainWindow.windowNumber, context: nil, eventNumber: 1, clickCount: 1, pressure: 1))
        line.mouseDown(with: down)
    }
    var early = words(0, "early thought")
    early.message.partial = true
    store.receive(.event(early))
    c.render()
    let pen = try #require(page.visibleViews.first { $0 is PenView })
    let bracket = try #require(page.visibleViews.compactMap { $0 as? BracketView }.first)
    #expect(page.labels.contains("early thought") && bracket.segments.last?.settled == false)
    store.receive(.event(event(1, .turnLifecycle(.with { $0.started = true }))))
    #expect(bracket.segments.last?.settled == false && pen.hitTest(.zero) == nil && bracket.hitTest(.zero) == nil)
    store.mergeSelectedEvents([words(2, "one **two**"), read(3, "d/needle"), read(4, "d/b"),
                               words(5, "thinking"), read(6, "e/needle")])
    store.receive(.event(event(7, .turnLifecycle(.init()))))
    let first = try #require(page.lines.first)
    #expect(page.lines.count == 2 && !first.opened && bracket.segments.last?.settled == true)
    #expect(page.labels.contains("one two") && pen.superview == nil)
    first.peek(at: CGPoint(x: 1, y: 12))
    #expect(page.lines.first === first && first.labels.contains { $0.contains("1 of 2 · read d/needle") })
    first.peek(at: nil)
    try click(first)
    #expect(page.lines.first?.opened == true && page.labels.contains("d/needle, b"))
    try click(try #require(page.lines.first))
    #expect(!page.labels.contains("d/needle, b"))
    c.setOverlay(.find(query: "needle", activeIndex: 0))
    let elapsed = ContinuousClock().measure {
        c.render()
        c.mainWindow.root.layoutSubtreeIfNeeded()
        c.mainWindow.root.displayIfNeeded()
    }
    #expect(elapsed < .milliseconds(400))
    #expect(c.findCount == 2 && page.lines.map(\.opened) == [true, false] && page.labels.contains("1 found"))
    try click(try #require(page.lines.first))
    c.moveMatch(1)
    #expect(page.lines.map(\.opened) == [false, true])
    var earlier = words(-1, "earlier needle")
    earlier.turnID = "earlier"
    store.mergeSelectedEvents([earlier])
    c.render()
    #expect(c.overlay == .find(query: "needle", activeIndex: 2) && page.lines.map(\.opened) == [false, true])
    store.mergeSelectedEvents([words(5, "thinking"), event(7, .turnLifecycle(.init()))])
    c.render()
    #expect(c.findCount == 2 && page.lines.map(\.opened) == [false] && page.labels.contains("1 found"))
    #expect(!transcript.hasActiveFindMatch && c.mainWindow.strip.labels.contains("0 of 2"))
    c.moveMatch(1)
    #expect(c.overlay == .find(query: "needle", activeIndex: 0) && c.mainWindow.strip.labels.contains("1 of 2"))
    c.dismissOverlay()
    c.setOverlay(.find(query: "two", activeIndex: 0))
    c.render()
    #expect(c.findCount == 1)
    c.dismissOverlay()

    // A sole hit arrives passively. Revealing it cannot rely on scrolling to reattach the other rows.
    c.setOverlay(.find(query: "quoted", activeIndex: 0))
    c.render()
    let quote = "> " + String(repeating: "long message ", count: 18) + "quoted\n\nbody"
    store.mergeSelectedEvents([event(0, .message(.with { $0.role = .user; $0.text = quote }))])
    c.render()
    let port = try #require(page.visibleViews.compactMap { $0 as? Scroll }.first)
    try #require(port.documentView?.bounds.height == port.contentSize.height && c.mainWindow.strip.labels.contains("0 of 1"))
    port.onScroll = nil
    c.moveMatch(1)
    let hit = try #require(page.visibleViews.compactMap { $0 as? NSTextView }.first { $0.string.hasSuffix("quoted") })
    let manager = try #require(hit.layoutManager)
    let glyphs = manager.glyphRange(forCharacterRange: (hit.string as NSString).range(of: "quoted"), actualCharacterRange: nil)
    let rect = manager.boundingRect(forGlyphRange: glyphs, in: try #require(hit.textContainer))
    #expect(rect.minY >= 16)
    #expect(hit.visibleRect.contains(rect), "quote \(hit.bounds), visible \(hit.visibleRect), match \(rect)")
    #expect(c.mainWindow.strip.labels.contains("1 of 1") && page.labels.contains("one two") && page.lines.count == 1)
    c.dismissOverlay()

    var scope = event(8, .scopeLifecycle(.with { $0.status = .running; $0.label = "probe" }))
    scope.scopeID = "s"
    var output = words(9, "private scope")
    output.scopeID = "s"
    store.mergeSelectedEvents([scope, output])
    c.render()
    let card = try #require(page.visibleViews.compactMap { $0 as? Press }.first { $0.labels.contains("probe") })
    card.run(card)
    #expect(c.inspectedScope?.id == "s" && c.mainWindow.dock.view.isHidden && page.labels.contains("private scope"))
    c.exitScope()
    #expect(!c.mainWindow.dock.view.isHidden && !page.labels.contains("private scope"))

    let now = Int64(Date().timeIntervalSince1970 * 1000)
    var next = event(10, .turnLifecycle(.with { $0.started = true }))
    next.turnID = "live"
    var done = read(11, "file")
    done.turnID = "live"
    done.tsUnixMs = now
    var running = event(12, .toolCall(.with { $0.toolName = "bash"; $0.summary = "slow"; $0.status = .inProgress }))
    running.turnID = "live"
    running.itemID = "run"
    running.tsUnixMs = now
    store.mergeSelectedEvents([next, done, running])
    c.setOverlay(.find(query: "1s", activeIndex: 0))
    c.render()
    #expect(c.findCount == 0)
    c.dismissOverlay()
    try click(try #require(page.lines.last))
    let line = try #require(page.lines.last)
    let status = try #require(page.visibleViews.first { $0.identifier?.rawValue == "status\(running.seq)" } as? NSTextField)
    let before = status.frame.minY
    #expect(line.opened && line.frame.height == 22 && pen.superview == nil)
    transcript.tick(now: now + 3000)
    #expect(status.stringValue == "3s" && line.labels.contains("slow"))
    let gutter = try #require(page.visibleViews.first { $0 is ReplyGutter })
    transcript.tick(now: now + 70000000)
    #expect(page.lines.last === line && line.frame.height == 38 && status.frame.minY == before + 16)
    #expect(page.visibleViews.first { $0 is ReplyGutter }?.frame.minY == gutter.frame.minY - 16)
    for role: Skid_V1_MessageRole in [.thought, .assistant] {
        store.receive(.event(.with {
            $0.sessionID = id; $0.message.role = role; $0.message.partial = true
            $0.message.text = role == .thought ? "streamed thought" : "streamed answer"
        }))
    }
    c.render()
    let live = try #require(page.visibleViews.compactMap { $0 as? NSTextView }.first { $0.string == "streamed answer" })
    let top = live.convert(live.bounds, to: pen.superview).minY
    #expect(page.labels.contains("streamed thought") && pen.frame.minY >= top && pen.frame.minY < top + 22)
    let bottom = try #require(bracket.segments.last?.bottom)
    #expect(bracket.frame.minY + bottom == top - 14)

    var provisional = event(13, .message(.with { $0.role = .assistant; $0.text = "provisional" }))
    provisional.turnID = "live"
    provisional.tsUnixMs = now + 4000
    store.receive(.event(provisional))
    let answer = try #require(page.visibleViews.compactMap { $0 as? NSTextView }.first { $0.string == "provisional" })
    let foot = try #require(bracket.segments.last?.bottom)
    #expect(bracket.frame.minY + foot == answer.convert(answer.bounds, to: pen.superview).minY - 14)
    #expect(page.labels.contains("streamed thought") && !page.labels.contains("streamed answer"))

    var ask = event(14, .interactionOpened(.with { $0.providerRequestID = "old"; $0.permission.summary = "check" }))
    ask.turnID = "live"
    store.mergeSelectedEvents([ask])
    c.render()
    let expired = try #require(page.lines.last)
    expired.peek(at: CGPoint(x: 1, y: 12))
    #expect(expired.labels.contains(" · expired"))
    c.setOverlay(.find(query: "expired", activeIndex: 0))
    c.render()
    #expect(c.findCount == 1 && page.lines.last?.opened == true)
    c.dismissOverlay()

    // A call still running in the first beat must leave the second beat's strip pen alone.
    c.selectSession(nil)
    c.selectSession(id)
    var bash = event(2, .toolCall(.with { $0.toolName = "bash"; $0.status = .inProgress }))
    bash.itemID = "x"
    var readY = read(4, "file")
    readY.itemID = "y"
    readY.tsUnixMs = now
    store.mergeSelectedEvents([event(1, .turnLifecycle(.with { $0.started = true })), bash, words(3, "thinking"), readY])
    c.render()
    try #require(page.lines.count == 2 && store.selectedPartials.isEmpty)
    let second = page.lines[1]
    let origin = try #require(second.strip.penOrigin)
    let parent = try #require(pen.superview)
    #expect(pen.frame.origin == second.convert(CGPoint(x: origin.x, y: origin.y + 3), to: parent))

    // Streaming thought separates the durable narration from a provisional answer.
    store.mergeSelectedEvents([words(5, "working"), event(6, .message(.with { $0.role = .assistant; $0.text = "answer" }))])
    var stream = words(7, "more thought")
    stream.message.partial = true
    store.receive(.event(stream))
    c.focus = .page
    c.render()
    try c.press(126)
    let last = try #require(page.visibleViews.compactMap { $0 as? ReplyGutter }.last)
    #expect(last.frame.height == 22 && bracket.subviews.first?.frame.height == 22)
    let thought = ReplyRef(beatID: base + 5, text: "working", isThought: true)
    last.mouseDown(with: try c.mouse())
    #expect(c.activeReplyRef == thought)
    try c.press(53)
    try c.press(48)
    try c.press(125, .option)
    try c.press(36)
    #expect(c.activeReplyRef == thought && c.focus == .composer)
    try c.press(48)
    let unchanged = try #require(page.visibleViews.last { $0 is ReplyGutter })
    try c.press(36)
    #expect(c.focus == .composer && c.mainWindow.editing && c.activeReplyRef == thought && unchanged.superview != nil)
    try c.press(53)

    c.selectSession(nil)
    c.selectSession(id)
    store.mergeSelectedEvents([event(1, .turnLifecycle(.with { $0.started = true })),
                               event(2, .message(.with { $0.role = .assistant; $0.text = "only answer" }))])
    c.render()
    try c.press(48)
    try c.press(126)
    try c.press(36)
    #expect(c.focus == .page && c.activeReplyRef == nil && !transcript.clearCursor())
    #expect(!page.visibleViews.contains { $0 is ReplyGutter })
}

@MainActor private extension AppController {
    @discardableResult func press(_ code: UInt16, _ flags: NSEvent.ModifierFlags = [], chars: String = "") throws -> Bool {
        let event = try #require(NSEvent.keyEvent(with: .keyDown, location: .zero, modifierFlags: flags, timestamp: 0,
            windowNumber: mainWindow.windowNumber, context: nil, characters: chars, charactersIgnoringModifiers: chars,
            isARepeat: false, keyCode: code))
        return key(event)
    }

    func mouse(_ flags: NSEvent.ModifierFlags = [], at point: NSPoint = .zero) throws -> NSEvent {
        try #require(NSEvent.mouseEvent(with: .leftMouseDown, location: point, modifierFlags: flags, timestamp: 0,
            windowNumber: mainWindow.windowNumber, context: nil, eventNumber: 1, clickCount: 1, pressure: 1))
    }
}

@MainActor private func pageControls(_ c: AppController, _ store: SkidStore, _ id: String) throws {
    let window = c.mainWindow, transcript = window.transcript, view = transcript.view, dock = window.dock.view
    c.selectSession(id, origin: .draft(originID: nil))
    let menu = MainMenu(c)
    let toggle = try #require(menu.item(withTitle: "View")?.submenu?.item(withTitle: "Toggle Contents"))
    #expect(toggle.keyEquivalent == "o" && toggle.keyEquivalentModifierMask == [.control, .command])
    #expect(c.canRunCommand(.contents) && window.editing)
    #expect(try !c.press(123, .command))
    try c.press(48)
    try #require(c.focus == .page && !window.editing)
    #expect(try !c.press(0, chars: "a"))
    #expect(c.focus == .composer && window.editing)
    c.performCommand(toggle)
    #expect(c.focus == .page && c.inContents && view.labels.isEmpty)
    #expect(try !c.press(0, chars: "a"))
    #expect(c.focus == .page && !window.editing)
    c.run(.finder)
    try c.press(53)
    #expect(c.inContents && c.focus == .page && !window.editing)
    try c.press(124, .command)
    #expect(!c.inContents && c.focus == .page)
    try c.press(123, .command)
    c.run(.find)
    #expect(c.isFindOpen && !c.inContents && !c.canRunCommand(.contents))
    try c.press(53)
    c.run(.finder)
    try c.press(48)
    #expect(c.focus == .finder)
    try c.press(53)

    func event(_ n: Seq, _ payload: Skid_V1_SessionEvent.OneOf_Payload) -> Skid_V1_SessionEvent {
        .with { $0.seq = 200000 + n; $0.sessionID = id; $0.tsUnixMs = n * 1000; $0.turnID = n < 15 ? "a" : "b"; $0.payload = payload }
    }
    func message(_ n: Seq, _ role: Skid_V1_MessageRole, _ text: String) -> Skid_V1_SessionEvent {
        event(n, .message(.with { $0.role = role; $0.text = text }))
    }
    func read(_ n: Seq, _ path: String) -> Skid_V1_SessionEvent {
        event(n, .toolCall(.with { $0.toolName = "read"; $0.summary = path; $0.status = .completed }))
    }
    var scope = event(12, .scopeLifecycle(.with { $0.status = .running; $0.label = "hit scope" }))
    scope.scopeID = "child"
    store.mergeSelectedEvents([
        event(1, .turnLifecycle(.with { $0.started = true })), message(2, .user, "hit prompt"),
        message(3, .thought, "**hit** thought"), message(4, .assistant, "note"), read(5, "d/hit"), read(6, "d/b"),
        message(7, .thought, "second"), read(8, "e/hit"), message(9, .user, "hit interjection"),
        event(10, .error(.with { $0.message = "hit error" })),
        event(11, .interactionOpened(.with { $0.providerRequestID = "plan"; $0.planExit.planMarkdown = "hit plan" })), scope,
        message(13, .assistant, "# title\nhit answer"), event(14, .turnLifecycle(.init())),
        event(15, .turnLifecycle(.with { $0.started = true })), read(16, "live")
    ])
    c.render()
    let bracket = try #require(view.visibleViews.compactMap { $0 as? BracketView }.first)
    let doc = try #require(bracket.superview)
    let down = try c.mouse(), option = try c.mouse(.option)
    var gutters: [ReplyGutter] { view.visibleViews.compactMap { $0 as? ReplyGutter } }
    var merged: StripLine? { view.visibleViews.compactMap { $0 as? StripLine }.first { !($0 is DeedLineView) } }
    let first = try #require(gutters.first)
    let oldLine = try #require(view.lines.first)
    #expect(first.superview === doc && first.frame.minX == bracket.frame.minX - 22 && first.frame.width == 24)
    #expect(first.frame.height == 52 && first.labels.isEmpty)
    first.mouseEntered(with: down)
    #expect(first.labels == ["re"] && view.lines.first === oldLine)
    first.mouseExited(with: down)
    #expect(first.labels.isEmpty)
    #expect(!c.setReplyRef(nil))
    first.mouseDown(with: down)
    #expect(c.activeReplyRef == ReplyRef(beatID: 200003, text: "**hit** thought\n\nnote", isThought: true))
    #expect(!c.setReplyRef(c.activeReplyRef))
    #expect(c.focus == .composer && dock.labels.contains("**hit** thought note") && gutters.first?.labels == ["re"])
    let drop = try #require(dock.visibleViews.compactMap { $0 as? Press }.first { $0.attributedTitle.string == "esc" })
    #expect(drop.frame.height == 28)
    drop.mouseDown(with: down)
    #expect(c.activeReplyRef == nil)
    gutters.first?.mouseDown(with: down)
    gutters.first?.mouseDown(with: down)
    #expect(c.activeReplyRef == nil)
    try c.press(48)
    try c.press(126)
    let liveLine = try #require(view.lines.last)
    try #require(!transcript.pendingPlacement && bracket.subviews.first?.frame.height == liveLine.frame.height)
    #expect(bracket.subviews.first?.frame.minY == bracket.convert(liveLine.bounds, from: liveLine).minY)
    try c.press(123, .option)
    view.lines.last?.mouseDown(with: option)
    #expect(merged == nil && view.lines.count == 3)
    try c.press(126)
    try c.press(124)
    #expect(view.lines.map(\.opened) == [false, true, false] && bracket.subviews.first!.frame.height > 45)
    try c.press(123)
    #expect(view.lines.allSatisfy { !$0.opened })
    try c.press(125, .option)
    try c.press(126, .option)
    try c.press(124)
    #expect(view.lines.first?.opened == true && view.labels.contains("d/hit, b"))
    try c.press(123, .option)
    #expect(merged?.strip.marks.count == 1 && view.lines.count == 2 && view.lines.first?.opened == true)
    #expect(view.labels.contains("hit thought") && view.labels.contains("second") && view.labels.contains("hit error"))
    try c.press(123, .option)
    #expect(gutters.isEmpty && !view.labels.contains("hit thought") && view.labels.contains("hit answer"))
    #expect(merged?.strip.marks.count == 4 && view.lines.count == 1)
    try c.press(124)
    #expect(gutters.count == 2 && merged != nil)
    try c.press(124, .option)
    #expect(merged == nil && view.lines.count == 3)
    try c.press(123)
    view.lines.first?.mouseDown(with: option)
    #expect(merged?.labels.contains("3 · 2 thoughts · 1 note") == true)
    c.setOverlay(.find(query: "hit", activeIndex: 0))
    c.render()
    #expect(c.findCount == 9 && merged?.labels.contains("2 found") == true)
    c.dismissOverlay()
    merged?.mouseDown(with: option)
    let folded = try #require(merged)
    #expect(folded.accessibilityRole() == .button && folded.accessibilityLabel()?.contains("3 actions") == true)
    folded.mouseDown(with: option)
    #expect(merged === folded)
    c.setOverlay(.find(query: "hit", activeIndex: 0))
    c.render()
    #expect(c.findCount == 9 && merged?.labels.contains("7 found") == true)
    c.moveMatch(1)
    #expect(merged == nil && view.lines.count == 3 && view.lines.allSatisfy { !$0.opened })
    #expect(bracket.subviews.isEmpty)
    c.moveMatch(1)
    #expect(view.lines.first?.opened == true)
    for _ in 0..<6 { c.moveMatch(1) }
    #expect(c.findCount == 9 && merged?.labels.contains("7 found") == true && view.lines.count == 1)
    c.dismissOverlay()
    merged?.mouseDown(with: down)
    #expect(merged == nil && view.lines.count == 3)
    view.lines.first?.mouseDown(with: option)
    #expect(merged?.accessibilityPerformPress() == true)
    #expect(merged == nil)

    c.focus = .page
    c.render()
    try c.press(126, .option)
    try c.press(126, .option)
    try c.press(36)
    try #require(c.activeReplyRef?.beatID == 200003 && c.focus == .composer)
    c.activeBuffer.delivery = .sending
    c.render()
    gutters.last?.mouseDown(with: down)
    #expect(c.activeReplyRef?.beatID == 200003)
    #expect(dock.visibleViews.compactMap { $0 as? Press }.first { $0.attributedTitle.string == "esc" }?.isEnabled == false)
    c.activeBuffer.delivery = .idle
    c.run(.contents)
    c.inspectScope("child")
    #expect(!c.inContents && gutters.isEmpty && !c.canRunCommand(.contents))
    try c.press(48)
    #expect(c.focus != .page)
    c.openDiff(RawUTF8("file"))
    try c.press(48)
    #expect(c.focus != .page && !c.canRunCommand(.contents))
    c.run(.find)
    try c.press(53)
    #expect(c.overlay == .none && c.showDiff)
    try c.press(53)
    #expect(!c.showDiff && c.inspectedScope != nil)
    try c.press(53)
    #expect(c.inspectedScope == nil && c.activeReplyRef != nil)
    c.run(.contents)
    try c.press(53)
    #expect(!c.inContents && c.focus == .page && c.activeReplyRef != nil)
    c.focusComposer()
    try c.press(53)
    #expect(c.activeReplyRef == nil && !bracket.subviews.isEmpty && window.editing)
    try c.press(53)
    #expect(bracket.subviews.isEmpty && store.selectedSessionID == id)
    try c.press(53)
    #expect(store.selectedSessionID == nil)
}

@MainActor private func pageChrome(_ c: AppController, _ store: SkidStore, _ id: String) throws {
    c.selectSession(id)
    defer { c.selectSession(nil) }
    let transcript = c.mainWindow.transcript, view = transcript.view
    let port = try #require(view.visibleViews.compactMap { $0 as? Scroll }.first)
    let page = try #require(port.documentView)
    let down = try c.mouse(), now = Int64(Date().timeIntervalSince1970 * 1000)
    func event(_ n: Seq, _ payload: Skid_V1_SessionEvent.OneOf_Payload) -> Skid_V1_SessionEvent {
        .with {
            $0.sessionID = id; $0.seq = 300000 + n; $0.tsUnixMs = now + (n - 40) * 1000
            $0.turnID = String(n / 10); $0.payload = payload
        }
    }
    func message(_ n: Seq, _ role: Skid_V1_MessageRole, _ text: String) -> Skid_V1_SessionEvent {
        event(n, .message(.with { $0.role = role; $0.text = text }))
    }
    let start = Skid_V1_SessionEvent.OneOf_Payload.turnLifecycle(.with { $0.started = true })
    let end = Skid_V1_SessionEvent.OneOf_Payload.turnLifecycle(.init())
    let long = String(repeating: "text\n", count: 50)
    store.mergeSelectedEvents([
        event(10, start), message(11, .user, "first   prompt\nomitted"), message(12, .thought, long),
        event(13, .toolCall(.with { $0.toolName = "read"; $0.status = .completed })),
        message(14, .assistant, "# title\n**answer** preview\nmore"), event(15, end),
        event(20, start), message(21, .thought, long), event(22, .turnLifecycle(.with { $0.stopped = true })),
        event(30, start), event(31, end), event(40, start)
    ])
    c.render()
    c.run(.contents)
    try #require(port.isHidden && transcript.pendingPlacement)
    c.exitContents(jumpingToTurn: -1)
    #expect(transcript.pendingPlacement)
    c.run(.contents)
    func rows() -> [Press] {
        view.visibleViews.compactMap { $0 as? Scroll }.first?.documentView?.subviews.compactMap { $0 as? Press } ?? []
    }
    let list = rows()
    try #require(list.count == 4)
    #expect(list[0].labels.contains("first prompt") && list[0].labels.contains("answer preview"))
    #expect(list[0].labels.contains("1 · 1 thought") && list[0].labels.contains("0:05"))
    #expect(list[1].labels.contains("no prompt") && list[1].labels.contains("stopped"))
    #expect(list[2].labels.contains("ended without an answer") && list[3].labels.contains("working"))
    #expect(list[1].frame.minY - list[0].frame.maxY == 14 && list[0].frame.width == c.layout.blockW)
    let strip = try #require(list[0].subviews.compactMap { $0 as? StripLine }.first)
    #expect(strip.trackingAreas.isEmpty && strip.hitTest(strip.frame.origin) == nil && strip.accessibilityRole() != .button)
    try c.press(126)
    #expect(rows().last?.fill == view.t.tint)
    try c.press(126, .option)
    #expect(rows()[2] === list[2] && list[2].fill == view.t.tint && list[3].fill == .clear)
    list[2].mouseExited(with: down)
    #expect(list[2].layer?.backgroundColor == view.t.tint.cgColor)
    try c.press(126, .command)
    #expect(rows().first?.fill == view.t.tint)
    try c.press(125)
    try c.press(36)
    try #require(!c.inContents && c.focus == .page && !transcript.pendingPlacement && transcript.scrollY > 900)
    let secondTop = transcript.scrollY
    func scroll(_ y: CGFloat) { page.scroll(NSPoint(x: 0, y: y)) }
    var bars: [Press] { view.subviews.compactMap { $0 as? Press }.filter { !$0.isHidden } }
    var head: Press? { bars.first { $0.frame.minY == 0 } }
    var mirror: Press? { bars.first { $0.labels.contains("⌘↓") } }
    var showsNew: Bool { bars.contains { $0.attributedTitle.string.hasPrefix("↓ ") } }
    #expect(head == nil && mirror?.labels.contains("working") == true)
    scroll(secondTop + 1)
    #expect(head?.labels.contains("no prompt") == true)
    head?.mouseDown(with: down)
    #expect(transcript.scrollY == secondTop && head == nil)
    try c.press(123, .command)
    #expect(bars.isEmpty)
    rows().first?.mouseDown(with: down)
    #expect(!c.inContents && !transcript.pendingPlacement && transcript.scrollY == 0)
    scroll(10)
    #expect(head == nil)
    scroll(100)
    #expect(head?.labels.contains("first prompt") == true && head?.frame.height == 28)
    head?.mouseDown(with: down)
    #expect(transcript.scrollY == 0)
    scroll(100)
    try c.press(126, .command)
    #expect(transcript.scrollY == 0 && !transcript.pendingPlacement)
    for _ in 0..<4 { try c.press(126, .option) }
    scroll(100)
    try c.press(123, .option)
    #expect(transcript.scrollY == 100)
    try c.press(124, .option)
    #expect(transcript.scrollY == 100)
    try c.press(53)
    let h = view.bounds.height
    func height(_ h: CGFloat) {
        view.frame.size.height = h
        transcript.render(store, c.layout)
    }
    height(80)
    #expect(head != nil && mirror != nil)
    height(79)
    #expect(head == nil && mirror != nil)
    height(52)
    #expect(mirror != nil)
    height(51)
    #expect(bars.isEmpty)
    height(h)
    c.run(.find)
    #expect(bars.isEmpty)
    try c.press(53)
    store.receive(.readUpdated(.with { $0.sessionID = id; $0.readSeq = 300001; $0.unread = true }))
    try #require(store.unreadBelowCount > 0 && mirror != nil && !showsNew)
    func hasPen(_ bar: Press?) -> Bool { bar?.subviews.contains { $0.frame.size == NSSize(width: 8, height: 2) } == true }
    #expect(hasPen(mirror))

    var session = try #require(store.selectedSession)
    let ask = Skid_V1_Interaction.with { $0.sessionID = id; $0.providerRequestID = "ask"; $0.permission.summary = "label" }
    let plan = Skid_V1_Interaction.with { $0.sessionID = id; $0.providerRequestID = "plan"; $0.planExit.planMarkdown = "plan body" }
    session.pendingInteractions = [plan, ask]
    store.receive(.sessionUpsert(session))
    store.mergeSelectedEvents([event(41, .interactionOpened(plan))])
    c.render()
    #expect(mirror?.labels.contains("ready to approve") == true && !hasPen(mirror))
    store.mergeSelectedEvents([event(42, .interactionOpened(ask))])
    c.render()
    #expect(mirror?.labels.contains("allow?") == true && mirror?.labels.contains("label") == true && !hasPen(mirror))
    c.run(.contents)
    let jump = try #require(c.mainWindow.dock.view.visibleViews.compactMap { $0 as? Press }.first {
        $0.attributedTitle.string == "ready · jump to plan"
    })
    jump.mouseDown(with: down)
    #expect(!c.inContents && !transcript.pendingPlacement && page.labels.contains("plan body"))
    scroll(100)
    store.mergeSelectedEvents([event(43, .toolCall(.with { $0.toolName = "bash"; $0.status = .inProgress }))])
    c.render()
    #expect(mirror?.labels.contains("bash") == true && !hasPen(mirror))
    store.mergeSelectedEvents([event(43, .toolCall(.with { $0.toolName = "bash"; $0.summary = "slow"; $0.status = .inProgress }))])
    c.render()
    let stable = try #require(page.visibleViews.first { $0 is ReplyGutter })
    transcript.tick(now: now + 12000)
    #expect(mirror?.labels.contains("slow") == true && mirror?.labels.contains("9s") == true && !hasPen(mirror))
    #expect(stable.superview === page)
    store.mergeSelectedEvents([message(44, .thought, "older\nlatest")])
    c.render()
    #expect(mirror?.labels.contains("…latest") == true && hasPen(mirror))
    store.mergeSelectedEvents([event(45, .error(.with { $0.message = "interruption" }))])
    c.render()
    #expect(mirror?.labels.contains("slow") == true && !hasPen(mirror))
    for role: Skid_V1_MessageRole in [.thought, .assistant] {
        var partial = message(46, role, role == .thought ? "thinking" : "writing")
        partial.message.partial = true
        store.receive(.event(partial))
        c.render()
        #expect(mirror?.labels.contains("…" + partial.message.text) == true && hasPen(mirror))
    }
    mirror?.mouseDown(with: down)
    #expect(transcript.isNearBottom && mirror == nil)
    c.run(.contents)
    c.run(.tail)
    #expect(!c.inContents && transcript.isNearBottom)
    store.mergeSelectedEvents([event(47, end)])
    c.render()
    scroll(100)
    #expect(mirror == nil && showsNew)
    height(52)
    #expect(head != nil)
    height(51)
    #expect(head == nil)
    height(h)
    c.run(.find)
    #expect(bars.isEmpty)
    c.dismissOverlay()

    // No durable block in this turn. Only the streaming role supplies its bounds.
    store.receive(.event(event(50, start)))
    var partial = message(51, .thought, long + long)
    partial.message.partial = true
    store.receive(.event(partial))
    c.render()
    scroll(page.bounds.height - h - 150)
    try #require(head?.labels.contains("no prompt") == true && hasPen(head) && hasPen(mirror))
    let streaming = try #require(page.visibleViews.compactMap { $0 as? NSTextView }.first { $0.string == partial.message.text })
    let pen = try #require(mirror?.subviews.first { $0.frame.size == NSSize(width: 8, height: 2) })
    let hidden = pen.isHidden
    transcript.tick(now: now + 22000)
    #expect(head?.labels.contains("0:12") == true && streaming.isDescendant(of: page))
    let blink = try #require(mirror?.subviews.first { $0.frame.size == NSSize(width: 8, height: 2) })
    #expect(blink.isHidden == (!NSWorkspace.shared.accessibilityDisplayShouldReduceMotion && !hidden))
    store.receive(.event(message(52, .assistant, "provisional")))
    c.render()
    scroll(page.bounds.height - h - 150)
    #expect(head?.labels.contains("no prompt") == true && hasPen(head))
    c.run(.contents)
    c.openDiff(RawUTF8("file"))
    #expect(!c.inContents && bars.isEmpty)
    c.exitDiff()
    // Backfill reveals a start and an earlier speech in the same implicit beat.
    store.mergeSelectedEvents([message(2, .thought, "survives"), message(3, .assistant, "# heading only"), event(4, end)])
    c.render()
    c.run(.contents)
    try c.press(126, .command)
    try #require(store.feed.turns.first?.id == 300002 && rows().first?.state == .on)
    #expect(store.feed.turns.first?.answer?.text == "# heading only" && rows().first?.labels.contains("# heading only") == false)
    store.mergeSelectedEvents([event(0, start), message(1, .thought, "earlier")])
    c.render()
    #expect(store.feed.turns.first?.id == 300000 && rows().first?.state == .on)
    store.mergeSelectedEvents([event(0, .error(.init())), event(10, start)])
    c.render()
    #expect(c.inContents && rows().allSatisfy { $0.state == .off })
    try c.press(36)
    #expect(c.inContents)
    c.selectSession(nil)
    #expect(!c.inContents)
}

@MainActor private func foldedNavigation(_ c: AppController, _ store: SkidStore, _ id: String) throws {
    c.selectSession(id)
    defer { c.selectSession(nil) }
    let window = c.mainWindow, transcript = window.transcript, view = transcript.view
    let port = try #require(view.visibleViews.compactMap { $0 as? Scroll }.first)
    let page = try #require(port.documentView)
    let down = try c.mouse(), option = try c.mouse(.option)
    func event(_ n: Seq, _ payload: Skid_V1_SessionEvent.OneOf_Payload) -> Skid_V1_SessionEvent {
        .with { $0.seq = 400000 + n; $0.sessionID = id; $0.tsUnixMs = n * 1000; $0.turnID = String(n / 1000); $0.payload = payload }
    }
    let start = Skid_V1_SessionEvent.OneOf_Payload.turnLifecycle(.with { $0.started = true })
    let end = Skid_V1_SessionEvent.OneOf_Payload.turnLifecycle(.init())
    let long = Skid_V1_SessionEvent.OneOf_Payload.message(.with { $0.role = .thought; $0.text = String(repeating: "text\n", count: 50) })
    let plan = Skid_V1_Interaction.with { $0.sessionID = id; $0.providerRequestID = "p"; $0.planExit.planMarkdown = "folded plan" }
    var session = try #require(store.selectedSession)
    session.pendingInteractions = [plan]
    store.receive(.sessionUpsert(session))
    let reads = (2002...2201).map { n in
        event(Seq(n), .toolCall(.with { $0.toolName = "read"; $0.summary = "d/f"; $0.status = .completed }))
    }
    store.mergeSelectedEvents([
        event(1000, start), event(1001, long), event(1002, end), event(2000, start)
    ] + reads + [
        event(2202, long), event(2203, end), event(3000, start), event(3001, .interactionOpened(plan)),
        event(3002, .error(.with { $0.message = "later" })), event(3003, end),
        event(4000, start), event(4001, long), event(4002, end), event(5000, start)
    ])
    c.render()
    func draw() {
        window.root.layoutSubtreeIfNeeded()
        window.root.displayIfNeeded()
    }
    let contentsTime = ContinuousClock().measure { c.run(.contents); draw() }
    let list = try #require(view.visibleViews.compactMap { $0 as? Scroll }.first?.documentView?.subviews)
    try #require(list.count == 5 && list.allSatisfy { $0.frame.height == 72 })
    #expect(list[2].labels.contains("2 items"))
    let strip = try #require(list[1].subviews.compactMap { $0 as? StripLine }.first)
    #expect(strip.labels.contains("200 · 1 thought") && strip.strip.height == 16 && strip.strip.marks.count < 200)
    list[1].mouseDown(with: down)
    let top = transcript.scrollY
    try #require(top > 900)
    let line = try #require(page.lines.first)
    var merged: StripLine? { page.visibleViews.compactMap { $0 as? StripLine }.first { !($0 is DeedLineView) } }
    let halfTime = ContinuousClock().measure { line.mouseDown(with: option); draw() }
    page.scroll(NSPoint(x: 0, y: top + 900))
    let half = try #require(merged)
    let foldTime = ContinuousClock().measure { half.mouseDown(with: option); draw() }
    print("offscreen contents \(contentsTime), half \(halfTime), folded \(foldTime) through layout and draw")
    #expect(contentsTime < .milliseconds(400))
    #expect(halfTime < .milliseconds(400))
    #expect(foldTime < .milliseconds(400))
    #expect(merged != nil && transcript.scrollY == top)

    // Bare arrows skip the empty live turn. Option arrows can visit every turn.
    try c.press(125, .option)
    try c.press(125)
    try c.press(36)
    #expect(c.activeReplyRef == nil && c.focus == .page && transcript.clearCursor())
    try c.press(126)
    try c.press(36)
    try #require(c.activeReplyRef?.beatID == 404001)
    try c.press(53)
    try c.press(48)
    try c.press(126, .option)
    try c.press(123, .option)
    try c.press(123, .option)
    let folded = try #require(merged)
    #expect(folded.labels.contains("2 items") && folded.accessibilityLabel() == "open work, 2 items")
    c.run(.contents)
    let jump = try #require(window.dock.view.visibleViews.compactMap { $0 as? Press }.first {
        $0.attributedTitle.string == "ready · jump to plan"
    })
    jump.mouseDown(with: down)
    #expect(!c.inContents && !transcript.pendingPlacement && page.labels.contains("folded plan"))

    // The first beat moves from the merged strip below the long thought to a ledger above it.
    try c.press(126)
    try c.press(124)
    try #require(merged?.labels.contains("200") == true)
    try c.press(124)
    let bracket = try #require(page.visibleViews.compactMap { $0 as? BracketView }.first)
    let cursor = try #require(bracket.subviews.first)
    #expect(page.lines.first?.opened == true && page.convert(cursor.bounds, from: cursor).intersects(port.documentVisibleRect))

    // Bare navigation skips a provisional-only beat before and after promotion.
    store.mergeSelectedEvents([event(5001, .message(.with { $0.role = .assistant; $0.text = "answer" }))])
    c.render()
    try #require(transcript.clearCursor())
    try c.press(125)
    try c.press(36)
    try #require(c.activeReplyRef?.beatID == 404001)
    try c.press(53)
    store.mergeSelectedEvents([event(5002, end)])
    c.render()
    #expect(store.feed.turns.last?.answer?.text == "answer" && transcript.clearCursor())

    // The selected contents row disappeared between painting the list and pressing return.
    c.run(.contents)
    try c.press(126, .command)
    store.mergeSelectedEvents([event(1000, .error(.init())), event(2000, start)])
    try c.press(36)
    #expect(c.inContents && !view.visibleViews.contains { ($0 as? Press)?.state == .on })
}

@MainActor private func stillLines(_ c: AppController, _ store: SkidStore) throws {
    let list = c.mainWindow.sessions, table = list.table, mouse = try c.mouse()
    func say(_ id: String, _ role: Skid_V1_MessageRole, _ text: String) {
        store.receive(.event(.with {
            $0.seq = store.streamSeq + 1; $0.sessionID = id; $0.message.role = role; $0.message.text = text
        }))
    }
    func click(_ row: Int, _ y: CGFloat) throws {
        let point = NSPoint(x: 64, y: table.rect(ofRow: row).minY + y)
        table.mouseDown(with: try c.mouse(at: table.convert(point, to: nil)))
    }
    // Draw the actual row into a transparent crop, in table coordinates at one pixel per point.
    func ink(_ row: Int, _ x: Int, _ y: Int, _ w: Int, _ h: Int) throws -> Data {
        let rect = table.rect(ofRow: row)
        let bitmap = try #require(NSBitmapImageRep(bitmapDataPlanes: nil, pixelsWide: w, pixelsHigh: h,
            bitsPerSample: 8, samplesPerPixel: 4, hasAlpha: true, isPlanar: false, colorSpaceName: .deviceRGB,
            bytesPerRow: 4 * w, bitsPerPixel: 32))
        let context = try #require(NSGraphicsContext(bitmapImageRep: bitmap)).cgContext
        context.clear(CGRect(x: 0, y: 0, width: w, height: h))
        context.translateBy(x: -CGFloat(x), y: rect.minY + CGFloat(y + h))
        context.scaleBy(x: 1, y: -1)
        NSGraphicsContext.saveGraphicsState()
        defer { NSGraphicsContext.restoreGraphicsState() }
        NSGraphicsContext.current = NSGraphicsContext(cgContext: context, flipped: true)
        table.drawRow(row, clipRect: rect)
        return Data(bytes: try #require(bitmap.bitmapData), count: w * h * 4)
    }

    let root = Skid_V1_Session.with { $0.sessionID = "a"; $0.phase = .working }
    var child = Skid_V1_Session.with {
        $0.sessionID = "b"; $0.parentID = "a"; $0.title = "child"; $0.phase = .working
        $0.activeScopes = ["one", "two"].map { id in .with { $0.scopeID = id } }
    }
    var ask = Skid_V1_Session.with {
        $0.sessionID = "c"; $0.phase = .awaitingInteraction
        $0.pendingInteractions = [.with {
            $0.sessionID = "c"; $0.providerRequestID = "q"
            $0.question.items = [.with { $0.prompt = " which\n  branch? " }]
        }]
    }
    var idle = Skid_V1_Session.with { $0.sessionID = "d"; $0.phase = .idle }
    store.receive(.snapshot(.with { $0.sessions = [root, child, ask, idle] }))
    c.selectSession("a")
    say("a", .assistant, "selected")
    say("d", .assistant, "idle")
    func heights() -> [CGFloat] { (0..<4).map { table.rect(ofRow: $0).height } }
    #expect(heights() == [28, 76, 46, 28])
    #expect(table.stillLine("c") == .ask("which branch?"))
    say("b", .thought, "line one\n\n\t" + String(repeating: "more words ", count: 10))
    #expect(heights() == [28, 112, 46, 28])
    #expect(try ink(1, 42, 0, 50, 28).contains { $0 != 0 })
    let guide = try ink(1, 17, 4, 1, 104)
    #expect(stride(from: 3, to: guide.count, by: 4).allSatisfy { guide[$0] != 0 })
    let thought = try ink(1, 42, 28, 214, 32), question = try ink(2, 30, 28, 226, 14)
    #expect(thought.suffix(214 * 16 * 4).contains { $0 != 0 } && question.contains { $0 != 0 })

    #expect(table.trackingAreas.contains { $0.options.contains([.mouseEnteredAndExited, .enabledDuringMouseDrag]) })
    table.mouseEntered(with: mouse)
    say("b", .assistant, "replacement")
    ask.pendingInteractions[0].question.message = "what\n next?"
    store.receive(.sessionUpsert(ask))
    idle.phase = .working
    store.receive(.sessionUpsert(idle))
    #expect(table.pointerInside && heights() == [28, 112, 46, 28])
    #expect(try ink(1, 42, 28, 214, 32) == thought)
    #expect(try ink(2, 30, 28, 226, 14) == question)

    c.jumpWaiting()
    #expect(store.selectedSessionID == "c" && table.stillLine("c") == nil && heights() == [28, 112, 28, 28])
    #expect(try ink(1, 42, 28, 214, 32) == thought)
    c.selectSession("b")
    #expect(table.pointerInside && table.stillLine("b") == nil && heights() == [28, 76, 46, 28])
    #expect(table.stillLine("c") == .ask("which branch?"))
    c.selectSession("a")
    #expect(try ink(1, 42, 28, 214, 32) == thought)

    child.pendingInteractions = [.with { $0.sessionID = "b"; $0.providerRequestID = "p"; $0.permission.summary = "run\t tests" }]
    store.receive(.sessionUpsert(child))
    #expect(heights()[1] == 112 && table.stillLine("d") == nil)
    try click(1, 64 + 24 + 10)
    #expect(store.selectedSessionID == "b" && c.inspectedScope?.id == "two")
    #expect(table.pointerInside && heights() == [64, 76, 46, 64] && table.stillLine("c") == .ask("what next?"))
    say("a", .thought, "after click")
    #expect(table.stillLine("a") == .narration(LiveNarration(text: "selected", isThought: false)))
    try click(0, 12)
    #expect(heights() == [28, 94, 46, 64] && table.stillLine("b") == .ask("run tests"))
    try click(1, 36)
    #expect(store.selectedSessionID == "b" && c.inspectedScope == nil && heights()[1] == 76)
    try click(4, 12)
    #expect(store.selectedSessionID == nil && heights()[1] == 94)

    ask.pendingInteractions[0].planExit.planMarkdown = "# plan\n\n- **ship** it"
    store.receive(.sessionUpsert(ask))
    store.receive(.sessionUpsert(.with { $0.sessionID = "finished"; $0.parentID = "a"; $0.phase = .ended }))
    store.receive(.sessionUpsert(.with { $0.sessionID = "settled"; $0.phase = .ended }))
    try click(2, 12)
    #expect(c.expandedFinishedParents.contains("a") && table.stillLine("c") == .ask("what next?"))
    try click(table.numberOfRows - 1, 28)
    #expect(c.showSettled && table.pointerInside && table.stillLine("c") == .ask("what next?"))

    #expect(heights()[0] == 64)
    store.receive(.snapshot(.with { $0.sessions = [root, child, ask, idle] }))
    #expect(table.pointerInside && table.stillLine("a") == nil && heights() == [28, 94, 46, 28])
    #expect(table.stillLine("c") == .ask("ready to approve"))
    say("a", .assistant, "reconnected")
    #expect(table.stillLine("a") == nil)
    list.view.isHidden = true
    #expect(!table.pointerInside && table.stillLine("a") == .narration(LiveNarration(text: "reconnected", isThought: false)))
    c.render()
    #expect(!list.view.isHidden && heights()[0] == 64)
    ask.pendingInteractions[0].question = .with { $0.message = " \n"; $0.items = [.with { $0.prompt = "unused" }] }
    store.receive(.sessionUpsert(ask))
    #expect(table.stillLine("c") == .ask("question"))
    child.pendingInteractions[0].permission.summary = " \n"
    store.receive(.sessionUpsert(child))
    #expect(table.stillLine("b") == .ask("allow?"))
    try stillLinePins(c, store, ask)
}

@MainActor private func stillLinePins(_ c: AppController, _ store: SkidStore, _ ask: Skid_V1_Session) throws {
    let list = c.mainWindow.sessions, table = list.table, mouse = try c.mouse()
    let port = try #require(table.enclosingScrollView)
    // Grow a row below the scroll anchor until the waiting row falls outside the viewport.
    let edge = Int((port.contentSize.height - 1) / 28)
    var rows = (0..<100).map { i in
        Skid_V1_Session.with { $0.sessionID = "s\(i)"; $0.createdAtUnixMs = Int64(i); $0.phase = .working }
    }
    rows[edge] = ask
    rows[edge].createdAtUnixMs = Int64(edge)
    store.receive(.snapshot(.with { $0.sessions = rows }))
    table.scrollRowToVisible(0)
    try #require(port.documentVisibleRect.intersects(table.rect(ofRow: edge)))
    var pinned: Bool { list.view.visibleViews.contains { ($0 as? Press)?.attributedTitle.string == "↓ 1 waiting" } }
    table.mouseEntered(with: mouse)
    store.receive(.event(.with { $0.sessionID = "s1"; $0.seq = 1; $0.message.role = .assistant; $0.message.text = "landed" }))
    #expect(!pinned && table.rect(ofRow: 1).height == 28)
    func draw() { list.view.layoutSubtreeIfNeeded(); list.view.displayIfNeeded() }
    let thaw = ContinuousClock().measure { table.mouseExited(with: mouse); draw() }
    #expect(table.rect(ofRow: edge).minY >= port.documentVisibleRect.maxY)
    #expect(!table.pointerInside && table.rect(ofRow: 1).height == 64 && pinned)
    let render = ContinuousClock().measure {
        store.receive(.event(.with { $0.sessionID = "s1"; $0.seq = 2; $0.turnID = "t"; $0.turnLifecycle.started = true }))
        draw()
    }
    #expect(!pinned && table.rect(ofRow: 1).height == 28)
    #expect(thaw < .milliseconds(400) && render < .milliseconds(400))
    print("offscreen session list render \(render), thaw \(thaw) through layout and draw")
    table.mouseEntered(with: mouse)
    #expect(table.pointerInside && table.stillLine("c") != nil)
}
