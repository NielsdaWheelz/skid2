import AppKit
import SkidCore
import SwiftUI
import UniformTypeIdentifiers

enum DragTarget: Equatable { case none, column, editor }

private struct AttachmentError: LocalizedError {
    let errorDescription: String?
    static let tooLarge = Self(errorDescription: "attachments exceed 12 mib total.")
}

private func loadAttachment(from url: URL, remaining: Int) throws -> Skid_V1_AttachmentUpload {
    let target = url.resolvingSymlinksInPath()
    let info = try target.resourceValues(forKeys: [.isRegularFileKey, .fileSizeKey])
    guard info.isRegularFile == true else { throw AttachmentError(errorDescription: "choose a regular file.") }
    guard let size = info.fileSize else { throw AttachmentError(errorDescription: "could not determine file size.") }
    guard size <= remaining else { throw AttachmentError.tooLarge }
    let type = (try? target.resourceValues(forKeys: [.contentTypeKey]).contentType) ?? UTType(filenameExtension: target.pathExtension)
    let file = try FileHandle(forReadingFrom: target)
    defer { try? file.close() }
    let data = try file.read(upToCount: remaining + 1) ?? Data()
    guard data.count >= size else { throw AttachmentError(errorDescription: "could not read the complete file.") }
    guard data.count <= remaining else { throw AttachmentError.tooLarge }
    return .with {
        $0.filename = url.lastPathComponent
        $0.mimeType = type?.preferredMIMEType ?? "application/octet-stream"
        $0.data = data
    }
}

extension AppModel {
    private static let attachmentReads = DispatchQueue(label: "skid.attachments", qos: .userInitiated)

    fileprivate func attach(_ name: String, read: @escaping @Sendable (Int) throws -> Skid_V1_AttachmentUpload) {
        guard let store, activeBuffer.delivery != .sending, selectedSession?.canCompose != false else { return }
        let id = store.selectedSessionID, token = UUID()
        guard activeBuffer.enqueueAttachment(id: token, named: name) else {
            statusNotice = "at most \(AttachmentLimits.files) attachments per message."
            return
        }
        // Publish each result before the next read takes its byte budget, including across pastes and drops.
        let chip = AttachmentEntry.reading(id: token, filename: name)
        Self.attachmentReads.async { [self] in
            let budget: Int? = DispatchQueue.main.sync {
                let files = self[buffer: id].attachments
                return files.contains(chip) ? AttachmentLimits.remainingBytes(in: files) : nil
            }
            guard let budget else { return }
            let result = Result { try read(budget) }
            DispatchQueue.main.async {
                guard self[buffer: id].attachments.contains(chip) else { return }
                _ = self[buffer: id].finishAttachment(id: token, upload: try? result.get())
                if case .failure(let error) = result, store.selectedSessionID == id {
                    self.statusNotice = error.localizedDescription
                }
            }
        }
    }

    @discardableResult func drop(_ urls: [URL]) -> Bool {
        let files = urls.filter(\.isFileURL)
        for url in files {
            attach(url.lastPathComponent) { try loadAttachment(from: url, remaining: $0) }
        }
        return !files.isEmpty
    }

    func chooseAttachments() {
        guard let store, let window = mainWindow, activeBuffer.delivery != .sending, selectedSession?.canCompose != false else { return }
        let visit = store.visitID
        let panel = NSOpenPanel()
        panel.allowsMultipleSelection = true
        panel.beginSheetModal(for: window) { [self] result in
            guard self.store === store, store.visitID == visit else { return }
            if result == .OK { drop(panel.urls) }
            focusComposer()
        }
    }
}

private struct ComposerEditor: NSViewRepresentable {
    let model: AppModel
    let visit: Int
    let focused: Bool
    let text: String
    let editable: Bool
    let color: Color
    @Binding var dragTarget: DragTarget

    func makeCoordinator() -> PasteDropTextView { PasteDropTextView(usingTextLayoutManager: false) }

    func makeNSView(context: Context) -> NSScrollView {
        let scroll = NSScrollView()
        scroll.drawsBackground = false
        scroll.hasVerticalScroller = true
        scroll.autohidesScrollers = true
        let editor = context.coordinator
        editor.isRichText = false
        editor.allowsUndo = true
        editor.isAutomaticQuoteSubstitutionEnabled = false
        editor.isAutomaticDashSubstitutionEnabled = false
        editor.isAutomaticTextReplacementEnabled = false
        editor.isAutomaticSpellingCorrectionEnabled = false
        editor.drawsBackground = false
        editor.autoresizingMask = [.width]
        editor.textContainerInset = .zero
        editor.textContainer?.lineFragmentPadding = 0
        editor.delegate = editor
        scroll.documentView = editor
        return scroll
    }

