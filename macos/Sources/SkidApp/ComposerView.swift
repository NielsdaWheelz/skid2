import AppKit
import SkidCore
import SwiftUI

struct ComposerTextView: NSViewRepresentable {
    let draft: SessionDraft
    let text: String
    let onSubmit: () -> Void
    var onRecallLast: () -> Bool = { false }

    func makeCoordinator() -> PasteDropTextView { PasteDropTextView(usingTextLayoutManager: false) }

    func makeNSView(context: Context) -> NSScrollView {
        let scroll = NSScrollView()
        scroll.drawsBackground = false
        let editor = context.coordinator
        editor.isRichText = false
        editor.allowsUndo = true
        editor.isAutomaticQuoteSubstitutionEnabled = false
        editor.isAutomaticDashSubstitutionEnabled = false
        editor.isAutomaticTextReplacementEnabled = false
        editor.drawsBackground = false
        editor.textColor = .labelColor
        editor.font = .systemFont(ofSize: 14)
        editor.autoresizingMask = [.width]
        editor.textContainerInset = NSSize(width: 1, height: 4)
        editor.delegate = editor
        scroll.documentView = editor
        return scroll
    }

    func updateNSView(_ scroll: NSScrollView, context: Context) {
        let editor = context.coordinator
        editor.parent = self
        editor.isEditable = !draft.inFlight && context.environment.isEnabled
        if text.isEmpty && !editor.string.isEmpty {
            editor.inputContext?.discardMarkedText()
            editor.unmarkText()
        }
        if !editor.hasMarkedText(), editor.string != text {
            editor.string = text
            editor.undoManager?.removeAllActions()
            editor.setSelectedRange(NSRange(location: (text as NSString).length, length: 0))
            scroll.invalidateIntrinsicContentSize()
        }
    }

    func sizeThatFits(_ proposal: ProposedViewSize, nsView: NSScrollView, context: Context) -> CGSize? {
        let editor = context.coordinator
        guard let container = editor.textContainer, let layout = editor.layoutManager, let font = editor.font else { return nil }
        let inset = editor.textContainerInset
        let line = layout.defaultLineHeight(for: font)
        let width = proposal.width ?? 0
        guard width > 0 else {
            return CGSize(width: 0, height: ceil(line + 2 * inset.height))
        }
        guard width.isFinite else { return nil }
        let original = container.containerSize
        container.containerSize = NSSize(width: max(1, width - 2 * inset.width), height: .greatestFiniteMagnitude)
        defer { container.containerSize = original }
        layout.ensureLayout(for: container)
        let height = max(layout.usedRect(for: container).maxY, layout.extraLineFragmentRect.maxY)
        return CGSize(width: width, height: ceil(min(8 * line, max(line, height)) + 2 * inset.height))
    }
}

final class PasteDropTextView: NSTextView, NSTextViewDelegate {
    var parent: ComposerTextView?
    private var activeDraft: SessionDraft? {
        guard isEditable, let draft = parent?.draft, !draft.inFlight else { return nil }
        return draft
    }

    func textDidChange(_ notification: Notification) {
        parent?.draft.text = string
        enclosingScrollView?.invalidateIntrinsicContentSize()
    }

    func textView(_ textView: NSTextView, doCommandBy selector: Selector) -> Bool {
        guard let parent, !textView.hasMarkedText(), isEditable else { return false }
        if selector == #selector(NSResponder.moveUp(_:)), string.isEmpty { return parent.onRecallLast() }
        let modifiers = NSApp.currentEvent?.modifierFlags ?? []
        guard selector == #selector(NSResponder.insertNewline(_:)), modifiers.intersection([.shift, .option]).isEmpty else { return false }
        parent.onSubmit()
        return true
    }
    override var readablePasteboardTypes: [NSPasteboard.PasteboardType] { [.fileURL, .png, .tiff] + super.readablePasteboardTypes }
    override var acceptableDragTypes: [NSPasteboard.PasteboardType] { [.fileURL] + super.acceptableDragTypes }

    private func attachFiles(from board: NSPasteboard) -> Bool {
        guard let draft = activeDraft,
              let urls = board.readObjects(forClasses: [NSURL.self], options: [.urlReadingFileURLsOnly: true]) as? [URL],
              !urls.isEmpty else { return false }
        draft.addFiles(urls)
        return true
    }

