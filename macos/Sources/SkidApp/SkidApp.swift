import SkidCore
import SwiftUI

// The standalone 6.4 toolchain ships the State property wrapper but omits the SDK's same-named macro plugin.
typealias ViewState<Value> = SwiftUI.State<Value>

@MainActor @Observable final class AppModel: NSObject, NSApplicationDelegate {
    var hubURL = (ProcessInfo.processInfo.environment["SKID_HUB_URL"] ?? UserDefaults.standard.string(forKey: "hubURL") ?? "")
        .trimmingCharacters(in: .whitespacesAndNewlines)
    private(set) var store: SkidStore?
    let notifications = NotificationController()
    @ObservationIgnored private var drafts: [String: SessionDraft] = [:]
    @ObservationIgnored private var inFlightControl: Set<String> = []
    var inFlightAnswers: Set<String> = []
    var answerFailures: [String: ActionFailure] = [:]
    var questionDrafts: [String: [String: QuestionDraftValue]] = [:]
    var lastAnsweredSessionID: String?
    var newSession: NewSessionForm?
    var sessionAlert: SessionAlert?
    var renameTitle = ""
    var selectedSession: Skid_V1_Session? { store?.selectedSessionID.flatMap { store?.sessions[$0] } }
    var activeDraft: SessionDraft? {
        if let newSession { return newSession.draft }
        guard let session = selectedSession, session.isOpen || (session.isTerminal && !session.nativeID.isEmpty) else { return nil }
        return draft(for: session.sessionID)
    }
    func draft(for id: String) -> SessionDraft {
        if let draft = drafts[id] { return draft }
        let draft = SessionDraft()
        drafts[id] = draft
        return draft
    }
    @ObservationIgnored private var runTask: Task<Void, Never>?
    var isQuickSearchPresented = false
    private(set) var findCommand: (id: Int, delta: Int?) = (0, nil)
    func requestFind(move delta: Int? = nil) { findCommand = (findCommand.id + 1, delta) }
    var showInspector = false
    var showSettled = false
    var expandedFinishedParents: Set<String> = []
    private(set) var invalidURL = false

    func connect(urlString: String, save: Bool = true) {
        let url = httpURL(urlString)
        invalidURL = url == nil
        guard let url else { return }
        disconnect()
        hubURL = url.absoluteString
        if save { UserDefaults.standard.set(hubURL, forKey: "hubURL") }
        let store = SkidStore(client: SkidClient(baseURL: url))
        store.isForeground = NSApplication.shared.isActive
        self.store = store
        store.onNotice = notifications.post
        store.onSessionsChanged = { [weak self] sessions in self?.syncSessions(sessions) }
        runTask = Task { await store.run() }
    }

    func disconnect() {
        store?.onNotice = nil
        store?.onSessionsChanged = nil
        runTask?.cancel()
        runTask = nil
        store = nil
        newSession = nil
        sessionAlert = nil
        drafts.removeAll()
        inFlightControl.removeAll()
        syncSessions([:])
        expandedFinishedParents.removeAll()
        showSettled = false
    }

    var tree: SessionTree {
        buildSessionTree(sessions: store.map { Array($0.sessions.values) } ?? [],
                         selectedID: store?.selectedSessionID, expandedFinishedParents: expandedFinishedParents)
    }

    func selectSession(_ id: String?) {
        if id != nil { newSession = nil }
        guard id != store?.selectedSessionID else { return }
        lastAnsweredSessionID = nil
        sessionAlert = nil
        store?.selectSession(id)
    }

    func jumpNextAttention() {
        let waiting = lastAnsweredSessionID.flatMap { answered in store?.activeSessions.first { $0.sessionID != answered && $0.phase == .awaitingInteraction } }
        if let id = waiting?.sessionID ?? store?.nextAttentionSessionID() { selectSession(id) }
        else { activeDraft?.showNote("nothing waiting on you") }
    }
    func jumpSibling(delta: Int) {
        guard let store, let id = store.selectedSessionID, let parent = store.sessions[id]?.parentID, !parent.isEmpty else { return }
        step(store.children(of: parent).map(\.sessionID), delta: delta)
    }
    func stepSession(delta: Int) {
        let tree = tree
        let ids: [String] = tree.rows.compactMap { row in
            if case .session(let node) = row { node.id } else { nil }
        }
        step(ids + (showSettled ? tree.settledRootSessions.map(\.sessionID) : []), delta: delta)
    }
    private func step(_ ids: [String], delta: Int) {
        guard !ids.isEmpty else { return }
        let index = store?.selectedSessionID.flatMap { ids.firstIndex(of: $0) } ?? (delta > 0 ? -1 : 0)
        selectSession(ids[(index + ids.count + delta) % ids.count])
    }