    func updateNSView(_ scroll: NSScrollView, context: Context) {
        let editor = context.coordinator
        editor.parent = self
        let unlocked = editable && !editor.isEditable
        editor.isEditable = editable
        editor.insertionPointColor = NSColor(context.environment.pageTheme.ink)
        if !editor.hasMarkedText() {
            let replace = !editor.string.utf8.elementsEqual(text.utf8)
            if replace || editor.textColor != NSColor(color) || editor.defaultParagraphStyle?.minimumLineHeight != 22 {
                let style = TypeStyle(14, 22, 550)
                let paragraph = NSMutableParagraphStyle()
                paragraph.minimumLineHeight = 22
                paragraph.maximumLineHeight = 22
                let attributes: [NSAttributedString.Key: Any] = [
                    .font: style.font, .paragraphStyle: paragraph, .baselineOffset: style.extra / 2,
                    .foregroundColor: NSColor(color)
                ]
                editor.defaultParagraphStyle = paragraph
                if replace {
                    editor.string = text
                    editor.undoManager?.removeAllActions(withTarget: editor)
                }
                editor.textStorage?.setAttributes(attributes, range: NSRange(location: 0, length: text.utf16.count))
                editor.typingAttributes = attributes
            }
            if replace || unlocked {
                editor.setSelectedRange(NSRange(location: text.utf16.count, length: 0))
                editor.scrollRangeToVisible(editor.selectedRange())
            }
        }
        if focused {
            if editor.window?.firstResponder !== editor { editor.window?.makeFirstResponder(editor) }
        } else if editor.window?.firstResponder === editor {
            editor.window?.makeFirstResponder(nil)
        }
    }

    func sizeThatFits(_ proposal: ProposedViewSize, nsView: NSScrollView, context: Context) -> CGSize? {
        let editor = context.coordinator
        guard let width = proposal.width, width.isFinite, let container = editor.textContainer,
              let layout = editor.layoutManager else { return nil }
        guard width > 0 else { return CGSize(width: 0, height: 22) }
        let original = container.containerSize
        container.containerSize = CGSize(width: width, height: .greatestFiniteMagnitude)
        defer { container.containerSize = original }
        layout.ensureLayout(for: container)
        let height = max(layout.usedRect(for: container).maxY, layout.extraLineFragmentRect.maxY)
        return CGSize(width: width, height: min(176, max(22, (height / 22).rounded() * 22)))
    }
}

final class PasteDropTextView: NSTextView, NSTextViewDelegate {
    fileprivate var parent: ComposerEditor?
    // During a switch the old first responder can resign after the new visit has taken focus.
    private var model: AppModel? {
        guard let parent, parent.visit == parent.model.store?.visitID else { return nil }
        return parent.model
    }
    var caretAtEnd: Bool { selectedRange() == NSRange(location: string.utf16.count, length: 0) }

    override func viewDidMoveToWindow() {
        super.viewDidMoveToWindow()
        if model?.focus == .composer { window?.makeFirstResponder(self) }
    }

    override func becomeFirstResponder() -> Bool {
        guard super.becomeFirstResponder() else { return false }
        if model?.focus != .composer { model?.focus = .composer }
        return true
    }

    override func resignFirstResponder() -> Bool {
        guard super.resignFirstResponder() else { return false }
        if model?.focus == .composer { model?.focus = nil }
        return true
    }

    func textDidChange(_ notification: Notification) {
        guard let model, isEditable else { return }
        model.activeBuffer.edit(text: string)
        if let id = model.store?.selectedSessionID { model.sessionDrafts[id]?.recallCursor = nil }
        enclosingScrollView?.invalidateIntrinsicContentSize()
    }

    func textView(_ textView: NSTextView, doCommandBy selector: Selector) -> Bool {
        guard let model, isEditable, !hasMarkedText() else { return false }
        switch selector {
        case #selector(NSResponder.insertNewline(_:)):
            if NSApp.currentEvent?.modifierFlags.contains(.shift) == true { return false }
            model.send()
        case #selector(NSResponder.moveUp(_:)), #selector(NSResponder.moveDown(_:)):
            let older = selector == #selector(NSResponder.moveUp(_:))
            guard let store = model.store, let id = store.selectedSessionID,
                  let move = RecallCursor.move(older ? .older : .newer, prompts: store.feed.prompts,
                                               text: string, cursor: model.sessionDrafts[id]?.recallCursor) else { return false }
            model.activeBuffer.edit(text: move.text)
            model.sessionDrafts[id]?.recallCursor = move.cursor
        case #selector(NSResponder.deleteBackward(_:)):
            guard selectedRange() == NSRange(location: 0, length: 0),
                  let last = model.activeBuffer.attachments.last else { return false }
            model.activeBuffer.removeAttachment(id: last.id)
        default: return false
        }
        return true
    }

