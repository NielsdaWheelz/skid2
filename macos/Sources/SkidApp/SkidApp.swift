import SkidCore
import SwiftUI

// The standalone 6.4 toolchain ships the State property wrapper but omits the SDK's same-named macro plugin.
typealias ViewState<Value> = SwiftUI.State<Value>

@MainActor @Observable final class AppModel {
    var hubURL: String
    var localHostID: String { didSet { UserDefaults.standard.set(localHostID, forKey: "localHostID") } }
    var terminalAppPath: String { didSet { UserDefaults.standard.set(terminalAppPath, forKey: "terminalAppPath") } }
    var localEditorTemplate: String { didSet { UserDefaults.standard.set(localEditorTemplate, forKey: "localEditorTemplate") } }
    var remoteEditorTemplate: String { didSet { UserDefaults.standard.set(remoteEditorTemplate, forKey: "remoteEditorTemplate") } }
    private(set) var store: SkidStore?
    let notifications = NotificationController()
    @ObservationIgnored private var runTask: Task<Void, Never>?
    var isQuickSearchPresented = false
    private(set) var findCommand: (id: Int, delta: Int?) = (0, nil)
    func requestFind(move delta: Int? = nil) { findCommand = (findCommand.id + 1, delta) }
    var showInspector = false
    var showSettled = false
    var expandedFinishedParents: Set<String> = []
    private(set) var invalidURL = false

    init() {
        let defaults = UserDefaults.standard
        hubURL = (ProcessInfo.processInfo.environment["SKID_HUB_URL"] ?? defaults.string(forKey: "hubURL") ?? "")
            .trimmingCharacters(in: .whitespacesAndNewlines)
        localHostID = defaults.string(forKey: "localHostID") ?? ProcessInfo.processInfo.hostName
        terminalAppPath = defaults.string(forKey: "terminalAppPath") ?? "/Applications/Ghostty.app"
        localEditorTemplate = defaults.string(forKey: "localEditorTemplate") ?? ""
        remoteEditorTemplate = defaults.string(forKey: "remoteEditorTemplate") ?? ""
        if !hubURL.isEmpty { connect(urlString: hubURL, save: false) }
    }

    func connect(urlString: String, save: Bool = true) {
        guard let url = httpURL(urlString) else {
            invalidURL = true
            return
        }
        disconnect()
        hubURL = url.absoluteString
        invalidURL = false
        if save { UserDefaults.standard.set(hubURL, forKey: "hubURL") }
        let store = SkidStore(client: SkidClient(baseURL: url))
        store.isForeground = NSApplication.shared.isActive
        self.store = store
        store.onNotice = { [weak self, weak store] notice in
            guard let self, let store, self.store === store else { return }
            self.notifications.post(notice: notice, store: store)
        }
        store.onSessionsChanged = notifications.syncSessions
        runTask = Task { await store.run() }
    }

    func disconnect() {
        store?.onSessionsChanged = nil
        notifications.clear()
        runTask?.cancel()
        runTask = nil
        store = nil
        expandedFinishedParents.removeAll()
        showSettled = false
    }

    var tree: SessionTree {
        buildSessionTree(sessions: store.map { Array($0.sessions.values) } ?? [],
                         selectedID: store?.selectedSessionID, expandedFinishedParents: expandedFinishedParents)
    }

    func jumpNextAttention() { if let id = store?.nextAttentionSessionID() { store?.selectSession(id) } }
    func jumpParent() {
        if let id = store?.selectedSessionID, let parent = store?.parent(of: id) { store?.selectSession(parent.sessionID) }
    }
    func jumpFirstChild() {
        if let id = store?.selectedSessionID, let child = store?.children(of: id).first { store?.selectSession(child.sessionID) }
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
        store?.selectSession(ids[(index + ids.count + delta) % ids.count])
    }
}

@MainActor private final class AppDelegate: NSObject, NSApplicationDelegate {
    let model = AppModel()
    func applicationWillFinishLaunching(_ notification: Notification) { NSApp.setActivationPolicy(.regular) }
    func applicationDidFinishLaunching(_ notification: Notification) {
        model.notifications.start(model: model)
        NSApp.activate()
    }
    func applicationDidBecomeActive(_ notification: Notification) { model.store?.isForeground = true }
    func applicationDidResignActive(_ notification: Notification) { model.store?.isForeground = false }
    func applicationWillTerminate(_ notification: Notification) { model.disconnect() }
}

@main struct SkidApp: App {
    @Environment(\.openWindow) private var openWindow
    @NSApplicationDelegateAdaptor(AppDelegate.self) private var delegate
    var body: some Scene {
        @Bindable var model = delegate.model
        Window("Skid", id: "main") {
            NavigationSplitView {
                SidebarView(model: model).navigationSplitViewColumnWidth(min: 220, ideal: 270, max: 400)
            } detail: {
                FeedView(model: model)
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
    var body: some Commands {
        CommandMenu("Skid") {
            Button("Next Attention") { model.jumpNextAttention() }.keyboardShortcut("j")
            Button("Find Session…") { model.isQuickSearchPresented = true }.keyboardShortcut("k")
            Group {
                Button("Find in Session…") { model.requestFind() }.keyboardShortcut("f")
                Button("Find Next") { model.requestFind(move: 1) }.keyboardShortcut("g")
                Button("Find Previous") { model.requestFind(move: -1) }.keyboardShortcut("g", modifiers: [.shift, .command])
            }.disabled(model.isQuickSearchPresented || model.store?.selectedSessionID == nil)
            Divider()
            Button("Next Session") { model.stepSession(delta: 1) }.keyboardShortcut("]", modifiers: [.shift, .command])
            Button("Previous Session") { model.stepSession(delta: -1) }.keyboardShortcut("[", modifiers: [.shift, .command])
            Divider()
            Button("Parent Session") { model.jumpParent() }.keyboardShortcut(.upArrow, modifiers: [.option, .command])
            Button("First Child") { model.jumpFirstChild() }.keyboardShortcut(.downArrow, modifiers: [.option, .command])
            Button("Previous Sibling") { model.jumpSibling(delta: -1) }.keyboardShortcut(.leftArrow, modifiers: [.option, .command])
            Button("Next Sibling") { model.jumpSibling(delta: 1) }.keyboardShortcut(.rightArrow, modifiers: [.option, .command])
        }
    }
}

private struct SettingsView: View {
    @Bindable var model: AppModel
    var body: some View {
        Form {
            TextField("Hub URL", text: $model.hubURL)
            TextField("This Mac host name", text: $model.localHostID)
            TextField("Terminal app path", text: $model.terminalAppPath)
            TextField("Local editor URL template", text: $model.localEditorTemplate)
            TextField("Remote editor URL template", text: $model.remoteEditorTemplate)
            if model.invalidURL { Text("enter a full http or https hub url.").font(.caption) }
            Button("Save and reconnect") { model.connect(urlString: model.hubURL) }.keyboardShortcut(.defaultAction)
        }.formStyle(.grouped).frame(width: 480)
    }
}
