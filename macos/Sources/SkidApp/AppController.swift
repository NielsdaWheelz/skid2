import AppKit
import SkidCore

enum OverlayMode: Equatable {
    case none
    case finder(query: String, highlightedID: String?)
    case find(query: String, activeIndex: Int?)
    case rename(text: String, original: String)
    case armedClose
}

enum StatusNotice: Equatable {
    case error(String), info(String)
    var text: String { switch self { case .error(let s), .info(let s): s } }
}

enum NarrowPane { case auto, none, left, right }
enum ManifestField { case terminal, editor, host, profile, dir, worktree, model, effort, parent }
enum FocusTarget: Hashable {
    case hub, composer, question(itemIndex: Int, optionIndex: Int?), manifest(ManifestField), finder, title
}

enum DiffLoad<Value> { case loading, loaded(Value), failed(String) }

struct ActiveDiffState {
    var listing = DiffLoad<DiffListingMetadata>.loading
    var openFile: (path: RawUTF8, load: DiffLoad<ParsedDiff>)?
}

struct NewSessionComposer { var buffer = ComposerBuffer(), manifest = DraftManifest() }

struct SavedPosition: Equatable {
    enum Target: Equatable { case tail, fragment(FragmentID, Double) }
    let epoch: Int64
    let target: Target
}

struct SessionComposer {
    var buffer = ComposerBuffer()
    var stagedModel = "", stagedEffort = ""
    var recallCursor: RecallCursor?
}

@MainActor final class AppController: NSObject, NSApplicationDelegate, NSWindowDelegate {
    lazy var mainWindow = MainWindowController(self)
    private let windowActive: @MainActor (MainWindowController) -> Bool

    private let pointerState: @MainActor (MainWindowController) -> FooterHover?

    init(windowActive: @escaping @MainActor (MainWindowController) -> Bool = {
        NSApp.isActive && $0.isKeyWindow && $0.isVisible && !$0.isMiniaturized
    }, pointerState: @escaping @MainActor (MainWindowController) -> FooterHover? = { w in
        w.isVisible ? FooterHover(windowPoint: w.mouseLocationOutsideOfEventStream, optionHeld: NSEvent.modifierFlags.contains(.option)) : nil
    }) {
        self.windowActive = windowActive
        self.pointerState = pointerState
    }

    var fields: [FocusTarget: NSTextField] = [:]
    var hubURL = (ProcessInfo.processInfo.environment["SKID_HUB_URL"] ?? UserDefaults.standard.string(forKey: "hubURL") ?? "")
        .trimmingCharacters(in: .whitespacesAndNewlines)
    private(set) var store: SkidStore?
    private var runTask, diffTask: Task<Void, Never>?
    private var rendering = false
    var attachmentReadTail: Task<Void, Never>?
    let notifications = NotificationController()
    let localMachineID = platformUUID()
    let editors = EditorApp.discover()
    let terminalAppURL = terminalURL()
    private(set) var isMainWindowKey = false
    var focus: FocusTarget?
    var statusNotice: StatusNotice? {
        didSet {
            guard statusNotice != oldValue else { return }
            if store == nil { mainWindow.connect.render(self, layout) }
            else if inspectedScope != nil { mainWindow.strip.render(self, layout) }
            else { mainWindow.dock.status() }
        }
    }
    private(set) var overlay = OverlayMode.none
    private(set) var sessionList = buildSessionList(sessions: [:]) { didSet { mainWindow.sessions.reload() } }
    private(set) var activeDiff = ActiveDiffState()
    private(set) var inspectedScope: RawUTF8?
    private(set) var savedPositions: [String: SavedPosition] = [:]
    private(set) var returnOrigin: ReturnOrigin?
    private var pendingStartedID: String?
    var leftWanted = true, rightWanted = true, narrowPane = NarrowPane.auto, draftManifestForced = false
    var expandedFinishedParents: Set<String> = [], showSettled = false
    var newDraft = NewSessionComposer() { didSet { pendingStartedID = nil } }
    var sessionDrafts: [String: SessionComposer] = [:]
    private(set) var interactions: [String: InteractionDraft] = [:]