    override var readablePasteboardTypes: [NSPasteboard.PasteboardType] { [.fileURL, .png, .tiff] + super.readablePasteboardTypes }
    override var acceptableDragTypes: [NSPasteboard.PasteboardType] { [.fileURL] + super.acceptableDragTypes }

    private func attachFiles(from board: NSPasteboard) -> Bool {
        guard isEditable, let model,
              let urls = board.readObjects(forClasses: [NSURL.self], options: [.urlReadingFileURLsOnly: true]) as? [URL] else { return false }
        return model.drop(urls)
    }

    override func paste(_ sender: Any?) {
        guard isEditable, let model else { return }
        let board = NSPasteboard.general
        if attachFiles(from: board) { return }
        let png = board.data(forType: .png)
        let tiff = png == nil && board.string(forType: .string)?.isEmpty != false ? board.data(forType: .tiff) : nil
        guard png != nil || tiff != nil else { return super.pasteAsPlainText(sender) }
        model.attach("image.png") { remaining in
            let data = png ?? tiff.flatMap { NSBitmapImageRep(data: $0)?.representation(using: .png, properties: [:]) }
            guard let data else { throw CocoaError(.fileReadCorruptFile) }
            guard data.count <= remaining else { throw AttachmentError.tooLarge }
            return .with { $0.filename = "image.png"; $0.mimeType = "image/png"; $0.data = data }
        }
    }

    private func fileDrag(_ sender: any NSDraggingInfo) -> NSDragOperation? {
        guard sender.draggingPasteboard.availableType(from: [.fileURL]) != nil else { return nil }
        guard isEditable else { return [] }
        parent?.dragTarget = .editor
        return .copy
    }

    override func draggingEntered(_ sender: any NSDraggingInfo) -> NSDragOperation {
        fileDrag(sender) ?? super.draggingEntered(sender)
    }

    override func draggingUpdated(_ sender: any NSDraggingInfo) -> NSDragOperation {
        fileDrag(sender) ?? super.draggingUpdated(sender)
    }

    override func draggingExited(_ sender: (any NSDraggingInfo)?) {
        if parent?.dragTarget == .editor { parent?.dragTarget = .none }
        super.draggingExited(sender)
    }

    override func performDragOperation(_ sender: any NSDraggingInfo) -> Bool {
        let board = sender.draggingPasteboard
        guard board.availableType(from: [.fileURL]) != nil else { return super.performDragOperation(sender) }
        parent?.dragTarget = .none
        return attachFiles(from: board)
    }

    override func concludeDragOperation(_ sender: (any NSDraggingInfo)?) {
        if parent?.dragTarget == .editor { parent?.dragTarget = .none }
        super.concludeDragOperation(sender)
    }
}

private struct CappedHeight: Layout {
    let limit: CGFloat
    func sizeThatFits(proposal: ProposedViewSize, subviews: Subviews, cache: inout ()) -> CGSize {
        let cap = max(0, limit)
        let size = subviews[0].sizeThatFits(ProposedViewSize(width: proposal.width, height: cap))
        return CGSize(width: size.width, height: min(size.height, cap))
    }
    func placeSubviews(in bounds: CGRect, proposal: ProposedViewSize, subviews: Subviews, cache: inout ()) {
        subviews[0].place(at: bounds.origin, proposal: ProposedViewSize(bounds.size))
    }
}

struct ComposerAndDockView: View {
    @Environment(AppModel.self) private var model
    @Environment(\.pageTheme) private var t
    let store: SkidStore
    let layout: PageShellLayout
    @Binding var dragTarget: DragTarget
    let proxy: ScrollViewProxy

    private var session: Skid_V1_Session? { model.selectedSession }
    private var buffer: ComposerBuffer { model.activeBuffer }
    private var sending: Bool { buffer.delivery == .sending }
    private var editable: Bool { !sending && session?.canCompose != false }
    private var dragging: Bool { editable && dragTarget != .none }
    private var muted: Bool { sending || buffer.delivery.isUncertain }
    private var keyPitch: CGFloat { 40 + t.bw + t.snap }

