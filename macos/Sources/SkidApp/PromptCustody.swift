import AppKit
import SkidCore

extension AppController {
    func send(queue: Bool = false) {
        guard let store, canSend(queue: queue) else { return }
        let target = selectedSession.flatMap { $0.phase == .working ? $0.activeTurnID : nil } ?? ""
        let enqueue = queue || (!target.isEmpty && staged?.hasUserChanges == true)
        let model = draftModel, effort = draftEffort
        do {
            let id = try draftStore.submit(sessionID: store.selectedSessionID, visit: store.visitID)
            transmit(id, store: store, model: model, effort: effort, enqueue: enqueue, target: target)
        } catch { statusNotice = .error(error.localizedDescription) }
    }

    private func transmit(_ inputID: String, store: SkidStore, model: String, effort: String,
                          enqueue: Bool, target: String) {
        guard let entry = draftStore.outbox[inputID] else { return }
        inFlightInputs.insert(inputID)
        focusComposer()
        render()
        Task {
            defer {
                inFlightInputs.remove(inputID)
                render()
            }
            do {
                switch entry.draft {
                case .message(let id, let draft):
                    _ = try await store.client.sendMessage(.with {
                        $0.sessionID = id; $0.inputID = inputID
                        $0.text = draft.buffer.text; $0.attachments = draft.buffer.uploads
                        $0.model = draft.stagedModel
                        if let effort = draft.stagedEffort { $0.effort = effort }
                        $0.dispatch = enqueue ? .queue(.init()) : .steerTurnID(target)
                    })
                    guard self.store === store else { return }
                    received(id, inputID)
                case .start(let draft):
                    let response = try await store.client.startSession(startRequest(draft, inputID, model, effort))
                    guard self.store === store else { return }
                    store.insertIfAbsent(response.session)
                    received(response.session.sessionID, inputID)
                }
            } catch {
                guard self.store === store, draftStore.outbox[inputID] != nil else { return }
                if case SkidError.refusal(_, let reason) = error {
                    statusNotice = .error(reason)
                    do { try draftStore.returnToComposer(inputID, refusal: reason) }
                    catch { statusNotice = .error(error.localizedDescription) }
                } else {
                    reconcile([inputID], store)
                }
            }
        }
    }

    private func startRequest(_ draft: NewSessionComposer, _ inputID: String,
                              _ model: String, _ effort: String) -> Skid_V1_StartSessionRequest {
        let m = draft.manifest
        return .with {
            $0.inputID = inputID
            $0.hostID = m.hostID; $0.profileKey = m.profileKey; $0.parentID = m.parentID
            $0.cwd = m.cwd; $0.createWorktree = m.createWorktree
            $0.model = model; $0.effort = effort
            $0.initialPrompt = draft.buffer.text; $0.attachments = draft.buffer.uploads
        }
    }

    func reconcile(_ ids: [String], _ store: SkidStore) {
        Task {
            for id in ids {
                guard self.store === store else { return }
                if let sessionID = await draftStore.lookup(id, using: store.client), self.store === store {
                    received(sessionID, id)
                    render()
                }
            }
            guard self.store === store else { return }
            do { try await store.hydrateDraftSessions() }
            catch { if self.store === store { statusNotice = .error(error.localizedDescription) } }
        }
    }

    func received(_ sessionID: String, _ inputID: String) {
        guard let entry = draftStore.outbox[inputID] else { return }
        do {
            switch entry.draft {
            case .start: try selectStartedSession(sessionID, inputID)
            case .message: try draftStore.remove(inputID)
            }
        } catch { statusNotice = .error(error.localizedDescription) }
    }

    func resolveDeferredStarts() {
        for (id, entry) in draftStore.outbox {
            if let sid = entry.startedSessionID { received(sid, id) }
        }
    }

    private func selectStartedSession(_ sessionID: String, _ inputID: String) throws {
        guard let store, let entry = draftStore.outbox[inputID], case .start(let draft) = entry.draft else { return }
        let follow = store.visitID == entry.visit && overlay == .none && draftStore.composerEmpty(nil)
        if follow && store.sessions[sessionID] == nil {
            try draftStore.deferStart(inputID, sessionID: sessionID)
            return
        }
        try draftStore.remove(inputID)
        if follow { selectSession(sessionID, startingPromptText: draft.buffer.startingPromptText) }
    }

    private func confirmRestore() -> Bool {
        let alert = NSAlert()
        alert.messageText = "may already have arrived — restore to composer?"
        alert.addButton(withTitle: "cancel")
        alert.addButton(withTitle: "restore")
        return alert.runModal() == .alertSecondButtonReturn
    }

    func editLocal(_ inputID: String, discard: Bool = false) {
        guard let entry = draftStore.outbox[inputID] else { return }
        do {
            if discard { try draftStore.remove(inputID) }
            else {
                guard entry.localError != nil || confirmRestore() else { return }
                try draftStore.returnToComposer(inputID)
            }
            render()
        } catch { statusNotice = .error(error.localizedDescription) }
    }

