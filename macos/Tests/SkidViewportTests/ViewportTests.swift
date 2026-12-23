import AppKit
import CoreGraphics
@testable import SkidApp
@testable import SkidCore
import Testing

@MainActor private final class ScrollSpy {
    private(set) var writes: [CGFloat] = []
    private(set) var bounds: [CGFloat] = []
    private(set) var reconcilingBoundsBeforeWrite: [CGFloat] = []
    private weak var scroll: TranscriptScroll?
    private nonisolated(unsafe) var token: NSObjectProtocol?

    init(_ scroll: TranscriptScroll) {
        self.scroll = scroll
        scroll.onScrollWrite = { [weak self] y in self?.writes.append(y) }
        token = NotificationCenter.default.addObserver(
            forName: NSView.boundsDidChangeNotification, object: scroll.contentView, queue: nil
        ) { [weak self] _ in
            MainActor.assumeIsolated {
                guard let self, let scroll = self.scroll else { return }
                let y = scroll.contentView.bounds.minY
                self.bounds.append(y)
                if scroll.isReconciling && self.writes.isEmpty { self.reconcilingBoundsBeforeWrite.append(y) }
            }
        }
    }

    func reset() { writes = []; bounds = []; reconcilingBoundsBeforeWrite = [] }
    deinit {
        if let token { NotificationCenter.default.removeObserver(token) }
    }
}

private extension NSView {
    var visibleViews: [NSView] { isHidden ? [] : [self] + subviews.flatMap(\.visibleViews) }
    var labels: [String] { visibleViews.compactMap { ($0 as? NSTextField)?.stringValue ?? ($0 as? NSTextView)?.string } }
}

private func wheelEvent(dx: Int32 = 0, dy: Int32 = 0, continuous: Bool = true, phase: Int64 = 0, momentum: Int64 = 0) throws -> NSEvent {
    let cg = try #require(CGEvent(scrollWheelEvent2Source: nil, units: continuous ? .pixel : .line, wheelCount: 2, wheel1: dy, wheel2: dx, wheel3: 0))
    cg.timestamp = DispatchTime.now().uptimeNanoseconds
    cg.setIntegerValueField(.scrollWheelEventIsContinuous, value: continuous ? 1 : 0)
    cg.setIntegerValueField(.scrollWheelEventScrollPhase, value: phase)
    cg.setIntegerValueField(.scrollWheelEventMomentumPhase, value: momentum)
    return try #require(NSEvent(cgEvent: cg))
}

@MainActor private func keyEvent(_ window: NSWindow, code: UInt16, chars: String, flags: NSEvent.ModifierFlags = []) throws -> NSEvent {
    try #require(NSEvent.keyEvent(with: .keyDown, location: .zero, modifierFlags: flags, timestamp: 0,
        windowNumber: window.windowNumber, context: nil, characters: chars, charactersIgnoringModifiers: chars,
        isARepeat: false, keyCode: code))
}

@MainActor private func liveScroll(_ scroll: TranscriptScroll, to y: CGFloat, end: Bool = true) {
    let nc = NotificationCenter.default
    nc.post(name: NSScrollView.willStartLiveScrollNotification, object: scroll)
    scroll.contentView.scroll(to: NSPoint(x: 0, y: y))
    scroll.reflectScrolledClipView(scroll.contentView)
    nc.post(name: NSScrollView.didLiveScrollNotification, object: scroll)
    if end { nc.post(name: NSScrollView.didEndLiveScrollNotification, object: scroll) }
}

private func msg(_ seq: Int64, _ text: String, session: String = "s1",
                 role: Skid_V1_MessageRole = .assistant, turn: String = "", scope: String = "") -> Skid_V1_SessionEvent {
    .with {
        $0.sessionID = session; $0.seq = seq; $0.tsUnixMs = seq * 1000
        $0.turnID = turn; $0.scopeID = scope
        $0.message.role = role; $0.message.text = text
    }
}

private func turnStart(_ seq: Int64, _ turn: String, session: String = "s1", scope: String = "") -> Skid_V1_SessionEvent {
    .with { $0.sessionID = session; $0.seq = seq; $0.tsUnixMs = seq * 1000; $0.turnID = turn; $0.scopeID = scope; $0.turnLifecycle.started = true }
}

private func turnEnd(_ seq: Int64, _ turn: String, session: String = "s1", scope: String = "") -> Skid_V1_SessionEvent {
    .with { $0.sessionID = session; $0.seq = seq; $0.tsUnixMs = seq * 1000; $0.turnID = turn; $0.scopeID = scope; $0.turnLifecycle.started = false }
}

private func session(_ id: String, phase: Skid_V1_SessionPhase = .idle, attention: Int64 = 0, ack: Int64 = 0, dir: String = "/tmp/repo") -> Skid_V1_Session {
    .with {
        $0.sessionID = id; $0.title = id; $0.phase = phase; $0.cwd = dir; $0.nativeID = "thread"
        $0.attentionSeq = attention; $0.ackSeq = ack; $0.hostID = "host"
    }
}

@MainActor private func seedPage(_ controller: AppController, _ store: SkidStore, _ events: [Skid_V1_SessionEvent], hasOlder: Bool = false) {
    if case .sync(let task, _) = store.selectedDocument?.activeLoad { task.cancel() }
    store.selectedDocument?.activeLoad = nil
    store.selectedDocument?.events = []
    store.selectedDocument?.hasOlder = hasOlder
    _ = store.mergeSelectedEvents(events)
    if let last = events.last?.seq, store.feed.lastEventSeq != last, var s = store.selectedSession {
        let orig = s.activeTurnID
        s.activeTurnID = orig + "\u{0}"
        store.receive(.sessionUpsert(s))
        s.activeTurnID = orig
        store.receive(.sessionUpsert(s))
    }
    controller.render()
}

@MainActor private func makeHarness(size: NSSize = NSSize(width: 1280, height: 800)) -> (AppController, SkidStore) {
    if NSApplication.shared.activationPolicy() != .accessory {
        _ = NSApplication.shared.setActivationPolicy(.accessory)
    }
    let controller = AppController(draftsDirectory: URL.temporaryDirectory.appending(path: UUID().uuidString), windowActive: { _ in true })
    let window = controller.mainWindow
    window.setContentSize(size)
    let hubURL = URL(fileURLWithPath: "/")
    let store = controller.attachTestStore(SkidClient(baseURL: hubURL), hubURL: hubURL)
    controller.windowDidBecomeKey(Notification(name: NSWindow.didBecomeKeyNotification, object: window))
    store.receive(.snapshot(.with {
        $0.latestSeq = 1000
        $0.hosts = [Skid_V1_HostInfo.with { $0.hostID = "host"; $0.online = true }]
        $0.sessions = [session("s1"), session("s2"), session("s3")]
    }))
    return (controller, store)
}