    var body: some View {
        VStack(spacing: 8) {
            if let session, session.isTerminal && !session.canCompose {
                Text("session failed before starting").type(14, 22).foregroundStyle(t.bad)
                    .padding(.horizontal, 14).frame(maxWidth: .infinity, minHeight: 44, alignment: .leading)
                    .border(t.bad, width: 1)
            } else {
                CappedHeight(limit: layout.H - 120) {
                    VStack(spacing: 0) {
                        if let draft = model.activeCard {
                            DockCard(store: store, draft: draft, proxy: proxy)
                                .id(ObjectIdentifier(draft))
                        } else if model.postAnswerNav == .showMoreWaiting, session?.pendingCard == nil, let next = model.nextWaiting {
                            MouseDownControl(action: { _ in model.jumpWaiting() }) {
                                HStack(spacing: 8) {
                                    Text("\(model.waitingCount) more waiting").type(13, 20, 550).fixedSize()
                                    Text(verbatim: next.displayTitle).type(13, 20).foregroundStyle(t.mid)
                                    InkTag(waitingWord(for: next.pendingCard))
                                    Spacer(minLength: 0)
                                    Text("⌘J").type(11, 14).foregroundStyle(t.mid).fixedSize()
                                }.lineLimit(1).padding(.leading, t.p14).padding(.trailing, 14).frame(height: 32)
                            }
                        }
                        composer.fixedSize(horizontal: false, vertical: true)
                    }
                    .padding([.leading, .trailing, .bottom], t.bw)
                    .padding(.top, model.activeCard == nil && model.postAnswerNav != .showMoreWaiting ? 0 : t.bw)
                }
                .background(dragging ? t.tint : t.paper)
                .overlay {
                    if dragging {
                        Rectangle().strokeBorder(t.ink, style: StrokeStyle(lineWidth: t.bw, dash: [4, 3])).allowsHitTesting(false)
                    } else {
                        Color.clear.rule(.top, t.ink, t.bw).rule(.bottom, t.ink, t.bw)
                            .rule(.leading, t.ink, t.bw).rule(.trailing, t.ink, t.bw)
                            .allowsHitTesting(false)
                    }
                }
            }
            status.frame(height: 16).lineLimit(1)
        }.frame(width: layout.blockW).padding(.bottom, 8)
    }

    private var placeholder: String {
        guard let session else {
            let agent = model.activeProfile.map { providerName($0.provider) } ?? "the agent"
            let dir = model.newDraft.manifest.cwd
            let scope = dir.isEmpty ? "" : " in " + (dir as NSString).lastPathComponent
            return "what should \(agent) do\(scope)?"
        }
        if model.activeDiff.openFile != nil { return "tell it what to change" }
        if case .planExit = session.pendingCard?.kind { return "or say what to change" }
        if session.pendingCard != nil { return "or tell it something else" }
        if session.isTerminal && isWakeCandidate(session, hosts: store.hosts) { return "wake it with a message" }
        return session.hasActiveTurn ? "interject" : "what next?"
    }

    private var composer: some View {
        HStack(alignment: .bottom, spacing: 0) {
            VStack(alignment: .leading, spacing: 6) {
                if !buffer.attachments.isEmpty {
                    ScrollView(.horizontal) {
                        HStack(spacing: 6) {
                            ForEach(buffer.attachments) { entry in
                                HStack(spacing: 6) {
                                    switch entry {
                                    case .reading(_, let name):
                                        Text(verbatim: name).type(12, 16, 550)
                                        Text("reading…").type(12, 16).foregroundStyle(t.mid)
                                    case .ready(_, let upload):
                                        Text(verbatim: upload.filename).type(12, 16, 550)
                                        Text(upload.data.count.formatted(.byteCount(style: .file)).lowercased())
                                            .type(12, 16).foregroundStyle(t.mid)
                                    }
                                    if editable {
                                        MouseDownControl(action: { _ in model.activeBuffer.removeAttachment(id: entry.id) }) {
                                            Glyph(.cross).frame(width: 14, height: 20).foregroundStyle(t.mid)
                                        }.padding(.trailing, -3).help("remove attachment")
                                    }
                                }.foregroundStyle(muted ? t.mid : t.ink)
                                    .padding(.horizontal, 8).frame(height: 22).background(t.tint)
                            }
                        }
                    }.frame(height: 22)
                }
                ComposerEditor(model: model, visit: store.visitID, focused: model.focus == .composer,
                               text: buffer.text, editable: editable, color: muted ? t.mid : t.ink,
                               dragTarget: $dragTarget)
                    .id(store.visitID)
                    .overlay(alignment: .leading) {
                        if buffer.text.isEmpty {
                            Text(verbatim: placeholder).type(14, 22).lineLimit(1).foregroundStyle(t.mid).allowsHitTesting(false)
                        }
                    }
            }.padding(.leading, t.p14).padding(.trailing, 14).padding(.top, 10).padding(.bottom, t.p11)
            HStack(spacing: 0) {
                if session?.hasActiveTurn == true {
                    if model.activeCard == nil, let turn = store.openTurn {
                        TurnClock(since: turn.tsUnixMs).foregroundStyle(t.mid).padding(.horizontal, 10)
                    }
                    key(.stop, "stop the turn", enabled: model.cancellableTurn != nil, action: model.cancelTurn)
                }
                key(.plus, "attach files", enabled: editable, action: model.chooseAttachments)
                key(sending ? .dots : .send, "send", enabled: model.canSendNow, filled: sending || model.canSendNow, action: model.send)
            }.frame(height: t.keyH).rule(.top, t.ink, t.bw, dashed: dragging)
        }.frame(minHeight: t.keyH + (buffer.attachments.isEmpty ? 0 : 28), alignment: .bottom)
            .rule(.top, dragging ? .clear : t.ink, t.bw)
    }