    func control(_ action: ActionKind, _ s: Skid_V1_Session, children: Bool = false) {
        let id = s.sessionID, key = "\(id):\(action)", title = renameTitle
        guard let store, store.selectedSessionID == id, inFlightControl.insert(key).inserted else { return }
        let draft = draft(for: id)
        draft.failure = nil
        Task {
            defer { if self.store === store { inFlightControl.remove(key) } }
            do {
                switch action {
                case .rename: _ = try await store.client.renameSession(.with { $0.sessionID = id; $0.manualTitle = sanitizeTitleInput(title) })
                case .close: _ = try await store.client.closeSession(.with { $0.sessionID = id; $0.includeChildren = children })
                case .cancel: _ = try await store.client.cancelTurn(.with { $0.sessionID = id })
                default: return
                }
            } catch {
                guard self.store === store else { return }
                if action == .cancel, s.provider == .codex, case SkidError.refusal(.invalidArgument, "no turn to interrupt") = error { return }
                if action == .close, case SkidError.refusal(.hasChildren, _) = error, store.selectedSessionID == id {
                    guard s.isLive(in: store.sessions) else { return }
                    sessionAlert = .close(s, children: true)
                } else { draft.failure = s.failure(error, action: action) }
            }
        }
    }
}

extension Skid_V1_Session {
    func isLive(in sessions: [String: Skid_V1_Session]) -> Bool {
        guard let live = sessions[sessionID] else { return false }
        return live.isOpen && live.incarnation == incarnation
    }

    func failure(_ error: Error, action: ActionKind) -> ActionFailure {
        describeError(error, action: action, hostID: hostID)
    }
}

enum SessionAlert { case rename(Skid_V1_Session), close(Skid_V1_Session, children: Bool) }


extension AppModel {
    func applicationWillFinishLaunching(_ notification: Notification) { NSApp.setActivationPolicy(.regular) }
    func applicationDidFinishLaunching(_ notification: Notification) {
        notifications.start(model: self)
        if !hubURL.isEmpty { connect(urlString: hubURL, save: false) }
        NSApp.activate()
    }
    func applicationDidBecomeActive(_ notification: Notification) { store?.isForeground = true }
    func applicationDidResignActive(_ notification: Notification) { store?.isForeground = false }
    func applicationWillTerminate(_ notification: Notification) { disconnect() }
}

@main struct SkidApp: App {
    @Environment(\.openWindow) private var openWindow
    @NSApplicationDelegateAdaptor(AppModel.self) private var appModel
    var body: some Scene {
        @Bindable var model = appModel
        let title = if case .close(let session, _) = model.sessionAlert { "Close " + session.displayTitle + "?" } else { "Rename Session" }
        Window("Skid", id: "main") {
            NavigationSplitView {
                SidebarView(model: model).navigationSplitViewColumnWidth(min: 220, ideal: 270, max: 400)
            } detail: {
                FeedView(model: model)
            }
            .toolbar {
                Button { model.startNewSession() } label: { Label("New Session", systemImage: "plus") }
                    .disabled(model.store?.connection != .connected || model.isQuickSearchPresented)
            }
            .alert(title, item: $model.sessionAlert) { alert in
                switch alert {
                case .rename(let session):
                    TextField("automatic title", text: $model.renameTitle)
                    Button("Rename") { model.control(.rename, session) }
                case .close(let session, let children):
                    Button(children ? "Close with children" : "Close Session", role: .destructive) {
                        model.control(.close, session, children: children)
                    }
                }
                Button("Cancel", role: .cancel) {}
            } message: { alert in
                if case .close(let session, let children) = alert {
                    if children { Text("closing this session will also close its live child sessions.") }
                    else if session.hasActiveTurn { Text("closing this session will interrupt its active turn.") }
                    else { Text("this will close the session on its host.") }
                }
            }
            .onAppear { model.notifications.openMainWindow = { [openWindow] in openWindow(id: "main") } }
            .inspector(isPresented: $model.showInspector) { InspectorPlaceholderView(model: model) }
            .sheet(isPresented: $model.isQuickSearchPresented) { QuickSearchView(model: model) }
        }
        .defaultSize(width: 1240, height: 780)
        .commands {
            SidebarCommands()
            InspectorCommands()
            SkidCommands(model: model)
        }
        Settings { SettingsView(model: model) }
    }
}