@Suite(.serialized) struct ViewportSuite {

@Test @MainActor func motionOwnershipZeroCaptureDiscreteWheelAndDisconnect() throws {
    let (controller, store) = makeHarness()
    defer { controller.disconnect(); controller.mainWindow.close() }
    let root = controller.mainWindow.transcript.root
    let scroll = root.scroll
    let diffSpy = ScrollSpy(controller.mainWindow.diff.scroll)

    // Uncommitted selectSession hides root.scroll; committing page 1 unhides & places at .tail.
    controller.rightWanted = false
    controller.render()
    controller.selectSession("s1")
    #expect(scroll.isHidden)
    seedPage(controller, store, (1...80).map { msg(Int64($0), "row \($0)") }, hasOlder: true)
    #expect(!scroll.isHidden && scroll.following && abs(scroll.contentView.bounds.minY - scroll.legalBottom) < 0.5)
    controller.selectSession(nil)
    #expect(scroll.isHidden)
    controller.selectSession("s1")
    #expect(scroll.isHidden)
    seedPage(controller, store, (1...80).map { msg(Int64($0), "row \($0)") }, hasOlder: true)
    #expect(!scroll.isHidden && scroll.following)

    // 1. 2pt upward scroll detaches during streaming (zero 24pt capture zone).
    var pInit = msg(0, "stream line 1")
    pInit.message.partial = true
    store.receive(.event(pInit))
    controller.mainWindow.transcript.cancelPartialTask()
    controller.mainWindow.transcript.reconcileRoot()
    let bottom = scroll.legalBottom
    try #require(bottom > 200 && scroll.following)
    liveScroll(scroll, to: bottom - 2)
    #expect(!scroll.following && !controller.mainWindow.transcript.pill.isHidden)
    let spy = ScrollSpy(scroll)
    var pDelta = msg(0, "\nstream line 2\nstream line 3")
    pDelta.message.partial = true
    store.receive(.event(pDelta))
    controller.mainWindow.transcript.cancelPartialTask()
    controller.mainWindow.transcript.reconcileRoot()
    #expect(!scroll.following && spy.writes.isEmpty && spy.bounds.isEmpty && abs(scroll.contentView.bounds.minY - (bottom - 2)) < 0.5)
    store.receive(.event(msg(81, "stream line 1\nstream line 2\nstream line 3")))
    #expect(!scroll.following && spy.writes.isEmpty && spy.bounds.isEmpty && abs(scroll.contentView.bounds.minY - (bottom - 2)) < 0.5)

    // 2. Bottom elastic pull while detached does NOT flip following; rebound settles cleanly.
    let nc = NotificationCenter.default
    nc.post(name: NSScrollView.willStartLiveScrollNotification, object: scroll)
    scroll.contentView.scroll(to: NSPoint(x: 0, y: scroll.legalBottom + 12))
    nc.post(name: NSScrollView.didLiveScrollNotification, object: scroll)
    #expect(!scroll.following && scroll.isElasticOverscroll)
    scroll.contentView.scroll(to: NSPoint(x: 0, y: scroll.legalBottom - 40))
    nc.post(name: NSScrollView.didEndLiveScrollNotification, object: scroll)
    #expect(!scroll.following && !scroll.isNativeMotionActive)

    // 3. Discrete non-phase mouse wheel updates intent without triggering premature settlement.
    controller.mainWindow.transcript.jumpToTail()
    try #require(scroll.following)
    var pDefer = msg(0, "deferred partial")
    pDefer.message.partial = true
    store.receive(.event(pDefer))
    try #require(controller.mainWindow.transcript.partialTask != nil)
    let bottomBeforeWheel = scroll.contentView.bounds.minY
    scroll.handleNonPhaseWheel {
        scroll.contentView.scroll(to: NSPoint(x: 0, y: bottomBeforeWheel - 50))
        scroll.reflectScrolledClipView(scroll.contentView)
    }
    try #require(scroll.contentView.bounds.minY < bottomBeforeWheel - 1)
    #expect(!scroll.following && controller.mainWindow.transcript.partialTask != nil) // Did NOT flush pending 30Hz partial!
    // Non-phase wheel leaving elastic overscroll updates following (true -> false) BEFORE firing onMotionSettled (I6/I7).
    controller.mainWindow.transcript.jumpToTail()
    try #require(scroll.following)
    scroll.contentView.scroll(to: NSPoint(x: 0, y: scroll.legalBottom + 10))
    try #require(scroll.following && scroll.isElasticOverscroll && scroll.wasElasticOverscroll)
    var settledFollowing: Bool?
    let prevSettled = scroll.onMotionSettled
    scroll.onMotionSettled = { settledFollowing = scroll.following; prevSettled?() }
    scroll.handleNonPhaseWheel {
        scroll.contentView.scroll(to: NSPoint(x: 0, y: scroll.legalBottom - 40))
        scroll.reflectScrolledClipView(scroll.contentView)
    }
    scroll.onMotionSettled = prevSettled
    try #require(!scroll.isElasticOverscroll)
    #expect(settledFollowing == false && !scroll.following)
    // Unrelated session upsert & composer typing also respect deferPartials and issue 0 writes.
    spy.reset()
    store.receive(.sessionUpsert(session("s2", phase: .working)))
    controller.activeBuffer.edit(text: "hello")
    controller.render()
    #expect(controller.mainWindow.transcript.partialTask != nil && spy.writes.isEmpty && spy.bounds.isEmpty)
    controller.activeBuffer.edit(text: "")
    controller.render()
    controller.mainWindow.transcript.cancelPartialTask()
    store.receive(.event(msg(82, "deferred partial")))

    // 4. LiveScroll + momentum + elastic rebound (-0.5pt) freeze; Find typing during momentum preserves activeIndex: nil;
    // ⌘G during momentum is rejected BEFORE mutating overlay!
    let detachedY: CGFloat = 400
    liveScroll(scroll, to: detachedY, end: false)
    spy.reset()
    let seqBeforeLive = root.displayedFeed.lastEventSeq
    store.receive(.event(msg(83, "during live scroll")))
    #expect(spy.writes.isEmpty && spy.bounds.isEmpty && root.displayedFeed.lastEventSeq == seqBeforeLive)
    nc.post(name: NSScrollView.didEndLiveScrollNotification, object: scroll)
    #expect(root.displayedFeed.lastEventSeq == 83 && spy.writes.isEmpty && spy.bounds.isEmpty)

    let momStart = try wheelEvent(dy: -10, momentum: 1)
    let momEnd = try wheelEvent(dy: 0, momentum: 3)
    try #require(momStart.momentumPhase.contains(.began) && momEnd.momentumPhase.contains(.ended))
    scroll.scrollWheel(with: momStart)
    #expect(scroll.momentum && scroll.isNativeMotionActive)
    let frozenHeight = scroll.frame.height
    spy.reset()
    controller.activeBuffer.edit(text: "line1\nline2")
    controller.render()
    #expect(scroll.frame.height == frozenHeight && spy.writes.isEmpty && spy.bounds.isEmpty)
    // Type in Find box during momentum -> activeIndex == nil, findCount == 0, 0 writes.
    controller.run(.find)
    let titleField = try #require(controller.fields[.title])
    titleField.stringValue = "row 1"
    controller.controlTextDidChange(Notification(name: NSControl.textDidChangeNotification, object: titleField))
    #expect(controller.overlay == .find(query: "row 1", activeIndex: nil) && controller.findCount == 0 && spy.writes.isEmpty)
    // Pressing ⌘G during momentum is rejected before mutating overlay!
    controller.moveMatch(1)
    #expect(controller.overlay == .find(query: "row 1", activeIndex: nil) && spy.writes.isEmpty)
    controller.mainWindow.sendEvent(momEnd)
    #expect(!scroll.momentum && !scroll.isNativeMotionActive)
    let totalMatches = controller.findCount
    try #require(totalMatches >= 2)
    #expect(controller.overlay == .find(query: "row 1", activeIndex: nil))
    #expect(controller.mainWindow.strip.labels.contains("0 of \(totalMatches)"))
    #expect(scroll.frame.height < frozenHeight && abs(scroll.contentView.bounds.minY - detachedY) < 0.5 && spy.writes.isEmpty)
    // Once settled, ⌘G moves to match 0 ("1 of N") in 1 write.
    controller.moveMatch(1)
    #expect(controller.overlay == .find(query: "row 1", activeIndex: 0) && spy.writes.count == 1)
    #expect(controller.mainWindow.strip.labels.contains("1 of \(totalMatches)"))
    // ⌘G while momentum active leaves activeIndex untouched at 0; backspacing to same query during momentum keeps activeIndex == nil!
    scroll.scrollWheel(with: momStart)
    spy.reset()
    controller.moveMatch(1)
    #expect(controller.overlay == .find(query: "row 1", activeIndex: 0) && spy.writes.isEmpty)
    titleField.stringValue = "row 12"
    controller.controlTextDidChange(Notification(name: NSControl.textDidChangeNotification, object: titleField))
    titleField.stringValue = "row 1"
    controller.controlTextDidChange(Notification(name: NSControl.textDidChangeNotification, object: titleField))
    #expect(controller.overlay == .find(query: "row 1", activeIndex: nil))
    controller.mainWindow.sendEvent(momEnd)
    #expect(controller.overlay == .find(query: "row 1", activeIndex: nil) && spy.writes.isEmpty)
    controller.dismissOverlay()
    controller.activeBuffer.edit(text: "")
    controller.render()

    // 5. Elastic rebound at y = -0.5pt freezes reconciliation, rebound to 0 settles via boundsDidChange.
    scroll.contentView.scroll(to: NSPoint(x: 0, y: -0.5))
    #expect(scroll.isElasticOverscroll && scroll.isNativeMotionActive)
    spy.reset()
    let seqBeforeElastic = root.displayedFeed.lastEventSeq
    store.receive(.event(msg(84, "during elastic")))
    #expect(spy.writes.isEmpty && spy.bounds.isEmpty && root.displayedFeed.lastEventSeq == seqBeforeElastic)
    scroll.contentView.scroll(to: NSPoint(x: 0, y: 0))
    #expect(!scroll.isElasticOverscroll && root.displayedFeed.lastEventSeq == 84 && spy.writes.isEmpty)

    // 6. didEndLiveScroll clears BOTH liveScroll and momentum; viewDidHide clears active motion immediately!
    scroll.scrollWheel(with: momStart)
    try #require(scroll.momentum)
    nc.post(name: NSScrollView.didEndLiveScrollNotification, object: scroll)
    #expect(!scroll.liveScroll && !scroll.momentum && !scroll.isNativeMotionActive)

    scroll.scrollWheel(with: momStart)
    nc.post(name: NSScrollView.willStartLiveScrollNotification, object: scroll)
    try #require(scroll.liveScroll && scroll.momentum)
    scroll.isHidden = true
    #expect(!scroll.liveScroll && !scroll.momentum && !scroll.isNativeMotionActive)
    scroll.isHidden = false

    // 7. O(1) applyPillTint updates pill styling when needsMe toggles on no-op render.
    liveScroll(scroll, to: 100)
    try #require(!controller.mainWindow.transcript.pill.isHidden)
    let tintBefore = controller.mainWindow.transcript.pill.layer?.backgroundColor
    store.receive(.sessionUpsert(session("s1", attention: 99, ack: 0)))
    let tintAfter = controller.mainWindow.transcript.pill.layer?.backgroundColor
    #expect(tintBefore != tintAfter)

    // 8. Horizontal dock strip disables vertical elasticity.
    var sAsk = session("s1", phase: .awaitingInteraction, attention: 99, ack: 0)
    sAsk.pendingInteractions = [.with {
        $0.sessionID = "s1"; $0.providerRequestID = "perm1"; $0.isBlocking = true
        $0.permission.toolName = "bash"; $0.permission.summary = "run"
        $0.permission.options = [.with { $0.optionID = "allow"; $0.label = "allow" }]
    }]
    store.receive(.sessionUpsert(sAsk))
    let hScrolls = controller.mainWindow.dock.view.visibleViews.compactMap { $0 as? NSScrollView }.filter(\.hasHorizontalScroller)
    try #require(!hScrolls.isEmpty)
    #expect(hScrolls.allSatisfy { $0.verticalScrollElasticity == .none })

    // 9. Disconnect during momentum replaces root cleanly without mutating frozen old root!
    scroll.scrollWheel(with: momStart)
    spy.reset()
    let frozenRows = root.displayedFeed.rows.count
    controller.disconnect()
    #expect(root.displayedFeed.rows.count == frozenRows && spy.writes.isEmpty && spy.bounds.isEmpty)
    #expect(controller.mainWindow.transcript.root !== root && controller.mainWindow.transcript.root.scroll.isHidden)
    #expect(controller.mainWindow.transcript.root.displayedVisitID == nil && controller.savedPositions.isEmpty)
    #expect(diffSpy.writes.isEmpty)
}

@Test @MainActor func fourQuadrantResizeDiffAuxAndJumpToPlan() async throws {
    let (controller, store) = makeHarness(size: NSSize(width: 1200, height: 600))
    defer { controller.disconnect(); controller.mainWindow.close() }
    let root = controller.mainWindow.transcript.root
    let scroll = root.scroll
    let diff = controller.mainWindow.diff
    let rootSpy = ScrollSpy(scroll)
    let diffSpy = ScrollSpy(diff.scroll)
    let momStart = try wheelEvent(dy: -5, momentum: 1)
    let momEnd = try wheelEvent(dy: 0, momentum: 3)

    let planEvt = Skid_V1_SessionEvent.with {
        $0.sessionID = "s1"; $0.seq = 1; $0.turnID = "t1"
        $0.interactionOpened.providerRequestID = "p1"; $0.interactionOpened.planExit.planMarkdown = "# plan body"
    }
    controller.selectSession("s1")
    seedPage(controller, store, [turnStart(0, "t1"), planEvt] + (2...80).map { msg(Int64($0), "row \($0)", turn: "t1") }, hasOlder: false)

    // 1. Q1: deferred viewport growth (480 -> 780) + appends while detached near bottom -> 0 writes, 0 bounds shifts.
    controller.mainWindow.setContentSize(NSSize(width: 1200, height: 480))
    let smallH = scroll.frame.height
    liveScroll(scroll, to: scroll.legalBottom - 5)
    let startY = scroll.contentView.bounds.minY
    scroll.scrollWheel(with: momStart)
    controller.mainWindow.setContentSize(NSSize(width: 1200, height: 780))
    for i in 81...95 { store.receive(.event(msg(Int64(i), "grown \(i)", turn: "t1"))) }
    rootSpy.reset()
    controller.mainWindow.sendEvent(momEnd)
    #expect(scroll.frame.height > smallH + 200 && rootSpy.writes.isEmpty && rootSpy.bounds.isEmpty && abs(scroll.contentView.bounds.minY - startY) < 0.5)

    // 2. Visit switch (long -> short) with deferred viewport enlargement while hidden: 1 placement write, no reentry.
    controller.mainWindow.setContentSize(NSSize(width: 1200, height: 480))
    liveScroll(scroll, to: scroll.legalBottom - 50)
    let hiddenHBefore = scroll.frame.height
    controller.selectSession("s2")
    #expect(scroll.isHidden)
    controller.mainWindow.setContentSize(NSSize(width: 1200, height: 780))
    #expect(scroll.frame.height == hiddenHBefore)
    rootSpy.reset()
    seedPage(controller, store, (1...5).map { msg(Int64($0), "short \($0)", session: "s2") }, hasOlder: false)
    #expect(!scroll.isHidden && scroll.frame.height > hiddenHBefore + 200)
    #expect(!rootSpy.reconcilingBoundsBeforeWrite.isEmpty && rootSpy.writes.count == 1)

    // 3. DiffViewController: lazy loading, 1-write top-align, momentum freeze, Find typing preserving nil,
    // width reflow anchor, viewDidHide via ancestor diff.view.isHidden, jumpToPlan in 1 root write + Find backfill!
    controller.selectSession("s1")
    seedPage(controller, store, [turnStart(0, "t1"), planEvt] + (2...80).map { msg(Int64($0), "row \($0)", turn: "t1") }, hasOlder: true)
    let patchLines = (1...120).map { "+line \($0) \(($0 == 90) ? "diffneedle" : String(repeating: "word ", count: 12))" }.joined(separator: "\n")
    let parsed = ParsedDiff(.with { $0.unifiedDiff = "diff --git a/f b/f\n--- a/f\n+++ a/f\n@@ -1,1 +1,120 @@\n" + patchLines + "\n" })
    diffSpy.reset()
    controller.openDiff(RawUTF8("f"))
    controller.render()
    #expect(diffSpy.writes.isEmpty && diff.scroll.isHidden)
    controller.setTestDiffLoaded(RawUTF8("f"), parsed)
    try #require(controller.showDiff && !diff.scroll.isHidden && root.scroll.isHidden && diffSpy.writes.count == 1)

    diffSpy.reset()
    controller.render()
    #expect(diffSpy.writes.isEmpty && diffSpy.bounds.isEmpty)

    // Width reflow preserves detached top line in Diff.
    liveScroll(diff.scroll, to: 400)
    let diffAnchorBefore = diff.text.layoutManager!.characterIndexForGlyph(at:
        diff.text.layoutManager!.glyphRange(forBoundingRect: NSRect(x: 0, y: 400 - 16, width: diff.text.textContainer!.size.width, height: 20), in: diff.text.textContainer!).location)
    controller.mainWindow.setContentSize(NSSize(width: 860, height: 780))
    let diffAnchorAfter = diff.text.layoutManager!.characterIndexForGlyph(at:
        diff.text.layoutManager!.glyphRange(forBoundingRect: NSRect(x: 0, y: diff.scroll.contentView.bounds.minY - 16, width: diff.text.textContainer!.size.width, height: 20), in: diff.text.textContainer!).location)
    #expect(abs(diffAnchorAfter - diffAnchorBefore) < 200)
    controller.mainWindow.setContentSize(NSSize(width: 1200, height: 780))

    // DiffTextView keyboard nav routes through TranscriptScroll and is gated during momentum.
    diff.text.scrollToEndOfDocument(nil)
    #expect(diff.scroll.following && abs(diff.scroll.contentView.bounds.minY - diff.scroll.legalBottom) < 0.5)
    diff.text.scrollToBeginningOfDocument(nil)
    #expect(!diff.scroll.following && diff.scroll.contentView.bounds.minY == 0)
    let space = try keyEvent(controller.mainWindow, code: 49, chars: " ")
    let shiftSpace = try keyEvent(controller.mainWindow, code: 49, chars: " ", flags: .shift)
    diff.text.keyDown(with: space)
    let afterSpaceY = diff.scroll.contentView.bounds.minY
    #expect(afterSpaceY > 100)
    diff.text.keyDown(with: shiftSpace)
    #expect(diff.scroll.contentView.bounds.minY == 0)
    diff.scroll.scrollWheel(with: momStart)
    diff.text.keyDown(with: space)
    #expect(diff.scroll.contentView.bounds.minY == 0) // Rejected during momentum!
    controller.mainWindow.sendEvent(momEnd)

    // Diff momentum freezes Find typing (`activeIndex: nil`, `"0 of N"`), rejects jumpToPlan, clears via ancestor hide on exitDiff!
    diff.scroll.scrollWheel(with: momStart)
    controller.jumpToPlan("p1")
    #expect(controller.showDiff) // Rejected during diff momentum!
    diffSpy.reset()
    controller.run(.find)
    let diffFindField = try #require(controller.fields[.title])
    diffFindField.stringValue = "diffneedle"
    controller.controlTextDidChange(Notification(name: NSControl.textDidChangeNotification, object: diffFindField))
    #expect(controller.overlay == .find(query: "diffneedle", activeIndex: nil) && controller.findCount == 0 && diffSpy.writes.isEmpty)
    controller.mainWindow.sendEvent(momEnd)
    #expect(controller.findCount == 1 && controller.overlay == .find(query: "diffneedle", activeIndex: nil))
    #expect(controller.mainWindow.strip.labels.contains("0 of 1") && diffSpy.writes.isEmpty)
    // Single-match ⌘G works in Diff!
    controller.moveMatch(1)
    #expect(diffSpy.writes.count == 1 && controller.overlay == .find(query: "diffneedle", activeIndex: 0))
    #expect(controller.mainWindow.strip.labels.contains("1 of 1"))

    // Ancestor hide (`diff.view.isHidden = true`) clears diff.scroll momentum via viewDidHide().
    diff.scroll.scrollWheel(with: momStart)
    try #require(diff.scroll.momentum)
    controller.exitDiff()
    #expect(!controller.showDiff && !diff.scroll.momentum && !diff.scroll.isNativeMotionActive)
    controller.dismissOverlay()

    // jumpToPlan exiting Diff with active Find overlay on hasOlder == true: 1 root write, 0 diff writes, resumes Find backfill!
    controller.openDiff(RawUTF8("f"))
    controller.setTestDiffLoaded(RawUTF8("f"), parsed)
    controller.setOverlay(.find(query: "older-only", activeIndex: nil))
    controller.mainWindow.diff.render(controller)
    rootSpy.reset()
    diffSpy.reset()
    controller.jumpToPlan("p1")
    #expect(!controller.showDiff && !root.scroll.isHidden && rootSpy.writes.count == 1 && diffSpy.writes.isEmpty && !root.scroll.following)
    await Task.yield()
    if case .older = store.selectedDocument?.activeLoad { } else { Issue.record("expected jumpToPlan to resume Find backfill") }
    controller.dismissOverlay()

    // 4. aux lazy allocation, scope switch X -> Y, shared motion freeze, Home/End/⌘↓, and preserved hidden root!
    let scopedEvents = (101...150).map { msg(Int64($0), "scope x \($0)", scope: "sx") } +
        (151...190).map { msg(Int64($0), "scope y \($0)", scope: "sy") }
    seedPage(controller, store, [turnStart(0, "t1"), planEvt] + (2...80).map { msg(Int64($0), "row \($0)", turn: "t1") } + scopedEvents, hasOlder: false)
    liveScroll(root.scroll, to: 300)
    let savedRootFrame = root.scroll.frame, savedRootY = root.scroll.contentView.bounds.minY
    #expect(controller.mainWindow.transcript.aux == nil)
    controller.inspectScope("sx")
    let auxX = try #require(controller.mainWindow.transcript.aux)
    #expect(root.scroll.isHidden && !auxX.scroll.isHidden && auxX.scroll.following)

    // Home / End / ⌘↓ work on aux while Find is open and not editing.
    let home = try keyEvent(controller.mainWindow, code: 115, chars: "\u{f729}")
    let end = try keyEvent(controller.mainWindow, code: 119, chars: "\u{f72b}")
    controller.mainWindow.makeFirstResponder(nil)
    #expect(controller.key(home) && !auxX.scroll.following && auxX.scroll.contentView.bounds.minY == 0)
    controller.setOverlay(.find(query: "scope x 120", activeIndex: 0))
    controller.mainWindow.transcript.reconcileFind()
    #expect(controller.canRunCommand(.tail))
    controller.run(.tail)
    #expect(auxX.scroll.following)
    #expect(controller.key(home) && !auxX.scroll.following)
    #expect(controller.key(end) && auxX.scroll.following)
    controller.dismissOverlay()

    // Switching scope X -> Y recreates aux cleanly, including canonically equivalent byte-distinct scope IDs (I10).
    controller.inspectScope("sy")
    let auxY = try #require(controller.mainWindow.transcript.aux)
    #expect(auxY !== auxX && auxY.scopeID == RawUTF8("sy") && auxY.scroll.following)
    let nfcScope = "\u{00e9}", nfdScope = "e\u{0301}"
    _ = store.mergeSelectedEvents([msg(191, "nfc body", scope: nfcScope), msg(192, "nfd body", scope: nfdScope)])
    controller.render()
    controller.inspectScope(nfcScope)
    let auxNFC = try #require(controller.mainWindow.transcript.aux)
    try #require(auxNFC.scopeID == RawUTF8(nfcScope) && auxNFC.storage.string.contains("nfc body"))
    controller.inspectScope(nfdScope)
    let auxNFD = try #require(controller.mainWindow.transcript.aux)
    #expect(auxNFD !== auxNFC && auxNFD.scopeID == RawUTF8(nfdScope) && auxNFD.storage.string.contains("nfd body"))
    #expect(!auxNFD.storage.string.contains("nfc body"))

    // Exiting scope discards aux and restores preserved root untouched!
    controller.exitScope()
    #expect(controller.mainWindow.transcript.aux == nil && !root.scroll.isHidden)
    #expect(root.scroll.frame == savedRootFrame && abs(root.scroll.contentView.bounds.minY - savedRootY) < 0.5)

    // Uncommitted session with inspectScope set does NOT allocate aux until page 1 commits!
    controller.selectSession("s2")
    controller.inspectScope("s2-sub")
    #expect(controller.mainWindow.transcript.aux == nil)
    seedPage(controller, store, (1...20).map { msg(Int64($0), "s2 sub \($0)", session: "s2", scope: "s2-sub") }, hasOlder: false)
    let auxS2 = try #require(controller.mainWindow.transcript.aux)
    #expect(!auxS2.scroll.isHidden && auxS2.scroll.following)
}

@Test @MainActor func savedPositionsPlacementTiersTailAnchorsAndStaleNearTop() async throws {
    let (controller, store) = makeHarness()
    defer { controller.disconnect(); controller.mainWindow.close() }
    let root = controller.mainWindow.transcript.root
    let scroll = root.scroll
    let spy = ScrollSpy(scroll)

    // 1. Detached streaming partial over 500 scoped events (lastEventSeq == 510):
    // prepending older root message seq 10 must NOT steal tail anchor!
    controller.selectSession("s1")
    seedPage(controller, store, (11...510).map { msg(Int64($0), "sub \($0)", scope: "sub") }, hasOlder: true)
    var p = msg(0, String(repeating: "streaming line\n", count: 80))
    p.message.partial = true
    store.receive(.event(p))
    controller.mainWindow.transcript.cancelPartialTask()
    controller.mainWindow.transcript.reconcileRoot()
    try #require(root.displayedFeed.lastEventSeq == 510 && root.item(.partial(.assistant)) != nil)
    liveScroll(scroll, to: 120)
    let partialBefore = try #require(root.item(.partial(.assistant)))
    let offBefore = root.rect(partialBefore.range).minY - scroll.contentView.bounds.minY
    _ = store.mergeSelectedEvents([msg(10, "older root assistant")])
    controller.render()
    let partialAfter = try #require(root.item(.partial(.assistant)))
    let offAfter = root.rect(partialAfter.range).minY - scroll.contentView.bounds.minY
    #expect(abs(offAfter - offBefore) < 0.5 && root.item(.text(10, 0)) != nil)

    // 2. Partial .replaced preserves markdown line offset; .cleared does NOT jump into a later turn's fresh partial;
    //    EOF-cut footer band survives rekeying + prepend; holdDocument freezes displayedFeed across reconnect .sync!
    seedPage(controller, store, (1...40).map { msg(Int64($0), "durable \($0)") }, hasOlder: false)
    let mdBody = (1...60).map { "paragraph line \($0) with **emphasis** and text" }.joined(separator: "\n\n")
    var pRep = msg(0, mdBody)
    pRep.message.partial = true
    store.receive(.event(pRep))
    controller.mainWindow.transcript.cancelPartialTask()
    controller.mainWindow.transcript.reconcileRoot()
    let partialRep = try #require(root.item(.partial(.assistant)))
    let targetNeedle = "paragraph line 30"
    let needleOffset = (partialRep.fragment.text as NSString).range(of: targetNeedle).location
    try #require(needleOffset != NSNotFound)
    let needleRect = root.rect(NSRange(location: partialRep.range.location + needleOffset, length: 1))
    liveScroll(scroll, to: needleRect.minY)
    store.receive(.event(msg(41, mdBody)))
    #expect(root.item(.partial(.assistant)) == nil && root.item(.text(41, 0)) != nil)
    let committedFrag = try #require(root.fragments.first { $0.fragment.text.contains(targetNeedle) })
    let committedRect = root.rect(committedFrag.range)
    #expect(!scroll.following && abs(committedRect.minY - scroll.contentView.bounds.minY) < 2.0)

    // Cancelled partial with no replacement preserves clamped scroll with ZERO writes and ignores a later turn's partial!
    var p2 = msg(0, String(repeating: "long partial\n", count: 80))
    p2.message.partial = true
    store.receive(.event(p2))
    controller.mainWindow.transcript.cancelPartialTask()
    controller.mainWindow.transcript.reconcileRoot()
    let partial2 = try #require(root.item(.partial(.assistant)))
    liveScroll(scroll, to: root.rect(partial2.range).minY + 40)
    spy.reset()
    store.receive(.event(turnEnd(42, "t")))
    #expect(abs(scroll.contentView.bounds.minY - scroll.legalBottom) < 0.5 && spy.writes.isEmpty)

    // EOF-cut footer band rekeyed by subsequent events + prepend keeps detached footer anchored.
    let footerEvents = [turnStart(10, "tf"), msg(11, "q", role: .user, turn: "tf"),
                        msg(12, String(repeating: "ans\n", count: 40), turn: "tf"), turnEnd(13, "tf")] +
        (14...50).map { msg(Int64($0), "after \($0)") }
    seedPage(controller, store, footerEvents, hasOlder: true)
    let oldFooter = try #require(root.fragments.first { if case .band(.footer, _) = $0.fragment.id { true } else { false } })
    liveScroll(scroll, to: root.bandRect(oldFooter, at: root.origin).minY + 4)
    let footerOffBefore = root.bandRect(oldFooter, at: root.origin).minY - scroll.contentView.bounds.minY
    // Rekey footer endSeq (turnEnd 15 > 13) AND prepend older events 1...9 concurrently.
    let updatedFooterEvents = (1...9).map { msg(Int64($0), "pre \($0)") } +
        [turnStart(10, "tf"), msg(11, "q", role: .user, turn: "tf"),
         msg(12, String(repeating: "ans\n", count: 40), turn: "tf"),
         msg(14, "late tool note", turn: "tf"), turnEnd(15, "tf")] +
        (16...50).map { msg(Int64($0), "after \($0)") }
    seedPage(controller, store, updatedFooterEvents, hasOlder: false)
    let newFooter = try #require(root.fragments.first { if case .band(.footer, 15) = $0.fragment.id { true } else { false } })
    let footerOffAfter = root.bandRect(newFooter, at: root.origin).minY - scroll.contentView.bounds.minY
    #expect(abs(footerOffAfter - footerOffBefore) < 2.0)

    // A consumed interjection anchors the viewport as the ephemeral live tail becomes a partial.
    let momStart = try wheelEvent(dy: -5, momentum: 1)
    let momEnd = try wheelEvent(dy: 0, momentum: 3)
    let text = (1...80).map { "steer line \($0)" }.joined(separator: "\n")
    var steer = msg(20, text, role: .user, turn: "t-live")
    steer.message.inputID = "taken"
    seedPage(controller, store, [turnStart(10, "t-live"), msg(11, "prompt", role: .user, turn: "t-live"),
                                 msg(12, "work", role: .thought, turn: "t-live"), steer], hasOlder: true)
    let prompt = try #require(root.item(.text(20, 0)))
    #expect(prompt.fragment.box == .user && prompt.fragment.isWorking && root.fragments.last?.fragment.band == .liveAnchor)
    liveScroll(scroll, to: root.rect(prompt.range).minY + 40)
    let promptOffset = root.rect(prompt.range).minY - scroll.contentView.bounds.minY
    scroll.scrollWheel(with: momStart)
    _ = store.mergeSelectedEvents((1...8).map { msg(Int64($0), "older \($0)") })
    var livePartial = msg(0, "live partial replaces anchor")
    livePartial.message.partial = true
    store.receive(.event(livePartial))
    controller.mainWindow.transcript.cancelPartialTask()
    controller.mainWindow.sendEvent(momEnd)
    let afterSteer = try #require(root.item(.text(20, 0)))
    let offsetAfter = root.rect(afterSteer.range).minY - scroll.contentView.bounds.minY
    #expect(root.item(.partial(.assistant)) != nil && abs(offsetAfter - promptOffset) < 2.0)

    // holdDocument during reconnect .sync holds displayedFeed coherent across window resize!
    let seqBeforeSync = root.displayedFeed.lastEventSeq
    store.selectedDocument?.activeLoad = .sync(task: Task {}, pendingLive: [])
    #expect(store.isSyncing)
    _ = store.mergeSelectedEvents([msg(99, "uncommitted gap")])
    controller.mainWindow.setContentSize(NSSize(width: 1100, height: 800))
    #expect(root.displayedFeed.lastEventSeq == seqBeforeSync) // Held coherent during .sync!
    store.selectedDocument?.activeLoad = nil
    controller.render()
    #expect(root.displayedFeed.lastEventSeq == 99)
    controller.mainWindow.setContentSize(NSSize(width: 1280, height: 800))

    // 3. I8 Tier 1 savedPositions across width reflow + epoch uses displayedFeed.lastEventSeq (NOT live attentionSeq!)
    // + frozen A1 -> B -> uncommitted A3 departure never overwrites A1's savedPosition.
    let longPara = String(repeating: "word ", count: 120)
    let reflowEvents = (1...60).map { msg(Int64($0), $0 == 8 ? longPara : "short \($0)") }
    seedPage(controller, store, reflowEvents, hasOlder: false)
    let frag8 = try #require(root.item(.text(8, 0)))
    let r8 = root.rect(frag8.range)
    liveScroll(scroll, to: r8.minY + r8.height * 0.5)
    // Open Diff to freeze root at epoch 60, then attention 70 arrives on s1 while frozen behind Diff!
    controller.openDiff(RawUTF8("f"))
    store.receive(.sessionUpsert(session("s1", attention: 70, ack: 0)))
    controller.selectSession("s2")
    let saved1 = try #require(controller.savedPositions["s1"])
    #expect(saved1.epoch == 60) // displayedFeed.lastEventSeq, NOT 70!
    if case .fragment(let id, let frac) = saved1.target {
        #expect(id == .text(8, 0) && abs(frac - 0.5) < 0.05)
    } else { Issue.record("expected saved .text(8, 0)") }

    // Because attention 70 > saved epoch 60, returning to s1 picks Tier 3 .attention(70), NOT stale saved!
    controller.selectSession("s1")
    #expect(store.selectedDocument?.initialPlacement == .attention(seq: 70))
    // Depart uncommitted s1 -> must NOT overwrite savedPositions["s1"]!
    controller.selectSession("s2")
    #expect(controller.savedPositions["s1"]?.epoch == 60)

    // Reset s1 attention back to 60 -> Tier 1 restores exact fraction ~0.5 even after narrowing window!
    store.receive(.sessionUpsert(session("s1", attention: 60, ack: 60)))
    controller.mainWindow.setContentSize(NSSize(width: 820, height: 800))
    controller.selectSession("s1")
    if case .saved(let id, let frac) = store.selectedDocument?.initialPlacement {
        #expect(id == .text(8, 0) && abs(frac - 0.5) < 0.05)
    } else { Issue.record("expected Tier 1 .saved placement") }
    seedPage(controller, store, reflowEvents, hasOlder: false)
    let r8Narrow = root.rect(try #require(root.item(.text(8, 0))).range)
    try #require(r8Narrow.height > r8.height)
    let expectedY = r8Narrow.minY + r8Narrow.height * 0.5
    #expect(!scroll.following && abs(scroll.contentView.bounds.minY - expectedY) < 2.0)
    controller.mainWindow.setContentSize(NSSize(width: 1280, height: 800))

    // 4. Tier 2 (waiting -> .tail) and Tier 3 (.attention -> turn.answer[0] detached mid-transcript & near-bottom following).
    var sWait = session("s2", phase: .awaitingInteraction, attention: 5, ack: 0)
    sWait.pendingInteractions = [.with { $0.sessionID = "s2"; $0.providerRequestID = "w"; $0.isBlocking = true }]
    store.receive(.sessionUpsert(sWait))
    controller.selectSession("s2")
    #expect(store.selectedDocument?.initialPlacement == .tail)

    let attnEvents = [turnStart(1, "t1", session: "s3"), msg(2, "prompt", session: "s3", role: .user, turn: "t1"),
                      msg(3, "thinking", session: "s3", role: .thought, turn: "t1"),
                      msg(4, "first answer line", session: "s3", turn: "t1"),
                      turnEnd(5, "t1", session: "s3")] + (6...70).map { msg(Int64($0), "after \($0)", session: "s3") }
    store.receive(.sessionUpsert(session("s3", attention: 5, ack: 0)))
    controller.selectSession("s3")
    #expect(store.selectedDocument?.initialPlacement == .attention(seq: 5))
    seedPage(controller, store, attnEvents, hasOlder: false)
    let ansRect = root.rect(try #require(root.item(.text(4, 0))).range)
    #expect(!scroll.following && abs(scroll.contentView.bounds.minY - ansRect.minY) < 1.0)

    // Implicit snapshot clear captures departing visit via visitID &- 1.
    liveScroll(scroll, to: 300)
    #expect(controller.savedPositions["s3"] == nil)
    store.receive(.snapshot(.with {
        $0.latestSeq = 2000
        $0.hosts = [Skid_V1_HostInfo.with { $0.hostID = "host"; $0.online = true }]
        $0.sessions = [session("s1"), session("s2")] // s3 removed!
    }))
    let savedS3 = try #require(controller.savedPositions["s3"])
    #expect(store.selectedSessionID == nil && scroll.isHidden && savedS3.epoch == 70)

    // 5. Stale-visit near-top live scroll must NOT trigger loadOlder on a newly committed visit with hasOlder == true (I9).
    controller.selectSession("s1")
    seedPage(controller, store, (1...50).map { msg(Int64($0), "a \($0)") }, hasOlder: true)
    liveScroll(scroll, to: 50)
    try #require(scroll.contentView.bounds.minY <= 200)
    // Enqueue near-top loadOlder Task capturing s1's visitID, then synchronously switch & commit s2 with hasOlder == true!
    NotificationCenter.default.post(name: NSScrollView.didLiveScrollNotification, object: scroll)
    controller.selectSession("s2")
    seedPage(controller, store, (1...50).map { msg(Int64($0), "b \($0)", session: "s2") }, hasOlder: true)
    try #require(store.selectedDocument?.hasOlder == true && store.selectedDocument?.activeLoad == nil)
    await Task.yield()
    await Task.yield()
    if case .older = store.selectedDocument?.activeLoad { Issue.record("stale visit must not trigger loadOlder") }
    // Also verify synchronous guard when root still holds prior visit while s1 is uncommitted.
    controller.selectSession("s1")
    try #require(root.displayedVisitID != store.visitID)
    NotificationCenter.default.post(name: NSScrollView.didLiveScrollNotification, object: scroll)
    await Task.yield()
    if case .older = store.selectedDocument?.activeLoad { Issue.record("uncommitted visit must not trigger loadOlder") }
}

@Test @MainActor func heavy500EventPathADohertyBudget() throws {
    let (controller, store) = makeHarness()
    defer { controller.disconnect(); controller.mainWindow.close() }
    let window = controller.mainWindow, root = window.transcript.root, scroll = root.scroll
    let image = window.root.bitmapImageRepForCachingDisplay(in: window.root.bounds)!

    func timed(_ name: String, _ work: () throws -> Void) rethrows {
        let elapsed = try ContinuousClock().measure {
            try work()
            window.root.layoutSubtreeIfNeeded()
            window.root.displayIfNeeded()
            window.root.cacheDisplay(in: window.root.bounds, to: image)
        }
        print("PathA-500 \(name): \(elapsed)")
        #expect(elapsed <= .milliseconds(400), "\(name) exceeded 400ms doherty budget: \(elapsed)")
    }

    // Build representative heavy 500-event Path A page: user prompts, thoughts, tool calls, tables, code, footers.
    var events: [Skid_V1_SessionEvent] = []
    var seq: Int64 = 100
    for t in 1...50 {
        let tid = "t\(t)"
        events.append(turnStart(seq, tid)); seq += 1
        events.append(msg(seq, "user prompt \(t) asking about architecture", role: .user, turn: tid)); seq += 1
        events.append(msg(seq, "reasoning step \(t) with **bold** and `code`", role: .thought, turn: tid)); seq += 1
        for k in 1...3 {
            events.append(.with {
                $0.sessionID = "s1"; $0.seq = seq; $0.tsUnixMs = seq * 1000; $0.turnID = tid
                $0.itemID = "\(tid)_tool_\(k)"; $0.toolCall.toolName = k == 1 ? "read" : "bash"
                $0.toolCall.summary = "src/file_\(t)_\(k).swift"; $0.toolCall.status = .completed
            }); seq += 1
        }
        let body: String
        if t % 5 == 0 {
            body = "## section \(t)\n\n| col a | col b | col c |\n| --- | --- | --- |\n| r1 | 42 | ok |\n| r2 | 99 | done |"
        } else if t % 3 == 0 {
            body = "summary \(t) with needle-token\n\n~~~swift\nfunc f\(t)() -> Int { return \(t) }\n~~~"
        } else {
            body = "answer paragraph \(t) with enough prose to wrap across lines cleanly."
        }
        events.append(msg(seq, body, turn: tid)); seq += 1
        if t < 50 {
            events.append(turnEnd(seq, tid)); seq += 1
        }
        // Pad to ~500 events total (50 * 10 = 500).
        while events.count < t * 10 {
            events.append(.with { $0.sessionID = "s1"; $0.seq = seq; $0.tsUnixMs = seq * 1000; $0.usageUpdated.contextUsed = seq }); seq += 1
        }
    }
    try #require(events.count == 500)

    controller.selectSession("s1")
    timed("initial 500-event load") {
        seedPage(controller, store, events, hasOlder: true)
    }
    try #require(!scroll.isHidden && scroll.following && root.fragments.count > 100)

    timed("streaming partial paint") {
        var delta = msg(0, "streaming final answer chunk with words")
        delta.message.partial = true
        store.receive(.event(delta))
        window.transcript.cancelPartialTask()
        window.transcript.reconcileRoot()
    }

    timed("0.5s clock tick") {
        window.transcript.activeSurface.tick(now: Int64(Date().timeIntervalSince1970 * 1000) + 1000)
    }

    liveScroll(scroll, to: 400)
    timed("prepend older 50 events") {
        let older = (1...50).map { msg(Int64($0), "older history \($0)") }
        _ = store.mergeSelectedEvents(older)
        controller.render()
    }

    timed("find query + reveal") {
        controller.setOverlay(.find(query: "needle-token", activeIndex: 0))
        controller.render(nav: .find)
    }
    #expect(controller.findCount >= 10)
    controller.dismissOverlay()

    // Settle turn 50 so thaw exercises the true O(1) settled no-op fast path!
    store.receive(.event(msg(seq, "streaming final answer chunk with words", turn: "t50")))
    store.receive(.event(turnEnd(seq + 1, "t50")))
    try #require(!root.hasLiveClock)
    controller.openDiff(RawUTF8("f"))
    controller.render()
    try #require(root.scroll.isHidden)
    let spy = ScrollSpy(scroll)
    timed("no-op thaw from Diff") {
        controller.exitDiff()
    }
    #expect(!root.scroll.isHidden && spy.writes.isEmpty && spy.bounds.isEmpty)
}
}