    private func key(_ mark: Glyph.Mark, _ title: String, enabled: Bool, filled: Bool = false,
                     action: @escaping () -> Void) -> some View {
        MouseDownControl(ground: filled ? t.ink : nil, action: { _ in action() }) {
            Glyph(mark).foregroundStyle(filled ? t.paper : enabled ? t.ink : t.mid)
                .padding(.leading, t.bw).padding(.trailing, t.snap)
                .frame(width: keyPitch, height: t.keyH)
        }.rule(.leading, t.ink, t.bw, dashed: dragging).disabled(!enabled).help(title)
    }

    @ViewBuilder private var status: some View {
        if case .armedClose(let children) = model.overlay {
            let warning = [(session?.hasActiveTurn == true ? "interrupts the active turn" : ""),
                           children ? "closes live children" : ""].filter { !$0.isEmpty }.joined(separator: " and ")
            HStack(spacing: 5) {
                Text("close?").type(12, 16, 550)
                Text(warning).type(12, 16).help(warning)
                Text("· ⌘⇧. again closes · esc keeps").type(12, 16).foregroundStyle(t.paperMid).fixedSize()
            }.padding(.horizontal, 14).frame(maxWidth: .infinity, alignment: .leading).foregroundStyle(t.paper).background(t.ink)
        } else {
            HStack(spacing: 5) {
                if dragging { Text("drop to attach").type(12, 16) }
                else if let notice = model.statusNotice { FailureLine(message: notice) }
                else {
                    switch buffer.delivery {
                    case .sending: EmptyView()
                    case .uncertain(let host):
                        FailureLine(message: "no receipt from \(host). it may have arrived.")
                        Spacer(minLength: 0)
                        Text("edit the words to send them again").type(12, 16)
                    case .refused(let message): FailureLine(message: "not sent: \(message)")
                    case .idle:
                        if session == nil, store.connection == .connected, !model.blockers.isEmpty {
                            Color.clear.frame(width: 6, height: 6).border(t.ink, width: t.bw)
                        }
                        Text(verbatim: reason).type(12, 16).help(reason)
                        Spacer(minLength: 0)
                        if let session, let staged = model.staged, staged.hasChanges {
                            let diff = [staged.model.utf8.elementsEqual(session.model.utf8) ? "" : staged.model,
                                        staged.effort.utf8.elementsEqual(session.effort.utf8) ? "" : staged.effort]
                                .filter { !$0.isEmpty }.joined(separator: " · ")
                            Text("sends with").type(12, 16)
                            Text(verbatim: diff).type(12, 16, 550).foregroundStyle(t.ink)
                            MouseDownControl(action: { _ in
                                model.sessionDrafts[session.sessionID]?.stagedModel = ""
                                model.sessionDrafts[session.sessionID]?.stagedEffort = ""
                                model.normalizeFocus()
                            }) { Glyph(.cross).frame(width: 16, height: 16) }
                            .disabled(!model.canEditSettings).help("clear staged changes")
                        }
                    }
                }
            }.padding(.horizontal, 14).frame(maxWidth: .infinity, alignment: .leading).foregroundStyle(t.mid)
        }
    }

    private var reason: String {
        switch store.connection {
        case .connecting: return "connecting…"
        case .reconnecting(let error): return "reconnecting · " + error
        case .connected: break
        }
        if let session {
            if !session.canCompose { return session.phase == .closing ? "closing…" : "" }
            if !model.hostOnline { return "\(session.hostID) is offline" }
            if session.phase == .starting { return "starting…" }
            if session.isTerminal {
                if !isWakeCandidate(session, hosts: store.hosts) { return "\(session.profileKey) is unavailable" }
                if case .exit(let exit, let atMs) = store.feed.items.last?.content {
                    let date = Date(timeIntervalSince1970: Double(atMs) / 1000)
                    let time = Calendar.current.dateComponents([.hour, .minute], from: date)
                    let state = session.phase == .failed ? "failed" : "ended"
                    return state + String(format: " %02d:%02d", time.hour!, time.minute!)
                        + (exit.reason.isEmpty ? "" : " · " + exit.reason)
                }
            }
            return ""
        }
        let issues = model.blockers
        var needs: [String] = []
        if issues.contains(.missingHost) || issues.contains(.offlineHost) { needs.append("an online host") }
        if issues.contains(.missingProfile) || issues.contains(.unavailableProfile) { needs.append("a signed-in profile") }
        if issues.contains(.emptyCwd) { needs.append("a directory") }
        if issues.contains(.invalidCwd) { needs.append("a directory starting with / or ~") }
        if issues.contains(.closedParent) { needs.append("an open parent") }
        return needs.isEmpty ? "" : "to start: " + needs.joined(separator: ", ")
    }
}

