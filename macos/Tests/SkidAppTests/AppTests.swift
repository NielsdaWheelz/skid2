import AppKit
@testable import SkidApp
@testable import SkidCore
import Testing

private let factory = ProcessInfo.processInfo.environment["SKID_TEST_FACTORY_URL"]

private extension NSView {
    var visibleViews: [NSView] { isHidden ? [] : [self] + subviews.flatMap(\.visibleViews) }
    var labels: [String] { visibleViews.compactMap { ($0 as? NSTextField)?.stringValue ?? ($0 as? NSTextView)?.string } }
}

private extension TranscriptViewController {
    var scroll: TranscriptScroll { activeSurface.scroll }
    var textView: TranscriptTextView { activeSurface.textView }
    func tick(now: Int64) { activeSurface.tick(now: now) }
    var fragments: [EmittedFragment] { activeSurface.fragments }
    var origin: NSPoint { activeSurface.origin }
    var storage: NSTextStorage { activeSurface.storage }
    var layoutManager: NSLayoutManager { activeSurface.layoutManager }
    var width: CGFloat { activeSurface.width }
    var scrollY: CGFloat { activeSurface.scrollY }
    var activeHit: TranscriptHit? { activeSurface.activeHit }
    var activeRange: NSRange? { activeSurface.activeRange }
    func item(_ id: FragmentID) -> EmittedFragment? { activeSurface.item(id) }
    func rect(_ range: NSRange) -> NSRect { activeSurface.rect(range) }
    func bandRect(_ f: EmittedFragment) -> NSRect { activeSurface.bandRect(f, at: origin) }
    var penRect: NSRect? { activeSurface.penRect(at: origin) }
    var brackets: [(top: CGFloat, bottom: CGFloat, settled: Bool)] { activeSurface.brackets(at: origin) }
    var marks: [EmittedFragment] { fragments.filter { if case .marks = $0.fragment.band { true } else { false } } }
    var opened: [Bool] { marks.compactMap { if case .marks(_, _, _, _, let open, _) = $0.fragment.band { open } else { nil } } }
    var found: [Int] { marks.compactMap { if case .marks(_, _, let n, _, _, _) = $0.fragment.band { n } else { nil } } }
    func text(_ id: FragmentID) -> String? {
        item(id).map { (storage.string as NSString).substring(with: $0.range) }
    }
    func has(_ value: String) -> Bool { fragments.contains { (storage.string as NSString).substring(with: $0.range) == value + "\n" } }
    func pixels(_ area: NSRect) -> Data {
        let r = area.integral
        let bitmap = NSBitmapImageRep(bitmapDataPlanes: nil, pixelsWide: Int(r.width), pixelsHigh: Int(r.height),
            bitsPerSample: 8, samplesPerPixel: 4, hasAlpha: true, isPlanar: false, colorSpaceName: .deviceRGB,
            bytesPerRow: 0, bitsPerPixel: 0)!
        let context = NSGraphicsContext(bitmapImageRep: bitmap)!.cgContext
        NSGraphicsContext.saveGraphicsState()
        defer { NSGraphicsContext.restoreGraphicsState() }
        NSGraphicsContext.current = NSGraphicsContext(cgContext: context, flipped: true)
        context.translateBy(x: -r.minX, y: r.maxY)
        context.scaleBy(x: 1, y: -1)
        context.clear(r)
        textView.draw(r)
        return Data(bytes: bitmap.bitmapData!, count: bitmap.bytesPerPlane)
    }
    func mouse(_ point: NSPoint, _ type: NSEvent.EventType = .leftMouseDown) throws -> NSEvent {
        try #require(NSEvent.mouseEvent(with: type, location: textView.convert(point, to: nil), modifierFlags: [], timestamp: 0,
            windowNumber: controller.mainWindow.windowNumber, context: nil, eventNumber: 1, clickCount: 1, pressure: 1))
    }
    func click(_ f: EmittedFragment, through window: NSWindow? = nil) throws {
        let rect = bandRect(f)
        textView.scrollToVisible(rect)
        let point = NSPoint(x: rect.midX, y: rect.midY)
        let event = try mouse(point)
        let target = try #require(controller.mainWindow.root.hitTest(event.locationInWindow))
        try #require(target === textView)
        if let window {
            window.sendEvent(event)
            window.sendEvent(try mouse(point, .leftMouseUp))
        } else { target.mouseDown(with: event) }
    }
    func showFind(_ query: String) {
        controller.setOverlay(.find(query: query, activeIndex: 0))
        controller.render(nav: .find)
    }
    func lineRect(_ id: FragmentID) throws -> NSRect { rect(try #require(item(id)).range) }
}

@MainActor private func measure(_ name: String, _ window: MainWindowController, _ action: () throws -> Void) rethrows {
    let image = window.root.bitmapImageRepForCachingDisplay(in: window.root.bounds)!
    let elapsed = try ContinuousClock().measure {
        try action()
        window.root.layoutSubtreeIfNeeded()
        window.root.displayIfNeeded()
        window.root.cacheDisplay(in: window.root.bounds, to: image)
    }
    print("I12 \(name): \(elapsed)")
    #expect(elapsed <= .milliseconds(400))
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
    try await exercise(AppController(draftsDirectory: URL.temporaryDirectory.appending(path: UUID().uuidString), windowActive: { _ in true }), stack)
}

@MainActor private func exercise(_ controller: AppController, _ stack: Stack) async throws {
    let window = controller.mainWindow, page = window.transcript, manifest = window.manifest.view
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
        try await wait { store.selectedDocument?.hasOlder != nil }
        controller.activeBuffer.edit(text: profile == "agy" ? "review" : "run echo hello and reply ok")
        try #require(controller.canSendNow)
        controller.send()
        #expect(controller.activeBuffer.text.isEmpty)
        try await wait { controller.activeCard != nil }
        return id
    }

    try await wait { store.connection == .connected }
    controller.selectSession(stack.session_id)
    try await wait { store.selectedDocument?.hasOlder != nil }
    #expect(!window.transcript.root.scroll.isHidden && window.transcript.root.scroll.following)
    // Viewing a session never clears attention (I4).
    #expect(store.selectedSession?.hasUnackedAttention == true && store.selectedSession?.ackSeq == 0)

    let claude = try await start("claude")
    let permission = try #require(controller.activeCard?.interaction.permission)
    #expect(permission.toolName == "bash" && permission.toolCallID == "id-11")
    #expect(store.selectedEvents.contains { $0.itemID == permission.toolCallID && $0.toolCall.status == .inProgress })
    #expect(page.marks.count == 1)
    guard case .marks(let strip, .waiting(_, let word), _, _, _, _) = page.marks.first?.fragment.band else { Issue.record(); return }
    #expect(strip.marks.count == 1 && word == "allow?")
    try command(.first)
    try await wait { controller.activeCard?.interaction.question.items.first?.id == "choose" }
    #expect(!page.marks.contains { if case .marks(_, .waiting(_, "allow?"), _, _, _, _) = $0.fragment.band { true } else { false } })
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
    #expect(store.selectedPartials[.thought] == "hmm" && page.text(.partial(.thought)) == "hmm\n")
    try command(.first)
    try await wait { controller.activeCard?.interaction.question.items.first?.id == "color" }
    #expect(store.selectedPartials[.assistant] == "ok" && page.text(.partial(.assistant)) == "ok\n")
    #expect(store.selectedEvents.contains { $0.message.role == .thought && $0.message.text == "hmm" })
    #expect(store.selectedEvents.contains { $0.toolCall.toolName == "bash" && $0.toolCall.status == .completed })

    let codex = try await start("codex")
    let options = try #require(controller.activeCard?.interaction.permission.options)
    #expect(options.map(\.optionID) == ["turn", "strict", "session", "decline"])
    let partial = "i’ll run `echo hello`."
    #expect(store.selectedPartials[.assistant] == partial && page.text(.partial(.assistant)) == partial + "\n")
    #expect(page.penRect?.size == NSSize(width: 8, height: 2))
    #expect(page.brackets.last?.settled == false)
    try command(.fourth)
    try await wait { controller.selectedSession?.phase == .idle && controller.activeCard == nil }
    #expect(store.selectedPartials.isEmpty && page.has("i’ll run echo hello."))
    #expect(page.penRect == nil && page.brackets.last?.settled == true)
    #expect(store.selectedEvents.contains { $0.message.role == .assistant && $0.message.text == partial })
    #expect(store.selectedEvents.contains { $0.interactionResolved.disposition == .declined })

    try command(.jump)
    try #require(store.selectedSessionID == agy && controller.returnOrigin == .session(codex))
    try #require(controller.activeCard?.interaction.question.items.first?.id == "color")
    try await wait { store.selectedDocument?.hasOlder != nil }
    #expect(!controller.canRunCommand(.answer))
    for (i, text) in ["ochre", "7", "true", "1.5"].enumerated() {
        try edit(.question(itemIndex: i, optionIndex: nil), text)
    }
    try command(.answer)
    try await wait { store.sessions[agy]?.phase == .idle && store.sessions[agy]?.answerableCard == nil }
    try await wait { store.selectedSessionID == codex && store.selectedDocument?.hasOlder != nil }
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
    #expect(!window.transcript.root.scroll.isHidden && page.has("i’ll run echo hello."))
    // Supply the previous visit's events synchronously, before the history request can run.
    measure("loaded switch", window) {
        controller.commitFinder()
        if case .sync(let task, _) = store.selectedDocument?.activeLoad { task.cancel() }
        store.selectedDocument?.activeLoad = nil
        store.selectedDocument?.hasOlder = false
        store.mergeSelectedEvents(claudeHistory)
        controller.render()
    }
    try #require(store.selectedSessionID == claude && page.has("draft"))
    #expect(controller.overlay == .none && !window.transcript.root.scroll.isHidden)
    try command(.find)
    try measure("find", window) { try edit(.title, "echo") }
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
    try command(.find)
    try edit(.title, "e")
    try command(.next)
    #expect(controller.overlay == .find(query: "e", activeIndex: 1) && page.findCount(forQuery: "e") == 0)
    controller.dismissOverlay()
    controller.exitDiff()
    try command(.close)
    try #require(controller.overlay == .armedClose && controller.selectedSession?.isOpen == true)
    try command(.close)
    try await wait { store.sessions[claude]?.phase == .ended && store.sessions[agy]?.phase == .ended }
    #expect(store.sessions[claude]?.hasUnackedAttention == false && store.sessions[agy]?.hasUnackedAttention == false)
    #expect(store.sessions[codex]?.isOpen == true && controller.overlay == .none)

    // Armed close survives incarnation changes while canSettle holds, recomputes subtree max attention,
    // disarms only on !canSettle, keeps terminal needs_me settleable, and omits "waiting " clock prefix on non-blocking asks.
    controller.selectSession(stack.session_id)
    try await wait { store.selectedDocument?.hasOlder != nil }
    let realSeed = try #require(store.sessions[stack.session_id])
    var s = realSeed
    s.phase = .working
    s.activeTurnStartedAtUnixMs = Int64(Date().timeIntervalSince1970 * 1000) - 5_000
    s.pendingInteractions = [.with { $0.sessionID = stack.session_id; $0.providerRequestID = "nb"; $0.isBlocking = false; $0.createdAtUnixMs = s.activeTurnStartedAtUnixMs; $0.question.items = [.with { $0.id = "q"; $0.prompt = "hi" }] }]
    store.receive(.sessionUpsert(s))
    controller.render()
    #expect(controller.activeCard != nil && !window.dock.view.labels.contains { $0.hasPrefix("waiting ") })
    // Unloaded pending plan renders its markdown inline in the dock when outside the loaded window (I9).
    var planS = realSeed
    planS.phase = .awaitingInteraction
    planS.pendingInteractions = [.with {
        $0.sessionID = stack.session_id; $0.providerRequestID = "unloaded-plan"; $0.isBlocking = true
        $0.planExit.planMarkdown = "inline plan body text"
    }]
    store.receive(.sessionUpsert(planS))
    controller.render()
    #expect(window.dock.view.labels.contains { $0.contains("inline plan body text") })
    store.receive(.sessionUpsert(s))
    controller.render()
    var highChild = Skid_V1_Session.with { $0.sessionID = "synthetic-child"; $0.parentID = stack.session_id; $0.phase = .failed; $0.attentionSeq = realSeed.attentionSeq + 50 }
    store.receive(.sessionUpsert(highChild))
    #expect(controller.maxAttentionInSubtree(s, includeChildren: false) == s.attentionSeq)
    #expect(controller.maxAttentionInSubtree(s, includeChildren: true) == highChild.attentionSeq)
    highChild.ackSeq = highChild.attentionSeq
    store.receive(.sessionUpsert(highChild))
    try command(.close)
    #expect(controller.overlay == .armedClose)
    s.incarnation += 1
    s.pendingInteractions = []
    s.phase = .failed
    s.attentionSeq = max(s.attentionSeq, 1)
    s.ackSeq = 0
    store.receive(.sessionUpsert(s))
    #expect(controller.canSettle && controller.canRunCommand(.close) == true && controller.overlay == .armedClose)
    s.ackSeq = s.attentionSeq
    store.receive(.sessionUpsert(s))
    #expect(!controller.canSettle && controller.overlay == .none)
    // Restore real seed session (idle root with zero live children) and settle with one cmd-shift-. on real hub.
    store.receive(.sessionUpsert(realSeed))
    try command(.close)
    try await wait { store.sessions[stack.session_id]?.phase == .ended && store.sessions[stack.session_id]?.hasUnackedAttention == false }
    #expect(controller.overlay == .none)

    controller.selectSession(codex)
    try await wait { store.selectedDocument?.hasOlder != nil }
    #expect(store.selectedSession?.hasUnackedAttention == true)
    try await viewportChanges(controller, store, codex)
    try gloss(controller, store, codex)
    try liveLedger(controller, store, codex)
    try documentCommands(controller, store, codex)
}