    override func paste(_ sender: Any?) {
        guard let draft = activeDraft else { return }
        let board = NSPasteboard.general
        if attachFiles(from: board) { return }
        let png = board.data(forType: .png)
        let tiff = png == nil && board.string(forType: .string)?.isEmpty != false ? board.data(forType: .tiff) : nil
        guard png != nil || tiff != nil else { return super.pasteAsPlainText(sender) }
        draft.attach { @concurrent count, bytes in
            let data = png ?? tiff.flatMap { NSBitmapImageRep(data: $0)?.representation(using: .png, properties: [:]) }
            guard let data else { throw CocoaError(.fileReadCorruptFile) }
            return try makeImageAttachment(pngData: data, currentCount: count, currentBytes: bytes)
        }
    }

    private func fileDragOperation(_ sender: any NSDraggingInfo) -> NSDragOperation? {
        guard sender.draggingPasteboard.availableType(from: [.fileURL]) != nil else { return nil }
        return activeDraft == nil ? [] : .copy
    }
    override func draggingEntered(_ sender: any NSDraggingInfo) -> NSDragOperation {
        fileDragOperation(sender) ?? super.draggingEntered(sender)
    }
    override func draggingUpdated(_ sender: any NSDraggingInfo) -> NSDragOperation {
        fileDragOperation(sender) ?? super.draggingUpdated(sender)
    }
    override func performDragOperation(_ sender: any NSDraggingInfo) -> Bool {
        let board = sender.draggingPasteboard
        return board.availableType(from: [.fileURL]) != nil ? attachFiles(from: board) : super.performDragOperation(sender)
    }
}

@MainActor @Observable final class SessionDraft {
    var text = ""
    var attachments: [AttachmentDraft] = []
    var stagedModel = ""
    var stagedEffort = ""
    var inFlight = false
    var failure: String?
    private var pending: [@Sendable (Int, Int) async throws -> AttachmentDraft] = []
    var canDeliver: Bool { !inFlight && pending.isEmpty }

    func selectModel(_ model: Skid_V1_ModelInfo?, keeping effort: String = "") {
        stagedModel = model?.id ?? ""
        stagedEffort = model?.preferredEffort(keeping: effort) ?? ""
    }

    func selection(in profile: Skid_V1_ProfileInfo?, current: String = "", currentEffort: String = "")
        -> (model: String, effort: String, overrides: (model: String, effort: String)) {
        modelSelection(in: profile, current: current, currentEffort: currentEffort, model: stagedModel, effort: stagedEffort)
    }

    func addFiles(_ urls: [URL]) {
        for url in urls { attach { @concurrent in try loadAttachment(from: url, currentCount: $0, currentBytes: $1) } }
    }

    fileprivate func attach(_ read: @escaping @Sendable (Int, Int) async throws -> AttachmentDraft) {
        guard !inFlight else { return }
        pending.append(read)
        guard pending.count == 1 else { return }
        Task {
            // Count the head until it finishes. The next file gets the remaining byte budget.
            while let next = pending.first {
                do {
                    let file = try await next(attachments.count, attachments.reduce(0) { $0 + $1.upload.data.count })
                    attachments.append(file)
                } catch { failure = error.localizedDescription }
                pending.removeFirst()
            }
        }
    }

    func deliver(_ action: ActionKind, hostID: String, clearSettings: Bool = true, operation: @escaping () async throws -> Void) {
        guard canDeliver else { return }
        inFlight = true
        failure = nil
        Task {
            defer { inFlight = false }
            do {
                try await operation()
                text = ""
                attachments.removeAll()
                if clearSettings { selectModel(nil) }
            } catch { failure = describeError(error, action: action, hostID: hostID) }
        }
    }
}

@MainActor func pickAttachments(_ draft: SessionDraft) {
    guard !draft.inFlight, let window = NSApp.keyWindow else { return }
    let panel = NSOpenPanel()
    panel.allowsMultipleSelection = true
    panel.beginSheetModal(for: window) { result in
        if result == .OK { draft.addFiles(panel.urls) }
    }
}

@MainActor func attachmentStrip(_ draft: SessionDraft) -> some View {
    HStack {
        Button("+") { pickAttachments(draft) }.accessibilityLabel("attach files")
        ScrollView(.horizontal) {
            HStack {
                ForEach(draft.attachments) { file in
                    Button("\(file.upload.filename) · \(file.upload.data.count.formatted(.byteCount(style: .file)))", systemImage: "xmark.circle") {
                        draft.attachments.removeAll { $0.id == file.id }
                    }.help("remove " + file.upload.filename)
                }
            }
        }
    }.controlSize(.small).disabled(draft.inFlight)
}