    var selectedSession: Skid_V1_Session? { store?.selectedSession }
    var highlightedID: String? { if case .finder(_, let id) = overlay { id } else { nil } }
    var finderQuery: String? { if case .finder(let query, _) = overlay { query } else { nil } }
    var showDiff: Bool { activeDiff.openFile != nil }
    var waitingCount: Int { sessionList.waitingSessionOrder.count }
    var activeCard: InteractionDraft? {
        inspectedScope == nil ? selectedSession?.answerableCard.flatMap { interactions[interactionKey($0)] } : nil
    }
    var canSettle: Bool {
        guard let store, store.connection == .connected, inspectedScope == nil else { return false }
        switch overlay {
        case .none, .armedClose: break
        default: return false
        }
        return selectedSession.map { $0.isHumanOwned && ($0.isOpen || $0.needsMe) } == true
    }
    var draftTitle: String {
        let words = sanitizeTitleInput(newDraft.buffer.text.replacingOccurrences(of: "\n", with: " "))
        return words.isEmpty ? "new session" : words
    }
    var isFindOpen: Bool { if case .find = overlay { true } else { false } }
    var findCount: Int {
        guard case .find(let query, _) = overlay, !query.isEmpty else { return 0 }
        return showDiff ? mainWindow.diff.findCount(forQuery: query) : mainWindow.transcript.findCount(forQuery: query)
    }