@MainActor private func viewportChanges(_ controller: AppController, _ store: SkidStore, _ id: String) async throws {
    let transcript = controller.mainWindow.transcript
    let port = transcript.scroll, page = transcript.textView
    let base = try #require(store.selectedEvents.last?.seq) + 100
    func message(_ index: Int, _ text: String) -> Skid_V1_SessionEvent {
        .with { $0.sessionID = id; $0.seq = base + Int64(index); $0.message.role = .assistant; $0.message.text = text }
    }
    let code = "```\n" + String(repeating: "x", count: 160) + " needle " + String(repeating: "x", count: 80) + "\n```"
    store.mergeSelectedEvents((0..<60).map { message($0, $0 == 30 ? code : "line \($0)") })
    controller.render()
    transcript.jumpToTail()
    try #require(controller.mainWindow.makeFirstResponder(page))
    func space(_ flags: NSEvent.ModifierFlags) throws {
        let event = try #require(NSEvent.keyEvent(with: .keyDown, location: .zero, modifierFlags: flags,
            timestamp: 0, windowNumber: controller.mainWindow.windowNumber, context: nil,
            characters: " ", charactersIgnoringModifiers: " ", isARepeat: false, keyCode: 49))
        #expect(!controller.key(event))
        page.keyDown(with: event)
    }
    try space(.shift)
    #expect(!port.following && controller.mainWindow.firstResponder === page)
    try space([])
    #expect(port.following)
    let stable = try #require(transcript.item(.text(base + 40, 0)))
    page.setSelectedRange(stable.range)

    // Isolate the scheduled 30Hz partial paint from unrelated live window updates.
    let probe = TranscriptViewController(controller)
    probe.view.frame = transcript.view.bounds
    probe.reconcileRoot(controller.layout)
    var delta = message(0, "answer\ncontinued")
    delta.seq = 0
    delta.message.partial = true
    store.receive(.event(delta))
    probe.partialsChanged()
    probe.reconcileRoot(controller.layout)
    #expect(probe.text(.partial(.assistant)) == nil) // Deferred while partialTask is pending.
    let partialDeadline = ContinuousClock.now + .seconds(2)
    while (transcript.partialTask != nil || probe.partialTask != nil) && ContinuousClock.now < partialDeadline {
        try await Task.sleep(for: .milliseconds(10))
    }
    #expect(transcript.text(.partial(.assistant)) == "answer\ncontinued\n" && transcript.selectedPlainText() == "line 40")
    try #require(probe.text(.partial(.assistant)) == "answer\ncontinued\n")
    controller.render()
    let height = page.bounds.height
    try #require(port.following && transcript.text(.partial(.assistant)) == "answer\ncontinued\n")
    store.receive(.event(message(60, "answer")))
    #expect(page.bounds.height < height && abs(port.contentView.bounds.minY - port.legalBottom) < 0.5)
    #expect(port.following && transcript.has("answer"))
    #expect(transcript.selectedPlainText() == "line 40")
    try await Task.sleep(for: .milliseconds(80))
    #expect(probe.text(.partial(.assistant)) == "answer\ncontinued\n")

    func offset() throws -> CGFloat {
        try transcript.lineRect(.text(base + 40, 0)).minY - port.documentVisibleRect.minY
    }
    transcript.root.navigate(to: page.bounds.height - 980, follow: false)
    try #require(!port.following)
    let y = try offset()
    store.mergeSelectedEvents([message(-1, "older page")])
    controller.render()
    #expect(abs(try offset() - y) < 0.5)
    #expect(transcript.selectedPlainText() == "line 40")

    var showsTailPill: Bool {
        transcript.view.visibleViews.contains { ($0 as? NSButton)?.attributedTitle.string == "⌘↓" }
    }
    store.mergeSelectedEvents([.with { $0.sessionID = id; $0.seq = base + 61; $0.error.message = "failed" }])
    controller.render()
    try #require(showsTailPill)
    transcript.showFind("needle")
    #expect(!showsTailPill && !port.following)
    func hit() throws -> NSRect {
        let rect = transcript.rect(try #require(transcript.activeRange))
        #expect(page.enclosingScrollView === port && rect.minY > 0 && rect.width <= controller.layout.blockW)
        return rect
    }
    let hitY = try hit().minY - port.documentVisibleRect.minY
    store.mergeSelectedEvents([message(-2, "earlier needle")])
    controller.render()
    #expect(controller.overlay == .find(query: "needle", activeIndex: 1))
    #expect(abs((try hit().minY - port.documentVisibleRect.minY) - hitY) < 0.5)

    let original = controller.mainWindow.root.bounds.size
    let small = NSSize(width: 1100, height: 480)
    transcript.root.navigate(to: page.bounds.height - 980, follow: false)
    let manualBeforeResize = try offset()
    controller.mainWindow.setContentSize(small)
    #expect(abs(try offset() - manualBeforeResize) < 0.5)
    controller.mainWindow.setContentSize(original)
    #expect(transcript.selectedPlainText() == "line 40")

    transcript.root.navigate(to: page.bounds.height - 980, follow: false)
    let manual = try offset()
    store.mergeSelectedEvents([message(-3, "oldest page")])
    controller.render()
    #expect(abs(try offset() - manual) < 0.5)
    controller.dismissOverlay()
    try #require(!transcript.pill.isHidden)
    transcript.pill.performClick(nil)
    #expect(port.following && transcript.pill.isHidden)

    // Short transcripts sit flush above the dock, and code language labels paint without glyphs in storage.
    let first = Skid_V1_SessionEvent.with { $0.seq = base + 62; $0.turnID = "new"; $0.turnLifecycle.started = true }
    let end = Skid_V1_SessionEvent.with { $0.seq = base + 64; $0.turnID = "new"; $0.turnLifecycle = .init() }
    let table = message(63, "a | b\n--- | ---\n1 | 2")
    store.mergeSelectedEvents([.with { $0.seq = 1 }, first, table, end])
    controller.render()
    let shortDoc = try #require(transcript.fragments.first)
    #expect(shortDoc.range.location == 0 && shortDoc.fragment.tableCells.count == 4)
    #expect(transcript.origin.y + transcript.root.contentHeight == page.bounds.height - 12)

    let codeRow = message(65, "~~~swift\n" + String(repeating: "long\n", count: 48) + "~~~")
    var closed = end
    closed.seq = base + 66
    store.mergeSelectedEvents([first, codeRow, closed])
    page.needsDisplay = false
    controller.render()
    let block = try #require(transcript.item(.text(codeRow.seq, 0)))
    let blockRect = transcript.rect(block.range)
    let label = NSRect(x: transcript.origin.x + transcript.width - 90, y: blockRect.minY - 14, width: 76, height: 14)
    #expect(transcript.pixels(label) != transcript.pixels(label.offsetBy(dx: -100, dy: 0)))

    // Fresh visit commits page 1 cleanly and hides while uncommitted (I10).
    func freshVisit() {
        selectEmpty(controller, store, id)
        controller.render()
    }
    controller.selectSession(nil)
    controller.selectSession(id)
    #expect(port.isHidden)
    freshVisit()
    store.mergeSelectedEvents((0..<60).map { message($0, "line \($0)") })
    controller.render()
    try #require(!port.isHidden && page.bounds.height > port.contentSize.height)
    transcript.root.navigate(to: 100, follow: false)
    #expect(!port.following)

    // Backfill adds paragraph spacing above the original first line.
    transcript.root.navigate(to: 0, follow: false)
    let top = try #require(transcript.fragments.first)
    let topRect = transcript.rect(top.range), topY = topRect.minY - port.documentVisibleRect.minY
    try #require(transcript.scrollY == 0 && top.fragment.topGap == 0 && port.documentVisibleRect.contains(topRect))
    store.mergeSelectedEvents([message(-2, "older page"), .with { $0.seq = base - 1; $0.turnID = "older"; $0.turnLifecycle = .init() }])
    controller.render()
    let backfilled = try #require(transcript.item(top.fragment.id))
    try #require(backfilled.fragment.topGap >= 28)
    #expect(abs((transcript.rect(backfilled.range).minY - port.documentVisibleRect.minY) - topY) < 0.5)

    let plan = Skid_V1_SessionEvent.with {
        $0.sessionID = id; $0.seq = base; $0.interactionOpened.providerRequestID = "p-plan"; $0.interactionOpened.planExit.planMarkdown = "plan"
    }
    freshVisit()
    store.mergeSelectedEvents([plan] + (1..<60).map { message($0, "after \($0)") })
    controller.render()
    try #require(port.following)
    controller.jumpToPlan("p-plan")
    #expect(!port.following)

    freshVisit()
    func scoped(_ i: Int) -> Skid_V1_SessionEvent {
        var event = message(i, "line \(i)")
        event.scopeID = "s"
        return event
    }
    var scopedPlan = plan
    scopedPlan.scopeID = "s"
    store.mergeSelectedEvents([scopedPlan] + (1..<60).map(scoped))
    controller.inspectScope("s")
    let aux = try #require(transcript.aux)
    try #require(port.isHidden && !aux.scroll.isHidden && aux.scroll.following)
    aux.navigate(to: 0, follow: false)
    #expect(!aux.scroll.following)
    transcript.jumpToTail()
    #expect(aux.scroll.following)
    store.receive(.event(scoped(60)))
    #expect(abs(aux.scroll.contentView.bounds.minY - aux.scroll.legalBottom) < 0.5)
    aux.navigate(to: aux.textView.bounds.height - 980, follow: false)
    let scopedTarget = try #require(aux.item(.text(base + 40, 0)))
    let scopedY = aux.rect(scopedTarget.range).minY - aux.scroll.documentVisibleRect.minY
    store.mergeSelectedEvents([scoped(-1)])
    controller.render()
    #expect(abs((aux.rect(try #require(aux.item(.text(base + 40, 0))).range).minY - aux.scroll.documentVisibleRect.minY) - scopedY) < 0.5)
    controller.exitScope()
    try #require(!port.isHidden && transcript.aux == nil)

    // Find was opened before the first root page supplied its sole match.
    transcript.showFind("needle")
    store.mergeSelectedEvents((100..<160).map { message($0, $0 == 130 ? code : "line \($0 == 140 ? 40 : $0)") })
    controller.render()
    try #require(controller.findCount == 1)
    controller.moveMatch(1)
    #expect(try port.documentVisibleRect.contains(hit()))
    transcript.root.navigate(to: 0, follow: false)
    controller.moveMatch(-1)
    #expect(try port.documentVisibleRect.contains(hit()))
    controller.dismissOverlay()
    transcript.root.navigate(to: 170, follow: false)
    let saved = transcript.scrollY
    try #require(!port.following && saved > 0)
    // A unique literal match would otherwise preserve the selection across the surface change.
    try #require(page.string.components(separatedBy: "line 40").count == 2)
    controller.inspectScope("s")
    let aux2 = try #require(transcript.aux)
    try #require(aux2.textView.string.components(separatedBy: "line 40").count == 2)
    aux2.textView.setSelectedRange((aux2.textView.string as NSString).range(of: "line 40"))
    try #require(transcript.selectedPlainText() == "line 40")
    controller.exitScope()
    #expect(page.selectedRange().length == 0 && abs(transcript.scrollY - saved) < 0.5)

    freshVisit()
    let name = String(repeating: "x", count: 150)
    var prompt = message(0, (1...7).map(String.init).joined(separator: "\n"))
    prompt.message.role = .user
    prompt.message.attachments = ["a.txt", "b.txt", name].map { file in .with { $0.filename = file } }
    let body = (1...17).map(String.init).joined(separator: "\n")
    store.mergeSelectedEvents([prompt, message(1, "~~~\n\(body)\n~~~")])
    controller.render()
    let promptHeight = try transcript.lineRect(.text(base, 0)).height
    let codeHeight = try transcript.lineRect(.text(base + 1, 0)).height
    #expect(promptHeight >= 154 && codeHeight >= 340)
    let files = try #require(transcript.item(.text(base, 1)))
    let chips = files.fragment.runs.map { run in
        transcript.rect(NSRange(location: files.range.location + run.range.location, length: run.range.length))
    }
    try #require(chips.count == 3)
    #expect(chips[0].minY == chips[1].minY && chips[0].maxX < chips[1].minX)
    #expect(chips[2].minY >= chips[0].maxY && chips[2].height > 22 && page.enclosingScrollView === port)
    freshVisit()
    store.mergeSelectedEvents([prompt])
    controller.render()
    #expect(transcript.origin.y > 12 && transcript.origin.y + transcript.root.contentHeight + 22 == page.bounds.height)
    let filesBottom = try transcript.lineRect(.text(base, 1)).maxY
    #expect(filesBottom <= page.bounds.height - 22)
    let border = NSRect(x: transcript.origin.x + 140, y: filesBottom + 9, width: 12, height: 1)
    #expect(transcript.pixels(border).contains { $0 != 0 })
    #expect(transcript.pixels(border) != transcript.pixels(border.offsetBy(dx: 0, dy: -3)))

    freshVisit()
    try #require(transcript.storage.length == 0)
    let empty = try #require(page.menu(for: transcript.mouse(.zero, .rightMouseDown)))
    #expect(empty.items.map(\.title) == ["Copy"])
    store.mergeSelectedEvents([.with { $0.seq = base - 1; $0.turnID = "only"; $0.turnLifecycle.started = true },
                               message(0, "~~~swift\nlet value = 1\n~~~")])
    controller.render()
    let only = try #require(transcript.fragments.first)
    try #require(transcript.fragments.count == 1 && only.fragment.isCode)
    let blank = NSPoint(x: transcript.origin.x + 48, y: transcript.rect(only.range).maxY + 14)
    let below = try #require(page.menu(for: transcript.mouse(blank, .rightMouseDown)))
    #expect(below.item(withTitle: "Copy Code Block") == nil)

    controller.mainWindow.setContentSize(NSSize(width: 1000, height: original.height))
    controller.narrowPane = .left
    controller.render()
    let prefix = NSRange(location: 0, length: 3), size = page.frame.size
    let left = transcript.rect(prefix), glyphs = transcript.pixels(left)
    try #require(page.textContainerOrigin.x == 22 && size.width == 728 && glyphs.contains { $0 != 0 })
    page.needsDisplay = false
    controller.toggleColumn(left: false)
    let right = transcript.rect(prefix)
    #expect(page.frame.size == size && page.textContainerOrigin.x == 54 && page.needsDisplay)
    #expect(right == left.offsetBy(dx: 32, dy: 0) && transcript.pixels(right) == glyphs)
    #expect(page.characterIndexForInsertion(at: NSPoint(x: right.minX + 1, y: right.midY)) == 0)
    // Detached top anchor preserves offset across narrow -> wide reflow without findAnchor clamping.
    freshVisit()
    let wanted = controller.leftWanted
    controller.leftWanted = false
    controller.mainWindow.setContentSize(NSSize(width: 640, height: original.height))
    controller.narrowPane = .right
    let wrapped = String(repeating: String(repeating: "x", count: 64) + "\n", count: 40)
    let target = String(repeating: " ", count: 20) + "needle"
    let tall = String(repeating: "tall ", count: 100), cell = String(repeating: "a", count: 32)
    let columns = "left | right\n--- | ---\n\(tall) | \(cell)"
    store.mergeSelectedEvents([message(0, "\(columns)\n\n~~~\n\(wrapped)\(target)\n\(wrapped)~~~")])
    transcript.showFind("needle")
    let narrowHit = try hit()
    try #require(controller.layout.rightOpen && port.documentVisibleRect.width == 368 && transcript.origin.x == 22)
    try #require(narrowHit.minX - transcript.origin.x >= 140 && abs(narrowHit.midY - port.documentVisibleRect.midY) <= 1)
    transcript.root.navigate(to: narrowHit.minY, follow: false)
    let topRelY = narrowHit.minY - transcript.scrollY
    controller.mainWindow.setContentSize(NSSize(width: 1240, height: original.height))
    let wideHit = try hit()
    #expect(controller.layout.rightOpen && transcript.origin.x == 294 && wideHit.minY < narrowHit.minY)
    #expect(abs((wideHit.minY - transcript.scrollY) - topRelY) < 0.5)
    controller.dismissOverlay()
    controller.leftWanted = wanted
    controller.mainWindow.setContentSize(original)
    controller.selectSession(nil)
}

@MainActor private func selectEmpty(_ c: AppController, _ store: SkidStore, _ id: String) {
    c.selectSession(nil)
    store.selectSession(id, initialPlacement: .tail)
    if case .sync(let task, _) = store.selectedDocument?.activeLoad { task.cancel() }
    store.selectedDocument?.activeLoad = nil
    store.selectedDocument?.hasOlder = false
    c.render()
}