struct ModelEffortMenus: View {
    let profile: Skid_V1_ProfileInfo?
    let currentModel: String
    let currentEffort: String
    let draft: SessionDraft

    var body: some View {
        let models = profile?.models ?? []
        let selection = draft.selection(in: profile, current: currentModel, currentEffort: currentEffort)
        let model = selection.model, effort = selection.effort
        let efforts = profile?.model(model)?.efforts ?? []
        let placeholder = profile?.unavailableReason.isEmpty == true ? "loading models…" : "models unavailable"
        HStack {
            Menu(models.isEmpty ? placeholder : (model.isEmpty ? "model" : model)) {
                ForEach(models, id: \.id) { choice in
                    Button(choice.label.isEmpty ? choice.id : choice.label) { draft.selectModel(choice, keeping: effort) }
                }
            }.disabled(models.isEmpty)
            Menu(effort.isEmpty ? "effort" : effort) {
                ForEach(efforts, id: \.self) { choice in
                    Button(choice) { (draft.stagedModel, draft.stagedEffort) = (selection.overrides.model, choice) }
                }
            }.disabled(efforts.isEmpty)
        }.fixedSize().controlSize(.small).disabled(draft.inFlight)
    }
}

@MainActor @ViewBuilder func actionStatus(_ draft: SessionDraft) -> some View {
    if let failure = draft.failure {
        Text(failure).font(.caption).foregroundStyle(.red).lineLimit(1).help(failure).textSelection(.enabled)
    }
}

struct ComposerBar: View {
    let model: AppModel
    let store: SkidStore
    let session: Skid_V1_Session
    private var draft: SessionDraft { model.draft(for: session.sessionID) }
    private var profile: Skid_V1_ProfileInfo? {
        guard let host = store.hosts[session.hostID], host.online else { return nil }
        return host.profiles.first { $0.key == session.profileKey && $0.provider == session.provider }
    }
    private var canSubmit: Bool {
        draft.canDeliver && session.canSendMessage && store.hosts[session.hostID]?.online == true
            && (!draft.attachments.isEmpty || draft.text.contains { !$0.isWhitespace })
    }

    var body: some View {
        VStack(alignment: .leading, spacing: 5) {
            if session.isTerminal && !session.canCompose {
                Text("session failed before starting").font(.caption).foregroundStyle(.secondary)
            } else {
                attachmentStrip(draft).disabled(!session.canCompose)
                ComposerTextView(draft: draft, text: draft.text, onSubmit: submit) {
                    guard let last = store.selectedEvents.last(where: { $0.message.role == .user && !$0.message.text.isEmpty }) else { return false }
                    draft.text = last.message.text
                    return true
                }.focusedValue(\.editingTranscript, true).opacity(draft.inFlight ? 0.5 : 1).disabled(!session.canCompose)
                if !session.canChangeSettings {
                    Text("wait for idle turn to change model/effort").font(.caption).foregroundStyle(.secondary)
                }
                HStack {
                    ModelEffortMenus(profile: profile, currentModel: session.model, currentEffort: session.effort, draft: draft)
                        .disabled(!session.canChangeSettings || !session.canCompose)
                    Spacer()
                    if session.hasActiveTurn {
                        Button("stop") { model.control(.cancel, session) }.disabled(model.cancelTurnID(for: session) == nil)
                    }
                    Button("send", action: submit).disabled(!canSubmit)
                }.controlSize(.small)
            }
            actionStatus(draft)
        }.padding(8).frame(maxWidth: 700)
    }

    private func submit() {
        guard canSubmit, model.store === store, store.selectedSessionID == session.sessionID,
              let live = store.sessions[session.sessionID], live.canSendMessage else { return }
        let canChange = live.canChangeSettings
        let draft = draft
        let request = Skid_V1_SendMessageRequest.with {
            $0.sessionID = session.sessionID; $0.text = draft.text; $0.attachments = draft.attachments.map(\.upload)
            if canChange { ($0.model, $0.effort) = draft.selection(in: profile, current: live.model, currentEffort: live.effort).overrides }
        }
        draft.deliver(.send, hostID: session.hostID, clearSettings: canChange) {
            _ = try await store.client.sendMessage(request)
        }
    }
}
