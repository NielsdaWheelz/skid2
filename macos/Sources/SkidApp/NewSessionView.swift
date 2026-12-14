import SkidCore
import SwiftUI

@MainActor @Observable final class NewSessionForm {
    var request = Skid_V1_StartSessionRequest()
    let draft = SessionDraft()
    var addDirs = ""
    private(set) var provider: Skid_V1_Provider?

    func select(in hosts: [String: Skid_V1_HostInfo], hostID: String? = nil, profileKey: String? = nil) {
        let preferred = hosts[hostID ?? request.hostID]
        let host = preferred?.online == true ? preferred
            : hosts.values.filter(\.online).min { $0.hostID < $1.hostID } ?? preferred
        let available = host?.profiles.filter { $0.unavailableReason.isEmpty } ?? []
        let nextHostID = host?.hostID ?? ""
        if request.hostID != nextHostID {
            request.hostID = nextHostID
            request.cwd = ""
            request.profileKey = ""
        }
        let profile = available.first { $0.key == (profileKey ?? request.profileKey) } ?? available.first
        if provider != profile?.provider {
            provider = profile?.provider
            (draft.stagedModel, draft.stagedEffort) = ("", "")
        }
        request.profileKey = profile?.key ?? ""
    }
}

extension AppModel {
    func startNewSession(parentID: String? = nil) {
        guard let store, store.connection == .connected, !isQuickSearchPresented else { return }
        if let parentID, store.sessions[parentID]?.isOpen != true { return }
        if parentID == nil, newSession != nil { return }

        let form = NewSessionForm()
        form.select(in: store.hosts, hostID: selectedSession?.hostID, profileKey: selectedSession?.profileKey)
        form.request.parentID = parentID ?? ""
        if let session = selectedSession {
            if session.hostID == form.request.hostID { form.request.cwd = session.cwd }
            if session.provider == form.provider {
                (form.draft.stagedModel, form.draft.stagedEffort) = (session.model, session.effort)
            }
        }
        selectSession(nil)
        newSession = form
    }
    func start(_ source: Skid_V1_StartSessionRequest, draft: SessionDraft, provider: Skid_V1_Provider) {
        guard let store, activeDraft === draft else { return }
        var request = source
        if request.model == "default" { request.model = "" }
        request.initialPrompt = draft.text
        request.attachments = draft.uploads
        draft.deliver {
            let response = try await store.client.startSession(request)
            guard self.store === store else { return }
            store.acceptStarted(response.session)
            if self.activeDraft === draft { self.selectSession(response.session.sessionID) }
        } failure: { error in
            describeError(error, action: .start, hostID: request.hostID, provider: provider,
                          profileKey: request.profileKey, nativeID: request.resumeNativeID, sessions: store.sessions)
        }
    }
}

struct NewSessionView: View {
    let model: AppModel
    let store: SkidStore
    @Bindable var form: NewSessionForm
    private var host: Skid_V1_HostInfo? { store.hosts[form.request.hostID] }
    private var profile: Skid_V1_ProfileInfo? { host?.profiles.first { $0.key == form.request.profileKey } }
    private var canStart: Bool {
        form.draft.canDeliver && host?.online == true && profile?.unavailableReason == ""
            && profile?.provider == form.provider
            && (form.request.parentID.isEmpty || store.sessions[form.request.parentID]?.isOpen == true)
            && !form.request.cwd.trimmingCharacters(in: .whitespacesAndNewlines).isEmpty
    }

    var body: some View {
        let draft = form.draft
        let hostSelection = Binding(get: { form.request.hostID }, set: { form.select(in: store.hosts, hostID: $0) })
        let profileSelection = Binding(get: { form.request.profileKey }, set: { form.select(in: store.hosts, profileKey: $0) })
        VStack(spacing: 0) {
            Form {
                if !form.request.parentID.isEmpty { Text("child of \(store.sessions[form.request.parentID]?.displayTitle ?? form.request.parentID)") }
                Picker("host", selection: hostSelection) {
                    ForEach(store.hosts.values.sorted { $0.hostID < $1.hostID }, id: \.hostID) { host in
                        Text(host.hostID + (host.online ? "" : " · offline")).tag(host.hostID).disabled(!host.online)
                    }
                }
                Picker("profile", selection: profileSelection) {
                    ForEach(host?.profiles ?? [], id: \.key) { profile in
                        let quota = store.quotas.first { $0.profileKey == profile.key && $0.provider == profile.provider }
                        let balance = quota?.tightest.flatMap { $0.percent == nil ? nil : $0.value + " left" }
                        let label = [profile.label.isEmpty ? profile.key : profile.label, profile.unavailableReason, balance ?? ""]
                        Text(label.filter { !$0.isEmpty }.joined(separator: " · ")).tag(profile.key).disabled(!profile.unavailableReason.isEmpty)
                    }
                }
                HStack {
                    TextField("cwd", text: $form.request.cwd)
                    let paths = Set(store.sessions.values.lazy.filter { $0.hostID == form.request.hostID && !$0.cwd.isEmpty }.map(\.cwd))
                    if !paths.isEmpty {
                        Menu("▾") {
                            ForEach(paths.sorted(), id: \.self) { path in Button(path) { form.request.cwd = path } }
                        }.menuStyle(.borderlessButton).fixedSize()
                    }
                }
                Toggle("create worktree", isOn: $form.request.createWorktree).disabled(!form.request.resumeNativeID.isEmpty)
                DisclosureGroup("options") {
                    TextField("manual title", text: $form.request.manualTitle)
                    TextField("resume native id", text: $form.request.resumeNativeID).onChange(of: form.request.resumeNativeID) {
                        if !form.request.resumeNativeID.isEmpty { form.request.createWorktree = false }
                    }
                    TextField("add dirs (comma-separated)", text: $form.addDirs)
                }
                Section("initial prompt") {
                    ComposerTextView(draft: draft, text: draft.text, onSubmit: start)
                    attachmentStrip(draft)
                    ModelEffortMenus(draft: draft, provider: form.provider ?? .unspecified, store: store).id(form.provider)
                }
            }.formStyle(.grouped).disabled(draft.inFlight)
            HStack {
                actionStatus(draft, in: model)
                Spacer()
                Button("Cancel") { model.newSession = nil }
                Button("Start", action: start).disabled(!canStart).buttonStyle(.borderedProminent)
            }.padding()
        }
        .onChange(of: store.hosts, initial: true) { form.select(in: store.hosts) }
    }

    private func start() {
        guard canStart, let profile, model.newSession === form else { return }
        let draft = form.draft
        var request = form.request
        request.cwd = request.cwd.trimmingCharacters(in: .whitespacesAndNewlines)
        request.resumeNativeID = request.resumeNativeID.trimmingCharacters(in: .whitespacesAndNewlines)
        request.manualTitle = sanitizeTitleInput(request.manualTitle)
        request.addDirs = form.addDirs.split(separator: ",").map { $0.trimmingCharacters(in: .whitespacesAndNewlines) }.filter { !$0.isEmpty }
        request.model = draft.stagedModel
        request.effort = draft.stagedEffort
        model.start(request, draft: draft, provider: profile.provider)
    }
}