@MainActor private func gloss(_ c: AppController, _ store: SkidStore, _ id: String) throws {
    let page = c.mainWindow.transcript
    selectEmpty(c, store, id)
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
    var early = words(0, "early thought")
    early.message.partial = true
    store.receive(.event(early))
    page.cancelPartialTask()
    c.render()
    #expect(page.has("early thought") && page.brackets.last?.settled == false && page.penRect != nil)
    store.receive(.event(event(1, .turnLifecycle(.with { $0.started = true }))))
    #expect(page.brackets.last?.settled == false && page.textView.subviews.isEmpty && page.penRect != nil)
    store.mergeSelectedEvents([words(2, "one **two**"), read(3, "d/needle"), read(4, "d/b"),
                               words(5, "thinking"), read(6, "e/needle")])
    store.receive(.event(event(7, .turnLifecycle(.init()))))
    let first = try #require(page.marks.first)
    #expect(page.opened == [false, false] && page.brackets.last?.settled == true)
    #expect(page.has("one two") && page.penRect == nil)
    // AppKit drops mouse-downs on an unordered window. Keep it invisible behind the other windows.
    let window = c.mainWindow
    window.alphaValue = 0
    window.orderBack(nil)
    window.becomeKey()
    try measure("ledger toggle", window) { try page.click(first, through: window) }
    #expect(page.opened.first == true && page.text(.ledgerRow(base + 3))?.contains("d/needle, b") == true)
    try page.click(try #require(page.marks.first))
    #expect(page.item(.ledgerRow(base + 3)) == nil)
    c.run(.find)
    measure("ledger find", c.mainWindow) { page.showFind("needle") }
    #expect(c.findCount == 2 && page.opened == [true, false] && page.found == [0, 1])
    let findEditor = try #require(c.fields[.title]?.currentEditor())
    try #require(c.focus == .title && window.firstResponder === findEditor)
    try page.click(try #require(page.marks.first), through: window)
    #expect(page.opened == [true, false])
    #expect(c.focus == .title && window.firstResponder === findEditor)
    window.orderOut(nil)
    window.alphaValue = 1
    c.windowDidBecomeKey(Notification(name: NSWindow.didBecomeKeyNotification, object: window))
    c.moveMatch(1)
    #expect(page.opened == [false, true])
    var earlier = words(-1, "earlier needle")
    earlier.turnID = "earlier"
    store.mergeSelectedEvents([earlier])
    c.render()
    #expect(c.overlay == .find(query: "needle", activeIndex: 2) && page.opened == [false, true])
    store.mergeSelectedEvents([words(5, "thinking"), event(7, .turnLifecycle(.init()))])
    c.render()
    #expect(c.findCount == 2 && page.opened == [false] && page.found == [1])
    #expect(page.activeHit == nil && c.mainWindow.strip.labels.contains("0 of 2"))
    c.moveMatch(1)
    #expect(c.overlay == .find(query: "needle", activeIndex: 0) && c.mainWindow.strip.labels.contains("1 of 2"))
    c.dismissOverlay()
    page.showFind("two")
    #expect(c.findCount == 1)
    c.dismissOverlay()

    // A sole hit arrives passively. Revealing it cannot rely on scrolling to reattach the other rows.
    page.showFind("quoted")
    let quote = "> " + String(repeating: "long message ", count: 18) + "quoted\n\nbody"
    store.mergeSelectedEvents([event(0, .message(.with { $0.role = .user; $0.text = quote }))])
    c.render()
    let port = page.scroll
    try #require(port.documentView?.bounds.height == port.contentSize.height && c.mainWindow.strip.labels.contains("0 of 1"))
    c.moveMatch(1)
    let rect = page.rect(try #require(page.activeRange))
    #expect(rect.minY >= page.origin.y + 16 && page.textView.visibleRect.contains(rect))
    #expect(c.mainWindow.strip.labels.contains("1 of 1") && page.has("one two") && page.marks.count == 1)
    c.dismissOverlay()

    var scope = event(8, .scopeLifecycle(.with { $0.status = .running; $0.label = "probe" }))
    scope.scopeID = "s"
    var output = words(9, "private scope")
    output.scopeID = "s"
    store.mergeSelectedEvents([scope, output])
    c.render()
    let card = try #require(page.item(.band(.scope, scope.seq)))
    guard case .scope("s", "probe", .running) = card.fragment.band else { Issue.record(); return }
    try page.click(card)
    #expect(c.inspectedScope == RawUTF8("s") && c.mainWindow.dock.view.isHidden && page.has("private scope"))
    c.exitScope()
    #expect(!c.mainWindow.dock.view.isHidden && !page.has("private scope"))
    var failed = scope
    failed.seq = base + 10
    failed.scopeLifecycle.status = .failed
    store.mergeSelectedEvents([failed])
    page.textView.needsDisplay = false
    c.render()
    #expect(page.textView.needsDisplay)
    guard case .scope("s", _, .failed) = page.item(card.fragment.id)?.fragment.band else { Issue.record(); return }

    let now = Int64(Date().timeIntervalSince1970 * 1000)
    var next = event(11, .turnLifecycle(.with { $0.started = true }))
    next.turnID = "live"
    var done = read(12, "file")
    done.turnID = "live"
    done.tsUnixMs = now
    var running = event(13, .toolCall(.with { $0.toolName = "bash"; $0.summary = "slow"; $0.status = .inProgress }))
    running.turnID = "live"
    running.itemID = "run"
    running.tsUnixMs = now
    store.mergeSelectedEvents([next, done, running])
    page.showFind("1s")
    #expect(c.findCount == 0)
    c.dismissOverlay()
    page.textView.needsDisplay = false
    page.tick(now: now + 3000)
    #expect(page.textView.needsDisplay)
    guard case .marks(_, .running("slow", "3s"), _, _, false, _) = page.marks.last?.fragment.band else { Issue.record(); return }
    try page.click(try #require(page.marks.last))
    func statusY() throws -> CGFloat {
        let line = try #require(page.marks.last), row = try #require(page.item(.ledgerRow(running.seq)))
        return page.rect(row.range).minY - page.bandRect(line).minY
    }
    let before = try statusY()
    let line = try #require(page.marks.last)
    #expect(page.opened.last == true && page.bandRect(line).height == 22 && page.penRect == nil)
    page.tick(now: now + 3000)
    #expect(page.text(.ledgerRow(running.seq))?.hasSuffix("3s\n\n") == true)
    guard case .marks(_, .running("slow", "3s"), _, _, true, _) = page.marks.last?.fragment.band else { Issue.record(); return }
    page.tick(now: now + 70000000)
    let wrapped = try #require(page.marks.last)
    #expect(wrapped.fragment.id == line.fragment.id && page.bandRect(wrapped).height == 38)
    #expect(try statusY() == before + 16)
    for role: Skid_V1_MessageRole in [.thought, .assistant] {
        store.receive(.event(.with {
            $0.sessionID = id; $0.message.role = role; $0.message.partial = true
            $0.message.text = role == .thought ? "streamed thought" : "streamed answer"
        }))
    }
    page.cancelPartialTask()
    c.render()
    let top = try page.lineRect(.partial(.assistant)).minY
    let pen = try #require(page.penRect)
    #expect(page.has("streamed thought") && pen.minY >= top && pen.minY < top + 22)
    #expect(page.brackets.last?.bottom == top - 14)

    var provisional = event(14, .message(.with { $0.role = .assistant; $0.text = "provisional" }))
    provisional.turnID = "live"
    provisional.tsUnixMs = now + 4000
    store.receive(.event(provisional))
    provisional.seq += 1
    provisional.message.text = "continued"
    store.receive(.event(provisional))
    let answer = try page.lineRect(.text(provisional.seq - 1, 0))
    let last = try page.lineRect(.text(provisional.seq, 0))
    #expect(page.has("provisional") && page.has("continued") && answer.maxY < last.minY)
    #expect(page.brackets.last?.bottom == answer.minY - 14)
    #expect(page.has("streamed thought") && !page.has("streamed answer"))

    var ask = event(16, .interactionOpened(.with { $0.providerRequestID = "old"; $0.permission.summary = "check" }))
    ask.turnID = "live"
    store.mergeSelectedEvents([ask])
    c.render()
    page.showFind("expired")
    #expect(c.findCount == 1 && page.opened.last == true && page.text(.ledgerRow(ask.seq))?.contains("expired") == true)
    c.dismissOverlay()
    #expect(page.opened.last == false && page.item(.ledgerRow(ask.seq)) == nil)

    // The clock offset becomes a wrapped filename when two reads coalesce.
    selectEmpty(c, store, id)
    let longName = String(repeating: "x", count: 120)
    var file = read(3, "d/" + longName)
    file.tsUnixMs = 2000
    store.mergeSelectedEvents([event(1, .turnLifecycle(.with { $0.started = true })),
                               words(2, String(repeating: "before\n\n", count: 36)), file,
                               words(5, String(repeating: "after\n\n", count: 36))])
    c.render()
    try page.click(try #require(page.marks.first))
    page.showFind("0:01")
    let clock = try #require(page.activeRange), oldY = page.scrollY
    let clockY = page.rect(clock).minY
    try #require(oldY > 0 && page.scroll.documentVisibleRect.contains(page.rect(clock)))
    store.mergeSelectedEvents([read(4, "d/" + String(repeating: "z", count: 120))])
    c.render()
    #expect(page.activeHit == nil && page.text(.ledgerRow(file.seq))?.hasSuffix("0:03\n") == true)
    #expect(page.rect(clock).minY > clockY && page.scrollY == oldY)
    c.dismissOverlay()

    // Backfilling A's permission changes the disclosure key, but B's match stays visible.
    selectEmpty(c, store, id)
    var a = read(4, "a/file"), b = read(5, "b/needle")
    a.itemID = "A"
    b.itemID = "B"
    store.mergeSelectedEvents([event(1, .turnLifecycle(.with { $0.started = true })),
                               words(2, String(repeating: "before\n\n", count: 36)), a, b,
                               words(6, String(repeating: "after\n\n", count: 36))])
    c.render()
    page.showFind("needle")
    let hit = try #require(page.activeHit), priorRect = page.rect(try #require(page.activeRange))
    try #require(hit.fragment == .ledgerRow(b.seq) && hit.tempLedgerID == a.seq && page.scroll.documentVisibleRect.contains(priorRect))
    let priorY = page.scrollY
    let permission = event(3, .interactionOpened(.with {
        $0.providerRequestID = "p"
        $0.permission.toolCallID = "A"
        $0.permission.summary = String(repeating: "wrap ", count: 64)
    }))
    store.mergeSelectedEvents([permission])
    c.render()
    let kept = try #require(page.activeHit), after = page.rect(try #require(page.activeRange))
    #expect(kept.fragment == hit.fragment && kept.range == hit.range && kept.tempLedgerID == permission.seq)
    #expect(after.minY > priorRect.minY && abs(page.scrollY - priorY) < 0.5)
    c.dismissOverlay()

    // A call still running in the first beat must leave the second beat's strip pen alone.
    selectEmpty(c, store, id)
    var bash = event(2, .toolCall(.with { $0.toolName = "bash"; $0.status = .inProgress }))
    bash.itemID = "x"
    var readY = read(4, "file")
    readY.itemID = "y"
    readY.tsUnixMs = now
    store.mergeSelectedEvents([event(1, .turnLifecycle(.with { $0.started = true })), bash, words(3, "thinking"), readY])
    c.render()
    try #require(page.marks.count == 2 && store.selectedPartials.isEmpty)
    let second = page.marks[1]
    guard case .marks(let strip, _, _, _, _, _) = second.fragment.band else { Issue.record(); return }
    let origin = try #require(strip.penOrigin), band = page.bandRect(second)
    #expect(page.penRect?.origin == CGPoint(x: band.minX + origin.x, y: band.minY + origin.y + 3))
}

@MainActor private func documentCommands(_ c: AppController, _ store: SkidStore, _ id: String) throws {
    let window = c.mainWindow, page = window.transcript, view = page.textView, board = NSPasteboard.general
    let menu = MainMenu(c), edit = try #require(menu.item(withTitle: "Edit")?.submenu)
    func invoke(_ name: String) throws {
        let command = try #require(edit.item(withTitle: name))
        try #require(c.validateMenuItem(command))
        edit.performActionForItem(at: edit.index(of: command))
    }
    func event(_ n: Seq, _ payload: Skid_V1_SessionEvent.OneOf_Payload) -> Skid_V1_SessionEvent {
        .with { $0.seq = n; $0.sessionID = id; $0.turnID = String(n / 10); $0.tsUnixMs = n * 1000; $0.payload = payload }
    }
    func say(_ n: Seq, _ text: String) -> Skid_V1_SessionEvent {
        event(n, .message(.with { $0.role = .assistant; $0.text = text }))
    }
    let start = Skid_V1_SessionEvent.OneOf_Payload.turnLifecycle(.with { $0.started = true })
    let end = Skid_V1_SessionEvent.OneOf_Payload.turnLifecycle(.init())
    let code = "    x\u{FFFC} " + String(repeating: "wrapped ", count: 24)
    let prose = "# heading\n\n- [link](https://example.org/path) [x](https://example.org/x) plain\n\n~~~swift\n\(code)\n~~~\n\n| **a** | b |\n| --- | --- |\n| *1* | 2 |"
    let answer = "**answer**\n\n~~~\nend\n~~~"
    let events = [event(10, start), say(11, prose), event(12, .toolCall(.with {
        $0.status = .completed; $0.toolName = "read"; $0.summary = "d/file"
    })), say(13, answer), event(14, end)]
    selectEmpty(c, store, id)
    defer { c.selectSession(nil) }
    store.mergeSelectedEvents(Array(events.prefix(3)))
    var delta = say(0, "answer")
    delta.message.partial = true
    store.receive(.event(delta))
    c.render()
    let partial = try #require(page.item(.partial(.assistant)))
    view.setSelectedRange(NSRange(location: partial.range.location, length: 6))
    let oldSize = view.frame.size, oldOrigin = view.textContainerOrigin
    let title = NSRange(location: try #require(page.item(.text(11, 0))).range.location, length: 7)
    let titleInk = page.pixels(page.rect(title))
    try #require(titleInk.contains { $0 != 0 })
    view.needsDisplay = false
    store.receive(.event(events[3]))
    let shifted = page.rect(title)
    #expect(view.needsDisplay && view.frame.size == oldSize && view.textContainerOrigin.y < oldOrigin.y)
    #expect(view.characterIndexForInsertion(at: NSPoint(x: shifted.minX + 1, y: shifted.midY)) == title.location)
    #expect(page.pixels(shifted) == titleInk)
    #expect(page.selectedPlainText() == "answer")
    let live = try page.lineRect(.text(13, 0))
    store.mergeSelectedEvents([events[4]])
    c.render()
    #expect(try page.lineRect(.text(13, 0)).size == live.size)
    #expect(page.selectedPlainText() == "answer")
    try #require(window.makeFirstResponder(view))
    try #require(view.subviews.isEmpty && view.isSelectable && !view.isEditable && !view.isRichText)
    let heading = try #require(page.item(.text(11, 0)))
    view.setSelectedRange(heading.range)
    try page.click(try #require(page.marks.first))
    #expect(page.selectedPlainText() == "heading")
    let observer = NotificationCenter.default.addObserver(forName: NSTextStorage.didProcessEditingNotification, object: page.storage, queue: nil) { _ in
        Issue.record("highlighting edited storage")
    }
    page.showFind("heading")
    let hit = try #require(page.activeRange)
    #expect(page.layoutManager.temporaryAttribute(.backgroundColor, atCharacterIndex: hit.location, effectiveRange: nil) != nil)
    #expect(page.selectedPlainText() == "heading")
    c.dismissOverlay()
    NotificationCenter.default.removeObserver(observer)
    let original = NSApp.appearance, oldInk = view.t.ink
    NSApp.appearance = NSAppearance(named: NSApp.effectiveAppearance.bestMatch(from: [.aqua, .darkAqua]) == .darkAqua ? .aqua : .darkAqua)
    c.render()
    #expect(view.t.ink != oldInk && page.selectedPlainText() == "heading")
    #expect(page.storage.attribute(.foregroundColor, at: heading.range.location, effectiveRange: nil) as? NSColor == view.t.ink)
    NSApp.appearance = original
    c.render()
    let cells = try #require(page.fragments.first { !$0.fragment.tableCells.isEmpty })
    for (i, size) in [(0, 12), (2, 13)] {
        let offset = cells.range.location + cells.fragment.tableCells[i].range.location
        #expect((page.storage.attribute(.font, at: offset, effectiveRange: nil) as? NSFont)?.pointSize == CGFloat(size))
    }
    let block = try #require(page.fragments.first { $0.fragment.isCode })
    #expect(page.rect(block.range).height > 20)
    func context(_ word: String) throws -> NSMenu {
        let r = page.rect((view.string as NSString).range(of: word))
        return try #require(view.menu(for: page.mouse(NSPoint(x: r.midX, y: r.midY), .rightMouseDown)))
    }
    let codeMenu = try context("wrapped")
    #expect(codeMenu.items.map(\.title) == ["Copy", "Quote in Reply", "Copy Code Block"])
    codeMenu.performActionForItem(at: try #require(codeMenu.items.indices.last))
    #expect(board.string(forType: .string) == code)
    let links = try context("link")
    try #require(links.items.map(\.title).contains("Copy Link"))
    links.performActionForItem(at: links.indexOfItem(withTitle: "Copy Link"))
    #expect(board.string(forType: .string) == "https://example.org/path")
    let x = page.rect(NSRange(location: (view.string as NSString).range(of: "x plain").location, length: 1))
    let trailing = try page.mouse(NSPoint(x: x.maxX - x.width / 4, y: x.midY), .rightMouseDown)
    let glyphMenu = try #require(view.menu(for: trailing))
    try #require(glyphMenu.item(withTitle: "Copy Link") != nil)
    glyphMenu.performActionForItem(at: glyphMenu.indexOfItem(withTitle: "Copy Link"))
    #expect(board.string(forType: .string) == "https://example.org/x")
    let outside = try page.mouse(NSPoint(x: x.maxX + 2, y: x.midY), .rightMouseDown)
    #expect(view.menu(for: outside)?.item(withTitle: "Copy Link") == nil)
    try #require(window.makeFirstResponder(view))
    view.selectAll(nil)
    #expect(view.selectedRange() == NSRange(location: 0, length: page.storage.length))
    let expected = "heading\n– link x plain\n\(code)\na\tb\n1\t2\nread\td/file\t\t0:02\nanswer\nend"
    func copy() { _ = NSApp.sendAction(#selector(NSText.copy(_:)), to: window.firstResponder, from: edit.item(withTitle: "Copy")) }
    measure("copy", window, copy)
    #expect(board.string(forType: .string) == expected && view.writablePasteboardTypes == [.string])
    #expect(board.data(forType: .rtf) == nil && board.data(forType: .html) == nil)
    view.setSelectedRange(try #require(page.marks.first).range)
    let change = board.changeCount
    copy()
    #expect(view.writablePasteboardTypes.isEmpty && board.changeCount == change)
    #expect(!view.writeSelection(to: board, type: .string) && !view.writeSelection(to: board, types: [.string]))
    #expect(board.changeCount == change)

    func footer(_ turn: Seq) throws -> NSEvent {
        let f = try #require(page.item(.band(.footer, turn)))
        let p = page.storage.attribute(.paragraphStyle, at: f.range.location, effectiveRange: nil) as? NSParagraphStyle
        #expect((p?.paragraphSpacingBefore ?? 0) > 0)
        let r = page.bandRect(f)
        view.scrollToVisible(r)
        return try page.mouse(NSPoint(x: r.maxX - 18, y: r.maxY - 2))
    }
    view.setSelectedRange(heading.range)
    c.focusComposer()
    let click = try footer(14)
    try #require(window.root.hitTest(click.locationInWindow) === view)
    window.sendEvent(click)
    #expect(board.string(forType: .string) == answer && c.statusNotice == .info("copied"))
    #expect(window.firstResponder === window.dock.editor && page.selectedPlainText() == "heading")
    #expect(window.dock.view.labels.contains("copied"))
    store.mergeSelectedEvents([event(20, start), say(21, "last **turn**"), event(22, end)])
    c.render()
    try #require(window.makeFirstResponder(view))
    view.setSelectedRange(heading.range)
    try invoke("Copy Turn")
    #expect(board.string(forType: .string) == prose + "\n\n" + answer && c.statusNotice == .info("copied turn"))
    c.run(.find)
    try invoke("Copy Turn")
    #expect(board.string(forType: .string) == "last **turn**")
    try #require(window.makeFirstResponder(view))
    view.setSelectedRange(heading.range)
    try invoke("Copy Turn")
    #expect(board.string(forType: .string) == prose + "\n\n" + answer)
    c.activeBuffer.edit(text: "draft")
    try invoke("Quote Selection")
    #expect(c.overlay == .none && c.activeBuffer.text == "draft\n> heading\n\n")
    #expect(window.firstResponder === window.dock.editor && window.dock.editor.caretAtEnd)
    c.activeBuffer.edit(text: "")

    let composer = window.dock.editor
    store.mergeSelectedEvents([event(23, .message(.with { $0.role = .user; $0.text = "recalled" }))])
    c.render()
    composer.doCommand(by: #selector(NSResponder.moveUp(_:)))
    try #require(c.activeBuffer.text == "recalled" && c.sessionDrafts[id]?.recallCursor != nil)
    view.setSelectedRange(heading.range)
    try invoke("Quote Selection")
    let quoted = "recalled\n> heading\n\n"
    try #require(c.activeBuffer.text == quoted && composer.caretAtEnd)
    composer.doCommand(by: #selector(NSResponder.moveDown(_:)))
    #expect(c.activeBuffer.text == quoted && composer.string == quoted && c.sessionDrafts[id]?.recallCursor == nil)
    c.activeBuffer.edit(text: "")

    // Put an actual live pill over a settled footer by scrolling that turn to the bottom edge.
    store.mergeSelectedEvents([say(1, String(repeating: "earlier\n\n", count: 28))])
    store.mergeSelectedEvents([event(30, start), say(31, String(repeating: "later\n\n", count: 28))])
    c.render()
    let covered = try #require(page.item(.band(.footer, 14)))
    let r = page.bandRect(covered)
    page.root.navigate(to: r.maxY - page.scroll.contentSize.height, follow: false)
    try #require(!page.pill.isHidden && page.pill.attributedTitle.string.contains("later"))
    let clickOverPill = try page.mouse(NSPoint(x: r.maxX - 18, y: r.midY))
    try #require(window.root.hitTest(clickOverPill.locationInWindow) === page.pill)
    let oldChange = board.changeCount
    window.sendEvent(clickOverPill)
    #expect(board.changeCount == oldChange)

    var scoped = events
    for i in scoped.indices { scoped[i].scopeID = "scope"; scoped[i].seq += 100 }
    store.mergeSelectedEvents(scoped)
    c.inspectScope("scope")
    #expect(page.textView.selectedRange().length == 0)
    window.sendEvent(try footer(114))
    #expect(c.statusNotice == .info("copied") && window.strip.labels.contains("copied"))
    let size = window.root.bounds.size
    window.setContentSize(.init(width: 640, height: 720))
    c.narrowPane = .right
    var session = try #require(store.selectedSession)
    var permission = event(121, .interactionOpened(.with { $0.providerRequestID = "q"; $0.permission.summary = "waiting" }))
    permission.scopeID = "scope"
    permission.tsUnixMs = Int64(Date().timeIntervalSince1970 * 1000) - 25_000
    session.phase = .awaitingInteraction
    session.pendingInteractions = [permission.interactionOpened]
    store.mergeSelectedEvents([permission])
    store.receive(.sessionUpsert(session))
    try page.click(try #require(page.marks.last))
    try #require(page.text(.ledgerRow(121))?.contains("allow?") == true)
    c.run(.find)
    try #require(c.waitingCount > 0 && c.layout.R == 272)
    let field = try #require(c.fields[.title]), editor = try #require(field.currentEditor())
    window.sendEvent(try footer(114))
    #expect(window.strip.labels.contains("copied") && window.firstResponder === editor && field.frame.width >= 60)
    try invoke("Copy Turn")
    #expect(window.strip.labels.contains("copied turn") && window.firstResponder === editor)
    #expect(window.strip.visibleViews.allSatisfy { $0.frame.width >= 0 && $0.frame.maxX <= 640 })
    #expect(!c.canRunCommand(.quoteSelection))
    func permissionMark() throws -> CGFloat {
        guard case .ledger(let mark, _, _, _) = page.item(.ledgerRow(121))?.fragment.margin else { Issue.record(); return 0 }
        return mark.rect.width
    }
    page.tick(now: permission.tsUnixMs)
    let narrow = try permissionMark(), row = try #require(page.item(.ledgerRow(121)))
    let margin = NSRect(x: page.origin.x + 14, y: page.rect(row.range).minY, width: 40, height: 16)
    let startInk = page.pixels(margin)
    let edits = NotificationCenter.default.addObserver(forName: NSTextStorage.didProcessEditingNotification, object: page.storage, queue: nil) { _ in
        Issue.record("growing permission mark edited storage during find")
    }
    page.textView.needsDisplay = false
    page.showFind("heading")
    NotificationCenter.default.removeObserver(edits)
    #expect(try permissionMark() > narrow && page.textView.needsDisplay)
    #expect(page.pixels(margin) != startInk)
    session.phase = .idle
    session.pendingInteractions = []
    store.receive(.sessionUpsert(session))
    c.dismissOverlay()
    c.exitScope()
    #expect(c.statusNotice == nil && view.selectedRange().length == 0)
    window.setContentSize(size)
    session.pendingInteractions = [.with {
        $0.providerRequestID = "question"
        $0.question.items = [.with { $0.id = "item"; $0.prompt = "choose"; $0.options = [.with { $0.label = "one" }] }]
    }]
    store.receive(.sessionUpsert(session))
    try #require(window.makeFirstResponder(page.textView))
    c.focus = .question(itemIndex: 0, optionIndex: 0)
    c.render()
    try #require(window.firstResponder === page.textView)
    let paragraph = try #require(page.fragments.first { $0.fragment.band == nil })
    let spot = page.rect(NSRange(location: paragraph.range.location, length: 1))
    let point = NSPoint(x: spot.midX, y: spot.midY)
    NSApp.postEvent(try page.mouse(point, .leftMouseUp), atStart: true)
    page.textView.mouseDown(with: try page.mouse(point))
    #expect(c.focus == nil && window.firstResponder === page.textView)
    session.pendingInteractions = []
    store.receive(.sessionUpsert(session))
}

@MainActor private func liveLedger(_ c: AppController, _ store: SkidStore, _ id: String) throws {
    let window = c.mainWindow, page = window.transcript, view = page.textView, original = window.root.bounds.size
    let now = Int64(Date().timeIntervalSince1970 * 1000)
    selectEmpty(c, store, id)
    let initial = try #require(store.selectedSession)
    defer {
        store.receive(.sessionUpsert(initial))
        c.selectSession(nil)
        window.setContentSize(original)
    }
    func event(_ n: Seq, _ payload: Skid_V1_SessionEvent.OneOf_Payload) -> Skid_V1_SessionEvent {
        .with { $0.seq = n; $0.turnID = "live"; $0.sessionID = id; $0.tsUnixMs = now; $0.payload = payload }
    }
    let start = event(1, .turnLifecycle(.with { $0.started = true }))
    let narration = event(2, .message(.with {
        $0.role = .assistant; $0.text = String(repeating: "paragraph\n\n", count: 36) + "anchor"
    }))
    var short = event(3, .toolCall(.with { $0.toolName = "read"; $0.summary = "file"; $0.status = .completed }))
    short.itemID = "file"
    var run = event(4, .toolCall(.with {
        $0.toolName = "bash"; $0.summary = String(repeating: "long ", count: 15); $0.status = .inProgress
    }))
    run.itemID = "run"
    store.mergeSelectedEvents([start, narration, short, run])
    c.render()
    page.showFind("anchor")
    page.jumpToTail()
    try #require(page.root.scroll.following)
    let height = view.bounds.height
    page.tick(now: now + 70_000_000)
    #expect(view.bounds.height > height && abs(page.scrollY - page.root.scroll.legalBottom) < 0.5)
    c.dismissOverlay()
    window.setContentSize(.init(width: 640, height: 600))
    c.narrowPane = .right
    c.render()
    page.jumpToTail()
    try page.click(try #require(page.marks.first))
    page.tick(now: now + 5000)
    let row = try #require(page.item(.ledgerRow(4)))
    func cell(_ i: Int) -> NSRange {
        let span = row.fragment.tableCells[i].range
        return NSRange(location: row.range.location + span.location, length: span.length)
    }
    let object = page.rect(cell(1)), clock = page.rect(cell(3))
    #expect(page.width == 324 && object.height > clock.height)
    #expect(object.maxY + 3 <= view.bounds.maxY - 12 && object.maxY <= page.scroll.documentVisibleRect.maxY)
    #expect(clock.maxX <= page.origin.x + page.width && page.rect(cell(0)).minX >= page.origin.x + 54)
    #expect(page.text(.ledgerRow(4))?.hasSuffix("5s\n\n") == true)
    view.setSelectedRange(NSRange(location: cell(2).location, length: 2))
    func table(_ offset: Int) throws -> NSTextTable {
        let p = try #require(page.storage.attribute(.paragraphStyle, at: offset, effectiveRange: nil) as? NSParagraphStyle)
        return try #require(p.textBlocks.first as? NSTextTableBlock).table
    }
    let shared = try table(cell(0).location)
    #expect(try table(page.item(.ledgerRow(3))!.range.location) === shared)
    var finished = run
    finished.seq = 5
    finished.tsUnixMs += 5000
    finished.toolCall.status = .completed
    store.receive(.event(finished))
    #expect(page.text(.ledgerRow(4))?.hasSuffix("5s\n0:05\n") == true && page.selectedPlainText() == "5s")
    #expect(try table(cell(3).location) === shared)
    let clockStyle = page.storage.attribute(.paragraphStyle, at: cell(3).location, effectiveRange: nil) as? NSParagraphStyle
    #expect((clockStyle?.textBlocks.first as? NSTextTableBlock)?.startingColumn == 3)

    var session = initial
    let ask = event(6, .interactionOpened(.with { $0.providerRequestID = "p"; $0.permission.summary = "permit" }))
    session.pendingInteractions = [ask.interactionOpened]
    store.receive(.sessionUpsert(session))
    var ticking = run
    ticking.seq = 7
    ticking.itemID = "ticking"
    ticking.toolCall.summary = "live"
    let note = event(8, .message(.with { $0.role = .assistant; $0.text = "next" }))
    var sibling = ticking
    sibling.seq = 9
    sibling.itemID = "sibling"
    sibling.toolCall.summary = "sibling"
    let close = event(10, .message(.with { $0.role = .assistant; $0.text = "closing beat" }))
    store.mergeSelectedEvents([ask, ticking, note, sibling, close])
    c.render()
    func pendingWidth() throws -> CGFloat {
        guard case .ledger(let mark, _, _, _) = page.item(.ledgerRow(6))?.fragment.margin else { Issue.record(); return 0 }
        return mark.rect.width
    }
    let before = try pendingWidth()
    page.tick(now: now + 25_000)
    #expect(try pendingWidth() > before)
    #expect(page.text(.ledgerRow(7))?.hasSuffix("25s\n\n") == true)
    guard case .marks(_, .running("sibling", "25s"), _, _, false, _) = page.marks.last?.fragment.band else { Issue.record(); return }
}

@Test(arguments: [false, true]) @MainActor func transcriptClock(reduceMotion: Bool) throws {
    _ = NSApplication.shared
    let app = AppController(draftsDirectory: URL.temporaryDirectory.appending(path: UUID().uuidString), windowActive: { _ in true }, reduceMotion: { reduceMotion })
    let window = app.mainWindow, page = window.transcript
    let hubURL = URL(fileURLWithPath: "/")
    let store = app.attachTestStore(SkidClient(baseURL: hubURL), hubURL: hubURL)
    defer { app.disconnect(); window.close() }
    store.receive(.snapshot(.with { $0.sessions = [.with { $0.sessionID = "s"; $0.phase = .working }] }))
    selectEmpty(app, store, "s")
    let start = page.root.nowMs - 120_000
    store.receive(.event(.with {
        $0.sessionID = "s"; $0.turnID = "t"; $0.seq = 1; $0.tsUnixMs = start; $0.turnLifecycle.started = true
    }))
    try #require(!window.windowRenderable && page.root.hasLiveClock && page.timer == nil && page.penBlinkOn)

    let note = Notification(name: NSWindow.didBecomeKeyNotification, object: window)
    page.textView.needsDisplay = false
    app.windowDidBecomeKey(note)
    let timer = try #require(page.timer)
    #expect(timer.isValid && timer.timeInterval == 0.5 && page.textView.needsDisplay)
    #expect(CFRunLoopContainsTimer(CFRunLoopGetMain(), timer as CFRunLoopTimer, .commonModes))
    let pen = try #require(page.penRect)
    let sample = NSRect(x: floor(pen.midX), y: floor(pen.midY), width: 1, height: 1)
    for on in [true, false, true] {
        #expect(page.penBlinkOn == on)
        let painted = page.pixels(sample).prefix(4).contains { $0 != 0 }
        #expect(painted == (reduceMotion || on))
        page.textView.needsDisplay = false
        timer.fire()
        #expect(page.textView.needsDisplay)
    }
    // Find changes the projection on this tick without moving the pen.
    app.setOverlay(.find(query: "", activeIndex: nil))
    page.textView.needsDisplay = false
    timer.fire()
    #expect(page.penBlinkOn && page.penRect == pen && page.textView.needsDisplay)
    app.dismissOverlay()
    app.windowDidResignKey(note)
    #expect(!window.windowRenderable && !timer.isValid && page.timer == nil)

    store.receive(.event(.with {
        $0.sessionID = "s"; $0.turnID = "t"; $0.seq = 2; $0.tsUnixMs = start
        $0.message.role = .assistant; $0.message.text = String(repeating: "paragraph\n\n", count: 40)
    }))
    store.receive(.event(.with {
        $0.sessionID = "s"; $0.turnID = "t"; $0.seq = 3; $0.tsUnixMs = start; $0.itemID = "run"
        $0.toolCall.toolName = "bash"; $0.toolCall.summary = "slow"; $0.toolCall.status = .inProgress
    }))
    #expect(page.timer == nil && page.penBlinkOn)
    app.applicationDidBecomeActive(note)
    try #require(page.timer?.isValid == true)
    try page.click(try #require(page.marks.last))
    store.receive(.event(.with {
        $0.sessionID = "s"; $0.message.role = .assistant; $0.message.partial = true; $0.message.text = "streaming"
    }))
    page.cancelPartialTask()
    app.render()
    page.navigateEdge(end: false)
    try #require(!page.pill.isHidden)

    // Keep isVisible true through the callbacks, as it is during windowWillClose.
    window.alphaValue = 0
    window.animationBehavior = .none
    window.orderBack(nil)
    try #require(window.isVisible)
    let transitions: [(@MainActor () -> Void, @MainActor () -> Void)] = [
        ({ app.windowDidMiniaturize(note) }, { app.windowDidDeminiaturize(note) }),
        ({ app.windowWillClose(note) }, { app.windowDidBecomeKey(note) }),
        ({ app.applicationDidHide(note) }, { app.applicationDidUnhide(note) })
    ]
    for (hide, show) in transitions {
        let current = try #require(page.timer)
        page.tick(now: start + 4_000)
        app.render()
        #expect(page.timer === current && !page.penBlinkOn)
        #expect(page.text(.ledgerRow(3))?.hasSuffix("\n4s\n\n") == true)
        hide()
        #expect(!current.isValid && page.timer == nil && page.penBlinkOn)
        show()
        #expect(page.timer?.isValid == true && page.penBlinkOn)
        #expect(page.text(.ledgerRow(3))?.hasSuffix("\n4s\n\n") == false)
    }

    // Lose visibility without a render. A stale delivery must stop even during native motion.
    for moving in [false, true] {
        window.orderBack(nil)
        app.windowDidResignKey(note)
        let current = try #require(page.timer)
        page.tick(now: start + 4_000)
        window.orderOut(nil)
        try #require(!window.windowRenderable && current.isValid && !page.penBlinkOn)
        if moving {
            NotificationCenter.default.post(name: NSScrollView.willStartLiveScrollNotification, object: page.scroll)
            page.scroll.onScrollWrite = { _ in Issue.record("clock scrolled during native motion") }
        }
        try #require(page.scroll.isNativeMotionActive == moving)
        let before = page.storage.string, frame = page.textView.frame, band = page.marks.last?.fragment.band
        let title = page.pill.attributedTitle.string
        guard case .marks(let frozen, .running("slow", "4s"), _, _, true, _) = band else { Issue.record(); return }
        #expect(frozen.width == 4 && title.hasPrefix("slow · 4s"))
        page.textView.needsDisplay = false
        page.tick(now: start + 9_000)
        #expect(page.timer === current && current.isValid && !page.penBlinkOn && !page.textView.needsDisplay)
        current.fire()
        #expect(!current.isValid && page.timer == nil && page.penBlinkOn && !page.textView.needsDisplay)
        #expect(page.storage.string == before && page.pill.attributedTitle.string == title)
        app.windowDidBecomeKey(note)
        let restored = try #require(page.timer)
        if moving {
            try #require(page.scroll.isNativeMotionActive && restored.isValid)
            restored.fire()
            #expect(page.timer === restored && page.penBlinkOn && !page.textView.needsDisplay)
            #expect(page.textView.frame == frame && page.storage.string == before && page.marks.last?.fragment.band == band)
            #expect(page.pill.attributedTitle.string == title)
            page.scroll.onScrollWrite = nil
            NotificationCenter.default.post(name: NSScrollView.didEndLiveScrollNotification, object: page.scroll)
        }
        guard case .marks(let strip, .running("slow", let duration), _, _, true, _) = page.marks.last?.fragment.band else {
            Issue.record(); return
        }
        #expect(page.penBlinkOn && strip.width > 4 && duration != "4s")
        #expect(page.text(.ledgerRow(3))?.hasSuffix("\n\(duration)\n\n") == true)
        #expect(page.pill.attributedTitle.string.hasPrefix("slow · \(duration)"))
    }
    let rootTimer = try #require(page.timer)
    page.tick(now: start + 9_000)
    try #require(!page.penBlinkOn)
    let tail = try #require(page.penRect)
    let pixel = NSRect(x: floor(tail.midX), y: floor(tail.midY), width: 1, height: 1)
    let painted = page.pixels(pixel).prefix(4).contains { $0 != 0 }
    #expect(painted == reduceMotion)
    guard case .marks(let advanced, .running("slow", "9s"), _, _, true, _) = page.marks.last?.fragment.band else {
        Issue.record(); return
    }
    #expect(advanced.width == 6 && page.text(.ledgerRow(3))?.hasSuffix("\n9s\n\n") == true)
    #expect(page.pill.attributedTitle.string.hasPrefix("slow · 9s"))

    store.receive(.event(.with {
        $0.sessionID = "s"; $0.scopeID = "child"; $0.seq = 4; $0.message.role = .assistant; $0.message.text = "done"
    }))
    app.inspectScope("child")
    #expect(page.activeSurface !== page.root && !page.activeSurface.hasLiveClock && !rootTimer.isValid && page.timer == nil)
    app.exitScope()
    let resumed = try #require(page.timer)
    try #require(page.activeSurface === page.root && resumed.isValid)
    resumed.fire()
    try #require(!page.penBlinkOn)
    store.receive(.event(.with {
        $0.sessionID = "s"; $0.turnID = "t"; $0.seq = 5; $0.tsUnixMs = start + 120_000; $0.turnLifecycle = .init()
    }))
    #expect(!page.root.hasLiveClock && !resumed.isValid && page.timer == nil && page.penBlinkOn)
    store.receive(.event(.with {
        $0.sessionID = "s"; $0.scopeID = "child"; $0.seq = 6; $0.turnID = "u"; $0.turnLifecycle.started = true
    }))
    #expect(page.timer == nil)
    app.inspectScope("child")
    let scoped = try #require(page.timer)
    #expect(page.activeSurface !== page.root && page.activeSurface.hasLiveClock && scoped.isValid)
    app.exitScope()
    #expect(page.activeSurface === page.root && !scoped.isValid && page.timer == nil)
}

@Test @MainActor func sidebarScopeInspection() throws {
    _ = NSApplication.shared
    let app = AppController(draftsDirectory: URL.temporaryDirectory.appending(path: UUID().uuidString))
    let window = app.mainWindow, sessions = window.sessions
    let hubURL = URL(fileURLWithPath: "/")
    let store = app.attachTestStore(SkidClient(baseURL: hubURL), hubURL: hubURL)
    defer { app.disconnect(); window.close() }

    let q = Skid_V1_Session.with {
        $0.sessionID = "q"; $0.phase = .working
        $0.activeScopes = (0..<48).map { i in .with { $0.scopeID = "q\(i)" } }
    }
    let nfc = "é", nfd = "e\u{301}"
    var parent = Skid_V1_Session.with {
        $0.sessionID = "p"; $0.phase = .awaitingInteraction; $0.createdAtUnixMs = 1
        $0.activeScopes = [.with { $0.scopeID = nfc }, .with { $0.scopeID = nfd }]
    }
    // Upserts keep the store offline so selecting a session never starts a history request.
    store.receive(.sessionUpsert(q))
    store.receive(.sessionUpsert(parent))
    let table = try #require(sessions.view.visibleViews.compactMap { $0 as? NSTableView }.first)
    let p = 1 + q.activeScopes.count, t = table.t
    try #require(app.listedIDs == ["q", "p"] && table.numberOfRows == p + 4 && table.enclosingScrollView?.scrollerStyle == .overlay)
    try #require(table.rect(ofRow: p).height == 28 && table.rect(ofRow: p + 1).height == 28)

    func click(_ row: Int) throws {
        let rect = table.rect(ofRow: row)
        let point = NSPoint(x: 60, y: rect.midY)
        try #require(table.visibleRect.contains(point))
        let event = try #require(NSEvent.mouseEvent(with: .leftMouseDown, location: table.convert(point, to: nil),
            modifierFlags: [], timestamp: 0, windowNumber: window.windowNumber, context: nil, eventNumber: 1, clickCount: 1, pressure: 1))
        table.mouseDown(with: event)
    }
    func key(_ code: UInt16, _ chars: String) throws {
        let event = try #require(NSEvent.keyEvent(with: .keyDown, location: .zero, modifierFlags: [], timestamp: 0,
            windowNumber: window.windowNumber, context: nil, characters: chars, charactersIgnoringModifiers: chars,
            isARepeat: false, keyCode: code))
        try #require(app.key(event))
    }
    func checkPaint(_ row: Int, _ body: NSColor, _ rule: NSColor, dashX: Int? = nil) throws {
        let rect = table.rect(ofRow: row)
        // Draw reference swatches in bitmap coordinates before applying the row transform.
        let image = try #require(NSBitmapImageRep(bitmapDataPlanes: nil, pixelsWide: 275, pixelsHigh: 28,
            bitsPerSample: 8, samplesPerPixel: 4, hasAlpha: true, isPlanar: false, colorSpaceName: .deviceRGB,
            bytesPerRow: 0, bitsPerPixel: 0))
        let graphics = try #require(NSGraphicsContext(bitmapImageRep: image))
        let ctx = graphics.cgContext
        NSGraphicsContext.saveGraphicsState()
        defer { NSGraphicsContext.restoreGraphicsState() }
        NSGraphicsContext.current = NSGraphicsContext(cgContext: ctx, flipped: true)
        ctx.clear(CGRect(x: 0, y: 0, width: 275, height: 28))
        body.setFill()
        NSRect(x: 272, y: 0, width: 1, height: 28).fill()
        rule.setFill()
        NSRect(x: 273, y: 0, width: 1, height: 28).fill()
        t.good.setFill()
        NSRect(x: 274, y: 0, width: 1, height: 28).fill()
        ctx.translateBy(x: 0, y: rect.maxY)
        ctx.scaleBy(x: 1, y: -1)
        table.drawRow(row, clipRect: rect)
        let fill = try #require(image.colorAt(x: 272, y: 14))
        let ink = try #require(image.colorAt(x: 273, y: 14))
        #expect(image.colorAt(x: 6, y: 14) == fill, "row \(row) fill")
        #expect(image.colorAt(x: 0, y: 0) == ink && image.colorAt(x: 271, y: 27) == ink, "row \(row) rules")
        if let dashX {
            let good = try #require(image.colorAt(x: 274, y: 14))
            for x in (dashX - 1)...(dashX + 8) {
                let expected = (dashX..<(dashX + 8)).contains(x) ? good : fill
                #expect(image.colorAt(x: x, y: 12) == fill && image.colorAt(x: x, y: 15) == fill)
                #expect(image.colorAt(x: x, y: 13) == expected && image.colorAt(x: x, y: 14) == expected)
                #expect(image.colorAt(x: x, y: 20) == fill)
            }
            let title = (dashX + 16)..<(dashX + 38)
            #expect(title.contains { x in (4..<24).contains { y in image.colorAt(x: x, y: y) != fill } }, "row \(row) title")
        }
    }

    try checkPaint(0, .clear, .clear, dashX: 14)
    table.scrollRowToVisible(p + 2)
    try click(p + 2)
    try #require(store.selectedSessionID == "p" && app.inspectedScope == RawUTF8(nfd))
    try checkPaint(p, .clear, .clear)
    try checkPaint(p + 1, .clear, .clear, dashX: 26)
    try checkPaint(p + 2, t.paper, t.ink, dashX: 26)
    try click(p)
    #expect(app.inspectedScope == nil)
    try checkPaint(p, t.paper, t.ink)
    try checkPaint(p + 2, .clear, .clear, dashX: 26)

    app.selectSession("q")
    app.run(.jump)
    try #require(store.selectedSessionID == "p" && app.returnOrigin == .session("q"))
    table.scrollRowToVisible(p + 2)
    try click(p + 2)
    #expect(app.inspectedScope == RawUTF8(nfd) && app.returnOrigin == .session("q"))
    parent.activeScopes.removeLast()
    store.receive(.sessionUpsert(parent))
    #expect(app.inspectedScope == RawUTF8(nfd))
    try checkPaint(p, t.paper, t.ink)
    try checkPaint(p + 1, .clear, .clear, dashX: 26)
    try click(p)
    #expect(app.inspectedScope == nil)

    // Filtering hides the inspected row. The cursor and selection now share its parent.
    app.inspectScope(nfc)
    app.run(.finder)
    sessions.finder.stringValue = "p"
    app.controlTextDidChange(Notification(name: NSControl.textDidChangeNotification, object: sessions.finder))
    try #require(table.numberOfRows == 1 && app.listedIDs == ["p"])
    try checkPaint(0, t.paper, t.ink)
    try key(125, "\u{f701}")
    try #require(app.highlightedID == "p" && app.inspectedScope == RawUTF8(nfc))
    try checkPaint(0, t.tint2Side, t.ink)
    try click(0)
    try #require(app.finderQuery == nil && app.inspectedScope == nil && store.selectedSessionID == "p")
    #expect(table.visibleRect.contains(table.rect(ofRow: p)))

    app.run(.finder)
    try key(125, "\u{f701}")
    try #require(app.highlightedID == "q" && !table.visibleRect.intersects(table.rect(ofRow: p)))
    try key(53, "\u{1b}")
    #expect(app.finderQuery == nil && table.visibleRect.contains(table.rect(ofRow: p)))

    // The transcript can open an absent scope before its session upsert arrives.
    app.inspectScope(nfd)
    try #require(app.inspectedScope == RawUTF8(nfd))
    try checkPaint(p, t.paper, t.ink)
    table.scrollRowToVisible(0)
    app.render()
    try #require(!table.visibleRect.intersects(table.rect(ofRow: p)))
    parent.activeScopes.append(.with { $0.scopeID = nfd })
    measure("sidebar scope upsert", window) { store.receive(.sessionUpsert(parent)) }
    #expect(table.visibleRect.contains(table.rect(ofRow: p + 2)))
    try checkPaint(p + 2, t.paper, t.ink, dashX: 26)

    parent.parentID = q.sessionID
    store.receive(.sessionUpsert(parent))
    let dash = try #require(window.manifest.view.visibleViews.first { $0.frame == NSRect(x: 168, y: 12, width: 8, height: 2) })
    #expect(dash.superview?.frame.height == 26 && dash.layer?.backgroundColor == t.good.cgColor)
}

@Test @MainActor func usageFooterInspection() throws {
    _ = NSApplication.shared
    let app = AppController(draftsDirectory: URL.temporaryDirectory.appending(path: UUID().uuidString), windowActive: { _ in true }, pointerState: { w in
        let point = w.root.convert(NSPoint(x: 55, y: w.root.bounds.maxY - 100), to: nil)
        return FooterHover(windowPoint: point, optionHeld: true)
    })
    let window = app.mainWindow, sessions = window.sessions, ledger = window.ledgerOverlay
    let footer = sessions.footer, scroll = footer.accountScroll, rows = footer.rows
    let hubURL = URL(fileURLWithPath: "/")
    let store = app.attachTestStore(SkidClient(baseURL: hubURL), hubURL: hubURL)
    defer { app.disconnect(); window.close() }
    let notification = Notification(name: NSWindow.didBecomeKeyNotification, object: window)
    #expect(footer.isHidden && !window.windowRenderable)
    app.newDraft.manifest.hostID = "host"
    app.newDraft.manifest.profileKey = "p"
    let now = Int64(Date().timeIntervalSince1970 * 1000)
    func account(_ provider: Skid_V1_Provider, _ key: String, _ label: String) -> Skid_V1_UsageAccount {
        .with {
            $0.provider = provider
            $0.profileKey = key
            $0.label = label
            $0.reading.readAtUnixMs = now
            $0.reading.week.usedMilliPercent = 35_000
            $0.reading.week.resetsAtUnixMs = now + 86_400_000
        }
    }
    let personal = account(.codex, "p", "personal")
    var f2 = account(.claude, "a", "work 2")
    f2.reading.readAtUnixMs = now - 60_000
    f2.reading.week.usedMilliPercent = 64_000
    f2.reading.week.resetsAtUnixMs = now + 235_800_000
    f2.reading.fable.usedMilliPercent = 100_000
    f2.reading.fiveHour.usedMilliPercent = 38_000
    f2.reading.fiveHour.resetsAtUnixMs = now + 6_600_000
    let accounts = [personal, account(.claude, "b", "work 10"), f2]
        + (1...4).map { account(.agy, "a\($0)", "extra \($0)") }
    store.receive(.snapshot(.with { snap in
        snap.usage.accounts = accounts
        snap.hosts = [.with {
            $0.hostID = "host"
            $0.online = true
            $0.profiles = [.with { $0.key = "p"; $0.provider = .codex; $0.label = "local name" },
                           .with { $0.key = "b"; $0.provider = .claude; $0.unavailableReason = "signed out" },
                           .with { $0.key = "a"; $0.provider = .claude }]
        }]
    }))
    app.render()
    let list = try #require(sessions.view.subviews.first { view in
        view.subviews.contains { ($0 as? NSScrollView)?.documentView is NSTableView }
    })
    #expect(!window.windowRenderable && sessions.tickTimer == nil)
    #expect(list.frame.height > 0 && list.frame.height == footer.frame.minY)
    window.alphaValue = 0
    window.orderBack(nil)
    app.windowDidBecomeKey(notification)
    #expect(footer.frame.height == 114 && scroll.frame.height == 102 && rows.frame.height == 119)
    #expect(scroll.documentVisibleRect.maxY == 102)
    #expect(footer.snapshot.rows.prefix(3).map(\.label) == ["work 2", "work 10", "personal"])
    #expect(rows.selectedAccount == UsageAccountID(.codex, "p"))
    let name = NSAttributedString(string: "personal", attributes: [.font: TypeStyle(12, 17, 550).font])
    #expect(CTLineGetTypographicBounds(CTLineCreateWithAttributedString(name), nil, nil, nil) <= UsageRowsView.nameSlotWidth)
    #expect(29 + UsageRowsView.nameSlotWidth <= 78)
    #expect(!footer.acceptsFirstResponder && sessions.tickTimer?.isValid == true)
    let children = try #require(rows.accessibilityChildren() as? [NSAccessibilityElement])
    try #require(children.count == 7)
    #expect(children[2].accessibilityLabel() == "codex personal")
    #expect(children[2].accessibilityValue() as? String == footer.snapshot.rows[2].ledger.spokenSummary)
    func checkFrames() {
        for (i, element) in children.enumerated() {
            let visual = NSRect(x: 0, y: CGFloat(17 * i), width: rows.bounds.width, height: 17)
            #expect(element.accessibilityFrame() == window.convertToScreen(rows.convert(visual, to: nil)), "row \(i)")
        }
    }
    checkFrames()

    let menu = app.manifestMenu(.profile, store)
    #expect(menu.items.map(\.title) == ["work 2", "work 10 · signed out", "personal"])
    #expect(!menu.items[1].isEnabled && menu.items.allSatisfy { $0.image?.isTemplate == true && $0.image?.size == NSSize(width: 14, height: 14) })
    let field = try #require(window.manifest.reveal(.profile))
    let mark = try #require(field.visibleViews.compactMap { $0 as? NSImageView }.first)
    let text = try #require(field.visibleViews.compactMap { $0 as? NSTextField }.first { $0.stringValue == "personal" })
    #expect(mark.frame == NSRect(x: 6, y: 6, width: 14, height: 14) && mark.image?.isTemplate == true)
    #expect(text.frame.minX == 25 && text.frame.maxX == 157 && text.lineBreakMode == .byTruncatingTail)
    #expect(field.labels == ["personal"])
    app.newDraft.manifest.profileKey = "b"
    app.render()
    let disabled = try #require(window.manifest.reveal(.profile))
    let labels = disabled.visibleViews.compactMap { $0 as? NSTextField }
    #expect(labels.map(\.stringValue) == ["work 10", "signed out"])
    #expect(labels[0].frame.minX == 25 && labels[0].frame.maxX + 6 == labels[1].frame.minX)
    #expect(footer.snapshot.rows[1].barArea != .empty)

    func move(_ point: NSPoint) throws {
        let event = try #require(NSEvent.mouseEvent(with: .mouseMoved, location: point, modifierFlags: [], timestamp: 0,
            windowNumber: window.windowNumber, context: nil, eventNumber: 1, clickCount: 0, pressure: 0))
        footer.mouseMoved(with: event)
    }
    func option(_ held: Bool) throws {
        let event = try #require(NSEvent.keyEvent(with: .flagsChanged, location: .zero, modifierFlags: held ? .option : [],
            timestamp: 0, windowNumber: window.windowNumber, context: nil, characters: "", charactersIgnoringModifiers: "",
            isARepeat: false, keyCode: 58))
        window.sendEvent(event)
    }
    let inside = rows.convert(NSPoint(x: 55, y: 8), to: nil)
    let outside = sessions.view.convert(NSPoint(x: 55, y: 50), to: nil)
    try move(outside)
    try option(true)
    #expect(footer.hover == nil && ledger.isHidden)
    try option(false)
    try move(inside)
    #expect(footer.ledgerMode == .single(0) && !ledger.isHidden)
    #expect(ledger.frame.maxX == 636 && ledger.frame.height == 31)
    let center = NSPoint(x: ledger.frame.midX, y: ledger.frame.midY)
    #expect(ledger.frame.contains(center) && ledger.hitTest(center) == nil)
    let bitmap = try #require(window.root.bitmapImageRepForCachingDisplay(in: window.root.bounds))
    let duration = try ContinuousClock().measure {
        try option(true)
        window.root.layoutSubtreeIfNeeded()
        window.root.cacheDisplay(in: window.root.bounds, to: bitmap)
    }
    print("usage ledger local paint \(duration)")
    #expect(duration < .milliseconds(400))
    #expect(footer.ledgerMode == .all(hovered: 0) && ledger.frame.height == 128)
    #expect(ledger.frame.maxY == window.root.bounds.maxY)
    let scale = window.backingScaleFactor
    func pixel(_ x: CGFloat, _ y: CGFloat) -> NSColor {
        bitmap.colorAt(x: Int(x * scale), y: Int(y * scale))!
    }
    let ink = pixel(10, footer.convert(footer.bounds, to: window.root).minY)
    guard case .weekly(_, let marker?, .spent) = footer.snapshot.rows[0].barArea else {
        Issue.record("missing f2 marker and spent fable")
        return
    }
    let width = markerWidth(scale: scale), left = snapLeftEdge(90 + marker - width / 2, scale: scale)
    let line = rows.convert(NSPoint(x: left, y: 13.5), to: window.root)
    let ground = pixel(10, line.y)
    #expect(ink != ground)
    #expect(pixel(line.x + width / 2, line.y) == ink)
    #expect(pixel(line.x - 0.5, line.y) == ground)
    let spent = pixel(line.x - 3, line.y).usingColorSpace(.sRGB)!
    #expect(spent.redComponent > spent.greenComponent)
    try option(false)

    // Programmatic NSClipView scrolling clamps elastic offsets and rounds to a device pixel.
    // Shift the document bounds to keep the precise offset through cacheDisplay.
    let clip = scroll.contentView
    func offset(_ y: CGFloat) {
        rows.bounds.origin.y = y
        scroll.reflectScrolledClipView(clip)
        #expect(abs(rows.convert(clip.bounds, from: clip).minY - y) < 0.0001)
    }
    let legalBottom = rows.bounds.height - clip.bounds.height
    for y in [-10, legalBottom + 10] {
        offset(y)
        let point = NSPoint(x: 55, y: y < 0 ? clip.bounds.minY + 3 : clip.bounds.maxY - 3)
        try move(clip.convert(point, to: nil))
        #expect(footer.hover != nil && footer.hoveredRow == nil && ledger.isHidden)
    }
    offset(30.0 / 7.0)
    try move(rows.convert(NSPoint(x: 55, y: 5 * 17 + 8), to: nil))
    try #require(footer.ledgerMode == .single(5))
    let seam = ledger.frame.minY + 14
    let backdrop = Panel(frame: NSRect(x: 272, y: seam - 4, width: 380, height: 8))
    window.root.addSubview(backdrop, positioned: .below, relativeTo: ledger)
    func seamPixels(_ color: NSColor) -> [NSColor] {
        backdrop.paint(color)
        window.root.cacheDisplay(in: window.root.bounds, to: bitmap)
        #expect(pixel(272 - ledger.t.bw, ledger.frame.minY + 4) == ink)
        #expect(pixel(273, ledger.frame.minY + 4) != ink)
        return stride(from: 272, to: 636, by: 1 / scale).map { pixel($0, seam) }
    }
    let dark = seamPixels(.black), control = pixel(640, seam)
    let light = seamPixels(.white)
    #expect(pixel(640, seam) != control)
    #expect(dark.elementsEqual(light))
    backdrop.removeFromSuperview()
    func headBand() throws -> Data {
        let header = NSRect(x: ledger.t.bw, y: 0, width: 364, height: 14)
        let image = try #require(ledger.bitmapImageRepForCachingDisplay(in: header))
        ledger.cacheDisplay(in: header, to: image)
        #expect(rows.bounds.minY == 30.0 / 7.0 && footer.ledgerMode == .single(5))
        return Data(bytes: image.bitmapData!, count: image.bytesPerPlane)
    }
    // A different row 4 must leave every pixel in row 5's heading unchanged.
    let header = try headBand()
    var changed = accounts
    changed[4].reading.week.usedMilliPercent = 100_000
    store.receive(.usageReplaced(.with { $0.accounts = changed }))
    try #require(footer.snapshot.rows[4].ledger.pace.text == "out")
    let after = try headBand()
    #expect(after == header)
    offset(0)
    try move(inside)
    scroll.contentView.scroll(to: NSPoint(x: 0, y: 4))
    scroll.reflectScrolledClipView(scroll.contentView)
    #expect(footer.ledgerMode == .single(0) && ledger.frame.height == 27)
    scroll.contentView.scroll(to: NSPoint(x: 0, y: 17))
    scroll.reflectScrolledClipView(scroll.contentView)
    #expect(footer.ledgerMode == .single(1))
    checkFrames()
    let origin = window.frame.origin
    window.setFrameOrigin(NSPoint(x: origin.x + 20, y: origin.y - 20))
    #expect(window.frame.origin != origin)
    checkFrames()
    app.render()
    #expect(rows === footer.rows && scroll.contentView.bounds.minY == 17)
    #expect((rows.accessibilityChildren() as? [NSAccessibilityElement])?[2] === children[2])
    app.windowDidResignKey(notification)
    #expect(ledger.isHidden && footer.hover == nil)
    app.menuEnded()
    #expect(ledger.isHidden && footer.hover == nil)
    app.windowDidBecomeKey(notification)
    #expect(footer.ledgerMode == .all(hovered: 1))
    app.menuBegan()
    #expect(ledger.isHidden && footer.hover == nil)
    app.menuEnded()
    #expect(footer.ledgerMode == .all(hovered: 1))
    store.receive(.usageReplaced(.with { $0.accounts = [personal] }))
    #expect(footer.frame.height == 29 && footer.hover == nil && ledger.isHidden)
    app.menuEnded()
    try option(true)
    #expect(ledger.isHidden)
    try move(footer.convert(NSPoint(x: 40, y: 2), to: nil))
    try option(true)
    #expect(footer.ledgerMode == .all(hovered: nil))
    let timer = try #require(sessions.tickTimer)
    app.run(.left)
    #expect(!timer.isValid && sessions.tickTimer == nil && footer.hover == nil && ledger.isHidden)
    app.run(.left)
    let beforeMini = try #require(sessions.tickTimer)
    try #require(window.isVisible && beforeMini.isValid)
    app.windowDidMiniaturize(notification)
    #expect(!beforeMini.isValid && sessions.tickTimer == nil)
    app.windowDidDeminiaturize(notification)
    let beforeHide = try #require(sessions.tickTimer)
    app.applicationDidHide(notification)
    #expect(!beforeHide.isValid && sessions.tickTimer == nil)
    app.applicationDidUnhide(notification)
    let beforeClose = try #require(sessions.tickTimer)
    try #require(window.isVisible && beforeClose.isValid)
    app.windowWillClose(notification)
    #expect(!beforeClose.isValid && sessions.tickTimer == nil && ledger.isHidden)
    app.windowDidBecomeKey(notification)

    store.receive(.hostUpdated(.with { $0.hostID = "host"; $0.online = true }))
    store.receive(.hostUpdated(.with {
        $0.hostID = "replica"
        $0.online = true
        $0.profiles = [.with { $0.key = "p"; $0.provider = .codex; $0.label = "personal" }]
    }))
    store.receive(.sessionUpsert(.with {
        $0.sessionID = "archive"
        $0.hostID = "host"
        $0.provider = .codex
        $0.profileKey = "p"
        $0.phase = .ended
    }))
    app.selectSession("archive")
    try #require(app.selectedSession?.profileKey == "p" && app.activeProfile == nil)
    let historical = try #require(window.manifest.reveal(.profile))
    #expect(historical.labels == ["personal"])
    let historicalMark = try #require(historical.visibleViews.compactMap { $0 as? NSImageView }.first)
    #expect(historicalMark.image?.isTemplate == true && historicalMark.frame == mark.frame)
    #expect(historicalMark.image?.tiffRepresentation == mark.image?.tiffRepresentation)
    app.selectSession(nil)

    store.receive(.usageReplaced(.init()))
    #expect(sessions.tickTimer == nil && footer.isHidden)
    store.receive(.hostUpdated(.with { $0.hostID = "host"; $0.online = false }))
    #expect(!footer.isHidden && footer.frame.height == 38 && sessions.tickTimer == nil)
}

// Hold only the HTTP boundary. The controller, editor, Connect client and store run together.
private final class DockRPC: URLProtocol {
    struct Held: @unchecked Sendable { let call: DockRPC }
    static let calls = AsyncStream.makeStream(of: Held.self)

    override class func canInit(with request: URLRequest) -> Bool { true }
    override class func canonicalRequest(for request: URLRequest) -> URLRequest { request }
    override func startLoading() {
        switch request.url?.lastPathComponent {
        case "GetEvents", "GetDiff": reply(Data())
        default: Self.calls.continuation.yield(Held(call: self))
        }
    }
    override func stopLoading() {}

    var body: Data {
        if let data = request.httpBody { return data }
        guard let stream = request.httpBodyStream else { return Data() }
        stream.open()
        defer { stream.close() }
        var data = Data(), bytes = [UInt8](repeating: 0, count: 4096)
        while case let count = stream.read(&bytes, maxLength: 4096), count > 0 {
            data.append(contentsOf: bytes.prefix(count))
        }
        return data
    }

    func reply(_ data: Data, status: Int = 200) {
        let response = HTTPURLResponse(url: request.url!, statusCode: status, httpVersion: nil,
                                       headerFields: ["Content-Type": "application/proto"])!
        client!.urlProtocol(self, didReceive: response, cacheStoragePolicy: .notAllowed)
        client!.urlProtocol(self, didLoad: data)
        client!.urlProtocolDidFinishLoading(self)
    }

    func refuse(_ code: Skid_V1_RefusalCode) throws {
        let detail = try Skid_V1_RefusalDetail.with { $0.code = code; $0.message = "refused" }.serializedData().base64EncodedString()
        reply(Data(#"{"code":"error","details":[{"type":"skid.v1.RefusalDetail","value":"\#(detail)"}]}"#.utf8), status: 400)
    }
}

@Suite(.serialized, .timeLimit(.minutes(1))) @MainActor final class DockInputTests {
    let app: AppController
    let store: SkidStore
    let host: Skid_V1_HostInfo
    var dock: ComposerDockViewController { app.mainWindow.dock }
    var editor: PasteDropTextView { dock.editor }
    var s = Skid_V1_Session.with {
        $0.sessionID = "s"; $0.phase = .idle; $0.hostID = "host"; $0.provider = .claude; $0.profileKey = "p"
        $0.model = "m"; $0.effort = "low"; $0.nativeID = "native"
    }

    init() async {
        _ = NSApplication.shared
        app = AppController(draftsDirectory: URL.temporaryDirectory.appending(path: UUID().uuidString), windowActive: { _ in true })
        let config = URLSessionConfiguration.ephemeral
        config.protocolClasses = [DockRPC.self]
        let hubURL = URL(string: "https://dock.test")!
        let client = SkidClient(baseURL: hubURL, configuration: config, openingTimeout: .seconds(1))
        store = app.attachTestStore(client, hubURL: hubURL)
        app.windowDidBecomeKey(Notification(name: NSWindow.didBecomeKeyNotification, object: app.mainWindow))
        let model = Skid_V1_ModelInfo.with { $0.id = "m"; $0.efforts = ["low", "high"]; $0.defaultEffort = "high" }
        host = .with {
            $0.hostID = "host"; $0.online = true
            $0.profiles = [.with { $0.key = "p"; $0.provider = .claude; $0.models = [model] }]
        }
        store.receive(.snapshot(.with { $0.hosts = [host]; $0.sessions = [s] }))
        app.selectSession("s")
        await store.waitForInitialSync(forVisit: store.visitID)
    }

    isolated deinit { app.disconnect(); app.mainWindow.close() }

    private func next(_ method: String) async throws -> DockRPC {
        var calls = DockRPC.calls.stream.makeAsyncIterator()
        let value = await calls.next(isolation: MainActor.shared)
        let call = try #require(value?.call)
        try #require(call.request.url?.lastPathComponent == method)
        return call
    }
    private func fullSnapshot() async throws -> DockRPC {
        let rpc = try await next("GetSnapshot")
        let query = try Skid_V1_GetSnapshotRequest(serializedBytes: rpc.body)
        #expect(query.includeEnded && query.endedLimit == UInt32.max)
        return rpc
    }

    func wait(_ condition: () -> Bool, at location: SourceLocation = #_sourceLocation) async throws {
        let deadline = ContinuousClock.now + .seconds(3)
        while !condition() {
            try #require(ContinuousClock.now < deadline, sourceLocation: location)
            await Task.yield()
        }
    }
    func buttons() -> [Press] { dock.view.visibleViews.compactMap { $0 as? Press } }

    private func submit(_ text: String, option: Bool = false, preview: String? = nil) async throws -> (DockRPC, Skid_V1_SendMessageRequest) {
        app.activeBuffer.edit(text: text)
        app.render()
        let command = option ? #selector(NSResponder.insertNewlineIgnoringFieldEditor(_:)) : #selector(NSResponder.insertNewline(_:))
        let elapsed = ContinuousClock().measure {
            _ = editor.textView(editor, doCommandBy: command)
            dock.view.layoutSubtreeIfNeeded()
            let bitmap = dock.view.bitmapImageRepForCachingDisplay(in: dock.view.bounds)!
            dock.view.cacheDisplay(in: dock.view.bounds, to: bitmap)
        }
        try #require(editor.string.isEmpty && editor.isEditable && dock.view.labels.contains(preview ?? text))
        #expect(dock.view.labels.contains("sending…") && !dock.view.labels.contains("uncertain · may have arrived"))
        let id = try #require(app.draftStore.outbox.first { $0.value.draft.buffer.text == text }?.key)
        print("optimistic dock paint \(elapsed)")
        #expect(elapsed < .milliseconds(16))
        #expect(UUID(uuidString: id)?.uuidString.lowercased() == id)
        let rpc = try await next("SendMessage")
        let request = try Skid_V1_SendMessageRequest(serializedBytes: rpc.body)
        #expect(request.inputID == id && request.text == text)
        return (rpc, request)
    }

    @Test func solidInterjectionAcrossSettlement() throws {
        let page = app.mainWindow.transcript
        func event(_ n: Seq, _ payload: Skid_V1_SessionEvent.OneOf_Payload) -> Skid_V1_SessionEvent {
            .with { $0.seq = n + 1; $0.sessionID = "s"; $0.turnID = "t"; $0.tsUnixMs = n * 1000; $0.payload = payload }
        }
        let thought = event(2, .message(.with { $0.role = .thought; $0.text = "~~~swift\n" + String(repeating: "let x = 1\n", count: 46) + "~~~" }))
        let prompt = event(1, .message(.with { $0.role = .user; $0.text = "first"; $0.inputID = "first" }))
        let steer = event(3, .message(.with { $0.role = .user; $0.text = "interject"; $0.inputID = "steer" }))
        store.mergeSelectedEvents([event(0, .turnLifecycle(.with { $0.started = true })), prompt, thought, steer])
        app.render()
        let text = page.textView, oldOrigin = page.origin
        let interjection = try #require(page.item(.text(steer.seq, 0)))
        let code = try #require(page.item(.text(thought.seq, 0)))
        let font = try #require(page.storage.attribute(.font, at: code.range.location, effectiveRange: nil) as? NSFont)
        #expect(font.isFixedPitch && (font.fontDescriptor.symbolicTraits.contains(.italic) || CTFontGetMatrix(font).c != 0))
        try #require(interjection.fragment.box == .user && interjection.fragment.isWorking && page.penRect != nil)
        #expect(page.storage.attribute(.foregroundColor, at: interjection.range.location, effectiveRange: nil) as? NSColor == text.t.ink)
        let bracket = try #require(page.brackets.last)
        try #require(!bracket.settled)
        // The transient pen band disappears. The settled bracket ends at the interjection.
        let line = page.rect(interjection.range)
        let tick = NSRect(x: oldOrigin.x + 2, y: line.maxY - 5, width: 3, height: 1)
        let fill = NSRect(x: oldOrigin.x + 106, y: line.minY - 5, width: 8, height: 2)
        let solid = page.pixels(fill)
        #expect(solid != page.pixels(fill.offsetBy(dx: -80, dy: 0)))
        let liveTick = page.pixels(tick)
        text.needsDisplay = false
        store.mergeSelectedEvents([event(4, .turnLifecycle(.init()))])
        app.render()
        let settled = try #require(page.item(interjection.fragment.id))
        #expect(page.origin == oldOrigin && text.needsDisplay && page.penRect == nil)
        #expect(page.brackets.last?.settled == true && page.pixels(tick) != liveTick)
        #expect(settled.fragment.box == .user && settled.fragment.isWorking && page.pixels(fill) == solid)
        #expect(page.storage.attribute(.foregroundColor, at: settled.range.location, effectiveRange: nil) as? NSColor == text.t.ink)
    }

    @Test func jarvisSessionHasNoComposerOrRecoveryChips() {
        app.activeBuffer.edit(text: "draft")
        s.clientLaunchKey = "jarvis"
        s.pendingInputs = [.with { $0.inputID = "i"; $0.state = .dispatched; $0.preview = "managed" }]
        store.receive(.sessionUpsert(s))
        #expect(!s.canCompose && !s.canSendMessage && !app.canCompose && !editor.isEditable)
        #expect(app.activeBuffer.isReady && !app.canSendNow && !app.canSend(queue: true))
        #expect(!dock.view.labels.contains("managed") && !dock.view.labels.contains("closing…"))
        #expect(!buttons().contains { $0.glyph == .send || $0.glyph == .plus })
    }

    @Test func targetCoherenceAndStartingCancellation() async throws {
        app.activeBuffer.edit(text: "draft")
        s.incarnation = 42
        for (phase, target, send, queue, stop) in [
            (Skid_V1_SessionPhase.starting, "", false, false, true), (.starting, "t", false, false, true),
            (.idle, "t", false, true, true), (.working, "", false, true, false),
            (.working, "t", true, true, true), (.awaitingInteraction, "t", false, true, true),
            (.closing, "t", false, false, false), (.ended, "", true, false, false), (.idle, "", true, true, false),
        ] {
            s.phase = phase
            s.activeTurnID = target
            store.receive(.sessionUpsert(s))
            #expect(app.canSendNow == send && app.canSend(queue: true) == queue)
            #expect(app.canRunCommand(.stop) == stop && buttons().contains { $0.glyph == .stop } == stop)
            #expect(app.canEditSettings == s.canSendMessage)
            if phase == .starting {
                #expect(editor.textView(editor, doCommandBy: #selector(NSResponder.insertNewlineIgnoringFieldEditor(_:))))
                #expect(app.activeBuffer.text == "draft")
                app.run(.stop)
                let stop = try await next("CancelTurn")
                let request = try Skid_V1_CancelTurnRequest(serializedBytes: stop.body)
                #expect(request.hasStartingIncarnation && request.startingIncarnation == 42 && request.turnID.isEmpty)
                stop.reply(Data())
            } else if phase == .working && stop {
                app.cancelTurn()
                let stop = try await next("CancelTurn")
                let request = try Skid_V1_CancelTurnRequest(serializedBytes: stop.body)
                #expect(!request.hasStartingIncarnation && request.turnID == "t")
                stop.reply(Data())
            }
        }
    }

    @Test func steeringAndStagedRefusalRecovery() async throws {
        let (idle, first) = try await submit("first")
        #expect(first.dispatch == .steerTurnID("") && !first.hasEffort)
        idle.reply(try Skid_V1_SendMessageResponse.with { $0.state = .dispatched }.serializedData())
        try await wait { app.draftStore.outbox[first.inputID] == nil }
        s.pendingInputs = [.with { $0.inputID = first.inputID; $0.state = .dispatched; $0.preview = "first" }]
        store.receive(.sessionUpsert(s))
        #expect(dock.view.labels.contains("sending…"))
        store.receive(.event(.with { $0.sessionID = "s"; $0.seq = 1; $0.message.role = .user; $0.message.inputID = first.inputID }))
        s.pendingInputs = []
        store.receive(.sessionUpsert(s))
        #expect(!dock.view.labels.contains("sending…"))
        s.phase = .working
        s.activeTurnID = "t"
        s.pendingInteractions = [.with {
            $0.sessionID = "s"; $0.providerRequestID = "nonblocking"
            $0.question.items = [.with { $0.id = "q"; $0.prompt = "what?" }]
        }]
        store.receive(.sessionUpsert(s))
        #expect(dock.view.labels.contains("interject · ⌥↩ queues"))
        let (steer, interjection) = try await submit("interjection")
        #expect(interjection.dispatch == .steerTurnID("t") && interjection.model.isEmpty && !interjection.hasEffort)
        steer.reply(try Skid_V1_SendMessageResponse.with { $0.state = .dispatched }.serializedData())
        try await wait { app.draftStore.outbox[interjection.inputID] == nil }
        s.pendingInputs = [.with { $0.inputID = interjection.inputID; $0.state = .dispatched; $0.preview = "interjection" }]
        store.receive(.sessionUpsert(s))
        #expect(dock.view.labels.contains("interjecting…"))
        s.pendingInputs = []
        store.receive(.sessionUpsert(s))
        store.receive(.event(.with {
            $0.seq = 2; $0.sessionID = "s"; $0.turnID = "t"; $0.message.role = .user; $0.message.inputID = interjection.inputID
        }))
        let model = host.profiles[0].models[0]
        app.pickEffort("low")
        #expect(app.staged?.hasEffortChange == true && app.staged?.overrides.model == "")
        app.pickModel(model)
        #expect(app.staged?.overrides.model == "m" && app.staged?.overrides.effort == "low")
        app.pickModel(.with { $0.id = "bare" })
        #expect(app.staged?.overrides.effort == nil)
        app.pickEffort("")
        app.pickModel(model)
        app.render()
        #expect(dock.view.labels.contains("queues with staged settings · ↩"))
        #expect(dock.view.labels.contains { $0.contains("clear effort override") })
        let (queued, staged) = try await submit("staged")
        #expect(staged.dispatch == .queue(.init()) && staged.model == "m" && staged.hasEffort && staged.effort == "")
        app.activeBuffer.edit(text: "next draft")
        try queued.refuse(.limitExceeded)
        try await wait { app.draftStore.outbox[staged.inputID]?.localError == "refused" }
        app.editLocal(staged.inputID)
        #expect(app.activeBuffer.text == "next draft" && app.statusNotice == .error("clear composer to restore"))
        app.activeBuffer.edit(text: "")
        app.editLocal(staged.inputID)
        #expect(app.activeBuffer.text == "staged" && app.staged?.overrides.effort == "" && app.staged?.overrides.model == "m")
        let (retry, restored) = try await submit("retry")
        #expect(restored.dispatch == .queue(.init()) && restored.model == "m" && restored.hasEffort && restored.effort == "")
        try retry.refuse(.invalidArgument)
        try await wait { app.activeBuffer.text == "retry" }
        #expect(app.draftStore.outbox[restored.inputID] == nil && app.staged?.overrides.effort == "")
    }

    @Test func providerRefusalAfterAdmissionCanBeDismissed() async throws {
        let (send, input) = try await submit("sent", option: true)
        send.reply(try Skid_V1_SendMessageResponse.with { $0.state = .queued }.serializedData())
        try await wait { app.draftStore.outbox[input.inputID] == nil }
        s.pendingInputs = [.with { $0.inputID = input.inputID; $0.state = .refused; $0.preview = "sent" }]
        store.receive(.sessionUpsert(s))
        #expect(dock.view.labels.contains("not sent"))
        let discard = try #require(buttons().first { $0.toolTip == "discard" && $0.glyph == .cross })
        discard.run(discard)
        let dismiss = try await next("DismissInput")
        #expect(try Skid_V1_DismissInputRequest(serializedBytes: dismiss.body).inputID == input.inputID)
        dismiss.reply(Data())
        s.pendingInputs = []
        store.receive(.sessionUpsert(s))
        #expect(!dock.view.labels.contains("not sent") && app.activeBuffer.text.isEmpty && app.draftStore.outbox.isEmpty)
    }

    @Test func optionReturnQueuesWhileCommandReturnAnswers() async throws {
        s.phase = .awaitingInteraction
        s.activeTurnID = "t"
        s.pendingInteractions = [.with {
            $0.sessionID = "s"; $0.providerRequestID = "question"; $0.isBlocking = true
            $0.question.items = [.with { $0.id = "q"; $0.prompt = "what?" }]
        }]
        store.receive(.sessionUpsert(s))
        #expect(dock.view.labels.contains("⌥↩ queues behind this ask"))
        let (option, pending) = try await submit("behind ask", option: true)
        #expect(pending.dispatch == .queue(.init()))
        option.reply(try Skid_V1_SendMessageResponse.with { $0.state = .queued }.serializedData())
        try await wait { app.draftStore.outbox[pending.inputID] == nil }
        app.editAnswer(0, "yes")
        app.activeBuffer.edit(text: "unsent")
        app.render()
        try #require(app.canRunCommand(.answer))
        app.run(.answer)
        let answer = try await next("AnswerInteraction")
        #expect(try Skid_V1_AnswerInteractionRequest(serializedBytes: answer.body).answer.questionAnswers.answers["q"]?.values == ["yes"])
        answer.reply(Data())
        s.pendingInteractions = [.with { $0.sessionID = "s"; $0.providerRequestID = "plan"; $0.planExit.planMarkdown = "plan" }]
        store.receive(.sessionUpsert(s))
        try #require(app.canRunCommand(.answer))
        app.run(.answer)
        let approve = try await next("AnswerInteraction")
        #expect(try Skid_V1_AnswerInteractionRequest(serializedBytes: approve.body).answer.approvePlan)
        approve.reply(Data())
        #expect(app.activeBuffer.text == "unsent")
    }

    @Test func racingWithdrawalsAndParkedWake() async throws {
        s.phase = .ended
        app.activeBuffer.edit(text: "unsent")
        s.pendingInputs = ["a", "b", "c"].map { id in .with { $0.inputID = id; $0.preview = id; $0.state = .queued } }
        store.receive(.sessionUpsert(s))
        #expect(!app.canSendNow && dock.view.labels.contains("next"))
        app.editInput(s.pendingInputs[1])
        #expect(app.statusNotice == .error("clear composer to edit queued message"))
        app.sessionDrafts["s"] = nil
        let body = try #require(buttons().first { $0.toolTip == "a" })
        body.run(body)
        let a = try await next("WithdrawInput")
        app.editInput(s.pendingInputs[1])
        let b = try await next("WithdrawInput")
        #expect(try Skid_V1_WithdrawInputRequest(serializedBytes: a.body).inputID == "a")
        #expect(try Skid_V1_WithdrawInputRequest(serializedBytes: b.body).inputID == "b")
        let file = Skid_V1_AttachmentUpload.with { $0.filename = "note"; $0.data = Data([1, 2]) }
        b.reply(try Skid_V1_WithdrawInputResponse.with { $0.payload.text = "B"; $0.payload.model = "old" }.serializedData())
        try await wait { app.activeBuffer.text == "B" }
        let dismissB = try await next("DismissInput")
        #expect(try Skid_V1_DismissInputRequest(serializedBytes: dismissB.body).inputID == "b")
        dismissB.reply(Data())
        let payload = Skid_V1_InputPayload.with { $0.text = "A"; $0.effort = "high"; $0.attachments = [file] }
        a.reply(try Skid_V1_WithdrawInputResponse.with { $0.payload = payload }.serializedData())
        s.pendingInputs.remove(at: 1)
        s.pendingInputs[0].state = .withdrawn
        store.receive(.sessionUpsert(s))
        try await wait { app.statusNotice == .error("input kept — clear composer to restore") }
        #expect(dock.view.labels.contains("withdrawn · restore"))
        #expect(app.activeBuffer.text == "B" && app.staged?.overrides.model == "old" && app.staged?.overrides.effort == nil)
        app.sessionDrafts["s"] = nil
        app.editInput(s.pendingInputs[0])
        let lookup = try await next("GetInput")
        let query = try Skid_V1_GetInputRequest(serializedBytes: lookup.body)
        #expect(query.inputID == "a" && query.includePayload)
        lookup.reply(try Skid_V1_GetInputResponse.with {
            $0.inputID = "a"; $0.sessionID = "s"; $0.state = .withdrawn; $0.payload = payload
        }.serializedData())
        let dismissA = try await next("DismissInput")
        #expect(try Skid_V1_DismissInputRequest(serializedBytes: dismissA.body).inputID == "a")
        dismissA.reply(Data())
        #expect(app.activeBuffer.text == "A" && app.staged?.overrides.model == "" && app.staged?.overrides.effort == "high")
        guard case .ready(_, file) = app.activeBuffer.attachments.first else { Issue.record(); return }
        s.pendingInputs.removeFirst()
        store.receive(.sessionUpsert(s))
        let drain = try #require(buttons().first { $0.attributedTitle.string == "paused · ▶ send next" })
        drain.run(drain)
        let sendNext = try await next("DrainQueue")
        #expect(try Skid_V1_DrainQueueRequest(serializedBytes: sendNext.body).sessionID == "s")
        sendNext.reply(try Skid_V1_DrainQueueResponse.with { $0.inputID = "c"; $0.state = .queued }.serializedData())
        store.receive(.event(.with { $0.sessionID = "s"; $0.seq = 1; $0.message.role = .user; $0.message.inputID = "c" }))
        s.pendingInputs.removeLast()
        store.receive(.sessionUpsert(s))
        #expect(app.canSendNow && !dock.view.labels.contains("next"))
    }

    @Test func discardAndAnotherClientsWithdrawal() async throws {
        s.pendingInputs = ["discard", "remote"].map { id in .with { $0.inputID = id; $0.preview = id; $0.state = .queued } }
        store.receive(.sessionUpsert(s))
        var offline = host
        offline.online = false
        store.receive(.hostUpdated(offline))
        #expect(buttons().first { $0.attributedTitle.string == "paused · ▶ send next" }?.isEnabled == false)
        store.receive(.hostUpdated(host))
        let discard = try #require(buttons().first { $0.toolTip == "discard" && $0.glyph == .cross })
        discard.run(discard)
        let rpc = try await next("DismissInput")
        #expect(try Skid_V1_DismissInputRequest(serializedBytes: rpc.body).inputID == "discard")
        rpc.reply(Data())
        #expect(store.selectedSession?.pendingInputs.first?.inputID == "discard")
        s.pendingInputs.removeFirst()
        s.pendingInputs[0].state = .withdrawn
        store.receive(.sessionUpsert(s))
        #expect(dock.view.labels.contains("withdrawn · restore") && dock.view.labels.contains("remote"))
        s.pendingInputs = []
        store.receive(.sessionUpsert(s))
        #expect(editor.string.isEmpty && app.draftStore.outbox.isEmpty && !dock.view.labels.contains("remote"))
    }

    @Test(arguments: [false, true]) func inputCustodyOutranksTimeoutInEitherOrder(timeoutFirst: Bool) async throws {
        let (rpc, request) = try await submit("one\n two", option: true, preview: "one two")
        let id = request.inputID
        s.pendingInputs = [.with { $0.inputID = id; $0.state = .queued; $0.preview = "hub preview" }]
        if !timeoutFirst { store.receive(.sessionUpsert(s)) }
        rpc.client!.urlProtocol(rpc, didFailWithError: URLError(.timedOut))
        if timeoutFirst {
            let lookup = try await next("GetInput")
            let query = try Skid_V1_GetInputRequest(serializedBytes: lookup.body)
            #expect(query.sessionID == "s" && query.inputID == id && !query.includePayload)
            #expect(app.draftStore.outbox[id]?.draft.buffer.text == "one\n two")
            #expect(dock.view.labels.contains("uncertain · may have arrived") && !dock.view.labels.contains("sending…"))
            store.receive(.sessionUpsert(s))
            try lookup.refuse(.notFound)
        }
        try await wait { !app.inFlightInputs.contains(id) }
        #expect(app.draftStore.outbox.isEmpty && editor.string.isEmpty)
        #expect(dock.view.labels.contains("next") && dock.view.labels.contains("hub preview"))
        #expect(!dock.view.labels.contains("one two") && !dock.view.labels.contains("uncertain · may have arrived"))
        s.pendingInputs[0].state = .dispatched
        store.receive(.sessionUpsert(s))
        #expect(dock.view.labels.contains("sending…") && !dock.view.labels.contains("next"))
        s.pendingInputs[0].state = .unknown
        store.receive(.sessionUpsert(s))
        #expect(dock.view.labels.contains("uncertain · may have arrived") && dock.view.labels.contains("hub preview"))
    }

    @Test func reconnectLooksUpOnlyMissingInputsAndCannotUndoALaterTake() async throws {
        let (rpc, request) = try await submit("late")
        let id = request.inputID
        s.pendingInputs = [.with { $0.inputID = "other"; $0.state = .queued; $0.preview = "waiting" }]
        store.receive(.snapshot(.with { $0.hosts = [host]; $0.sessions = [s] }))
        let lookup = try await next("GetInput")
        let query = try Skid_V1_GetInputRequest(serializedBytes: lookup.body)
        #expect(query.sessionID == "s" && query.inputID == id)
        store.receive(.event(.with {
            $0.sessionID = "s"; $0.seq = 1; $0.message.role = .user; $0.message.inputID = id
        }))
        lookup.reply(try Skid_V1_GetInputResponse.with { $0.inputID = id; $0.sessionID = "s"; $0.state = .dispatched }.serializedData())
        rpc.client!.urlProtocol(rpc, didFailWithError: URLError(.timedOut))
        await store.waitForInitialSync(forVisit: store.visitID)
        #expect(app.draftStore.outbox[id] == nil && store.selectedSession?.pendingInputs.first?.inputID == "other")
        s.pendingInputs.append(.with { $0.inputID = "12345678-lost"; $0.state = .unknown; $0.preview = "12345678" })
        store.receive(.sessionUpsert(s))
        #expect(dock.view.labels.contains("12345678") && dock.view.labels.contains("uncertain · may have arrived"))
        s.pendingInputs[1].state = .refused
        store.receive(.sessionUpsert(s))
        #expect(dock.view.labels.contains("not sent") && !dock.view.labels.contains("uncertain · may have arrived"))
    }

    @Test func birthReceiptLeavesNewTypingAlone() async throws {
        app.blankDraft()
        app.newDraft.manifest.hostID = "host"
        app.newDraft.manifest.profileKey = "p"
        app.newDraft.manifest.cwd = "/tmp"
        app.activeBuffer.edit(text: "start")
        app.send()
        let request = try await next("StartSession")
        let id = try Skid_V1_StartSessionRequest(serializedBytes: request.body).inputID
        app.activeBuffer.edit(text: "second draft")
        request.reply(try Skid_V1_StartSessionResponse.with {
            $0.session.sessionID = "new"; $0.inputState = .queued
        }.serializedData())
        try await wait { app.draftStore.outbox[id] == nil }
        store.receive(.sessionUpsert(.with { $0.sessionID = "new"; $0.phase = .starting }))
        #expect(store.selectedSessionID == nil && app.newDraft.buffer.text == "second draft")
        #expect(app.listedIDs.contains("new"))
    }

    @Test(arguments: [false, true]) func lostStartAfterUpsert(typed: Bool) async throws {
        app.blankDraft()
        app.newDraft.manifest.hostID = "host"
        app.newDraft.manifest.profileKey = "p"
        app.newDraft.manifest.cwd = "/tmp"
        app.activeBuffer.edit(text: "birth")
        app.send()
        let rpc = try await next("StartSession")
        let id = try Skid_V1_StartSessionRequest(serializedBytes: rpc.body).inputID
        s.sessionID = "new"
        s.nativeID = ""
        s.phase = .starting
        s.pendingInputs = [.with { $0.inputID = id; $0.state = .queued; $0.preview = "birth" }]
        if typed { app.activeBuffer.edit(text: "second draft") }
        store.receive(.sessionUpsert(s))
        rpc.client!.urlProtocol(rpc, didFailWithError: URLError(.timedOut))
        try await wait { !app.inFlightInputs.contains(id) }
        if typed {
            #expect(app.draftStore.outbox[id] == nil && app.listedIDs.contains("new"))
            #expect(store.selectedSessionID == nil && app.activeBuffer.text == "second draft")
        } else {
            try await wait { store.selectedSessionID == "new" }
            #expect(app.draftStore.outbox[id] == nil && store.selectedDocument?.startingPromptText == "birth")
            #expect(app.mainWindow.transcript.has("birth") && !dock.view.labels.contains("next"))
            s.nativeID = "bound"
            s.phase = .ended
            s.pendingInputs[0].state = .unknown
            store.receive(.sessionUpsert(s))
            #expect(dock.view.labels.contains("uncertain · may have arrived"))
        }
    }

    @Test func promptedStartPreservesLaterManifestAndReconcilesLostReceipt() async throws {
        app.blankDraft()
        var draft = NewSessionComposer()
        draft.manifest.hostID = "host"; draft.manifest.profileKey = "p"; draft.manifest.cwd = "/tmp"
        draft.buffer.edit(text: "birth")
        app.newDraft = draft
        app.send()
        #expect(app.newDraft.buffer.text.isEmpty && app.newDraft.manifest == DraftManifest() && dock.view.labels.contains("birth"))
        #expect(dock.view.labels.contains("sending…") && !dock.view.labels.contains("uncertain · may have arrived"))
        let start = try await next("StartSession")
        let birth = try Skid_V1_StartSessionRequest(serializedBytes: start.body)
        #expect(birth.model == "m" && birth.effort == "high" && !birth.inputID.isEmpty)
        app.newDraft.manifest.cwd = "/other"
        try start.refuse(.limitExceeded)
        try await wait { app.draftStore.outbox[birth.inputID]?.localError == "refused" }
        #expect(app.newDraft.manifest.cwd == "/other")
        app.newDraft = NewSessionComposer()
        app.editLocal(birth.inputID)
        #expect(app.newDraft.manifest == draft.manifest && app.newDraft.buffer.text == "birth")
        app.send()
        let lost = try await next("StartSession")
        let lostID = try Skid_V1_StartSessionRequest(serializedBytes: lost.body).inputID
        lost.client!.urlProtocol(lost, didFailWithError: URLError(.timedOut))
        let lookup = try await next("GetInput")
        let query = try Skid_V1_GetInputRequest(serializedBytes: lookup.body)
        #expect(query.sessionID.isEmpty && query.inputID == lostID && !query.includePayload)
        #expect(dock.view.labels.contains("uncertain · may have arrived"))
        try lookup.refuse(.notFound)
        store.receive(.snapshot(.with { $0.hosts = [host] }))
        let retry = try await next("GetInput")
        #expect(app.draftStore.outbox[lostID]?.draft.buffer.text == "birth")
        retry.reply(try Skid_V1_GetInputResponse.with { $0.sessionID = "new"; $0.inputID = lostID; $0.state = .taken }.serializedData())
        let hydrate = try await fullSnapshot()
        #expect(app.draftStore.outbox[lostID]?.startedSessionID == "new" && store.selectedSessionID == nil)
        hydrate.reply(try Skid_V1_GetSnapshotResponse.with {
            $0.sessions = [.with { $0.sessionID = "new"; $0.nativeID = "bound"; $0.phase = .idle }]
        }.serializedData())
        try await wait { store.selectedSessionID == "new" && app.draftStore.outbox.isEmpty }
    }
    @Test func oldChildDraftHydratesOnlyItsAncestryAndSurvivesReconnect() async throws {
        app.sessionDrafts["leaf"] = SessionComposer(stagedModel: "legacy", stagedEffort: "")
        store.receive(.snapshot(.with { $0.hosts = [host]; $0.sessions = [s] }))
        let hydrate = try await fullSnapshot()
        var snapshot = Skid_V1_GetSnapshotResponse.with {
            $0.sessions = [.with { $0.sessionID = "unrelated"; $0.phase = .ended },
                           .with { $0.sessionID = "parent"; $0.phase = .ended },
                           .with { $0.sessionID = "leaf"; $0.parentID = "parent"; $0.phase = .ended; $0.nativeID = "id" }]
        }
        hydrate.reply(try snapshot.serializedData())
        try await wait { store.sessions["leaf"] != nil }
        #expect(store.sessions["unrelated"] == nil && store.sessions["parent"] != nil)
        app.selectSession("leaf")
        let visit = store.visitID
        store.receive(.snapshot(.with { $0.hosts = [host]; $0.sessions = [s] }))
        #expect(store.visitID == visit && store.selectedSessionID == "leaf" && app.listedIDs.contains("leaf"))
        let refresh = try await fullSnapshot()
        snapshot.sessions[2].title = "refreshed"
        refresh.reply(try snapshot.serializedData())
        try await wait { store.selectedSession?.title == "refreshed" }
        #expect(store.visitID == visit && store.selectedSessionID == "leaf" && store.sessions["unrelated"] == nil)
        #expect(app.staged?.overrides.model == "legacy" && app.staged?.overrides.effort == "")
    }

    @Test func localDiscardCannotCancelOrResurrectAnInFlightMessage() async throws {
        let (rpc, request) = try await submit("local")
        let discard = try #require(buttons().first { $0.toolTip == "discard" && $0.glyph == .cross })
        discard.run(discard)
        #expect(app.draftStore.outbox.isEmpty && !dock.view.labels.contains("local"))
        s.pendingInputs = [.with { $0.inputID = request.inputID; $0.state = .queued; $0.preview = "local" }]
        store.receive(.sessionUpsert(s))
        rpc.reply(try Skid_V1_SendMessageResponse.with { $0.state = .queued }.serializedData())
        #expect(app.draftStore.outbox.isEmpty && dock.view.labels.contains("local") && dock.view.labels.contains("next"))
    }

    @Test func offlineBirthPaintsBeforeHistoryAndTargetsIncarnationZero() async throws {
        s.nativeID = ""; s.phase = .starting
        s.createdAtUnixMs = Int64(Date().timeIntervalSince1970 * 1000) - 65_000
        s.pendingInputs = [.with { $0.inputID = "i"; $0.state = .queued; $0.preview = "short" }]
        app.selectSession(nil)
        store.receive(.sessionUpsert(s))
        var offline = host
        offline.online = false
        store.receive(.hostUpdated(offline))
        app.selectSession("s")
        #expect(store.selectedDocument?.hasOlder == nil && !app.mainWindow.transcript.root.scroll.isHidden)
        #expect(dock.view.labels.contains("starting…") && dock.view.labels.contains { $0.hasPrefix("1:") })
        #expect(!editor.isEditable && !dock.view.labels.contains("next") && app.canRunCommand(.stop))
        let get = try await next("GetInput")
        let req = try Skid_V1_GetInputRequest(serializedBytes: get.body)
        #expect(req.includePayload && req.inputID == "i")
        get.reply(try Skid_V1_GetInputResponse.with {
            $0.inputID = "i"; $0.state = .queued; $0.payload.text = "complete birth prompt"
        }.serializedData())
        try await wait { app.mainWindow.transcript.has("complete birth prompt") }
        s.updatedAtUnixMs = Int64(Date().timeIntervalSince1970 * 1000)
        store.receive(.sessionUpsert(s))
        #expect(dock.view.labels.contains { $0.hasPrefix("1:") })
        let stop = try #require(buttons().first { $0.glyph == .stop && $0.isEnabled })
        stop.run(stop)
        let cancel = try await next("CancelTurn")
        let target = try Skid_V1_CancelTurnRequest(serializedBytes: cancel.body)
        #expect(target.hasStartingIncarnation && target.startingIncarnation == 0 && target.turnID.isEmpty)
        cancel.reply(Data())
        app.selectSession(nil)
        s.nativeID = "wake"; s.incarnation = 3; s.pendingInputs = []
        store.receive(.sessionUpsert(s))
        app.selectSession("s")
        #expect(app.mainWindow.transcript.root.scroll.isHidden && store.selectedDocument?.startingPromptText == nil)
        #expect(editor.isEditable && !app.canRunCommand(.stop) && dock.view.labels.contains { $0.hasPrefix("0:") })
    }

    @Test func queuedWakeKeepsHistoryAndClockAcrossVisitsWithoutFetchingThePrompt() async throws {
        let page = app.mainWindow.transcript
        store.receive(.event(.with {
            $0.sessionID = "s"; $0.seq = 1; $0.message.role = .user; $0.message.text = "earlier question"
        }))
        var other = s
        other.sessionID = "other"
        store.receive(.sessionUpsert(other))
        s.phase = .starting; s.incarnation = 3
        s.createdAtUnixMs = Int64(Date().timeIntervalSince1970 * 1000) - 90_000
        s.pendingInputs = [.with { $0.inputID = "wake"; $0.state = .queued; $0.preview = "wake prompt" }]
        store.receive(.sessionUpsert(s))
        #expect(!page.scroll.isHidden && page.has("earlier question") && !page.has("wake prompt"))
        #expect(dock.view.labels.contains("0:00"))
        app.selectSession("other")
        try await Task.sleep(for: .seconds(1))
        app.selectSession("s")
        #expect(page.scroll.isHidden && store.selectedDocument?.hasOlder == nil)
        #expect(dock.view.labels.contains { $0.hasPrefix("0:") && $0 != "0:00" })
        await store.waitForInitialSync(forVisit: store.visitID)
        #expect(!page.scroll.isHidden && !page.has("wake prompt"))
        #expect(store.selectedDocument?.startingPromptText == nil && page.item(.partial(.user)) == nil)
        #expect(dock.view.labels.filter { $0 == "wake prompt" }.count == 1 && dock.view.labels.contains("next"))
        #expect(editor.isEditable && !buttons().contains { $0.attributedTitle.string == "paused · ▶ send next" })
        // GetEvents and GetDiff are auto-answered. Any GetInput would precede cancellation here.
        app.run(.stop)
        let cancel = try await next("CancelTurn")
        #expect(try Skid_V1_CancelTurnRequest(serializedBytes: cancel.body).startingIncarnation == 3)
        cancel.reply(Data())
        s.incarnation += 1
        store.receive(.sessionUpsert(s))
        #expect(dock.view.labels.contains("0:00"))
    }

    @Test(arguments: [false, true]) func startingPromptUsesUserStyleAndAttachmentFallback(attachmentOnly: Bool) async throws {
        app.blankDraft()
        app.newDraft.manifest.hostID = "host"
        app.newDraft.manifest.profileKey = "p"
        app.newDraft.manifest.cwd = "/tmp"
        let file = Skid_V1_AttachmentUpload.with { $0.filename = "note"; $0.data = Data([1]) }
        let text = attachmentOnly ? "" : "first prompt"
        let files = attachmentOnly ? [file] : []
        app.newDraft.buffer = ComposerBuffer(text: text, attachments: files)
        app.send()
        let start = try await next("StartSession")
        let request = try Skid_V1_StartSessionRequest(serializedBytes: start.body)
        #expect(request.initialPrompt == text && request.attachments == files && !request.inputID.isEmpty)
        s.sessionID = "new"; s.phase = .starting; s.nativeID = ""
        s.pendingInputs = [.with { $0.inputID = request.inputID; $0.state = .queued }]
        start.reply(try Skid_V1_StartSessionResponse.with { $0.session = s; $0.inputState = .queued }.serializedData())
        try await wait { store.selectedSessionID == "new" }
        let page = app.mainWindow.transcript, expected = attachmentOnly ? "[attachment]" : text
        #expect(store.selectedDocument?.startingPromptText == expected)
        #expect(page.has(expected) && !dock.view.labels.contains("next"))
        #expect(dock.view.labels.contains("0:00"))
        await store.waitForInitialSync(forVisit: store.visitID)
        let prompt = try #require(page.item(.partial(.user)))
        let attrs = page.storage.attributes(at: prompt.range.location, effectiveRange: nil)
        let style = try #require(attrs[.paragraphStyle] as? NSParagraphStyle)
        let inset: CGFloat = page.width < 600 ? 48 : 96
        #expect(prompt.fragment.box == .user && style.headIndent == inset + 14 && style.firstLineHeadIndent == style.headIndent)
        #expect(attrs[.font] as? NSFont == TypeStyle(14, 22, 550).font)
        #expect(attrs[.foregroundColor] as? NSColor == page.textView.t.ink)
        page.root.navigate(to: 0, follow: false)
        #expect(!page.scroll.following && page.root.captureSavedPosition().target == .tail)
        page.showFind(expected)
        #expect(app.findCount == 0)
        app.dismissOverlay()
        if !attachmentOnly {
            // Compare the left border and fill with the same prompt after it becomes durable.
            func edge(_ range: NSRange) -> Data {
                page.pixels(NSRect(x: page.origin.x + inset - 2, y: page.rect(range).midY, width: 12, height: 3))
            }
            let starting = edge(prompt.range)
            s.nativeID = "bound"; s.phase = .idle; s.pendingInputs = []
            store.receive(.sessionUpsert(s))
            store.receive(.event(.with {
                $0.sessionID = "new"; $0.seq = 1; $0.message.role = .user
                $0.message.text = text; $0.message.inputID = request.inputID
            }))
            let durable = try #require(page.item(.text(1, 0)))
            #expect(page.item(.partial(.user)) == nil && edge(durable.range) == starting)
        }
    }

    @Test(arguments: [false, true]) func retryRefusalLeavesTheSourceAndNewDraftAlone(typed: Bool) async throws {
        var draft = NewSessionComposer()
        if typed {
            draft.manifest.cwd = "/other"
            draft.buffer = ComposerBuffer(text: "unrelated", attachments: [.with { $0.filename = "other"; $0.data = Data([2]) }])
        }
        app.newDraft = draft
        s.phase = .failed; s.nativeID = ""; s.cwd = "/repo"; s.endReason = "startup failed"
        s.pendingInputs = [.with { $0.inputID = "first"; $0.state = .refused; $0.preview = "original" }]
        store.receive(.sessionUpsert(s))
        let retry = try #require(buttons().first { $0.attributedTitle.string == "Retry" })
        retry.run(retry)
        let get = try await next("GetInput")
        let query = try Skid_V1_GetInputRequest(serializedBytes: get.body)
        #expect(query.includePayload && query.sessionID == "s" && query.inputID == "first")
        get.reply(try Skid_V1_GetInputResponse.with {
            $0.inputID = "first"; $0.sessionID = "s"; $0.state = .refused; $0.payload.text = "original"
        }.serializedData())
        let start = try await next("StartSession")
        let request = try Skid_V1_StartSessionRequest(serializedBytes: start.body)
        #expect(request.initialPrompt == "original" && !request.inputID.isEmpty && request.inputID != "first")
        #expect(app.draftStore.outbox.isEmpty)
        try start.refuse(.limitExceeded)
        try await wait { app.statusNotice == .error("refused") }
        #expect(store.selectedSession == s && dock.view.labels.contains("startup failed"))
        #expect(buttons().contains { $0.attributedTitle.string == "Retry" })
        #expect(!buttons().contains { $0.toolTip == "discard" } && !dock.view.labels.contains("not sent · restore"))
        #expect(app.newDraft.manifest == draft.manifest && app.newDraft.buffer.text == draft.buffer.text)
        #expect(app.newDraft.buffer.uploads == draft.buffer.uploads && app.draftStore.outbox.isEmpty)
        app.blankDraft()
        #expect(!dock.view.labels.contains("original") && !buttons().contains { $0.toolTip == "discard" })
    }

    @Test(arguments: [false, true]) func retryPreservesBlankAndSettlesOnlyTheSource(prompted: Bool) async throws {
        app.newDraft.buffer.edit(text: "unrelated")
        s.nativeID = ""; s.phase = prompted ? .failed : .ended
        s.endReason = "start stopped"; s.cwd = "/repo"; s.createWorktree = true; s.parentID = "parent"
        s.model = "retired"; s.effort = "verbatim"; s.attentionSeq = 12
        store.receive(.sessionUpsert(.with { $0.sessionID = "parent"; $0.phase = .idle; $0.nativeID = "parent" }))
        if prompted { s.pendingInputs = [.with { $0.inputID = "first"; $0.state = .refused }] }
        store.receive(.sessionUpsert(s))
        #expect(dock.view.labels.contains("start stopped") && !editor.isEditable)
        let retry = try #require(buttons().first { $0.attributedTitle.string == "Retry" })
        retry.run(retry)
        if prompted {
            let read = try await next("GetInput")
            let request = try Skid_V1_GetInputRequest(serializedBytes: read.body)
            #expect(request.includePayload && request.inputID == "first")
            read.reply(try Skid_V1_GetInputResponse.with {
                $0.inputID = "first"; $0.state = .refused; $0.payload.text = "again"
                $0.payload.attachments = [.with { $0.filename = "a"; $0.data = Data([1]) }]
            }.serializedData())
        }
        let start = try await next("StartSession")
        let request = try Skid_V1_StartSessionRequest(serializedBytes: start.body)
        #expect(request.parentID == "parent" && request.createWorktree && request.cwd == "/repo")
        #expect(request.model == "retired" && request.effort == "verbatim" && request.profileKey == "p" && request.hostID == "host")
        #expect(request.inputID.isEmpty == !prompted && request.initialPrompt == (prompted ? "again" : ""))
        if prompted { #expect(request.attachments.first?.data == Data([1])) }
        start.reply(try Skid_V1_StartSessionResponse.with {
            $0.session.sessionID = "new"; $0.session.phase = .starting; $0.session.parentID = "parent"
        }.serializedData())
        if prompted {
            let dismiss = try await next("DismissInput")
            #expect(try Skid_V1_DismissInputRequest(serializedBytes: dismiss.body).inputID == "first")
            dismiss.reply(Data())
        }
        let close = try await next("CloseSession")
        let ack = try Skid_V1_CloseSessionRequest(serializedBytes: close.body)
        #expect(ack.sessionID == "s" && !ack.includeChildren && !ack.clearDescendantInputs_p && ack.ackThroughSeq == 12)
        close.reply(Data())
        try await wait { store.selectedSessionID == "new" }
        #expect(app.newDraft.buffer.text == "unrelated" && app.draftStore.outbox.isEmpty)
    }

    @Test func legacyBirthEditChecksTheDestinationAgainAndKeepsRemainingInputs() async throws {
        s.phase = .failed; s.nativeID = ""; s.createWorktree = true; s.cwd = "/tmp"
        s.pendingInputs = ["one", "two"].map { id in .with { $0.inputID = id; $0.state = .refused; $0.preview = id } }
        store.receive(.sessionUpsert(s))
        #expect(!buttons().contains { $0.attributedTitle.string == "Retry" })
        #expect(buttons().filter { $0.attributedTitle.string == "Edit & Retry" }.count == 2)
        let raw = try Skid_V1_GetInputResponse.with {
            $0.inputID = "one"; $0.state = .refused; $0.payload.text = "keep me"
            $0.payload.model = "missing"; $0.payload.effort = "extreme"
        }.serializedData()
        app.recoverBirth(.edit, input: s.pendingInputs[0])
        let first = try await next("GetInput")
        app.newDraft.manifest.cwd = "/newer"
        first.reply(raw)
        try await wait { app.statusNotice == .error("clear new draft to edit") }
        #expect(app.newDraft.manifest.cwd == "/newer" && app.newDraft.buffer.text.isEmpty)
        app.newDraft = .init()
        app.recoverBirth(.edit, input: s.pendingInputs[0])
        let second = try await next("GetInput")
        second.reply(raw)
        let dismiss = try await next("DismissInput")
        #expect(app.newDraft.buffer.text == "keep me" && app.newDraft.manifest.createWorktree)
        dismiss.reply(Data())
        let refresh = try await fullSnapshot()
        s.pendingInputs.removeFirst()
        refresh.reply(try Skid_V1_GetSnapshotResponse.with { $0.sessions = [s] }.serializedData())
        try await wait { store.selectedSessionID == nil }
        #expect(app.draftModel == "missing" && app.draftEffort == "extreme")
        store.receive(.sessionUpsert(s))
        app.selectSession("s")
        app.recoverBirth(.discard, input: s.pendingInputs[0])
        let last = try await next("DismissInput")
        #expect(try Skid_V1_DismissInputRequest(serializedBytes: last.body).inputID == "two")
        last.reply(Data())
        let close = try await next("CloseSession")
        close.reply(Data())
        try await wait { store.selectedSessionID == nil }
        #expect(app.newDraft.buffer.text == "keep me")
    }

    @Test func legacyBirthClosesWhenAnotherClientDismissedTheOtherInput() async throws {
        s.phase = .ended; s.nativeID = ""; s.attentionSeq = 12
        s.pendingInputs = ["one", "two"].map { id in .with { $0.inputID = id; $0.state = .refused } }
        store.receive(.sessionUpsert(s))
        app.recoverBirth(.discard, input: s.pendingInputs[0])
        let dismiss = try await next("DismissInput")
        #expect(try Skid_V1_DismissInputRequest(serializedBytes: dismiss.body).inputID == "one")
        dismiss.reply(Data())
        let refresh = try await fullSnapshot()
        s.pendingInputs = []
        refresh.reply(try Skid_V1_GetSnapshotResponse.with { $0.sessions = [s] }.serializedData())
        let close = try await next("CloseSession")
        let request = try Skid_V1_CloseSessionRequest(serializedBytes: close.body)
        #expect(request.sessionID == "s" && request.ackThroughSeq == 12)
        close.reply(Data())
    }

    @Test func refusedRecoveryVerifiesReceiptBeforeWritingAndDismissing() async throws {
        let pending = Skid_V1_PendingInput.with { $0.inputID = "id"; $0.state = .refused }
        s.pendingInputs = [pending]
        store.receive(.sessionUpsert(s))
        var response = Skid_V1_GetInputResponse.with { $0.state = .refused; $0.inputID = "id"; $0.refusalReason = "no model" }
        for i in 0...2 {
            app.statusNotice = nil
            app.editInput(pending)
            let read = try await next("GetInput")
            if i == 1 { response.payload.text = "wrong"; response.inputID = "other" }
            if i == 2 { response.inputID = "id"; response.state = .taken }
            read.reply(try response.serializedData())
            try await wait { app.statusNotice == .error("input changed — check the session") }
            #expect(app.activeBuffer.text.isEmpty)
        }
        response.state = .refused; response.payload.text = "old"
        response.payload.model = "retired"; response.payload.effort = ""
        app.editInput(pending)
        let read = try await next("GetInput")
        read.reply(try response.serializedData())
        let dismiss = try await next("DismissInput")
        #expect(app.activeBuffer.text == "old" && app.staged?.overrides.model == "retired" && app.staged?.overrides.effort == "")
        #expect(app.statusNotice == .error("no model"))
        dismiss.reply(Data())
    }

    @Test func settledParentCanClearOnlyAfterConfirmingHiddenGrandchild() async throws {
        s.phase = .ended
        store.receive(.sessionUpsert(s))
        store.receive(.sessionUpsert(.with { $0.sessionID = "middle"; $0.parentID = "s"; $0.phase = .ended }))
        store.receive(.sessionUpsert(.with {
            $0.sessionID = "leaf"; $0.parentID = "middle"; $0.phase = .ended
            $0.pendingInputs = [.with { $0.inputID = "draft"; $0.state = .withdrawn }]
        }))
        #expect(app.canSettle && app.sessionList.rollups["middle"]?.membership == .stub)
        app.closeSession()
        #expect(app.overlay == .armedClose && dock.view.labels.contains { $0.contains("clears child drafts") })
        app.closeSession()
        let close = try await next("CloseSession")
        let request = try Skid_V1_CloseSessionRequest(serializedBytes: close.body)
        #expect(request.sessionID == "s" && request.includeChildren && request.clearDescendantInputs_p)
        close.reply(Data())
    }
}