private struct FailureLine: View {
    @Environment(\.pageTheme) private var t
    let message: String
    var body: some View {
        HStack(spacing: 5) {
            Text("!").type(10, 10, 700).frame(width: 12, height: 12).border(t.bad, width: 1)
                .foregroundStyle(t.bad)
            Text(verbatim: message).type(12, 16).foregroundStyle(t.ink).help(message)
        }
    }
}

extension AppModel {
    fileprivate func choose(_ choice: QuestionItemSelection.Choice, item: Skid_V1_QuestionItem, draft: InteractionDraft) {
        var selection = draft.answers[item.id] ?? .init()
        if !item.multiSelect { selection.selected = [choice] }
        else if !selection.selected.insert(choice).inserted { selection.selected.remove(choice) }
        draft.answers[item.id] = selection
    }

    func questionKey(_ event: NSEvent) -> Bool {
        guard case .question(let i, let option?) = focus, let draft = activeCard, !draft.delivery.isSending,
              case .question(let prompt) = draft.interaction.kind else { return false }
        let item = prompt.items[i]
        switch event.keyCode {
        case 49:
            choose(.option(option), item: item, draft: draft)
        case 125, 126:
            let next = option + (event.keyCode == 125 ? 1 : -1)
            if item.options.indices.contains(next) {
                focus = .question(itemIndex: i, optionIndex: next)
                if !item.multiSelect { choose(.option(next), item: item, draft: draft) }
            } else if next == item.options.count && item.allowOther {
                focus = .question(itemIndex: i, optionIndex: nil)
            }
        default: return false
        }
        return true
    }
}

private struct DockCard: View {
    @Environment(AppModel.self) private var model
    @Environment(\.pageTheme) private var t
    @ViewState private var rawInputExpanded = false
    let store: SkidStore
    let draft: InteractionDraft
    let proxy: ScrollViewProxy

    private var card: Skid_V1_Interaction { draft.interaction }
    private var enabled: Bool { model.answerableCard(draft) }
    private var pending: String? {
        if draft.delivery.isSending { return "sending…" }
        if store.connection != .connected { return "disconnected" }
        if !model.hostOnline { return "\(model.selectedSession?.hostID ?? "") is offline" }
        return nil
    }

    var body: some View {
        VStack(spacing: 0) {
            switch card.kind {
            case .permission(let prompt):
                header
                scrollable {
                    VStack(alignment: .leading, spacing: 0) {
                        Text(verbatim: prompt.summary.isEmpty ? prompt.toolName : prompt.summary)
                            .type(12.5, 20, mono: true).textSelection(.enabled)
                            .padding(.horizontal, t.p14).padding(.vertical, 8)
                        if rawInputExpanded {
                            Text(verbatim: prompt.rawInputJson).type(11, 16, mono: true).textSelection(.enabled)
                                .padding(.horizontal, t.p14).padding(.vertical, 6)
                                .frame(maxWidth: .infinity, alignment: .leading).background(t.tint)
                        }
                    }.frame(maxWidth: .infinity, alignment: .leading)
                }
                failure
                ViewThatFits(in: .horizontal) {
                    buttons(prompt)
                    ScrollView(.horizontal) { buttons(prompt) }
                }.frame(height: 32).padding(.top, t.bw).rule(.top, t.ink, t.bw)
            case .question(let prompt):
                header
                let collision = hasCollidingItemIDs(prompt)
                scrollable {
                    VStack(alignment: .leading, spacing: 6) {
                        if collision {
                            Text("two fields share one key. dismiss, or answer from the cli.")
                                .type(14, 22).padding(.horizontal, t.p14)
                        } else {
                            if !prompt.message.isEmpty {
                                Text(verbatim: prompt.message).type(14, 22, 550).padding(.horizontal, t.p14)
                            }
                            ForEach(prompt.items.indices, id: \.self) { i in
                                question(prompt.items[i], i)
                            }
                        }
                    }.padding(.vertical, 8).frame(maxWidth: .infinity, alignment: .leading)
                }
                failure
                HStack(spacing: 0) {
                    cancel("dismiss")
                    Spacer(minLength: 0).rule(.leading, t.ink, t.bw)
                    if !collision {
                        if !model.activeBuffer.text.isEmpty { wordsFirst }
                        submit("answer")
                    }
                }.frame(height: 32).padding(.top, t.bw).rule(.top, t.ink, t.bw)
            case .planExit(let prompt):
                let details = HStack(spacing: 0) {
                    Text("plan").type(12, 16, 550).foregroundStyle(t.paper)
                        .padding(.horizontal, t.p14).frame(height: 32).background(t.ink)
                    plan(prompt).padding(.horizontal, 14).fixedSize()
                    Spacer(minLength: 0)
                    if !model.activeBuffer.text.isEmpty { wordsFirst.fixedSize() }
                    cancel("keep planning").fixedSize().rule(.leading, t.ink, t.bw)
                }
                HStack(spacing: 0) {
                    ViewThatFits(in: .horizontal) {
                        details
                        ScrollView(.horizontal) { details }
                    }
                    submit("approve")
                }.frame(height: 32)
                failure
            case nil: EmptyView()
            }
        }
    }

