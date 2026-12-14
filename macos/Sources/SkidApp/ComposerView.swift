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
        draft.attach { count, bytes in
            let data = png ?? tiff.flatMap { NSBitmapImageRep(data: $0)?.representation(using: .png, properties: [:]) }
            guard let data else { return .failure(.init(message: "could not read the clipboard image")) }
            return makeImageAttachment(pngData: data, currentCount: count, currentBytes: bytes)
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
    var failure: ActionFailure?
    var statusNote: String?
    private(set) var loading = 0
    var canDeliver: Bool { !inFlight && loading == 0 }
    @ObservationIgnored private var loadTask: Task<Void, Never>?
    @ObservationIgnored private var noteTask: Task<Void, Never>?

    var uploads: [Skid_V1_AttachmentUpload] {
        attachments.map { file in .with { $0.filename = file.filename; $0.mimeType = file.mimeType; $0.data = file.data } }
    }

    func showNote(_ note: String) {
        noteTask?.cancel()
        statusNote = note
        noteTask = Task {
            try? await Task.sleep(for: .seconds(2))
            if !Task.isCancelled { statusNote = nil }
        }
    }

    func addFiles(_ urls: [URL]) {
        for url in urls { attach { loadAttachment(from: url, currentCount: $0, currentBytes: $1) } }
    }

    fileprivate func attach(_ read: @escaping @Sendable (Int, Int) -> Result<AttachmentDraft, ActionFailure>) {
        guard !inFlight else { return }
        loading += 1
        loadTask = Task { [previous = loadTask] in
            await previous?.value
            let count = attachments.count, bytes = attachments.reduce(0) { $0 + $1.sizeBytes }
            switch await Task.detached(priority: .userInitiated, operation: { read(count, bytes) }).value {
            case .failure(let error): failure = error
            case .success(let file): attachments.append(file)
            }
            loading -= 1
        }
    }

    func deliver(clearSettings: Bool = true, _ operation: @escaping () async throws -> Void, failure describe: @escaping (Error) -> ActionFailure) {
        guard canDeliver else { return }
        inFlight = true
        failure = nil
        Task {
            defer { inFlight = false }
            do {
                try await operation()
                text = ""
                attachments.removeAll()
                if clearSettings { stagedModel = ""; stagedEffort = "" }
            } catch { failure = describe(error) }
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
                    Button("\(file.filename) · \(file.sizeBytes.formatted(.byteCount(style: .file)))", systemImage: "xmark.circle") {
                        draft.attachments.removeAll { $0.id == file.id }
                    }.help("remove " + file.filename)
                }
            }
        }
    }.controlSize(.small).disabled(draft.inFlight)
}

struct ModelEffortMenus: View {
    let draft: SessionDraft
    let provider: Skid_V1_Provider
    let store: SkidStore
    var editingSession = false
    @ViewState private var custom = ""
    @ViewState private var enteringCustom = false
    var body: some View {
        let emptyLabel = editingSession ? "keep current" : "default"
        let models = Set(store.sessions.values.lazy.filter { $0.provider == provider }.map(\.model)).subtracting(["", "default"])
        HStack {
            Menu(draft.stagedModel.isEmpty ? "model" : draft.stagedModel) {
                Button(emptyLabel) { draft.stagedModel = "" }
                if editingSession && provider == .claude { Button("default") { draft.stagedModel = "default" } }
                ForEach(models.sorted(), id: \.self) { model in Button(model) { draft.stagedModel = model } }
                Button("custom…") { custom = draft.stagedModel; enteringCustom = true }
            }
            Menu(draft.stagedEffort.isEmpty ? "effort" : draft.stagedEffort) {
                Button(emptyLabel) { draft.stagedEffort = "" }
                ForEach(["low", "medium", "high", "xhigh", "max"], id: \.self) { effort in Button(effort) { draft.stagedEffort = effort } }
            }
        }.fixedSize().controlSize(.small).disabled(draft.inFlight)
        .alert("custom model", isPresented: $enteringCustom) {
            TextField("model", text: $custom)
            Button("cancel", role: .cancel) {}
            Button("use model") { draft.stagedModel = custom.trimmingCharacters(in: .whitespacesAndNewlines) }
        }
    }
}

