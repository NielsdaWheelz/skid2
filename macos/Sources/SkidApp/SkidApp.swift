import SkidCore
import SwiftUI

// The standalone CLT omits the SDK's same-named macro plugin.
typealias ViewState<Value> = SwiftUI.State<Value>

enum OverlayMode: Equatable {
    case none
    case finder(query: String, previewID: String?)
    case find(query: String, activeIndex: Int)
    case rename(text: String, original: String)
    case armedClose(includeChildren: Bool)
}

enum NarrowPane { case auto, none, left, right }
enum ManifestField { case terminal, editor, host, profile, dir, worktree, model, effort, parent }
enum FocusTarget: Equatable {
    case composer, question(itemIndex: Int, optionIndex: Int?), manifest(ManifestField), finder, title
}

enum PostAnswerNav: Equatable {
    case none, armed(InteractionDraft), showMoreWaiting
    static func == (lhs: Self, rhs: Self) -> Bool {
        switch (lhs, rhs) {
        case (.none, .none), (.showMoreWaiting, .showMoreWaiting): true
        case (.armed(let a), .armed(let b)): a === b
        default: false
        }
    }
}

enum DiffLoad<Value: Equatable>: Equatable { case loading, loaded(Value), failed(String) }

struct ActiveDiffState {
    var listing = DiffLoad<DiffListingMetadata>.loading
    var openFile: (path: RawUTF8, load: DiffLoad<ParsedDiff>)?
    var generation = 0

    mutating func reset() {
        openFile = nil
        invalidate()
    }

    mutating func invalidate() {
        if case .loaded = openFile?.load { return }
        if openFile == nil { listing = .loading }
        generation &+= 1
    }
}

struct NewSessionComposer {
    var buffer = ComposerBuffer()
    var manifest = DraftManifest()
}

struct SessionComposer {
    var buffer = ComposerBuffer()
    var stagedModel = "", stagedEffort = ""
    var recallCursor: RecallCursor?
}

@MainActor @Observable final class AppModel: NSObject, NSApplicationDelegate {
    var hubURL = (ProcessInfo.processInfo.environment["SKID_HUB_URL"] ?? UserDefaults.standard.string(forKey: "hubURL") ?? "")
        .trimmingCharacters(in: .whitespacesAndNewlines)
    private(set) var store: SkidStore?
    @ObservationIgnored private var runTask: Task<Void, Never>?
    @ObservationIgnored private var localEventMonitor: Any?
    let notifications = NotificationController()
    #if DEBUG
    let localMachineID: String = {
        let id = platformUUID()
        return DebugFixtures.current != nil && id.isEmpty ? "fixture-macbook" : id
    }()
    #else
    let localMachineID = platformUUID()
    #endif
    let editors = EditorApp.discover()
    let terminalAppURL = terminalURL()
    @ObservationIgnored @AppStorage("defaultEditorBundleID") var defaultEditorBundleID = ""
    private(set) var isMainWindowKey = false
    var mainWindow: NSWindow? { NSApp.windows.first { $0.identifier?.rawValue == "main" } }
    var focus: FocusTarget?
    var statusNotice: String?
    @ObservationIgnored var transcriptIndex: TranscriptIndex?
    private(set) var overlay = OverlayMode.none {
        didSet {
            if case .find = overlay { return }
            transcriptIndex = nil
        }
    }
    private(set) var activeDiff = ActiveDiffState()
    private(set) var returnOrigin: ReturnOrigin?
    private var pendingStartedID: String?
    private(set) var pinnedInLiveList = false
    var leftWanted = true
    var rightWanted = true
    var narrowPane = NarrowPane.auto
    var draftManifestForced = false
    var expandedFinishedParents: Set<String> = []
    var showSettled = false
    var newDraft = NewSessionComposer() { didSet { pendingStartedID = nil } }
    var sessionDrafts: [String: SessionComposer] = [:]
    private(set) var interactions: [String: InteractionDraft] = [:]
    private(set) var postAnswerNav = PostAnswerNav.none

    var selectedSession: Skid_V1_Session? { store?.selectedSession }
    var previewID: String? { if case .finder(_, let id) = overlay { id } else { nil } }
    var finderQuery: String? { if case .finder(let query, _) = overlay { query } else { nil } }
    var showDiff: Bool { activeDiff.openFile != nil && previewID == nil }
    var markReadEligible: Bool { isMainWindowKey && activeDiff.openFile == nil && previewID == nil }
    var waitingCount: Int { store?.waitingCount ?? 0 }
    var activeCard: InteractionDraft? { selectedSession?.pendingCard.flatMap { interactions[interactionKey($0)] } }
    var draftTitle: String {
        let words = sanitizeTitleInput(newDraft.buffer.text.replacingOccurrences(of: "\n", with: " "))
        return words.isEmpty ? "new session" : words
    }