    @ViewBuilder private var failure: some View {
        if case .failed(let message) = draft.delivery {
            FailureLine(message: message).lineLimit(1).frame(maxWidth: .infinity, alignment: .leading)
                .padding(.horizontal, t.p14).padding(.bottom, 8)
        }
    }

    private func scrollable<Content: View>(@ViewBuilder _ content: () -> Content) -> some View {
        let body = content()
        return ViewThatFits(in: .vertical) {
            body
            ScrollViewReader { scroll in
                ScrollView { body }
                    .onChange(of: model.focus, initial: true) {
                        if case .question(let i, let option) = model.focus {
                            scroll.scrollTo("q\(i).\(option ?? -1)")
                        }
                    }
            }
        }
    }

    private var header: some View {
        HStack(spacing: 8) {
            Text(waitingWord(for: card)).type(12, 16, 550).foregroundStyle(t.paper)
            if case .permission(let permission) = card.kind {
                Text(verbatim: permission.toolName).type(12, 16).foregroundStyle(t.paper)
            }
            if let count = model.selectedSession?.pendingInteractions.count, count > 1 {
                Text("1 of \(count)").type(12, 16)
            }
            if case .question(let prompt) = card.kind, !hasCollidingItemIDs(prompt) {
                if prompt.items.count > 1 {
                    let answered = prompt.items.count { item in
                        guard let answer = draft.answers[item.id] else { return false }
                        return item.options.isEmpty || answer.selected.contains(.other)
                            ? !answer.otherText.trimmingCharacters(in: .whitespacesAndNewlines).isEmpty : !answer.selected.isEmpty
                    }
                    Text("\(answered) of \(prompt.items.count) answered").type(12, 16)
                } else if let item = prompt.items.first, item.multiSelect {
                    Text("\(draft.answers[item.id]?.selected.count ?? 0) chosen").type(12, 16)
                }
            }
            Spacer(minLength: 0)
            if let pending { Text(pending).type(12, 16) }
            else {
                let raw = card.permission.rawInputJson
                if !["", "null", "{}", "[]"].contains(raw.trimmingCharacters(in: .whitespacesAndNewlines)) {
                    MouseDownControl(ground: t.ink, action: { _ in rawInputExpanded.toggle() }) {
                        Text("\(rawInputExpanded ? "hide" : "show") input · \(raw.utf8.count) bytes").type(12, 16)
                    }
                }
                TurnClock(since: card.createdAtUnixMs, prefix: "waiting ").fixedSize()
            }
        }.lineLimit(1).foregroundStyle(t.paperMid).padding(.horizontal, t.p14).frame(height: 24 - t.bw)
            .background(t.ink)
    }

    private func buttons(_ prompt: Skid_V1_PermissionPrompt) -> some View {
        HStack(spacing: 0) {
            ForEach(prompt.options.indices, id: \.self) { index in
                let option = prompt.options[index], pressed = draft.delivery == .sending(optionIndex: index)
                if index != 0 { Rectangle().fill(t.ink).frame(width: t.bw) }
                MouseDownControl(ground: pressed ? t.ink : nil, action: { _ in model.answer(draft, optionIndex: index) }) {
                    HStack(spacing: 8) {
                        if index < 4 {
                            Text("⌘\(index + 1)").type(11, 14).foregroundStyle(pressed ? t.paperMid : t.mid)
                        }
                        Text(verbatim: option.label).type(13, 20, pressed ? 550 : 400)
                            .foregroundStyle(pressed ? t.paper : enabled ? t.ink : t.mid)
                    }.fixedSize().padding(.horizontal, t.p14).frame(maxWidth: .infinity, minHeight: 32, alignment: .leading)
                }.disabled(!enabled)
            }
        }
    }

