import SkidCore
import SwiftUI

struct InteractionState {
    enum Status: Equatable { case editing, sending, failed(String) }
    var status = Status.editing
    var questions: [String: QuestionDraftValue] = [:]
}

struct QuestionDraftValue {
    enum Choice: Hashable { case option(String), other }
    var selected: Set<Choice> = []
    var text = ""
}

typealias AnswerKind = Skid_V1_InteractionAnswer.OneOf_Kind
extension Skid_V1_Interaction {
    var key: String { "interaction:\(sessionID):\(providerRequestID)" }
}

extension AppModel {
    func syncSessions(_ sessions: [String: Skid_V1_Session]) {
        switch sessionAlert {
        case .close(let session, _), .rename(let session):
            if !session.isLive(in: sessions) { sessionAlert = nil }
        case .error, nil: break
        }
        let pending = Set(sessions.values.flatMap(\.pendingInteractions).map(\.key))
        for key in answers.keys where !pending.contains(key) { answers[key] = nil }
        for id in expandedFinishedParents where sessions[id] == nil { expandedFinishedParents.remove(id) }
        if lastAnsweredSessionID != nil && otherWaiting == 0 { lastAnsweredSessionID = nil }
        notifications.syncSessions(waiting: store?.waitingCount ?? 0, pending: store == nil ? nil : pending)
    }

    var otherWaiting: Int { (store?.waitingCount ?? 0) - (selectedSession?.phase == .awaitingInteraction ? 1 : 0) }

    var answerableCard: Skid_V1_Interaction? {
        guard !isQuickSearchPresented, newSession == nil, let session = selectedSession,
              store?.hosts[session.hostID]?.online == true, let card = session.pendingCard,
              answers[card.key]?.status != .sending else { return nil }
        return card
    }

    var primaryAnswer: AnswerKind? {
        guard let card = answerableCard else { return nil }
        if case .planExit = card.kind { return .approvePlan(true) }
        guard case .question(let prompt) = card.kind else { return nil }
        var map = Skid_V1_QuestionAnswerMap()
        let drafts = answers[card.key]?.questions
        for item in prompt.items {
            guard let draft = drafts?[item.id] else { return nil }
            var values = item.options.map(\.value).filter { draft.selected.contains(.option($0)) }
            if !draft.text.trimmingCharacters(in: .whitespacesAndNewlines).isEmpty { values.append(draft.text) }
            guard !values.isEmpty else { return nil }
            map.answers[item.id] = .with { $0.values = values }
        }
        return .questionAnswers(map)
    }

    func answer(_ kind: AnswerKind?, to request: Skid_V1_Interaction?) {
        guard let store, let session = selectedSession, let kind, let request, request == answerableCard else { return }
        let key = request.key
        answers[key, default: .init()].status = .sending
        let rpc = Skid_V1_AnswerInteractionRequest.with {
            $0.sessionID = session.sessionID
            $0.providerRequestID = request.providerRequestID
            $0.answer.kind = kind
        }
        Task {
            do {
                _ = try await store.client.answerInteraction(rpc)
                if self.store === store, store.selectedSessionID == session.sessionID, otherWaiting > 0 {
                    lastAnsweredSessionID = session.sessionID
                }
            } catch {
                guard self.store === store else { return }
                answers[key]?.status = .failed(session.failure(error, action: .answer))
            }
        }
    }
}

