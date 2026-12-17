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

    let claudeHistory = store.selectedEvents
    let agy = try await start("agy", parent: claude)
    #expect(store.selectedPartials[.thought] == "hmm" && page.labels.contains("hmm"))
    try command(.first)
    try await wait { controller.activeCard?.interaction.question.items.first?.id == "color" }
    #expect(store.selectedPartials[.assistant] == "ok" && page.labels.contains("ok"))
    #expect(store.selectedEvents.contains { $0.message.role == .thought && $0.message.text == "hmm" })
    #expect(store.selectedEvents.contains { $0.toolCall.toolName == "bash" && $0.toolCall.status == .completed })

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
    let history = try await store.client.getEvents(.with { $0.sessionID = agy })
    #expect(history.events.contains { $0.message.role == .assistant && $0.message.text == "ok" })

    _ = try await store.client.renameSession(.with { $0.sessionID = stack.session_id; $0.manualTitle = "alpha seed" })
    try await wait { store.sessions[stack.session_id]?.title == "alpha seed" }
    try command(.finder)
    try edit(.finder, "alpha")
    try #require(controller.listedIDs == [stack.session_id, claude])
    let table = try #require(window.sessions.view.visibleViews.compactMap { $0 as? NSTableView }.first)
    let list = try #require(table.enclosingScrollView)
    list.frame.size.height = table.rect(ofRow: 0).height
    try key(125, "\u{f701}")
    try #require(controller.highlightedID == stack.session_id)
    table.scrollRowToVisible(1)
    try key(126, "\u{f700}")
    #expect(table.visibleRect.contains(table.rect(ofRow: 0)))
    try key(125, "\u{f701}")
    let second = table.rect(ofRow: 1)
    try #require(controller.highlightedID == claude && table.visibleRect.contains(second))
    table.scrollRowToVisible(0)
    try #require(!table.visibleRect.intersects(second))
    try key(125, "\u{f701}")
    #expect(table.visibleRect.contains(second))
    try #require(controller.highlightedID == claude && store.selectedSessionID == codex)
    #expect(controller.isTranscriptVisible && page.labels.contains("i’ll run echo hello."))
    // Supply the previous visit's events synchronously, before the history request can run.
    let elapsed = ContinuousClock().measure {
        controller.commitFinder()
        store.mergeSelectedEvents(claudeHistory)
        controller.render()
        window.root.layoutSubtreeIfNeeded()
        window.root.displayIfNeeded()
    }
    try #require(store.selectedSessionID == claude && page.labels.contains("draft"))
    #expect(elapsed <= .milliseconds(400))
    print("offscreen loaded session switch through layout and draw took \(elapsed)")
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
    func hit() throws -> NSRect {
        let view = try #require(page.visibleViews.compactMap { $0 as? NSTextView }.first { $0.string.contains("needle") })
        let manager = try #require(view.layoutManager)
        let glyphs = manager.glyphRange(forCharacterRange: (view.string as NSString).range(of: "needle"), actualCharacterRange: nil)
        let rect = manager.boundingRect(forGlyphRange: glyphs, in: try #require(view.textContainer))
        #expect(view.enclosingScrollView === port && rect.minY > 0 && view.visibleRect.contains(rect))
        return page.convert(rect, from: view)
    }
    let hitY = try hit().minY - port.documentVisibleRect.minY
    store.mergeSelectedEvents([message(-2, "earlier needle")])
    controller.render()
    #expect(controller.overlay == .find(query: "needle", activeIndex: 1))
    #expect(try hit().minY - port.documentVisibleRect.minY == hitY)

    let original = controller.mainWindow.root.bounds.size
    let small = NSSize(width: 1100, height: 480)
    page.scroll(NSPoint(x: 0, y: try hit().minY - small.height - 10))
    try #require(try hit().minY - port.documentVisibleRect.minY > small.height)
    controller.mainWindow.setContentSize(small)
    #expect(try port.documentVisibleRect.contains(hit()))
    controller.mainWindow.setContentSize(original)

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
    #expect(try port.documentVisibleRect.contains(hit()))
    page.scroll(.zero)
    controller.moveMatch(-1)
    #expect(try port.documentVisibleRect.contains(hit()))

    pendingVisit()
    let name = String(repeating: "x", count: 150)
    var prompt = message(0, (1...7).map(String.init).joined(separator: "\n"))
    prompt.message.role = .user
    prompt.message.attachments = ["a.txt", "b.txt", name].map { file in .with { $0.filename = file } }
    let body = (1...17).map(String.init).joined(separator: "\n")
    store.mergeSelectedEvents([prompt, message(1, "~~~\n\(body)\n~~~")])
    controller.render()
    let fields = page.visibleViews.compactMap { $0 as? NSTextField }
    let promptHeight = try #require(fields.first { $0.stringValue == prompt.message.text }?.frame.height)
    let codeHeight = try #require(fields.first { $0.stringValue == body }?.frame.height)
    #expect(promptHeight >= 154 && codeHeight >= 340)
    let first = try #require(fields.first { $0.stringValue == "a.txt" }?.superview)
    let second = try #require(fields.first { $0.stringValue == "b.txt" }?.superview)
    let wide = try #require(fields.first { $0.stringValue == name }?.superview)
    #expect(first.frame.minY == second.frame.minY && first.frame.maxX < second.frame.minX)
    #expect(wide.frame.minY > first.frame.maxY && wide.frame.height > 22 && wide.enclosingScrollView === port)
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
    transcript.tick(now: now + 70000000)
    #expect(page.lines.last === line && line.frame.height == 38 && status.frame.minY == before + 16)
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
    provisional.seq += 1
    provisional.message.text = "continued"
    store.receive(.event(provisional))
    let answer = try #require(page.visibleViews.first { ($0 as? NSTextField)?.stringValue == "provisional" })
    let last = try #require(page.visibleViews.first { ($0 as? NSTextView)?.string == "continued" })
    #expect(answer.convert(answer.bounds, to: page).maxY < last.convert(last.bounds, to: page).minY)
    let foot = try #require(bracket.segments.last?.bottom)
    #expect(bracket.frame.minY + foot == answer.convert(answer.bounds, to: pen.superview).minY - 14)
    #expect(page.labels.contains("streamed thought") && !page.labels.contains("streamed answer"))

    var ask = event(15, .interactionOpened(.with { $0.providerRequestID = "old"; $0.permission.summary = "check" }))
    ask.turnID = "live"
    store.mergeSelectedEvents([ask])
    c.render()
    c.setOverlay(.find(query: "expired", activeIndex: 0))
    c.render()
    #expect(c.findCount == 1 && page.lines.last?.opened == true && page.labels.contains("expired"))
    c.dismissOverlay()
    #expect(page.lines.last?.opened == false && !page.labels.contains("expired"))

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
}