    private func question(_ item: Skid_V1_QuestionItem, _ i: Int) -> some View {
        let selection = draft.answers[item.id] ?? .init()
        let text = Binding(get: { draft.answers[item.id]?.otherText ?? "" }, set: { value in
            var answer = draft.answers[item.id] ?? .init()
            answer.otherText = value
            if !item.options.isEmpty {
                if item.multiSelect && value.isEmpty { answer.selected.remove(.other) }
                else if item.multiSelect { answer.selected.insert(.other) }
                else { answer.selected = [.other] }
            }
            draft.answers[item.id] = answer
        })
        let field = InlineField(text: text, prompt: item.options.isEmpty ? "" : "other…",
                                target: .question(itemIndex: i, optionIndex: nil), secret: item.secret,
                                style: TypeStyle(14, 22))
            .frame(height: item.options.isEmpty ? 32 : 26).rule(.bottom, t.ink, t.bw)
        return VStack(spacing: 0) {
            HStack(alignment: .firstTextBaseline, spacing: 16) {
                let title = [item.header == item.prompt ? "" : item.header, item.prompt].filter { !$0.isEmpty }.joined(separator: " · ")
                Text(verbatim: title).type(14, 22, 550)
                Spacer(minLength: 0)
                if item.secret || !item.options.isEmpty {
                    Text(item.secret ? "hidden as you type" : item.multiSelect ? "choose any · space" : "choose one · ↑ ↓")
                        .type(12, 16).foregroundStyle(t.mid)
                }
            }.padding(.horizontal, t.p14)
            if item.options.isEmpty {
                field.padding(.horizontal, t.p14).id("q\(i).-1")
            } else {
                ForEach(item.options.indices, id: \.self) { index in
                    let option = item.options[index]
                    let target = FocusTarget.question(itemIndex: i, optionIndex: index)
                    let selected = selection.selected.contains(.option(index))
                    MouseDownControl(ground: selected || model.focus == target ? t.tint : nil, action: { _ in
                        guard model.activeCard === draft else { return }
                        model.focus = target
                        model.choose(.option(index), item: item, draft: draft)
                    }) {
                        HStack(spacing: 8) {
                            check(selected)
                            Text(verbatim: option.label).type(13, 20, selected ? 550 : 400).lineLimit(1)
                            Spacer(minLength: 0)
                        }.padding(.horizontal, t.p14).frame(height: 28)
                    }.id("q\(i).\(index)").help(option.description_p.isEmpty ? option.label : option.description_p)
                }
                if item.allowOther {
                    HStack(spacing: 8) {
                        MouseDownControl(action: { _ in
                            guard model.activeCard === draft else { return }
                            model.choose(.other, item: item, draft: draft)
                            if draft.answers[item.id]?.selected.contains(.other) == true {
                                model.focus = .question(itemIndex: i, optionIndex: nil)
                            }
                        }) { check(selection.selected.contains(.other)) }
                        field
                    }.padding(.horizontal, t.p14).frame(height: 28).id("q\(i).-1")
                }
            }
        }.disabled(draft.delivery.isSending)
    }

    private func check(_ checked: Bool) -> some View {
        Glyph(.check).opacity(checked ? 1 : 0).frame(width: 12, height: 12).border(t.ink, width: t.bw)
    }

    private var wordsFirst: some View {
        HStack(spacing: 5) {
            Glyph(.smallSend)
            Text("sends your words first").type(12, 16)
        }.padding(.horizontal, 12).lineLimit(1).foregroundStyle(t.mid)
    }

    private func cancel(_ label: String) -> some View {
        MouseDownControl(action: { _ in model.answer(draft, cancel: true) }) {
            Text(label).type(13, 20).foregroundStyle(enabled ? t.ink : t.mid)
                .padding(.horizontal, t.p14).frame(height: 32)
        }.disabled(!enabled)
    }

    private func submit(_ label: String) -> some View {
        let live = model.canSubmitAnswer(draft)
        let filled = live || draft.delivery == .sending(optionIndex: nil)
        return MouseDownControl(ground: filled ? t.ink : nil, action: { _ in model.answer(draft) }) {
            HStack(spacing: 8) {
                Text("⌘↩").type(11, 14).foregroundStyle(filled ? t.paperMid : t.mid)
                Text(label).type(13, 20, filled ? 550 : 400).foregroundStyle(filled ? t.paper : t.mid)
            }.frame(width: 3 * (40 + t.snap + t.bw), height: 32)
        }.rule(.leading, t.ink, t.bw).disabled(!live)
    }

    @ViewBuilder private func plan(_ prompt: Skid_V1_PlanExitPrompt) -> some View {
        let items = store.feed.items
        let latest = items.last { item in
            guard case .plan(let opening, "plan") = item.content else { return false }
            return isSameInteraction(opening, card)
        }
        if let pending { Text(pending).type(12, 16).foregroundStyle(t.mid) }
        else if let latest {
            if latest.id == items.last?.id {
                Text("ready. it is the last thing in the transcript.").type(13, 20)
            } else {
                MouseDownControl(action: { _ in
                    if model.showDiff { model.exitDiff() }
                    proxy.scrollTo(latest.id, anchor: .center)
                }) { Text("ready · jump to plan").type(13, 20) }
            }
        } else if !prompt.planMarkdown.isEmpty && store.history != .complete {
            Text("loading plan…").type(13, 20)
        } else {
            Text("ready to approve").type(13, 20)
        }
    }
}
