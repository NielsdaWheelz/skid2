import AppKit
import SkidCore

enum OverlayMode: Equatable {
    case none
    case finder(query: String, previewID: String?)
    case find(query: String, activeIndex: Int)
    case rename(text: String, original: String)
    case armedClose(includeChildren: Bool)
}

enum NarrowPane { case auto, none, left, right }
enum ManifestField { case terminal, editor, host, profile, dir, worktree, model, effort, parent }
enum FocusTarget: Hashable {
    case hub, composer, page, question(itemIndex: Int, optionIndex: Int?), manifest(ManifestField), finder, title
}

enum PostAnswerNav: Equatable { case none, armed(ObjectIdentifier), showMoreWaiting }
enum DiffLoad<Value> { case loading, loaded(Value), failed(String) }

struct ActiveDiffState {
    var listing = DiffLoad<DiffListingMetadata>.loading
    var openFile: (path: RawUTF8, load: DiffLoad<ParsedDiff>)?
}

struct NewSessionComposer { var buffer = ComposerBuffer(), manifest = DraftManifest() }

struct ReplyRef: Equatable, Sendable {
    let beatID: Seq
    let text: String
    let isThought: Bool
}

extension Beat {
    var reply: ReplyRef {
        ReplyRef(beatID: id, text: said.map(\.text).joined(separator: "\n\n"), isThought: said.first?.voice == .thought)
    }
}

struct SessionComposer {
    var buffer = ComposerBuffer()
    var stagedModel = "", stagedEffort = ""
    var recallCursor: RecallCursor?
    var replyRef: ReplyRef?
}

@MainActor final class AppController: NSObject, NSApplicationDelegate, NSWindowDelegate {
    lazy var mainWindow = MainWindowController(self)
    private let windowActive: @MainActor (MainWindowController) -> Bool

    init(windowActive: @escaping @MainActor (MainWindowController) -> Bool = {
        NSApp.isActive && $0.isKeyWindow && $0.isVisible && !$0.isMiniaturized
    }) {
        self.windowActive = windowActive
    }

    var fields: [FocusTarget: NSTextField] = [:]
    var hubURL = (ProcessInfo.processInfo.environment["SKID_HUB_URL"] ?? UserDefaults.standard.string(forKey: "hubURL") ?? "")
        .trimmingCharacters(in: .whitespacesAndNewlines)
    private(set) var store: SkidStore?
    private var runTask, diffTask, markReadTask: Task<Void, Never>?
    private var readKey: MarkReadKey?
    private var rendering = false
    var attachmentReadTail: Task<Void, Never>?
    let notifications = NotificationController()
    let localMachineID = platformUUID()
    let editors = EditorApp.discover()
    let terminalAppURL = terminalURL()
    private(set) var isMainWindowKey = false
    var focus: FocusTarget?
    var statusNotice: String? {
        didSet {
            guard statusNotice != oldValue else { return }
            if store != nil { mainWindow.dock.status() } else { mainWindow.connect.render(self, layout) }
        }
    }
    private(set) var overlay = OverlayMode.none
    private(set) var sessionList = buildSessionList(sessions: [:]) { didSet { mainWindow.sessions.reload() } }
    private(set) var activeDiff = ActiveDiffState()
    private(set) var inspectedScope: (id: String, rootScrollY: CGFloat)?
    private(set) var inContents = false
    private(set) var returnOrigin: ReturnOrigin?
    private var pendingStartedID: String?
    var leftWanted = true, rightWanted = true, narrowPane = NarrowPane.auto, draftManifestForced = false
    var expandedFinishedParents: Set<String> = [], showSettled = false
    var newDraft = NewSessionComposer() { didSet { pendingStartedID = nil } }
    var sessionDrafts: [String: SessionComposer] = [:]
    private(set) var interactions: [String: InteractionDraft] = [:]
    private(set) var postAnswerNav = PostAnswerNav.none

    var selectedSession: Skid_V1_Session? { store?.selectedSession }
    var previewID: String? { if case .finder(_, let id) = overlay { id } else { nil } }
    var finderQuery: String? { if case .finder(let query, _) = overlay { query } else { nil } }
    var showDiff: Bool { activeDiff.openFile != nil && previewID == nil }
    private(set) var isTranscriptVisible = false
    var waitingCount: Int { sessionList.waitingSessionOrder.count }
    var activeCard: InteractionDraft? {
        inspectedScope == nil ? selectedSession?.pendingCard.flatMap { interactions[interactionKey($0)] } : nil
    }
    var draftTitle: String {
        let words = sanitizeTitleInput(newDraft.buffer.text.replacingOccurrences(of: "\n", with: " "))
        return words.isEmpty ? "new session" : words
    }
    var isFindOpen: Bool { if case .find = overlay { true } else { false } }
    var findCount: Int { showDiff ? mainWindow.diff.findCount : mainWindow.transcript.findCount }