    #if DEBUG
    func loadFixture(_ fixture: DebugFixtures) {
        hubURL = ""
        (store, interactions) = fixture.makeStore(localMachineID)
        activeDiff = fixture.populate(self)
    }
    #endif

    func applicationWillFinishLaunching(_ notification: Notification) { NSApp.setActivationPolicy(.regular) }
    func applicationDidFinishLaunching(_ notification: Notification) {
        #if DEBUG
        if let fixture = DebugFixtures.current { loadFixture(fixture) }
        #endif
        notifications.start(model: self)
        for name in [NSApplication.didBecomeActiveNotification, NSApplication.didResignActiveNotification,
                     NSWindow.didBecomeKeyNotification, NSWindow.didResignKeyNotification, NSWindow.willCloseNotification,
                     NSWindow.didMiniaturizeNotification, NSWindow.didDeminiaturizeNotification] {
            NotificationCenter.default.addObserver(self, selector: #selector(updateVisibility), name: name, object: nil)
        }
        NotificationCenter.default.addObserver(self, selector: #selector(disarmClose), name: NSMenu.didBeginTrackingNotification, object: nil)
        NSWorkspace.shared.notificationCenter.addObserver(self, selector: #selector(didWake), name: NSWorkspace.didWakeNotification, object: nil)
        localEventMonitor = NSEvent.addLocalMonitorForEvents(matching: [.keyDown, .leftMouseDown, .rightMouseDown, .otherMouseDown]) { [weak self] event in
            self?.handle(event) == true ? nil : event
        }
        updateVisibility(notification)
        if let url = httpURL(hubURL) { connect(url, save: false) }
        NSApp.activate()
    }

    func applicationWillTerminate(_ notification: Notification) {
        if let localEventMonitor { NSEvent.removeMonitor(localEventMonitor) }
        disconnect()
    }

    func connect(_ url: URL, save: Bool = true) {
        guard self.store == nil else { return }
        hubURL = url.absoluteString
        if save { UserDefaults.standard.set(hubURL, forKey: "hubURL") }
        let store = SkidStore(client: SkidClient(baseURL: url)) { [weak self] in self?.onEvent($0) }
        self.store = store
        focus = .composer
        runTask = Task { await listen(store) }
    }

    private func listen(_ store: SkidStore) async {
        await store.run()
        if !Task.isCancelled, self.store === store, case .reconnecting(let reason) = store.connection {
            disconnect()
            statusNotice = reason
        }
    }

    func disconnect() {
        runTask?.cancel()
        runTask = nil
        activeDiff.reset()
        overlay = .none
        store = nil
        newDraft = NewSessionComposer()
        sessionDrafts = [:]
        interactions = [:]
        returnOrigin = nil
        pinnedInLiveList = false
        postAnswerNav = .none
        focus = nil
        statusNotice = nil
        draftManifestForced = false
        expandedFinishedParents = []
        showSettled = false
        notifications.syncSessions(waiting: 0, pending: nil)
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

    @objc private func updateVisibility(_ notification: Notification) {
        let window = mainWindow
        let closing = notification.name == NSWindow.willCloseNotification && notification.object as? NSWindow === window
        let key = NSApp.isActive && window?.isKeyWindow == true && window?.isVisible == true && window?.isMiniaturized == false && !closing
        if key != isMainWindowKey {
            updateMarkReadVisibility { isMainWindowKey = key }
            if !key { disarmClose() }
        }
    }

    private func updateMarkReadVisibility(_ change: () -> Void) {
        let visible = markReadEligible
        change()
        if visible && !markReadEligible { store?.recordDisplayedTail() }
        if !visible && markReadEligible { store?.captureUnreadBoundary() }
    }

    func setOverlay(_ mode: OverlayMode) {
        if mode != .none { pendingStartedID = nil }
        updateMarkReadVisibility { overlay = mode }
    }

    @objc func disarmClose() {
        if case .armedClose = overlay { setOverlay(.none) }
    }

    private func onEvent(_ event: SkidStoreEvent) {
        guard let store else { return }
        switch event {
        case .notice(let notice):
            notifications.post(notice)
            guard notice.sessionID == store.selectedSessionID else { return }
            switch notice.kind {
            case .turnCompleted, .sessionExited: activeDiff.invalidate()
            default: break
            }
        case .hostUpdated(let host):
            if host.online, selectedSession?.hostID.utf8.elementsEqual(host.hostID.utf8) == true { activeDiff.invalidate() }
            normalizeFocus()
        case .sessionsChanged(let old, let snapshot):
            if snapshot && markReadEligible { store.recordDisplayedTail() }
            let session = selectedSession
            if old.map({ RawUTF8($0.effectiveDir) }) != session.map({ RawUTF8($0.effectiveDir) }) {
                updateMarkReadVisibility { activeDiff.reset() }
                if case .find = overlay { setOverlay(.none) }
            } else if snapshot { activeDiff.invalidate() }

            let replaced = session?.isOpen != true || old?.incarnation != session?.incarnation
            if replaced {
                switch overlay {
                case .rename, .armedClose: setOverlay(.none)
                default: break
                }
            }
            if replaced || (postAnswerNav == .showMoreWaiting && waitingCount == 0) { postAnswerNav = .none }
            if case .question = focus, let previous = old?.pendingCard,
               session?.pendingCard.map({ isSameInteraction(previous, $0) }) != true {
                focusComposer()
            }
            var pending: Set<String> = []
            for s in store.sessions.values where s.isOpen {
                for card in s.pendingInteractions {
                    let key = interactionKey(card)
                    pending.insert(key)
                    if interactions[key].map({ isSameInteraction($0.interaction, card) }) != true {
                        interactions[key] = InteractionDraft(interaction: card)
                        if s.sessionID == store.selectedSessionID { postAnswerNav = .none }
                    }
                }
            }
            for key in interactions.keys where !pending.contains(key) { interactions[key] = nil }
            notifications.syncSessions(waiting: waitingCount, pending: pending)
            returnOrigin = reconcileReturnOrigin(returnOrigin, selectedSessionID: store.selectedSessionID, sessions: store.sessions)
            expandedFinishedParents = expandedFinishedParents.filter { store.sessions[$0] != nil }
            latchSelection(store)
            if let pid = previewID, !listedIDs.contains(pid) { setOverlay(.finder(query: finderQuery ?? "", previewID: nil)) }
            normalizeFocus()
            if let pid = pendingStartedID, store.sessions[pid] != nil { selectSession(pid) }
        }
    }

    private func latchSelection(_ store: SkidStore) {
        guard let id = store.selectedSessionID else { pinnedInLiveList = false; return }
        if !pinnedInLiveList {
            pinnedInLiveList = computeLiveIDs(sessions: store.sessions, selectedSessionID: id, pinnedInLiveList: false).contains(id)
        }
    }

    var tree: SessionListProjection {
        buildSessionList(sessions: store?.sessions ?? [:], selectedSessionID: store?.selectedSessionID,
                         pinnedInLiveList: pinnedInLiveList, expandedFinishedParents: expandedFinishedParents,
                         showSettled: showSettled, filterQuery: finderQuery ?? "")
    }

    var listedIDs: [String] {
        tree.rows.compactMap { if case .session(let id, _, _) = $0 { id } else { nil } }
    }

    func selectSession(_ id: String?, origin: ReturnOrigin? = nil) {
        guard let store, id == nil || id.flatMap({ store.sessions[$0] }) != nil else { return }
        commitRename()
        let wasRightOpen = layout.rightOpen
        pendingStartedID = nil
        statusNotice = nil
        returnOrigin = origin
        if id != nil { draftManifestForced = false }
        else if !wasRightOpen { draftManifestForced = true }
        updateMarkReadVisibility {
            overlay = .none
            if id != store.selectedSessionID {
                pinnedInLiveList = false
                postAnswerNav = .none
                activeDiff.reset()
                store.selectSession(id)
                latchSelection(store)
            }
        }
        focusComposer()
    }

    func blankDraft(child: Bool = false) {
        if child, let s = selectedSession, s.isOpen, newDraft.buffer.delivery != .sending {
            newDraft.manifest.parentID = s.sessionID
        }
        selectSession(nil, origin: enterBlankDraft(selectedSessionID: store?.selectedSessionID, returnOrigin: returnOrigin))
    }

    var nextWaiting: Skid_V1_Session? {
        let ids = tree.waitingSessionOrder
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
        }
    }

    func goBack() {
        let empty = newDraft.buffer.text.isEmpty && newDraft.buffer.attachments.isEmpty
        if let back = escapeReturn(selectedSessionID: store?.selectedSessionID, returnOrigin: returnOrigin, draftIsEmpty: empty) {
            selectSession(back.selectedSessionID, origin: back.returnOrigin)
        } else { focusComposer() }
    }

    func openDiff(_ path: RawUTF8) {
        guard activeDiff.openFile?.path != path else { return }
        commitRename()
        updateMarkReadVisibility {
            overlay = .none
            activeDiff.openFile = (path, .loading)
            activeDiff.generation &+= 1
        }
        focusComposer()
    }

    func exitDiff() {
        updateMarkReadVisibility { activeDiff.reset() }
        focusComposer()
    }

    func unfoldManifest() { activeDiff.invalidate() }

    func refreshDiff() {
        activeDiff.openFile?.load = .loading
        activeDiff.invalidate()
    }

    func loadDiff(_ generation: Int) async {
        guard let store, let id = store.selectedSessionID, activeDiff.generation == generation else { return }
        let path = activeDiff.openFile?.path
        do {
            let payload = try await store.client.getDiff(.with {
                $0.sessionID = id
                $0.path = path?.raw ?? ""
                $0.filesOnly = path == nil
            }).diff
            guard !Task.isCancelled, activeDiff.generation == generation else { return }
            activeDiff.listing = .loaded(DiffListingMetadata(payload))
            if path != nil { activeDiff.openFile?.load = .loaded(ParsedDiff(payload)) }
        } catch {
            guard !Task.isCancelled, activeDiff.generation == generation else { return }
            if path != nil { activeDiff.openFile?.load = .failed(error.localizedDescription) }
            else { activeDiff.listing = .failed(error.localizedDescription) }
        }
    }
}

extension AppModel {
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
        let s = selectedSession
        let key = s?.profileKey ?? newDraft.manifest.profileKey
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
        guard activeBuffer.delivery != .sending else { return false }
        guard let s = selectedSession else { return true }
        return s.canSendMessage && s.canChangeSettings && hostOnline &&
            activeProfile?.unavailableReason.isEmpty == true && activeProfile?.models.isEmpty == false
    }
    var canSendNow: Bool {
        guard previewID == nil, let store, store.connection == .connected, hostOnline, activeBuffer.isReady else { return false }
        guard let s = selectedSession else { return blockers.isEmpty }
        return s.isTerminal ? isWakeCandidate(s, hosts: store.hosts) : s.canSendMessage
    }

    func send() {
        guard let store, canSendNow else { return }
        NotificationCenter.default.post(name: .jumpToTail, object: nil)
        let buffer = activeBuffer
        let files = buffer.attachments.compactMap { if case .ready(_, let file) = $0 { file } else { nil } }
        focusComposer()
        if let s = selectedSession, let staged {
            let id = s.sessionID
            let request = Skid_V1_SendMessageRequest.with {
                $0.sessionID = id
                $0.text = buffer.text
                $0.attachments = files
                let (model, effort) = staged.overrides
                $0.model = model
                if !effort.isEmpty { $0.effort = effort }
            }
            activeBuffer.delivery = .sending
            Task {
                do {
                    _ = try await store.client.sendMessage(request)
                    guard self.store === store else { return }
                    if s.canChangeSettings { sessionDrafts[id] = nil }
                    else {
                        sessionDrafts[id]?.buffer = ComposerBuffer()
                        sessionDrafts[id]?.recallCursor = nil
                    }
                } catch {
                    guard self.store === store else { return }
                    sessionDrafts[id]?.buffer.delivery = classifySendError(error, hostID: s.hostID)
                }
            }
        } else {
            let startVisitID = store.visitID
            let manifest = newDraft.manifest
            let request = Skid_V1_StartSessionRequest.with {
                $0.hostID = manifest.hostID
                $0.profileKey = manifest.profileKey
                $0.parentID = manifest.parentID
                $0.cwd = manifest.cwd
                $0.createWorktree = manifest.createWorktree
                $0.model = draftModel?.id ?? ""
                $0.effort = draftEffort
                $0.initialPrompt = buffer.text
                $0.attachments = files
            }
            newDraft.buffer.delivery = .sending
            Task {
                do {
                    let response = try await store.client.startSession(request)
                    guard self.store === store else { return }
                    newDraft = NewSessionComposer()
                    if store.visitID == startVisitID && store.selectedSessionID == nil && overlay == .none {
                        let id = response.session.sessionID
                        if store.sessions[id] != nil { selectSession(id) }
                        else { pendingStartedID = id }
                    }
                } catch {
                    guard self.store === store else { return }
                    newDraft.buffer.delivery = classifySendError(error, hostID: request.hostID)
                }
            }
        }
    }

    func answerableCard(_ draft: InteractionDraft) -> Bool {
        guard overlay == .none, store?.connection == .connected, hostOnline,
              let current = selectedSession?.pendingCard else { return false }
        return interactions[interactionKey(current)] === draft && !draft.delivery.isSending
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
        case .question:
            if cancel { request.answer.kind = .cancel(true) }
            else {
                guard activeBuffer.text.isEmpty, let answers = draft.questionAnswers else { return }
                request.answer.kind = .questionAnswers(answers)
            }
            focusComposer()
        case .planExit:
            guard cancel || activeBuffer.text.isEmpty else { return }
            request.answer.kind = .approvePlan(!cancel)
            focusComposer()
        case nil: return
        }
        draft.delivery = cancel ? .cancelling : .sending(optionIndex: optionIndex)
        postAnswerNav = .armed(draft)
        Task {
            do {
                _ = try await store.client.answerInteraction(request)
                guard self.store === store, postAnswerNav == .armed(draft) else { return }
                postAnswerNav = .none
                guard selectedSession?.pendingInteractions.contains(where: { !isSameInteraction($0, card) }) != true else { return }
                if store.sessions.values.contains(where: { $0.sessionID != card.sessionID && $0.pendingCard != nil }) {
                    postAnswerNav = .showMoreWaiting
                } else if returnOrigin != nil && overlay == .none { goBack() }
            } catch {
                guard self.store === store else { return }
                draft.delivery = .failed(classifyAnswerError(error, hostID: session.hostID))
                if postAnswerNav == .armed(draft) { postAnswerNav = .none }
            }
        }
    }

    func beginRename() {
        guard overlay == .none, !showDiff else { return }
        guard let s = selectedSession, s.isOpen else { statusNotice = "ended sessions cannot be renamed"; return }
        setOverlay(.rename(text: s.title, original: s.title))
        focus = .title
    }

    func commitRename() {
        guard case .rename(let text, let original) = overlay else { return }
        setOverlay(.none)
        focusComposer()
        if shouldCommitRename(text: text, original: original) { control(.rename(sanitizeTitleInput(text))) }
    }

    func closeSession() {
        guard let store, let s = selectedSession else { return }
        if case .armedClose(let children) = overlay {
            disarmClose()
            control(.close(children))
        } else {
            let children = hasLiveDescendants(of: s.sessionID, in: store.sessions)
            if s.phase == .idle && !children { control(.close(false)) }
            else { setOverlay(.armedClose(includeChildren: children)) }
        }
    }

    var cancellableTurn: String? {
        guard let s = selectedSession, s.hasActiveTurn, hostOnline, store?.connection == .connected else { return nil }
        if let id = store?.openTurn?.turnID, !id.isEmpty { return id }
        return s.provider == .claude ? "" : nil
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
                   store.sessions[id]?.incarnation == s.incarnation, isMainWindowKey, overlay == .none {
                    setOverlay(.armedClose(includeChildren: true))
                } else { statusNotice = error.localizedDescription }
            }
        }
    }
}

#if !DEBUG
@main
#endif
struct SkidApp: App {
    @Environment(\.openWindow) private var openWindow
    @NSApplicationDelegateAdaptor(AppModel.self) private var model
    @AppStorage("themeChoice") private var themeChoice = ThemeChoice.system
    var body: some Scene {
        Window("Skid", id: "main") {
            WindowShell().environment(model)
                .preferredColorScheme(themeChoice == .system ? nil : themeChoice == .dark ? .dark : .light)
                #if DEBUG
                .onAppear { if let window = model.mainWindow { DebugFixtures.current?.configure(window) } }
                #endif
                .onAppear { model.notifications.openMainWindow = { [openWindow] in openWindow(id: "main") } }
        }
        .defaultSize(width: 1240, height: 780)
        .windowStyle(.hiddenTitleBar)
        .commands { SkidCommands(model: model, themeChoice: $themeChoice) }
    }
}