    func applicationDidFinishLaunching(_ notification: Notification) {
        notifications.start(controller: self)
        let nc = NotificationCenter.default
        nc.addObserver(self, selector: #selector(menuBegan), name: NSMenu.didBeginTrackingNotification, object: nil)
        nc.addObserver(self, selector: #selector(menuEnded), name: NSMenu.didEndTrackingNotification, object: nil)
        nc.addObserver(self, selector: #selector(clockChanged), name: .NSSystemClockDidChange, object: nil)
        nc.addObserver(self, selector: #selector(clockChanged), name: .NSSystemTimeZoneDidChange, object: nil)
        NSWorkspace.shared.notificationCenter.addObserver(self, selector: #selector(didWake), name: NSWorkspace.didWakeNotification, object: nil)
        if let url = httpURL(hubURL) { connect(url, save: false) }
        showMainWindow()
    }
    func applicationWillTerminate(_ notification: Notification) { disconnect() }
    func applicationShouldHandleReopen(_ sender: NSApplication, hasVisibleWindows flag: Bool) -> Bool {
        showMainWindow()
        return true
    }
    func showMainWindow() {
        if mainWindow.isMiniaturized { mainWindow.deminiaturize(nil) }
        mainWindow.makeKeyAndOrderFront(nil)
        NSApp.activate()
        render()
    }
    func applicationDidBecomeActive(_ notification: Notification) { visibility() }
    func applicationDidResignActive(_ notification: Notification) { visibility(false) }
    func windowDidBecomeKey(_ notification: Notification) { visibility() }
    func windowDidResignKey(_ notification: Notification) { visibility(false) }
    func windowWillClose(_ notification: Notification) { visibility(false, hiding: true) }
    func windowDidMiniaturize(_ notification: Notification) { visibility(false, hiding: true) }
    func windowDidDeminiaturize(_ notification: Notification) { visibility() }
    private func visibility(_ showing: Bool = true, hiding: Bool = false) {
        let wasKey = isMainWindowKey
        isMainWindowKey = showing && windowActive(mainWindow)
        if !isMainWindowKey {
            if case .armedClose = overlay { overlay = .none }
            // AppKit still reports a visible window during windowWillClose.
            if hiding { mainWindow.sessions.hideFooter(); return }
            mainWindow.sessions.footer.track(nil)
        }
        render()
        if !wasKey && isMainWindowKey { menuEnded() }
    }

    @objc func menuBegan() {
        mainWindow.sessions.footer.track(nil)
        disarmClose()
    }

    @objc func menuEnded() {
        let w = mainWindow
        w.sessions.footer.track(w.showSidebar && w.windowRenderable && isMainWindowKey ? pointerState(w) : nil)
    }

    @objc private func clockChanged() {
        mainWindow.sessions.refreshClock()
    }

    func connect(_ url: URL, save: Bool = true) {
        guard self.store == nil else { return }
        hubURL = url.absoluteString
        if save { UserDefaults.standard.set(hubURL, forKey: "hubURL") }
        let store = SkidStore(client: SkidClient(baseURL: url)) { [weak self] in self?.onEvent($0) }
        self.store = store
        focus = .composer
        runTask = Task { await listen(store) }
        render()
    }

    private func listen(_ store: SkidStore) async {
        await store.run()
        if !Task.isCancelled, case .reconnecting(let reason) = store.connection {
            disconnect()
            statusNotice = .error(reason)
        }
    }

    func disconnect() {
        runTask?.cancel()
        runTask = nil
        attachmentReadTail?.cancel()
        attachmentReadTail = nil
        resetDiff()
        endVisit()
        savedPositions = [:]
        mainWindow.transcript.reset()
        overlay = .none
        store = nil
        newDraft = NewSessionComposer()
        sessionDrafts = [:]
        interactions = [:]
        returnOrigin = nil
        sessionList = buildSessionList(sessions: [:])
        mainWindow.dock.stopClock()
        statusNotice = nil
        draftManifestForced = false
        expandedFinishedParents = []
        showSettled = false
        notifications.syncSessions(waiting: 0, pending: nil)
        render()
    }

    @objc private func didWake(_ notification: Notification) {
        mainWindow.sessions.refreshClock()
        guard let store, let old = runTask else { return }
        old.cancel()
        runTask = Task {
            await old.value
            guard !Task.isCancelled else { return }
            await store.client.resetConnections()
            await listen(store)
        }
    }

    func render(nav: SurfaceNav? = nil) {
        guard !rendering else { return }
        rendering = true
        defer { rendering = false }
        normalizeFocus()
        mainWindow.render(nav: nav)
    }

    func resumeFindBackfill() {
        guard let store, isFindOpen, !showDiff else { return }
        let visit = store.visitID
        Task {
            while self.store === store, self.isFindOpen, !self.showDiff, store.visitID == visit,
                  await store.loadOlder(forVisit: visit) {}
        }
    }

    func setOverlay(_ mode: OverlayMode) {
        let old = finderQuery
        if mode != .none { pendingStartedID = nil }
        overlay = mode
        if (old ?? "") != (finderQuery ?? "") { rebuildList() }
    }
    @objc func disarmClose() {
        if case .armedClose = overlay { overlay = .none; render() }
    }

    private func onEvent(_ event: SkidStoreEvent) {
        guard let store else { return }
        switch event {
        case .selectedPartialsChanged:
            mainWindow.transcript.partialsChanged()
        case .selectedDocumentChanged:
            render()
        case .connectionChanged:
            if store.connection != .connected { diffTask?.cancel(); diffTask = nil }
            render()
        case .notice(let notice):
            notifications.post(notice)
            guard notice.sessionID == store.selectedSessionID else { return }
            switch notice.kind {
            case .turnCompleted, .sessionExited: invalidateDiff(); render()
            default: break
            }
        case .hostsOrQuotasChanged(let host):
            if let host, host.online, selectedSession?.hostID.utf8.elementsEqual(host.hostID.utf8) == true { invalidateDiff() }
            render()
        case .sessionsChanged(let old, let snapshot):
            let session = selectedSession
            if old.map({ RawUTF8($0.effectiveDir) }) != session.map({ RawUTF8($0.effectiveDir) }) {
                if session == nil {
                    if let old { captureSavedPositionIfMatching(sessionID: old.sessionID, departingVisitID: store.visitID &- 1) }
                    endVisit()
                }
                resetDiff()
                invalidateDiff()
                if case .find = overlay { setOverlay(.none) }
            } else if snapshot { invalidateDiff() }

            if (session?.isOpen != true || old?.incarnation != session?.incarnation), case .rename = overlay {
                setOverlay(.none)
            }
            if case .armedClose = overlay, !canSettle { setOverlay(.none) }
            if case .question = focus, session?.answerableCard.map(interactionKey) != old?.answerableCard.map(interactionKey) { focusComposer() }
            var pending = [String: InteractionDraft]()
            for s in store.sessions.values where s.isOpen && s.isHumanOwned {
                for card in s.pendingInteractions {
                    let key = interactionKey(card)
                    pending[key] = interactions[key] ?? InteractionDraft(interaction: card)
                }
            }
            interactions = pending
            expandedFinishedParents = expandedFinishedParents.filter { store.sessions[$0] != nil }
            rebuildList()
            notifications.syncSessions(waiting: waitingCount, pending: Set(pending.keys))
            returnOrigin = reconcileReturnOrigin(returnOrigin, selectedSessionID: store.selectedSessionID, sessions: store.sessions)
            if let pid = pendingStartedID, store.sessions[pid] != nil { selectSession(pid) }
            if snapshot { resumeFindBackfill() }
            render()
        }
    }

    func rebuildList() { project(store?.selectedSessionID) }
    private func project(_ id: String?) {
        let pin = id == store?.selectedSessionID && id.flatMap { sessionList.rollups[$0]?.membership } == .live
        sessionList = buildSessionList(sessions: store?.sessions ?? [:], selectedSessionID: id, pinnedInLiveList: pin,
                                       expandedFinishedParents: expandedFinishedParents, showSettled: showSettled, filterQuery: finderQuery ?? "")
        if case .finder(let query, let id?) = overlay, !listedIDs.contains(id) {
            overlay = .finder(query: query, highlightedID: nil)
        }
    }
    var listedIDs: [String] {
        sessionList.rows.compactMap { if case .session(let id, _, _) = $0 { id } else { nil } }
    }

    private func discardMarkedText() {
        if let editor = mainWindow.firstResponder as? NSTextView, editor.hasMarkedText() {
            editor.inputContext?.discardMarkedText()
            editor.unmarkText()
        }
    }
    func inspectScope(_ id: String) {
        let key = RawUTF8(id)
        guard inspectedScope != key else { return }
        commitRename()
        setOverlay(.none)
        mainWindow.transcript.clearSelection()
        inspectedScope = key
        if showDiff { exitDiff() }
        else { focusComposer(); render() }
    }

    func exitScope() {
        guard inspectedScope != nil else { return }
        inspectedScope = nil
        mainWindow.transcript.clearSelection()
        statusNotice = nil
        focusComposer()
        render()
    }

    func computeInitialPlacement(for session: Skid_V1_Session) -> InitialPlacement {
        if let saved = savedPositions[session.sessionID], saved.epoch >= session.attentionSeq {
            switch saved.target {
            case .tail: return .tail
            case .fragment(let id, let frac): return .saved(fragmentID: id, offsetFraction: frac)
            }
        }
        if session.isWaiting { return .tail }
        if session.needsMe { return .attention(seq: session.attentionSeq) }
        return .tail
    }

    private func captureSavedPositionIfMatching(sessionID: String, departingVisitID: Int) {
        let root = mainWindow.transcript.root
        guard root.displayedVisitID == departingVisitID else { return }
        savedPositions[sessionID] = root.captureSavedPosition()
    }

    func jumpToPlan(_ requestID: String) {
        let root = mainWindow.transcript.root
        guard !root.scroll.isNativeMotionActive, !mainWindow.diff.scroll.isNativeMotionActive,
              showDiff || !root.scroll.isHidden,
              let plan = root.targetFeed.latestOpenPlan(requestID: requestID) else { return }
        if showDiff { exitDiff(explicitRootNav: .plan(plan.id)) }
        else { mainWindow.transcript.reconcileRoot(nav: .plan(plan.id)) }
    }

    private func endVisit() {
        inspectedScope = nil
        discardMarkedText()
        mainWindow.dock.editor.undoManager?.removeAllActions()
    }
    func selectSession(_ id: String?, origin: ReturnOrigin? = nil) {
        guard let store, id == nil || id.flatMap({ store.sessions[$0] }) != nil else { return }
        discardMarkedText()
        commitRename()
        pendingStartedID = nil
        statusNotice = nil
        returnOrigin = origin
        draftManifestForced = id == nil && (draftManifestForced || !layout.rightOpen)
        if id != store.selectedSessionID {
            if let oldID = store.selectedSessionID {
                captureSavedPositionIfMatching(sessionID: oldID, departingVisitID: store.visitID)
            }
            endVisit()
            overlay = .none
            resetDiff()
            project(id)
            focus = .composer
            let placement = id.flatMap { store.sessions[$0] }.map(computeInitialPlacement) ?? .tail
            store.selectSession(id, initialPlacement: placement)
            invalidateDiff()
            render()
        } else if inspectedScope != nil {
            setOverlay(.none)
            exitScope()
        } else { dismissOverlay() }
    }

    func blankDraft(child: Bool = false) {
        if child, let s = selectedSession, s.isOpen, newDraft.buffer.delivery != .sending {
            newDraft.manifest.parentID = s.sessionID
        }
        selectSession(nil, origin: enterBlankDraft(selectedSessionID: store?.selectedSessionID, returnOrigin: returnOrigin))
    }

    var nextWaiting: Skid_V1_Session? {
        let ids = sessionList.waitingSessionOrder
        guard let first = ids.first else { return nil }
        let next = selectedSession.flatMap { ids.firstIndex(of: $0.sessionID) }.map { ids[($0 + 1) % ids.count] }
        return store?.sessions[next ?? first]
    }

    func jumpWaiting() {
        guard let next = nextWaiting else { return }
        let origin = jumpToWaiting(selectedSessionID: store?.selectedSessionID, nextID: next.sessionID, returnOrigin: returnOrigin)
        selectSession(next.sessionID, origin: origin)
        if case .question(let prompt) = next.answerableCard?.kind, let first = prompt.items.first, !hasCollidingItemIDs(prompt) {
            focus = .question(itemIndex: 0, optionIndex: first.options.isEmpty ? nil : 0)
            render()
        }
    }

    func goBack() {
        let empty = newDraft.buffer.text.isEmpty && newDraft.buffer.attachments.isEmpty
        if let back = escapeReturn(selectedSessionID: store?.selectedSessionID, returnOrigin: returnOrigin, draftIsEmpty: empty) {
            selectSession(back.selectedSessionID, origin: back.returnOrigin)
        } else { focusComposer() }
    }

    private func resetDiff() {
        diffTask?.cancel()
        activeDiff = ActiveDiffState()
    }
    func openDiff(_ path: RawUTF8) {
        guard activeDiff.openFile?.path != path else { return }
        discardMarkedText()
        commitRename()
        setOverlay(.none)
        activeDiff.openFile = (path, .loading)
        focusComposer()
        invalidateDiff()
        render()
    }
    func exitDiff(explicitRootNav: SurfaceNav? = nil) {
        resetDiff()
        focusComposer()
        invalidateDiff()
        resumeFindBackfill()
        render(nav: explicitRootNav)
    }
    func refreshDiff() { activeDiff.openFile?.load = .loading; invalidateDiff(); render() }
    func invalidateDiff() {
        if case .loaded = activeDiff.openFile?.load { return }
        let path = activeDiff.openFile?.path
        if path == nil && !layout.rightOpen { return }
        diffTask?.cancel()
        if path == nil { activeDiff.listing = .loading }
        guard let store, let id = store.selectedSessionID, store.connection == .connected, hostOnline else { return }
        diffTask = Task {
            do {
                let payload = try await store.client.getDiff(.with {
                    $0.sessionID = id; $0.path = path?.raw ?? ""; $0.filesOnly = path == nil
                }).diff
                guard !Task.isCancelled else { return }
                activeDiff.listing = .loaded(DiffListingMetadata(payload))
                if path != nil { activeDiff.openFile?.load = .loaded(ParsedDiff(payload)) }
            } catch {
                guard !Task.isCancelled else { return }
                if path != nil { activeDiff.openFile?.load = .failed(error.localizedDescription) }
                else { activeDiff.listing = .failed(error.localizedDescription) }
            }
            render()
        }
    }

    #if DEBUG
    func attachTestStore(_ client: SkidClient) -> SkidStore {
        let store = SkidStore(client: client, reconnectDelay: .seconds(60)) { [weak self] in self?.onEvent($0) }
        self.store = store
        return store
    }
    func setTestDiffLoaded(_ path: RawUTF8, _ patch: ParsedDiff) {
        activeDiff.openFile = (path, .loaded(patch))
        render()
    }
    #endif
}

extension AppController {
    subscript(buffer id: String?) -> ComposerBuffer {
        get { id.map { sessionDrafts[$0]?.buffer ?? ComposerBuffer() } ?? newDraft.buffer }
        set {
            if let id { sessionDrafts[id, default: .init()].buffer = newValue }
            else { newDraft.buffer = newValue }
        }
    }

    var activeBuffer: ComposerBuffer {
        get { self[buffer: store?.selectedSessionID] }
        set { self[buffer: store?.selectedSessionID] = newValue }
    }

    var activeHost: Skid_V1_HostInfo? { store?.hosts[RawUTF8(selectedSession?.hostID ?? newDraft.manifest.hostID)] }
    var hostOnline: Bool { activeHost?.online == true }
    var activeProfile: Skid_V1_ProfileInfo? {
        let s = selectedSession, key = s?.profileKey ?? newDraft.manifest.profileKey
        return activeHost?.profiles.first { $0.key.utf8.elementsEqual(key.utf8) && (s == nil || s?.provider == $0.provider) }
    }
    var draftModel: Skid_V1_ModelInfo? { activeProfile?.model(newDraft.manifest.model) ?? activeProfile?.defaultModel }
    var draftEffort: String { draftModel?.preferredEffort(keeping: newDraft.manifest.effort) ?? "" }
    var blockers: Set<DraftValidation> { newDraft.manifest.blockers(in: store?.hosts ?? [:], sessions: store?.sessions ?? [:]) }
    var staged: StagedOverride? {
        guard let s = selectedSession else { return nil }
        let draft = sessionDrafts[s.sessionID]
        return resolveStagedOverride(in: activeProfile, currentModel: s.model, currentEffort: s.effort,
                                     stagedModel: draft?.stagedModel ?? "", stagedEffort: draft?.stagedEffort ?? "",
                                     canChangeSettings: s.canSendMessage && s.canChangeSettings)
    }
    var canEditSettings: Bool {
        guard inspectedScope == nil, activeBuffer.delivery != .sending else { return false }
        guard let s = selectedSession else { return true }
        return s.canSendMessage && s.canChangeSettings && hostOnline &&
            activeProfile?.unavailableReason.isEmpty == true && activeProfile?.models.isEmpty == false
    }
    var canSendNow: Bool {
        guard inspectedScope == nil, let store, store.connection == .connected, hostOnline, activeBuffer.isReady else { return false }
        guard let s = selectedSession else { return blockers.isEmpty }
        return s.isTerminal ? isWakeCandidate(s, hosts: store.hosts) : s.canSendMessage
    }

    func send() {
        guard let store, canSendNow else { return }
        let buffer = activeBuffer, session = selectedSession, visit = store.visitID, manifest = newDraft.manifest
        let files = buffer.attachments.compactMap { if case .ready(_, let file) = $0 { file } else { nil } }
        let settings = staged?.overrides ?? (model: draftModel?.id ?? "", effort: draftEffort)
        focusComposer()
        activeBuffer.delivery = .sending
        render()
        Task {
            do {
                if let session {
                    let id = session.sessionID
                    _ = try await store.client.sendMessage(.with {
                        $0.sessionID = id; $0.text = buffer.text; $0.attachments = files
                        $0.model = settings.model
                        if let effort = settings.effort { $0.effort = effort }
                    })
                    guard self.store === store else { return }
                    if session.canChangeSettings { sessionDrafts[id] = nil }
                    else { sessionDrafts[id]?.buffer = ComposerBuffer(); sessionDrafts[id]?.recallCursor = nil }
                } else {
                    let response = try await store.client.startSession(.with {
                        $0.hostID = manifest.hostID; $0.profileKey = manifest.profileKey; $0.parentID = manifest.parentID
                        $0.cwd = manifest.cwd; $0.createWorktree = manifest.createWorktree
                        $0.model = settings.model; $0.effort = settings.effort ?? ""
                        $0.initialPrompt = buffer.text; $0.attachments = files
                    })
                    guard self.store === store else { return }
                    newDraft = NewSessionComposer()
                    if store.visitID == visit && overlay == .none {
                        let id = response.session.sessionID
                        if store.sessions[id] != nil { return selectSession(id) }
                        pendingStartedID = id
                    }
                }
            } catch {
                guard self.store === store else { return }
                self[buffer: session?.sessionID].delivery = classifySendError(error, hostID: session?.hostID ?? manifest.hostID)
            }
            render()
        }
    }

    func answerableCard(_ draft: InteractionDraft) -> Bool {
        overlay == .none && store?.connection == .connected && hostOnline && activeCard === draft && !draft.delivery.isSending
    }

    func canSubmitAnswer(_ draft: InteractionDraft) -> Bool {
        guard activeBuffer.text.isEmpty, answerableCard(draft) else { return false }
        switch draft.interaction.kind {
        case .planExit: return true
        case .question: return draft.questionAnswers != nil
        default: return false
        }
    }

    func answer(_ draft: InteractionDraft, optionIndex: Int? = nil, cancel: Bool = false) {
        guard let store, let session = selectedSession, answerableCard(draft) else { return }
        let card = draft.interaction
        var request = Skid_V1_AnswerInteractionRequest()
        request.sessionID = card.sessionID
        request.providerRequestID = card.providerRequestID
        switch card.kind {
        case .permission(let prompt):
            guard let i = optionIndex, prompt.options.indices.contains(i) else { return }
            request.answer.kind = .permissionOptionID(prompt.options[i].optionID)
        case .question where cancel: request.answer.kind = .cancel(true)
        case .question:
            guard activeBuffer.text.isEmpty, let answers = draft.questionAnswers else { return }
            request.answer.kind = .questionAnswers(answers)
        case .planExit:
            guard cancel || activeBuffer.text.isEmpty else { return }
            request.answer.kind = .approvePlan(!cancel)
        case nil: return
        }
        if optionIndex == nil { focusComposer() }
        draft.delivery = cancel ? .cancelling : .sending(optionIndex: optionIndex)
        let visit = store.visitID
        render()
        Task {
            do {
                _ = try await store.client.answerInteraction(request)
                guard self.store === store else { return }
                if store.visitID == visit, overlay == .none,
                   selectedSession?.pendingInteractions.contains(where: { interactionKey($0) != interactionKey(card) }) != true,
                   !sessionList.waitingSessionOrder.contains(where: { $0 != card.sessionID }),
                   returnOrigin != nil {
                    goBack()
                }
            } catch {
                guard self.store === store else { return }
                draft.delivery = .failed(classifyAnswerError(error, hostID: session.hostID))
            }
            render()
        }
    }

    func beginRename() {
        guard overlay == .none, !showDiff else { return }
        guard let s = selectedSession, s.isOpen else { statusNotice = .error("ended sessions cannot be renamed"); return }
        setOverlay(.rename(text: s.title, original: s.title))
        focus = .title
        render()
    }

    func commitRename() {
        guard case .rename(let text, let original) = overlay else { return }
        setOverlay(.none)
        focusComposer()
        render()
        if shouldCommitRename(text: text, original: original) { control(.rename(sanitizeTitleInput(text))) }
    }

    func maxAttentionInSubtree(_ session: Skid_V1_Session, includeChildren: Bool) -> Int64 {
        guard includeChildren, let store else { return session.attentionSeq }
        let byParent = Dictionary(grouping: store.sessions.values, by: \.parentID)
        var best = session.attentionSeq
        var stack = [session.sessionID]
        while let id = stack.popLast() {
            for child in byParent[id] ?? [] {
                best = max(best, child.attentionSeq)
                stack.append(child.sessionID)
            }
        }
        return best
    }

    func closeSession() {
        guard let store, let s = selectedSession, canSettle else { return }
        let liveChildren = (sessionList.rollups[s.sessionID]?.liveManaged ?? 0) > 0
        if overlay != .armedClose && (liveChildren || (s.phase != .idle && !s.isTerminal)) {
            setOverlay(.armedClose)
            render()
            return
        }
        disarmClose()
        let id = s.sessionID, ack = maxAttentionInSubtree(s, includeChildren: liveChildren)
        Task {
            do {
                _ = try await store.client.closeSession(.with {
                    $0.sessionID = id
                    $0.includeChildren = liveChildren
                    $0.ackThroughSeq = ack
                })
            } catch {
                guard self.store === store else { return }
                statusNotice = .error(error.localizedDescription)
            }
        }
    }

    var cancellableTurn: String? {
        guard let s = selectedSession, s.hasActiveTurn, hostOnline, store?.connection == .connected else { return nil }
        return !s.activeTurnID.isEmpty || s.provider == .claude ? s.activeTurnID : nil
    }

    func cancelTurn() { if let turn = cancellableTurn { control(.cancel(turn)) } }

    private enum Control { case rename(String), cancel(String) }
    private func control(_ action: Control) {
        guard let store, let s = selectedSession, s.isOpen else { return }
        let id = s.sessionID
        Task {
            do {
                switch action {
                case .rename(let title): _ = try await store.client.renameSession(.with { $0.sessionID = id; $0.manualTitle = title })
                case .cancel(let turn): _ = try await store.client.cancelTurn(.with { $0.sessionID = id; $0.turnID = turn })
                }
            } catch {
                guard self.store === store else { return }
                statusNotice = .error(error.localizedDescription)
            }
        }
    }
}
