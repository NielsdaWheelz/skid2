import SkidCore
import SwiftUI

// The standalone 6.4 toolchain ships the State property wrapper but omits the SDK's same-named macro plugin.
typealias ViewState<Value> = SwiftUI.State<Value>

@MainActor @Observable final class AppModel: NSObject, NSApplicationDelegate {
    private(set) var hubURL = (ProcessInfo.processInfo.environment["SKID_HUB_URL"] ?? UserDefaults.standard.string(forKey: "hubURL") ?? "")
        .trimmingCharacters(in: .whitespacesAndNewlines)
    private(set) var store: SkidStore?
    let localMachineID = platformUUID()
    let editors = EditorApp.discover()
    let notifications = NotificationController()
    private(set) var isMainWindowKey = false
    var mainWindow: NSWindow? { NSApp.windows.first { $0.identifier?.rawValue == "main" } }
    @ObservationIgnored private var drafts: [String: SessionDraft] = [:]
    var answers: [String: InteractionState] = [:]
    var lastAnsweredSessionID: String?
    var newSession: NewSessionForm?
    var sessionAlert: SessionAlert?
    var selectedSession: Skid_V1_Session? { store?.selectedSessionID.flatMap { store?.sessions[$0] } }
    var activeDraft: SessionDraft? {
        if let newSession { return newSession.draft }
        guard let session = selectedSession, session.canCompose else { return nil }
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

    func connect(_ url: URL, save: Bool = true) {
        guard store == nil || url.absoluteString != hubURL else { return }
        disconnect()
        hubURL = url.absoluteString
        if save { UserDefaults.standard.set(hubURL, forKey: "hubURL") }
        let store = SkidStore(client: SkidClient(baseURL: url))
        store.isForeground = isMainWindowKey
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
        isQuickSearchPresented = false
        newSession = nil
        sessionAlert = nil
        drafts.removeAll()
        syncSessions([:])
        showSettled = false
    }

    var tree: SessionTree {
        buildSessionTree(sessions: store.map { Array($0.sessions.values) } ?? [],
                         selectedID: store?.selectedSessionID, expandedFinishedParents: expandedFinishedParents)
    }

    func selectSession(_ id: String?) {
        if let id {
            guard store?.sessions[id] != nil else { return }
            newSession = nil
        }
        guard id != store?.selectedSessionID else { return }
        lastAnsweredSessionID = nil
        sessionAlert = nil
        store?.selectSession(id)
    }

    func jumpNextAttention() {
        let waiting = lastAnsweredSessionID.flatMap { answered in store?.activeSessions.first { $0.sessionID != answered && $0.phase == .awaitingInteraction } }
        if let id = waiting?.sessionID ?? store?.nextAttentionSessionID() { selectSession(id) }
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

    enum Control { case rename(String), close(children: Bool), cancel }

    func cancelTurnID(for session: Skid_V1_Session) -> String? {
        guard let store, store.connection == .connected, store.selectedSessionID == session.sessionID,
              session.isLive(in: store.sessions), store.sessions[session.sessionID]?.hasActiveTurn == true else { return nil }
        if let id = store.openTurn?.turnID, !id.isEmpty { return id }
        return session.provider == .claude ? "" : nil
    }

    func control(_ action: Control, _ s: Skid_V1_Session) {
        let id = s.sessionID
        guard let store, store.connection == .connected, store.selectedSessionID == id, s.isLive(in: store.sessions) else { return }
        let turnID: String
        if case .cancel = action {
            guard let active = cancelTurnID(for: s) else { return }
            turnID = active
        } else { turnID = "" }
        let draft = draft(for: id)
        draft.failure = nil
        Task {
            do {
                switch action {
                case .rename(let title): _ = try await store.client.renameSession(.with { $0.sessionID = id; $0.manualTitle = sanitizeTitleInput(title) })
                case .close(let children): _ = try await store.client.closeSession(.with { $0.sessionID = id; $0.includeChildren = children })
                case .cancel: _ = try await store.client.cancelTurn(.with { $0.sessionID = id; $0.turnID = turnID })
                }
            } catch {
                guard self.store === store else { return }
                if case .close = action, case SkidError.refusal(.hasChildren, _) = error, store.selectedSessionID == id {
                    if s.isLive(in: store.sessions) { sessionAlert = .close(s, children: true) }
                } else { draft.failure = s.failure(error, action: .control) }
            }
        }
    }
}

extension Skid_V1_Session {
    func isLive(in sessions: [String: Skid_V1_Session]) -> Bool {
        guard let live = sessions[sessionID] else { return false }
        return live.isOpen && live.incarnation == incarnation
    }

    func failure(_ error: Error, action: ActionKind) -> String {
        describeError(error, action: action, hostID: hostID)
    }
}

enum SessionAlert: Equatable { case rename(Skid_V1_Session), close(Skid_V1_Session, children: Bool), error(String) }

extension AppModel {
    func applicationWillFinishLaunching(_ notification: Notification) { NSApp.setActivationPolicy(.regular) }
    func applicationDidFinishLaunching(_ notification: Notification) {
        notifications.start(model: self)
        for name in [NSApplication.didBecomeActiveNotification, NSApplication.didResignActiveNotification,
                     NSWindow.didBecomeKeyNotification, NSWindow.didResignKeyNotification, NSWindow.willCloseNotification,
                     NSWindow.didMiniaturizeNotification, NSWindow.didDeminiaturizeNotification] {
            NotificationCenter.default.addObserver(self, selector: #selector(updateVisibility), name: name, object: nil)
        }
        NSWorkspace.shared.notificationCenter.addObserver(self, selector: #selector(didWake), name: NSWorkspace.didWakeNotification, object: nil)
        updateVisibility(notification)
        if let url = httpURL(hubURL) { connect(url, save: false) }
        NSApp.activate()
    }

    @objc private func didWake(_ notification: Notification) {
        guard let store else { return }
        let old = runTask
        old?.cancel()
        runTask = Task {
            _ = await old?.value
            guard !Task.isCancelled else { return }
            await store.client.resetConnections()
            guard !Task.isCancelled else { return }
            await store.run()
        }
    }

    @objc private func updateVisibility(_ notification: Notification) {
        let window = mainWindow
        let closing = notification.name == NSWindow.willCloseNotification && notification.object as? NSWindow === window
        let key = NSApp.isActive && window?.isKeyWindow == true && window?.isVisible == true && window?.isMiniaturized == false && !closing
        if key != isMainWindowKey {
            isMainWindowKey = key
            store?.isForeground = key
        }
    }

    func applicationWillTerminate(_ notification: Notification) { disconnect() }
}

@main struct SkidApp: App {
    @Environment(\.openWindow) private var openWindow
    @NSApplicationDelegateAdaptor(AppModel.self) private var appModel
    var body: some Scene {
        @Bindable var model = appModel
        Window("Skid", id: "main") {
            NavigationSplitView {
                SidebarView(model: model).navigationSplitViewColumnWidth(min: 220, ideal: 270, max: 400)
            } detail: {
                FeedView(model: model)
            }
            .toolbar {
                Button { model.startNewSession() } label: { Label("New Session", systemImage: "plus") }
                    .disabled(model.store?.connection != .connected || model.isQuickSearchPresented)
                LauncherButtons(model: model)
                Button { model.showInspector.toggle() } label: { Label("Toggle Inspector", systemImage: "sidebar.right") }
            }
            .modifier(SessionAlertModifier(model: model))
            .onAppear { model.notifications.openMainWindow = { [openWindow] in openWindow(id: "main") } }
            .inspector(isPresented: $model.showInspector) {
                if model.showInspector { InspectorView(model: model) }
            }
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

private struct SessionAlertModifier: ViewModifier {
    @Bindable var model: AppModel
    @ViewState private var renameTitle = ""

    func body(content: Content) -> some View {
        let title = switch model.sessionAlert {
        case .close(let session, _): "Close " + session.displayTitle + "?"
        case .error: "Launch failed"
        default: "Rename Session"
        }
        content
            .onChange(of: model.sessionAlert) { _, alert in
                if case .rename(let session) = alert { renameTitle = session.manualTitled ? session.title : "" }
            }
            .alert(title, item: $model.sessionAlert) { alert in
                switch alert {
                case .rename(let session):
                    TextField("automatic title", text: $renameTitle)
                    Button("Rename") { model.control(.rename(renameTitle), session) }
                case .close(let session, let children):
                    Button(children ? "Close with children" : "Close Session", role: .destructive) {
                        model.control(.close(children: children), session)
                    }
                case .error: EmptyView()
                }
                if case .error = alert { Button("OK", role: .cancel) {} }
                else { Button("Cancel", role: .cancel) {} }
            } message: { alert in
                if case .error(let message) = alert { Text(message) }
                if case .close(let session, let children) = alert {
                    if children { Text("closing this session will also close its live child sessions.") }
                    else if session.hasActiveTurn { Text("closing this session will interrupt its active turn.") }
                    else { Text("this will close the session on its host.") }
                }
            }
    }
}

private struct EditingTranscript: FocusedValueKey { typealias Value = Bool }

extension FocusedValues {
    var editingTranscript: Bool? {
        get { self[EditingTranscript.self] }
        set { self[EditingTranscript.self] = newValue }
    }
}

private struct SkidCommands: Commands {
    let model: AppModel
    @FocusedValue(\.editingTranscript) private var editingTranscript

    private func answer(_ kind: AnswerKind?, to card: Skid_V1_Interaction?) {
        // The embedded AppKit editor can take first responder independently of SwiftUI focus.
        guard !(NSApp.keyWindow?.firstResponder is PasteDropTextView) else { return }
        model.answer(kind, to: card)
    }

    private func shortcut(_ title: String, _ key: KeyEquivalent, _ modifiers: EventModifiers = .command,
                          enabled: Bool = true, _ action: @escaping () -> Void) -> some View {
        Button(title, action: action).keyboardShortcut(key, modifiers: modifiers)
            .disabled(!enabled || !model.isMainWindowKey || model.isQuickSearchPresented || model.sessionAlert != nil)
    }
    var body: some Commands {
        let session = model.selectedSession
        let draft = model.activeDraft
        let card = model.answerableCard
        let primary = model.primaryAnswer
        let connected = model.store?.connection == .connected
        let canEdit = connected && session?.isOpen == true
        let shifted: EventModifiers = [.command, .shift], option: EventModifiers = [.command, .option]
        CommandGroup(replacing: .newItem) {
            shortcut("New Session", "n", enabled: connected) { model.startNewSession() }
            shortcut("New Child Session", "n", shifted, enabled: canEdit) { model.startNewSession(parentID: session?.sessionID) }
        }
        CommandMenu("Skid") {
            shortcut("Attach Files…", "a", shifted, enabled: draft?.inFlight == false) { draft.map(pickAttachments) }
            shortcut("Stop Turn", ".", enabled: session.flatMap(model.cancelTurnID) != nil) { if let session { model.control(.cancel, session) } }
            shortcut("Rename Session…", "r", shifted, enabled: canEdit) {
                guard let session else { return }
                model.sessionAlert = .rename(session)
            }
            shortcut("Close Session", ".", shifted, enabled: canEdit) {
                guard let session = model.selectedSession, let store = model.store else { return }
                let children = hasLiveDescendants(of: session.sessionID, in: store.sessions)
                if session.phase == .idle && !children { model.control(.close(children: false), session) }
                else { model.sessionAlert = .close(session, children: children) }
            }
            shortcut("Copy Native ID", "c", shifted, enabled: session?.nativeID.isEmpty == false) {
                guard let session else { return }
                NSPasteboard.general.clearContents()
                NSPasteboard.general.setString(session.nativeID, forType: .string)
            }
            ForEach(0..<4) { index in
                let options = card?.permission.options ?? []
                shortcut("Answer Option \(index + 1)", KeyEquivalent(Character(String(index + 1))),
                         enabled: editingTranscript != true && options.indices.contains(index)) {
                    answer(.permissionOptionID(options[index].optionID), to: card)
                }
            }
            shortcut("Submit Answer / Approve Plan", .return, enabled: editingTranscript != true && primary != nil) {
                answer(primary, to: card)
            }
            Divider()
            shortcut("Next Attention", "j") { model.jumpNextAttention() }
            shortcut("Find Session…", "k") { model.isQuickSearchPresented = true }
            Group {
                shortcut("Find in Session…", "f") { model.requestFind() }
                shortcut("Find Next", "g") { model.requestFind(move: 1) }
                shortcut("Find Previous", "g", shifted) { model.requestFind(move: -1) }
            }.disabled(session == nil)
            Divider()
            shortcut("Next Session", "]", shifted) { model.stepSession(delta: 1) }
            shortcut("Previous Session", "[", shifted) { model.stepSession(delta: -1) }
            Divider()
            shortcut("Parent Session", .upArrow, option) { if let id = session?.parentID { model.selectSession(id) } }
            shortcut("First Child", .downArrow, option) { if let session, let child = model.store?.children(of: session.sessionID).first { model.selectSession(child.sessionID) } }
            shortcut("Previous Sibling", .leftArrow, option) { model.jumpSibling(delta: -1) }
            shortcut("Next Sibling", .rightArrow, option) { model.jumpSibling(delta: 1) }
        }
    }
}

struct SkidPrefs: DynamicProperty {
    @AppStorage("terminalAppPath") var terminalAppPath = "/Applications/Ghostty.app"
    @AppStorage("defaultEditorBundleID") var defaultEditorBundleID = ""

    func activeEditor(in editors: [EditorApp]) -> EditorApp? {
        editors.first { $0.bundleID == defaultEditorBundleID } ?? editors.first
    }
}

private struct SettingsView: View {
    let model: AppModel
    private var prefs = SkidPrefs()

    var body: some View {
        Form {
            Section("Hub") { HubConnection(model: model, draft: model.hubURL).id(model.hubURL) }
            Section("Launchers") {
                TextField("Terminal app path", text: prefs.$terminalAppPath)
                Picker("Default editor", selection: prefs.$defaultEditorBundleID) {
                    Text("Automatic").tag("")
                    ForEach(model.editors, id: \.bundleID) { app in Text(app.name).tag(app.bundleID) }
                }
            }
        }.formStyle(.grouped).frame(width: 480)
    }
}

struct HubConnection: View {
    let model: AppModel
    @ViewState var draft: String

    var body: some View {
        let url = httpURL(draft)
        TextField("Hub URL", text: $draft, prompt: Text("https://dev-server.your-tailnet.ts.net:7341"))
            .onSubmit { if let url { model.connect(url) } }
        if !draft.isEmpty && url == nil { Text("enter a full http or https hub url.").font(.caption) }
        Button(model.store == nil ? "Connect" : "Save and reconnect") {
            if let url { model.connect(url) }
        }.disabled(url == nil || (model.store != nil && url?.absoluteString == model.hubURL))
    }
}