private struct SkidCommands: Commands {
    let model: AppModel
    private func shortcut(_ title: String, _ key: KeyEquivalent, _ modifiers: EventModifiers = .command,
                          enabled: Bool = true, _ action: @escaping () -> Void) -> some View {
        Button(title, action: action).keyboardShortcut(key, modifiers: modifiers).disabled(!enabled)
    }
    var body: some Commands {
        let session = model.selectedSession
        let browsing = !model.isQuickSearchPresented && model.newSession == nil
        let draft = model.activeDraft
        let card = model.answerableCard
        let primary = model.primaryAnswer
        let canEdit = browsing && session?.isOpen == true
        let shifted: EventModifiers = [.command, .shift], option: EventModifiers = [.command, .option]
        let connected = model.store?.connection == .connected && !model.isQuickSearchPresented
        CommandGroup(replacing: .newItem) {
            shortcut("New Session", "n", enabled: connected) { model.startNewSession() }
            shortcut("New Child Session", "n", shifted, enabled: connected && canEdit) { model.startNewSession(parentID: session?.sessionID) }
        }
        CommandMenu("Skid") {
            shortcut("Attach Files…", "a", shifted, enabled: !model.isQuickSearchPresented && draft?.inFlight == false) { draft.map(pickAttachments) }
            shortcut("Stop Turn", ".", enabled: browsing && session?.hasActiveTurn == true) { if let session { model.control(.cancel, session) } }
            shortcut("Rename Session…", "r", shifted, enabled: canEdit) {
                guard let session else { return }
                model.renameTitle = session.manualTitled ? session.title : ""
                model.sessionAlert = .rename(session)
            }
            shortcut("Close Session", ".", shifted, enabled: canEdit) {
                guard let session, let store = model.store else { return }
                let children = liveDescendantCount(of: session.sessionID, in: store.sessions) > 0
                if session.phase == .idle && !children { model.control(.close, session) }
                else { model.sessionAlert = .close(session, children: children) }
            }
            shortcut("Copy Native ID", "c", shifted, enabled: browsing && session?.nativeID.isEmpty == false) {
                guard let session else { return }
                NSPasteboard.general.clearContents()
                NSPasteboard.general.setString(session.nativeID, forType: .string)
                model.draft(for: session.sessionID).showNote("copied native id")
            }
            ForEach(0..<4) { index in
                let options = card?.permission.options ?? []
                shortcut("Answer Option \(index + 1)", KeyEquivalent(Character(String(index + 1))),
                         enabled: options.indices.contains(index)) {
                    model.answer(.permissionOptionID(options[index].optionID), to: card)
                }
            }
            shortcut("Submit Answer / Approve Plan", .return, enabled: primary != nil) {
                model.answer(primary, to: card)
            }
            Divider()
            shortcut("Next Attention", "j") { model.jumpNextAttention() }
            shortcut("Find Session…", "k") { model.newSession = nil; model.isQuickSearchPresented = true }
            Group {
                shortcut("Find in Session…", "f") { model.requestFind() }
                shortcut("Find Next", "g") { model.requestFind(move: 1) }
                shortcut("Find Previous", "g", shifted) { model.requestFind(move: -1) }
            }.disabled(!browsing || session == nil)
            Divider()
            shortcut("Next Session", "]", shifted) { model.stepSession(delta: 1) }
            shortcut("Previous Session", "[", shifted) { model.stepSession(delta: -1) }
            Divider()
            shortcut("Parent Session", .upArrow, option) { if let id = session?.parentID, model.store?.sessions[id] != nil { model.selectSession(id) } }
            shortcut("First Child", .downArrow, option) { if let session, let child = model.store?.children(of: session.sessionID).first { model.selectSession(child.sessionID) } }
            shortcut("Previous Sibling", .leftArrow, option) { model.jumpSibling(delta: -1) }
            shortcut("Next Sibling", .rightArrow, option) { model.jumpSibling(delta: 1) }
        }
    }
}

private struct SettingsView: View {
    @AppStorage("localHostID") private var localHostID = ProcessInfo.processInfo.hostName
    @AppStorage("terminalAppPath") private var terminalAppPath = "/Applications/Ghostty.app"
    @AppStorage("localEditorTemplate") private var localEditorTemplate = ""
    @AppStorage("remoteEditorTemplate") private var remoteEditorTemplate = ""
    @Bindable var model: AppModel
    var body: some View {
        Form {
            TextField("Hub URL", text: $model.hubURL)
            TextField("This Mac host name", text: $localHostID)
            TextField("Terminal app path", text: $terminalAppPath)
            TextField("Local editor URL template", text: $localEditorTemplate)
            TextField("Remote editor URL template", text: $remoteEditorTemplate)
            if model.invalidURL { Text("enter a full http or https hub url.").font(.caption) }
            Button("Save and reconnect") { model.connect(urlString: model.hubURL) }.keyboardShortcut(.defaultAction)
        }.formStyle(.grouped).frame(width: 480)
    }
}