@MainActor func actionStatus(_ draft: SessionDraft, in model: AppModel) -> some View {
    HStack {
        if let note = draft.statusNote { Text(note).foregroundStyle(.secondary) }
        else if let failure = draft.failure {
            Text(failure.message).foregroundStyle(.red).lineLimit(1).help(failure.message).textSelection(.enabled)
            if let id = failure.conflictingSessionID, model.store?.sessions[id]?.isTerminal == false {
                Button("go to it") {
                    if model.store?.sessions[id]?.isTerminal == false { model.selectSession(id) }
                }.buttonStyle(.link)
            }
        }
    }.font(.caption)
}

struct ComposerBar: View {
    let model: AppModel
    let store: SkidStore
    let session: Skid_V1_Session
    private var draft: SessionDraft { model.draft(for: session.sessionID) }
    private var canChangeSettings: Bool { session.provider == .claude || !session.hasActiveTurn }
    private var canSubmit: Bool {
        guard draft.canDeliver, store.hosts[session.hostID]?.online == true else { return false }
        if session.canResume { return true }
        return session.isOpen && session.phase != .starting && (!draft.attachments.isEmpty || draft.text.contains { !$0.isWhitespace })
    }

    var body: some View {
        VStack(alignment: .leading, spacing: 5) {
            if session.isTerminal && !session.canResume {
                Text("session ended without a resumable id.").font(.caption).foregroundStyle(.secondary)
            } else {
                if session.canResume { Text("resume on " + session.hostID).font(.caption).foregroundStyle(.secondary) }
                attachmentStrip(draft).disabled(session.phase == .closing)
                ComposerTextView(draft: draft, text: draft.text, onSubmit: submit) {
                    guard let last = store.selectedEvents.last(where: { $0.message.role == .user && !$0.message.text.isEmpty }) else { return false }
                    draft.text = last.message.text
                    return true
                }.opacity(draft.inFlight ? 0.5 : 1).disabled(session.phase == .closing)
                if !canChangeSettings {
                    Text("wait for idle turn to change model/effort").font(.caption).foregroundStyle(.secondary)
                }
                HStack {
                    ModelEffortMenus(draft: draft, provider: session.provider, store: store, editingSession: true)
                        .disabled(!canChangeSettings || session.phase == .closing)
                    Spacer()
                    if session.hasActiveTurn { Button("stop") { model.control(.cancel, session) } }
                    Button(session.canResume ? "resume" : "send", action: submit).disabled(!canSubmit)
                }.controlSize(.small)
            }
            actionStatus(draft, in: model)
        }.padding(8).frame(maxWidth: 700)
    }

    private func submit() {
        guard canSubmit, model.store === store, store.selectedSessionID == session.sessionID,
              store.sessions[session.sessionID]?.phase == session.phase else { return }
        let draft = draft
        if session.canResume {
            model.start(.with {
                $0.hostID = session.hostID; $0.profileKey = session.profileKey
                $0.cwd = session.resumeCWD; $0.resumeNativeID = session.nativeID
                $0.model = draft.stagedModel.isEmpty ? session.model : draft.stagedModel
                $0.effort = draft.stagedEffort.isEmpty ? session.effort : draft.stagedEffort
            }, draft: draft, provider: session.provider)
            return
        }
        let request = Skid_V1_SendMessageRequest.with {
            $0.sessionID = session.sessionID; $0.text = draft.text; $0.attachments = draft.uploads
            if canChangeSettings { $0.model = draft.stagedModel; $0.effort = draft.stagedEffort }
        }
        draft.deliver(clearSettings: canChangeSettings) {
            _ = try await store.client.sendMessage(request)
        } failure: { session.failure($0, action: .send, store: store) }
    }
}