struct InteractionDock: View {
    let model: AppModel
    let session: Skid_V1_Session
    var body: some View {
        VStack(alignment: .leading, spacing: 0) {
            if let card = session.pendingCard {
                let key = card.key
                let disabled = model.answerableCard == nil
                let respond = { (kind: AnswerKind?) in model.answer(kind, to: card) }
                VStack(alignment: .leading, spacing: 6) {
                    if session.pendingInteractions.count > 1 { Text("1 of \(session.pendingInteractions.count)").font(.caption) }
                    switch card.kind {
                    case .permission(let prompt):
                        Text("\(prompt.toolName.isEmpty ? "tool" : prompt.toolName) wants permission").fontWeight(.semibold)
                        if !prompt.summary.isEmpty { Text(verbatim: prompt.summary).font(.body.monospaced()).lineLimit(6).textSelection(.enabled) }
                        if !["", "null", "{}", "[]"].contains(prompt.rawInputJson.trimmingCharacters(in: .whitespacesAndNewlines)) {
                            DisclosureGroup("input") {
                                ScrollView { Text(verbatim: prompt.rawInputJson).font(.caption.monospaced()).textSelection(.enabled) }
                                    .frame(maxHeight: 200)
                            }
                        }
                        let buttons = ForEach(Array(prompt.options.enumerated()), id: \.element.optionID) { index, option in
                            Button(option.label + (index < 4 ? " ⌘\(index + 1)" : "")) { respond(.permissionOptionID(option.optionID)) }
                        }
                        ViewThatFits(in: .horizontal) { HStack { buttons }; VStack(alignment: .leading) { buttons } }.disabled(disabled)
                    case .question(let prompt):
                        ScrollView {
                            VStack(alignment: .leading, spacing: 8) {
                                if !prompt.message.isEmpty { Text(verbatim: prompt.message).fontWeight(.semibold) }
                                ForEach(prompt.items, id: \.id) { item in
                                    QuestionField(item: item, draft: Binding(get: { model.answers[key]?.questions[item.id] ?? .init() },
                                        set: { model.answers[key, default: .init()].questions[item.id] = $0 })).disabled(disabled)
                                }
                            }.frame(maxWidth: .infinity, alignment: .leading)
                        }.frame(maxHeight: 260)
                        HStack {
                            Button("answer ⌘↩") { respond(model.primaryAnswer) }.disabled(model.primaryAnswer == nil)
                            Button("dismiss") { respond(.cancel(true)) }
                        }.disabled(disabled)
                    case .planExit:
                        HStack {
                            Text("plan ready for review")
                            Button("approve ⌘↩") { respond(.approvePlan(true)) }.disabled(disabled)
                            Button("keep planning") { respond(.approvePlan(false)) }.disabled(disabled)
                        }
                    case nil: EmptyView()
                    }
                    if model.store?.hosts[session.hostID]?.online != true { Text("\(session.hostID) is offline.").font(.caption) }
                    if case .failed(let error) = model.answers[key]?.status { Text(verbatim: error).foregroundStyle(.red).textSelection(.enabled) }
                }
                .controlSize(.small).padding(10).frame(maxWidth: .infinity, alignment: .leading)
                .overlay(alignment: .leading) { if case .permission = card.kind { Rectangle().fill(.orange).frame(width: 2.5) } }
                .id(key)
            }
            let waiting = model.otherWaiting
            if model.lastAnsweredSessionID == session.sessionID && waiting > 0 {
                Button("⌘J · \(waiting) more waiting") { model.jumpNextAttention() }.buttonStyle(.plain).font(.caption).padding(6)
            }
        }
    }
}

private struct QuestionField: View {
    let item: Skid_V1_QuestionItem
    @Binding var draft: QuestionDraftValue
    var body: some View {
        VStack(alignment: .leading) {
            if !item.header.isEmpty { Text(verbatim: item.header).fontWeight(.semibold) }
            if item.prompt != item.header { Text(verbatim: item.prompt) }
            if item.multiSelect {
                ForEach(item.options, id: \.value) { option in
                    Toggle(option.label, isOn: $draft.selected[contains: .option(option.value)]).toggleStyle(.checkbox).help(option.description_p)
                }
            } else if !item.options.isEmpty {
                Picker("answer", selection: Binding<QuestionDraftValue.Choice?>(get: { draft.selected.first }, set: { option in
                    draft.selected = option.map { [$0] } ?? []
                    if case .option = option { draft.text = "" }
                })) {
                    ForEach(item.options, id: \.value) { Text(verbatim: $0.label).tag(QuestionDraftValue.Choice.option($0.value)).help($0.description_p) }
                    if item.allowOther { Text("other").tag(QuestionDraftValue.Choice.other) }
                }.pickerStyle(.radioGroup).labelsHidden()
            }
            if item.allowOther || item.options.isEmpty {
                let text = Binding(get: { draft.text }, set: { draft.text = $0; if !item.multiSelect { draft.selected = [.other] } })
                let label = item.options.isEmpty ? "answer" : "other answer"
                if item.secret { SecureField(label, text: text) } else { TextField(label, text: text, axis: .vertical).lineLimit(1...4) }
            }
        }
    }
}