    private func recover(_ input: Skid_V1_PendingInput, from sessionID: String, store: SkidStore) async throws -> Skid_V1_InputPayload {
        let reply = try await store.client.getInput(.with {
            $0.sessionID = sessionID; $0.inputID = input.inputID; $0.includePayload = true
        })
        guard reply.hasPayload, reply.inputID == input.inputID,
              [.refused, .withdrawn, .unknown].contains(reply.state),
              reply.state != .unknown || input.state == .unknown else {
            throw SkidError.protocolError("input changed — check the session")
        }
        if self.store === store, !reply.refusalReason.isEmpty { statusNotice = .error(reply.refusalReason) }
        return reply.payload
    }

    func editInput(_ input: Skid_V1_PendingInput, discard: Bool = false) {
        guard let store, let s = selectedSession, !s.nativeID.isEmpty else { return }
        let id = s.sessionID
        if !discard {
            guard draftStore.composerEmpty(id) else { statusNotice = .error("clear composer to edit queued message"); return }
            guard input.state != .unknown || confirmRestore() else { return }
        }
        Task {
            do {
                if !discard {
                    let payload: Skid_V1_InputPayload
                    if input.state == .queued {
                        let reply = try await store.client.withdrawInput(.with { $0.inputID = input.inputID })
                        guard reply.hasPayload else { throw SkidError.protocolError("missing withdrawn input") }
                        payload = reply.payload
                    } else {
                        payload = try await recover(input, from: id, store: store)
                    }
                    guard self.store === store, store.sessions[id]?.nativeID.isEmpty == false else { return }
                    guard draftStore.composerEmpty(id) else {
                        statusNotice = .error("input kept — clear composer to restore")
                        return
                    }
                    var drafts = sessionDrafts
                    drafts[id] = SessionComposer(buffer: ComposerBuffer(text: payload.text, attachments: payload.attachments),
                                                 stagedModel: payload.model, stagedEffort: payload.hasEffort ? payload.effort : nil)
                    try draftStore.save(drafts)
                    render()
                }
                _ = try await store.client.dismissInput(.with { $0.inputID = input.inputID })
            } catch { if self.store === store { statusNotice = .error(error.localizedDescription) } }
        }
    }

    enum BirthAction { case retry, edit, discard }

    func recoverBirth(_ action: BirthAction, input: Skid_V1_PendingInput?) {
        guard let store, let s = selectedSession, s.isTerminal, s.nativeID.isEmpty, s.isHumanOwned else { return }
        let visit = store.visitID
        if action == .edit && !draftStore.composerEmpty(nil) { statusNotice = .error("clear new draft to edit"); return }
        if action != .discard && input?.state == .unknown && !confirmRestore() { return }
        Task {
            do {
                if action != .discard {
                    var draft = NewSessionComposer()
                    draft.manifest.hostID = s.hostID; draft.manifest.profileKey = s.profileKey
                    draft.manifest.cwd = s.cwd; draft.manifest.createWorktree = s.createWorktree
                    draft.manifest.parentID = s.parentID; draft.manifest.model = s.model; draft.manifest.effort = s.effort
                    if let input {
                        let payload = try await recover(input, from: s.sessionID, store: store)
                        guard self.store === store else { return }
                        draft.buffer = ComposerBuffer(text: payload.text, attachments: payload.attachments)
                        if !payload.model.isEmpty { draft.manifest.model = payload.model }
                        if payload.hasEffort { draft.manifest.effort = payload.effort }
                    }
                    if action == .retry {
                        let m = draft.manifest
                        let inputID = input == nil ? "" : UUID().uuidString.lowercased()
                        let response = try await store.client.startSession(startRequest(draft, inputID, m.model, m.effort))
                        guard self.store === store else { return }
                        store.insertIfAbsent(response.session)
                        if store.visitID == visit && overlay == .none {
                            selectSession(response.session.sessionID, startingPromptText: draft.buffer.startingPromptText)
                        }
                    } else {
                        guard draftStore.composerEmpty(nil) else { statusNotice = .error("clear new draft to edit"); return }
                        try draftStore.save(draft)
                        render()
                    }
                }
                let closed = try await finishBirth(store, s, inputID: input?.inputID)
                if self.store === store, store.visitID == visit, action != .retry,
                   action == .edit || closed { selectSession(nil) }
            } catch { if self.store === store { statusNotice = .error(error.localizedDescription) } }
        }
    }

    private func finishBirth(_ store: SkidStore, _ session: Skid_V1_Session, inputID: String?) async throws -> Bool {
        let id = session.sessionID
        if let inputID {
            _ = try await store.client.dismissInput(.with { $0.inputID = inputID })
            if session.pendingInputs.count > 1 {
                // Concurrent dismissals can both beat the stream. GetSession only accepts a launch key.
                let snapshot = try await store.client.getSnapshot(.with { $0.includeEnded = true; $0.endedLimit = .max })
                guard snapshot.sessions.first(where: { $0.sessionID == id })?.pendingInputs.isEmpty == true else { return false }
            }
        }
        _ = try await store.client.closeSession(.with { $0.sessionID = id; $0.ackThroughSeq = session.attentionSeq })
        return true
    }
}