    func applicationDidFinishLaunching(_ notification: Notification) {
        notifications.start(controller: self)
        NotificationCenter.default.addObserver(self, selector: #selector(disarmClose), name: NSMenu.didBeginTrackingNotification, object: nil)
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
    func windowWillClose(_ notification: Notification) { visibility(false) }
    func windowDidMiniaturize(_ notification: Notification) { visibility(false) }
    func windowDidDeminiaturize(_ notification: Notification) { visibility() }
    private func visibility(_ showing: Bool = true) {
        isMainWindowKey = showing && windowActive(mainWindow)
        if !isMainWindowKey { disarmClose() }
        render()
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
            statusNotice = reason
        }
    }

    func disconnect() {
        runTask?.cancel()
        runTask = nil
        attachmentReadTail?.cancel()
        attachmentReadTail = nil
        markReadTask?.cancel()
        markReadTask = nil
        readKey = nil
        resetDiff()
        endVisit()
        overlay = .none
        store = nil
        newDraft = NewSessionComposer()
        sessionDrafts = [:]
        interactions = [:]
        returnOrigin = nil
        sessionList = buildSessionList(sessions: [:])
        mainWindow.transcript.reset()
        mainWindow.dock.stopClock()
        mainWindow.sessions.reset()
        statusNotice = nil
        draftManifestForced = false
        expandedFinishedParents = []
        showSettled = false
        notifications.syncSessions(waiting: 0, pending: nil)
        render()
    }

    @objc private func didWake(_ notification: Notification) {
        guard let store, let old = runTask else { return }
        old.cancel()
        runTask = Task {
            await old.value
            guard !Task.isCancelled else { return }
            await store.client.resetConnections()
            await listen(store)
        }
    }

    func render(restoring: RootScroll? = nil) {
        let wasVisible = isTranscriptVisible
        isTranscriptVisible = isMainWindowKey && activeDiff.openFile == nil && previewID == nil && !inContents
        guard !rendering else { return }
        rendering = true
        defer { rendering = false }
        if !wasVisible && isTranscriptVisible && inspectedScope == nil && restoring == nil, let store {
            mainWindow.transcript.becameVisible(store)
        }
        normalizeFocus()
        mainWindow.render(restoring: restoring)
    }

    private var eligibility: MarkReadKey? {
        let page = mainWindow.transcript
        return store?.markReadKey(isTranscriptVisible: isTranscriptVisible && inspectedScope == nil, isNearBottom: page.isNearBottom,
                                  pendingScrollToDivider: page.pendingPlacement)
    }
    func reevaluateRead() {
        let key = eligibility
        guard readKey != key else { return }
        markReadTask?.cancel()
        readKey = key
        guard let key, key.eligible, let store, let id = store.selectedSessionID else { return }
        markReadTask = Task {
            var delay = Duration.milliseconds(500)
            while !Task.isCancelled, eligibility == key, let tail = store.selectedEvents.last?.seq {
                do {
                    _ = try await store.client.markRead(.with { $0.sessionID = id; $0.throughSeq = tail })
                    return
                } catch SkidError.refusal { return }
                catch {
                    try? await Task.sleep(for: delay)
                    delay = min(delay * 2, .seconds(5))
                }
            }
        }
    }

    func setOverlay(_ mode: OverlayMode) {
        let old = finderQuery
        if mode != .none { pendingStartedID = nil }
        overlay = mode
        if isFindOpen { inContents = false }
        if (old ?? "") != (finderQuery ?? "") { rebuildList() }
    }
    @objc func disarmClose() {
        if case .armedClose = overlay { overlay = .none; render() }
    }

    private func onEvent(_ event: SkidStoreEvent) {
        guard let store else { return }
        switch event {
        case .stateChanged(true): mainWindow.transcript.partialsChanged()
        case .stateChanged(false):
            if store.connection != .connected { diffTask?.cancel(); diffTask = nil }
            render()
        case .notice(let notice):
            notifications.post(notice)
            if notice.sessionID == previewID { mainWindow.transcript.invalidatePreview() }
            guard notice.sessionID == store.selectedSessionID else { return }
            switch notice.kind {
            case .turnCompleted, .sessionExited: invalidateDiff(); render()
            default: break
            }
        case .hostUpdated(let host):
            if host.online, selectedSession?.hostID.utf8.elementsEqual(host.hostID.utf8) == true { invalidateDiff() }
        case .sessionsChanged(let old, let snapshot):
            let session = selectedSession
            if old.map({ RawUTF8($0.effectiveDir) }) != session.map({ RawUTF8($0.effectiveDir) }) {
                if session == nil { endVisit() }
                resetDiff()
                invalidateDiff()
                if case .find = overlay { setOverlay(.none) }
            } else if snapshot { invalidateDiff() }

            let replaced = session?.isOpen != true || old?.incarnation != session?.incarnation
            if replaced {
                switch overlay {
                case .rename, .armedClose: setOverlay(.none)
                default: break
                }
            }
            if case .question = focus, session?.pendingCard.map(interactionKey) != old?.pendingCard.map(interactionKey) { focusComposer() }
            var pending = [String: InteractionDraft]()
            for s in store.sessions.values where s.isOpen {
                for card in s.pendingInteractions {
                    let key = interactionKey(card)
                    if interactions[key] == nil && s.sessionID == store.selectedSessionID { postAnswerNav = .none }
                    pending[key] = interactions[key] ?? InteractionDraft(interaction: card)
                }
            }
            interactions = pending
            expandedFinishedParents = expandedFinishedParents.filter { store.sessions[$0] != nil }
            rebuildList()
            if snapshot { mainWindow.sessions.table.refreshFrozenLines() }
            if replaced || (postAnswerNav == .showMoreWaiting && waitingCount == 0) { postAnswerNav = .none }
            notifications.syncSessions(waiting: waitingCount, pending: Set(pending.keys))
            returnOrigin = reconcileReturnOrigin(returnOrigin, selectedSessionID: store.selectedSessionID, sessions: store.sessions)
            if let pid = previewID {
                if !listedIDs.contains(pid) { setOverlay(.finder(query: finderQuery ?? "", previewID: nil)) }
                else { mainWindow.transcript.invalidatePreview() }
            }
            if let pid = pendingStartedID, store.sessions[pid] != nil { selectSession(pid) }
        }
    }

    func rebuildList() { project(store?.selectedSessionID) }
    private func project(_ id: String?) {
        let pin = id == store?.selectedSessionID && id.map(sessionList.liveIDs.contains) == true
        sessionList = buildSessionList(sessions: store?.sessions ?? [:], selectedSessionID: id, pinnedInLiveList: pin,
                                       expandedFinishedParents: expandedFinishedParents, showSettled: showSettled, filterQuery: finderQuery ?? "")
    }
    var listedIDs: [String] {
        sessionList.rows.compactMap { if case .session(let id, _, _, _) = $0 { id } else { nil } }
    }

    private func discardMarkedText() {
        if let editor = mainWindow.firstResponder as? NSTextView, editor.hasMarkedText() {
            editor.inputContext?.discardMarkedText()
            editor.unmarkText()
        }
    }
    func enterContents() {
        inContents = true
        focus = .page
        render()
    }

    func exitContents(jumpingToTurn id: Seq? = nil) {
        inContents = false
        focus = .page
        if let id, store?.feed.turns.contains(where: { $0.id == id }) == true {
            mainWindow.transcript.cancelPlacement()
        }
        render(restoring: id.map(RootScroll.turn))
    }

    func inspectScope(_ id: String) {
        commitRename()
        inContents = false
        setOverlay(.none)
        inspectedScope = (id, inspectedScope?.rootScrollY ?? mainWindow.transcript.scrollY)
        if showDiff { exitDiff() }
        else { focusComposer(); render() }
        mainWindow.transcript.jumpToTail()
    }

    func exitScope() {
        guard let scope = inspectedScope else { return }
        inspectedScope = nil
        render(restoring: .y(scope.rootScrollY))
        focusComposer()
    }

    private func endVisit() {
        inContents = false
        inspectedScope = nil
        discardMarkedText()
        mainWindow.dock.editor.undoManager?.removeAllActions()
        postAnswerNav = .none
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
            endVisit()
            overlay = .none
            resetDiff()
            project(id)
            focus = .composer
            store.selectSession(id)
            invalidateDiff()
        } else if inspectedScope != nil {
            setOverlay(.none)
            exitScope()
        } else {
            inContents = false
            dismissOverlay()
        }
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
        if case .question(let prompt) = next.pendingCard?.kind, let first = prompt.items.first, !hasCollidingItemIDs(prompt) {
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
        inContents = false
        setOverlay(.none)
        activeDiff.openFile = (path, .loading)
        focusComposer()
        invalidateDiff()
        render()
    }
    func exitDiff() { resetDiff(); focusComposer(); invalidateDiff(); render() }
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

    var activeReplyRef: ReplyRef? { store?.selectedSessionID.flatMap { sessionDrafts[$0]?.replyRef } }

    @discardableResult func setReplyRef(_ ref: ReplyRef?) -> Bool {
        guard let id = store?.selectedSessionID, inspectedScope == nil, self[buffer: id].delivery != .sending else { return false }
        if ref != nil { focusComposer() }
        guard sessionDrafts[id]?.replyRef != ref else { return false }
        sessionDrafts[id, default: .init()].replyRef = ref
        render()
        return true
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
        guard inspectedScope == nil, previewID == nil, let store, store.connection == .connected, hostOnline, activeBuffer.isReady else { return false }
        guard let s = selectedSession else { return blockers.isEmpty }
        return s.isTerminal ? isWakeCandidate(s, hosts: store.hosts) : s.canSendMessage
    }

    func send() {
        guard let store, canSendNow else { return }
        let buffer = activeBuffer, session = selectedSession, visit = store.visitID, manifest = newDraft.manifest
        let wireText = activeReplyRef.map { formatQuotedReply(quote: $0.text, body: buffer.text) } ?? buffer.text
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
                        $0.sessionID = id; $0.text = wireText; $0.attachments = files
                        $0.model = settings.model
                        if let effort = settings.effort { $0.effort = effort }
                    })
                    guard self.store === store else { return }
                    if session.canChangeSettings { sessionDrafts[id] = nil }
                    else {
                        sessionDrafts[id]?.buffer = ComposerBuffer()
                        sessionDrafts[id]?.recallCursor = nil
                        sessionDrafts[id]?.replyRef = nil
                    }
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
        postAnswerNav = .armed(ObjectIdentifier(draft))
        render()
        Task {
            do {
                _ = try await store.client.answerInteraction(request)
                guard self.store === store, postAnswerNav == .armed(ObjectIdentifier(draft)) else { return }
                postAnswerNav = .none
                guard selectedSession?.pendingInteractions.contains(where: { interactionKey($0) != interactionKey(card) }) != true else { return }
                if sessionList.waitingSessionOrder.contains(where: { $0 != card.sessionID }) {
                    postAnswerNav = .showMoreWaiting
                } else if returnOrigin != nil && overlay == .none { goBack() }
            } catch {
                guard self.store === store else { return }
                draft.delivery = .failed(classifyAnswerError(error, hostID: session.hostID))
                if postAnswerNav == .armed(ObjectIdentifier(draft)) { postAnswerNav = .none }
            }
            render()
        }
    }

    func beginRename() {
        guard overlay == .none, !showDiff else { return }
        guard let s = selectedSession, s.isOpen else { statusNotice = "ended sessions cannot be renamed"; return }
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

    func closeSession() {
        guard let s = selectedSession else { return }
        if case .armedClose(let children) = overlay {
            disarmClose()
            control(.close(children))
        } else {
            let children = (sessionList.rollups[s.sessionID]?.liveManaged ?? 0) > 0
            if s.phase == .idle && !children { control(.close(false)) }
            else { setOverlay(.armedClose(includeChildren: children)); render() }
        }
    }

    var cancellableTurn: String? {
        guard let s = selectedSession, s.hasActiveTurn, hostOnline, store?.connection == .connected else { return nil }
        return !s.activeTurnID.isEmpty || s.provider == .claude ? s.activeTurnID : nil
    }

    func cancelTurn() { if let turn = cancellableTurn { control(.cancel(turn)) } }

    private enum Control { case rename(String), close(Bool), cancel(String) }
    private func control(_ action: Control) {
        guard let store, let s = selectedSession, s.isOpen else { return }
        let id = s.sessionID
        Task {
            do {
                switch action {
                case .rename(let title): _ = try await store.client.renameSession(.with { $0.sessionID = id; $0.manualTitle = title })
                case .close(let children): _ = try await store.client.closeSession(.with { $0.sessionID = id; $0.includeChildren = children })
                case .cancel(let turn): _ = try await store.client.cancelTurn(.with { $0.sessionID = id; $0.turnID = turn })
                }
            } catch {
                guard self.store === store else { return }
                if case .close(false) = action, case SkidError.refusal(.hasChildren, _) = error,
                   store.selectedSessionID == id, store.sessions[id]?.isOpen == true,
                   store.sessions[id]?.incarnation == s.incarnation, isMainWindowKey, overlay == .none, inspectedScope == nil {
                    setOverlay(.armedClose(includeChildren: true))
                    render()
                } else { statusNotice = error.localizedDescription }
            }
        }
    }
}
