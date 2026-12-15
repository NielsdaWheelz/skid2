import SkidCore
import SwiftUI

@MainActor @Observable final class NewSessionForm {
    var request = Skid_V1_StartSessionRequest()
    let draft = SessionDraft()

    func selectHost(_ host: Skid_V1_HostInfo?, preferring key: String? = nil) {
        if request.hostID != host?.hostID { request.cwd = "" }
        request.hostID = host?.hostID ?? ""
        let available = host?.profiles.filter { $0.unavailableReason.isEmpty } ?? []
        selectProfile(available.first { $0.key == key } ?? available.first)
    }

    func selectProfile(_ profile: Skid_V1_ProfileInfo?) {
        request.profileKey = profile?.key ?? ""
        draft.selectModel(profile?.defaultModel)
    }
}

extension AppModel {
    func startNewSession(parentID: String? = nil) {
        guard let store, store.connection == .connected, !isQuickSearchPresented else { return }
        if let parentID, store.sessions[parentID]?.isOpen != true { return }
        if parentID == nil, newSession?.request.parentID.isEmpty == true { return }

        let form = NewSessionForm()
        let preferred = selectedSession.flatMap { store.hosts[$0.hostID] }
        let host = preferred?.online == true ? preferred
            : store.sortedHosts.first(where: \.online) ?? preferred
        form.selectHost(host, preferring: selectedSession?.profileKey)
        form.request.parentID = parentID ?? ""
        if let session = selectedSession, session.hostID == form.request.hostID, session.hasReusableCwd { form.request.cwd = session.cwd }
        selectSession(nil)
        newSession = form
    }
}

struct NewSessionView: View {
    let model: AppModel
    let store: SkidStore
    @Bindable var form: NewSessionForm
    private var host: Skid_V1_HostInfo? { store.hosts[form.request.hostID] }
    private var profile: Skid_V1_ProfileInfo? { host?.profiles.first { $0.key == form.request.profileKey } }
    private var canStart: Bool {
        guard let profile, profile.unavailableReason.isEmpty else { return false }
        return form.draft.canDeliver && store.connection == .connected && host?.online == true
            && (profile.models.isEmpty || profile.model(form.draft.stagedModel) != nil)
            && (form.request.parentID.isEmpty || store.sessions[form.request.parentID]?.isOpen == true)
            && !form.request.cwd.trimmingCharacters(in: .whitespacesAndNewlines).isEmpty
    }

    var body: some View {
        let draft = form.draft
        let hostSelection = Binding(get: { form.request.hostID }, set: { id in
            if id != form.request.hostID, let host = store.hosts[id] { form.selectHost(host) }
        })
        let profileSelection = Binding(get: { form.request.profileKey }, set: { key in
            if key != form.request.profileKey, let profile = host?.profiles.first(where: { $0.key == key }) {
                form.selectProfile(profile)
            }
        })
        VStack(spacing: 0) {
            Form {
                if !form.request.parentID.isEmpty { Text("child of \(store.sessions[form.request.parentID]?.displayTitle ?? form.request.parentID)") }
                Picker("host", selection: hostSelection) {
                    if host == nil {
                        let id = form.request.hostID
                        Text(id.isEmpty ? "select host" : id + " · offline").tag(id).disabled(true)
                    }
                    ForEach(store.sortedHosts, id: \.hostID) { host in
                        Text(host.hostID + (host.online ? "" : " · offline")).tag(host.hostID).disabled(!host.online)
                    }
                }
                Picker("profile", selection: profileSelection) {
                    if profile == nil {
                        let key = form.request.profileKey
                        Text(key.isEmpty ? "select profile" : key + " · unavailable").tag(key).disabled(true)
                    }
                    ForEach(host?.profiles ?? [], id: \.key) { profile in
                        let quota = store.quotas.first { $0.profileKey == profile.key && $0.provider == profile.provider }
                        let balance = quota?.tightest.flatMap { $0.percent == nil ? nil : $0.value + " left" }
                        let label = [profile.displayLabel, profile.unavailableReason, balance ?? ""]
                        Text(label.filter { !$0.isEmpty }.joined(separator: " · ")).tag(profile.key).disabled(!profile.unavailableReason.isEmpty)
                    }
                }
                HStack {
                    TextField("cwd", text: $form.request.cwd)
                    let paths = Set(store.sessions.values.lazy.filter { $0.hostID == form.request.hostID && $0.hasReusableCwd }.map(\.cwd))
                    if !paths.isEmpty {
                        Menu("▾") {
                            ForEach(paths.sorted(), id: \.self) { path in Button(path) { form.request.cwd = path } }
                        }.menuStyle(.borderlessButton).fixedSize()
                    }
                }
                Toggle("create worktree", isOn: $form.request.createWorktree)
                TextField("title", text: $form.request.manualTitle)
                Section("initial prompt") {
                    ComposerTextView(draft: draft, text: draft.text, onSubmit: start)
                    attachmentStrip(draft)
                    ModelEffortMenus(profile: host?.online == true ? profile : nil, currentModel: "", currentEffort: "", draft: draft)
                }
            }.formStyle(.grouped).disabled(draft.inFlight)
            HStack {
                actionStatus(draft)
                Spacer()
                Button("Cancel") { model.newSession = nil }
                Button("Start", action: start).disabled(!canStart).buttonStyle(.borderedProminent)
            }.padding()
        }
        .onChange(of: profile?.models, initial: true) {
            if let model = profile?.model(draft.stagedModel) ?? profile?.defaultModel {
                draft.selectModel(model, keeping: draft.stagedEffort)
            }
        }
    }

    private func start() {
        guard canStart, model.store === store, model.newSession === form else { return }
        let draft = form.draft
        var request = form.request
        request.cwd = request.cwd.trimmingCharacters(in: .newlines)
        request.manualTitle = sanitizeTitleInput(request.manualTitle)
        (request.model, request.effort) = draft.selection(in: profile).overrides
        request.initialPrompt = draft.text
        request.attachments = draft.attachments.map(\.upload)
        draft.deliver(.start, hostID: request.hostID) {
            let response = try await store.client.startSession(request)
            guard model.store === store else { return }
            store.acceptStarted(response.session)
            if model.newSession === form { model.selectSession(response.session.sessionID) }
        }
    }
}
