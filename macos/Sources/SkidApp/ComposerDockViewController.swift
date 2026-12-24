import AppKit
import SkidCore
import UniformTypeIdentifiers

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

@concurrent private func readAttachment(_ read: @Sendable (Int) throws -> Skid_V1_AttachmentUpload,
                                        budget: Int) async -> Result<Skid_V1_AttachmentUpload, Error> {
    Result { try read(budget) }
}

extension AppController {
    fileprivate func attach(_ name: String, read: @escaping @Sendable (Int) throws -> Skid_V1_AttachmentUpload) {
        guard let store, selectedSession?.canCompose != false else { return }
        let id = store.selectedSessionID, token = UUID()
        guard activeBuffer.enqueueAttachment(id: token, named: name) else {
            statusNotice = .error("at most \(AttachmentLimits.files) attachments per message.")
            return
        }
        // Each read takes its budget after the preceding chip has settled.
        attachmentReadTail = Task { [previous = attachmentReadTail] in
            await previous?.value
            let budget = AttachmentLimits.remainingBytes(in: self[buffer: id].attachments)
            let result = await readAttachment(read, budget: budget)
            guard self.store === store, self[buffer: id].attachments.contains(where: { $0.id == token }) else { return }
            _ = self[buffer: id].finishAttachment(id: token, upload: try? result.get())
            if store.selectedSessionID == id, case .failure(let error) = result { statusNotice = .error(error.localizedDescription) }
            render()
        }
        render()
    }

    fileprivate func drop(_ board: NSPasteboard) -> Bool {
        let urls = board.readObjects(forClasses: [NSURL.self], options: [.urlReadingFileURLsOnly: true]) as? [URL] ?? []
        attach(urls)
        return !urls.isEmpty
    }

    private func attach(_ urls: [URL]) {
        for url in urls { attach(url.lastPathComponent) { try loadAttachment(from: url, remaining: $0) } }
    }

    func chooseAttachments() {
        guard let store else { return }
        let visit = store.visitID, panel = NSOpenPanel()
        panel.allowsMultipleSelection = true
        panel.beginSheetModal(for: mainWindow) { [self] result in
            guard self.store === store, store.visitID == visit else { return }
            if result == .OK { attach(panel.urls) }
            focusComposer()
        }
    }

    func editAnswer(_ index: Int, _ value: String) {
        guard let draft = activeCard else { return }
        let item = draft.interaction.question.items[index]
        var answer = draft.answers[item.id] ?? .init()
        answer.otherText = value
        if !item.options.isEmpty {
            if !item.multiSelect { answer.selected = [.other] }
            else if value.isEmpty { answer.selected.remove(.other) }
            else { answer.selected.insert(.other) }
        }
        draft.answers[item.id] = answer
    }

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
            } else if next == item.options.count && item.allowOther { focus = .question(itemIndex: i, optionIndex: nil) }
        default: return false
        }
        render()
        return true
    }
}

final class DropColumn: Panel {
    private unowned let model: AppController
    init(_ model: AppController) {
        self.model = model
        super.init(frame: .zero)
        registerForDraggedTypes([.fileURL])
    }
    required init?(coder: NSCoder) { nil }
    override func draggingEntered(_ sender: any NSDraggingInfo) -> NSDragOperation { model.mainWindow.dock.drag(true) }
    override func draggingExited(_ sender: (any NSDraggingInfo)?) { model.mainWindow.dock.drag(false) }
    override func performDragOperation(_ sender: any NSDraggingInfo) -> Bool {
        model.mainWindow.dock.drag(false)
        return model.drop(sender.draggingPasteboard)
    }
}

final class PasteDropTextView: NSTextView, NSTextViewDelegate {
    private var model: AppController? { (window as? MainWindowController)?.controller }
    var caretAtEnd: Bool { selectedRange() == NSRange(location: string.utf16.count, length: 0) }
    override func becomeFirstResponder() -> Bool {
        guard super.becomeFirstResponder() else { return false }
        if let model, model.focus != .composer {
            model.focus = .composer
            model.render()
        }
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
        if let store = model.store, let id = store.selectedSessionID {
            if model.sessionDrafts[id]?.recallCursor != nil { model.sessionDrafts[id]?.recallCursor = nil }
            model.mainWindow.renderColumn(store, model.layout)
        } else { model.render() }
    }

    func textView(_ textView: NSTextView, doCommandBy selector: Selector) -> Bool {
        guard let model, isEditable, !hasMarkedText() else { return false }
        switch selector {
        case #selector(NSResponder.insertNewline(_:)):
            if NSApp.currentEvent?.modifierFlags.contains(.shift) == true { return false }
            model.send()
            return true
        case #selector(NSResponder.insertNewlineIgnoringFieldEditor(_:)):
            model.send(queue: true)
            return true
        case #selector(NSResponder.moveUp(_:)), #selector(NSResponder.moveDown(_:)):
            let older = selector == #selector(NSResponder.moveUp(_:))
            guard let store = model.store, let id = store.selectedSessionID else { return false }
            let cursorBefore = model.sessionDrafts[id]?.recallCursor
            if let move = RecallCursor.move(older ? .older : .newer, prompts: store.feed.prompts,
                                            text: string, cursor: cursorBefore) {
                model.activeBuffer.edit(text: move.text)
                model.sessionDrafts[id]?.recallCursor = move.cursor
            } else if older, string.isEmpty || cursorBefore != nil,
                      let doc = store.selectedDocument, doc.hasOlder != false {
                let visit = store.visitID, draftBefore = string
                Task {
                    await store.waitForInitialSync(forVisit: visit)
                    while model.store === store, store.visitID == visit,
                          model.activeBuffer.text == draftBefore,
                          model.sessionDrafts[id]?.recallCursor == cursorBefore,
                          model.focus == .composer, model.overlay == .none {
                        if let move = RecallCursor.move(.older, prompts: store.feed.prompts,
                                                        text: draftBefore, cursor: cursorBefore) {
                            model.activeBuffer.edit(text: move.text)
                            model.sessionDrafts[id]?.recallCursor = move.cursor
                            model.render()
                            break
                        }
                        guard await store.loadOlder(forVisit: visit) else { break }
                    }
                }
                return true
            } else { return false }
        case #selector(NSResponder.deleteBackward(_:)):
            guard string.isEmpty, let last = model.activeBuffer.attachments.last else { return false }
            model.activeBuffer.removeAttachment(id: last.id)
        default: return false
        }
        model.render()
        return true
    }

    override var readablePasteboardTypes: [NSPasteboard.PasteboardType] { [.fileURL, .png, .tiff] + super.readablePasteboardTypes }
    override var acceptableDragTypes: [NSPasteboard.PasteboardType] { [.fileURL] + super.acceptableDragTypes }

    override func paste(_ sender: Any?) {
        guard isEditable, let model else { return }
        let board = NSPasteboard.general
        if model.drop(board) { return }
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

    // Only file drops belong to the column. AppKit still owns native text drag and drop.
    private func fileDrop(_ sender: any NSDraggingInfo) -> DropColumn? {
        sender.draggingPasteboard.availableType(from: [.fileURL]) == nil ? nil : model?.mainWindow.column
    }
    override func draggingEntered(_ sender: any NSDraggingInfo) -> NSDragOperation {
        fileDrop(sender)?.draggingEntered(sender) ?? super.draggingEntered(sender)
    }
    override func draggingUpdated(_ sender: any NSDraggingInfo) -> NSDragOperation {
        if fileDrop(sender) != nil { return isEditable ? .copy : [] }
        return super.draggingUpdated(sender)
    }
    override func draggingExited(_ sender: (any NSDraggingInfo)?) {
        model?.mainWindow.column.draggingExited(sender)
        super.draggingExited(sender)
    }
    override func performDragOperation(_ sender: any NSDraggingInfo) -> Bool {
        fileDrop(sender)?.performDragOperation(sender) ?? super.performDragOperation(sender)
    }

    func update(_ buffer: ComposerBuffer, editable: Bool, width: CGFloat) -> CGFloat {
        let unlocked = editable && !isEditable
        isEditable = editable
        insertionPointColor = t.ink
        if !hasMarkedText() {
            let replace = !string.utf8.elementsEqual(buffer.text.utf8)
            if replace || textColor != t.ink || defaultParagraphStyle?.minimumLineHeight != 22 {
                var attributes = TypeStyle(14, 22, 550).attributes
                attributes[.foregroundColor] = t.ink
                defaultParagraphStyle = attributes[.paragraphStyle] as? NSParagraphStyle
                if replace {
                    string = buffer.text
                    undoManager?.removeAllActions(withTarget: self)
                }
                textStorage?.setAttributes(attributes, range: NSRange(location: 0, length: string.utf16.count))
                typingAttributes = attributes
            }
            if replace || unlocked {
                setSelectedRange(NSRange(location: string.utf16.count, length: 0))
                scrollRangeToVisible(selectedRange())
            }
        }
        setFrameSize(NSSize(width: width, height: bounds.height))
        guard let layout = layoutManager, let container = textContainer else { return 22 }
        layout.ensureLayout(for: container)
        let height = max(layout.usedRect(for: container).maxY, layout.extraLineFragmentRect.maxY)
        return min(176, max(22, (height / 22).rounded() * 22))
    }
}

private final class DockFrame: Panel {
    var dragging = false
    override func draw(_ dirtyRect: NSRect) {
        (dragging ? t.tint : t.paper).setFill()
        bounds.fill()
        let line = NSBezierPath(rect: bounds.insetBy(dx: t.bw / 2, dy: t.bw / 2))
        line.lineWidth = t.bw
        if dragging { line.setLineDash([4, 3], count: 2, phase: 0) }
        t.ink.setStroke()
        line.stroke()
    }
}

private extension Panel {
    func failure(_ message: String, y: CGFloat, width: CGFloat) {
        box(14, y + 2, 12, 12, .clear, border: t.bad).label("!", 0, 0, 12, 12, 10, 700, t.bad, align: .center)
        label(message, 31, y, width - 45, 16, 12).toolTip = message
    }
    func horizontal(_ x: CGFloat, _ y: CGFloat, _ w: CGFloat, _ h: CGFloat) -> Panel {
        let scroll = put(Scroll(), x, y, w, h), doc = Panel()
        scroll.hasVerticalScroller = false
        scroll.hasHorizontalScroller = true
        scroll.verticalScrollElasticity = .none
        scroll.scrollerStyle = .overlay
        scroll.documentView = doc
        doc.setFrameSize(NSSize(width: w, height: h))
        return doc
    }
}

@MainActor final class ComposerDockViewController {
    private unowned let model: AppController
    let view = Panel(), editor = PasteDropTextView(usingTextLayoutManager: false)
    private let frame = DockFrame(), controls = Panel(), line = Panel(), input = Scroll()
    private var card: InteractionCardView?
    private let clock = NSTextField(labelWithString: "")

    init(_ model: AppController) {
        self.model = model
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
        input.documentView = editor
        view.addSubview(frame)
        frame.addSubview(controls)
        frame.addSubview(input)
        clock.font = TypeStyle(12, 16).font
        clock.alignment = .center
    }

    private var startups: [String: (incarnation: Int64, since: ContinuousClock.Instant)] = [:]
    private var clockTimer: Timer?
    func stopClock() {
        clockTimer?.invalidate()
        clockTimer = nil
        clock.stringValue = ""
    }

    private func updateTurnClock() {
        let seconds: Int
        if let s = model.selectedSession, s.phase == .starting, let startup = startups[s.sessionID] {
            seconds = Int(startup.since.duration(to: .now).components.seconds)
        } else if let since = card?.draft.interaction.createdAtUnixMs ?? model.selectedSession?.activeTurnStartedAtUnixMs, since > 0 {
            seconds = Int(Date().timeIntervalSince1970 - Double(since) / 1000)
        } else {
            stopClock()
            return
        }
        if clockTimer == nil {
            clockTimer = Timer.scheduledTimer(withTimeInterval: 1, repeats: true) { [weak self] _ in
                MainActor.assumeIsolated { self?.updateTurnClock() }
            }
        }
        clock.stringValue = (model.selectedSession?.isWaiting == true ? "waiting " : "") + formatElapsed(seconds: seconds)
    }

    @discardableResult func drag(_ inside: Bool) -> NSDragOperation {
        frame.dragging = inside && editor.isEditable
        frame.needsDisplay = true
        status()
        return frame.dragging ? .copy : []
    }

    func render(_ store: SkidStore, _ layout: PageShellLayout) -> CGFloat {
        let session = store.selectedSession, buffer = model.activeBuffer, t = view.t, w = layout.blockW
        let ask = model.activeCard, canSend = model.canSendNow
        let recovery = session?.isTerminal == true && session?.nativeID.isEmpty == true
        let editable = session?.canCompose != false
        startups = startups.filter { id, start in
            guard let current = store.sessions[id] else { return false }
            return current.phase == .starting && current.incarnation == start.incarnation
        }
        if let s = session, s.phase == .starting, startups[s.sessionID] == nil {
            let age = s.nativeID.isEmpty && s.createdAtUnixMs > 0
                ? max(0, Int64(Date().timeIntervalSince1970 * 1000) - s.createdAtUnixMs) : 0
            startups[s.sessionID] = (s.incarnation, .now - .milliseconds(age))
        }
        let showStop = session?.isOpen == true && (session?.phase == .starting || session?.activeTurnID.isEmpty == false)
        let pitch = 40 + t.bw + t.snap, keys = (showStop ? 3 : 2) * pitch
        let timer: CGFloat = showStop && ask == nil && (session?.phase == .starting || (session?.activeTurnStartedAtUnixMs ?? 0) > 0) ? 62 : 0
        let width = w - keys - timer - 28, textH = editor.update(buffer, editable: editable, width: width)
        let chips: CGFloat = buffer.attachments.isEmpty ? 0 : 28
        let rows = max(1, session?.pendingInputs.count ?? 0)
        let composeH: CGFloat = editable ? 22 + textH + chips : recovery ? 32 + 32 * CGFloat(min(5, rows)) : 44
        var top: CGFloat = 0
        if card?.draft !== ask {
            card?.removeFromSuperview()
            card = ask.map(InteractionCardView.init)
        }
        controls.subviews = []
        if showStop || ask != nil { updateTurnClock() } else { stopClock() }
        let tray = inputTray(store, width: w)
        if let card {
            frame.put(card, t.bw, tray + t.bw, w - 2 * t.bw, card.frame.height)
            top = card.render(model, store, clock, layout.H - 120 - composeH - tray) + t.bw
        }
        top += tray
        frame.isHidden = session?.isHumanOwned == false && session?.nativeID.isEmpty == false
        let h = frame.isHidden ? 0 : top + composeH
        view.put(frame, 0, 0, w, h).needsDisplay = true
        frame.put(controls, 0, 0, w, h)
        view.put(line, 0, h + 8, w, 16)
        status()
        input.isHidden = !editable
        if !editable, let session {
            if recovery { recoveryBar(session, width: w, height: composeH) }
            else if session.isStartingBirth {
                controls.label("starting…", 14, 0, w - 144, 44, 14, 550)
                controls.put(clock, w - 116, 14, 62, 16).textColor = t.mid
                controls.button("", w - pitch - t.bw, t.bw, pitch, t.keyH, glyph: .stop,
                                enabled: model.cancellation != nil, help: "stop startup") { [model] _ in model.cancelTurn() }
            } else if session.phase == .closing { controls.label("closing…", 14, top, w - 28, 44) }
            return h + 32
        }
        if card != nil { controls.box(0, top, w, t.bw, t.ink) }
        if chips > 0 {
            let doc = controls.horizontal(14, top + 10, width, 22)
            var x: CGFloat = 0
            for file in buffer.attachments {
                let (name, size) = switch file {
                case .reading(_, let name): (name, "reading…")
                case .ready(_, let upload): (upload.filename, upload.data.count.formatted(.byteCount(style: .file)).lowercased())
                }
                let chip = doc.box(x, 0, 0, 22, t.tint)
                let label = chip.label(name, 8, 0, 0, 22, 12, 550, t.ink)
                label.sizeToFit()
                let bytes = chip.label(size, label.frame.maxX + 6, 0, 0, 22, 12, 400, t.mid)
                bytes.sizeToFit()
                chip.button("", bytes.frame.maxX + 4, 1, 14, 20, glyph: .cross, help: "remove attachment") { [model] _ in
                    model.activeBuffer.removeAttachment(id: file.id)
                    model.render()
                }
                chip.frame.size.width = bytes.frame.maxX + 24
                x = chip.frame.maxX + 6
            }
            doc.frame.size.width = x
        }
        frame.put(input, 14, h - t.bw - t.p11 - textH, width, textH)
        if buffer.text.isEmpty { controls.label(placeholder(store), 14, input.frame.minY, width, 22, 14, 400, t.mid) }
        let y = h - 44
        func key(_ n: CGFloat, _ glyph: Glyph, _ title: String, _ enabled: Bool = true, filled: Bool = false, _ action: @escaping () -> Void) {
            let x = w - t.bw - n * pitch
            controls.button("", x, y, pitch, t.keyH, color: filled ? t.paper : nil, fill: filled ? t.ink : nil,
                            glyph: glyph, enabled: enabled, help: title) { _ in action() }
            controls.box(x, y, t.bw, t.keyH, t.ink)
        }
        if timer > 0 { controls.put(clock, w - keys - timer, y + 14, timer, 16).textColor = t.mid }
        if showStop { key(3, .stop, "stop the turn", model.cancellation != nil, model.cancelTurn) }
        key(2, .plus, "attach files") { [model] in model.chooseAttachments() }
        key(1, .send, "send", canSend, filled: canSend) { [model] in model.send() }
        if composeH > 44 { controls.box(w - keys - timer - t.bw, y, keys + timer, t.bw, t.ink) }
        return h + 32
    }

    private func recoveryBar(_ session: Skid_V1_Session, width w: CGFloat, height h: CGFloat) {
        let reason = session.endReason.isEmpty ? "stopped before starting" : session.endReason
        controls.label(reason, 14, 0, w - 28, 32, 13, 550).toolTip = reason
        guard session.isHumanOwned else { return }
        let pending = session.pendingInputs
        let scroll = controls.put(Scroll(), 2, 30, w - 4, h - 32)
        scroll.scrollerStyle = .overlay
        let rows = Panel(frame: NSRect(x: 0, y: 0, width: w - 4, height: CGFloat(max(1, pending.count)) * 32))
        scroll.documentView = rows
        for index in 0..<max(1, pending.count) {
            let input = pending.isEmpty ? nil : pending[index]
            let y = CGFloat(index) * 32
            let enabled = model.store?.connection == .connected
            if pending.count <= 1 {
                rows.button("Retry", w - 240, y, 60, 30, weight: 550, enabled: enabled) { [model] _ in
                    model.recoverBirth(.retry, input: input)
                }
            }
            if let input {
                rows.label(input.preview, 12, y, w - (pending.count <= 1 ? 258 : 198), 30, 12).toolTip = input.preview
            }
            rows.button("Edit & Retry", w - 180, y, 96, 30, enabled: enabled) { [model] _ in model.recoverBirth(.edit, input: input) }
            rows.button("Discard", w - 84, y, 70, 30, enabled: enabled) { [model] _ in model.recoverBirth(.discard, input: input) }
        }
    }

    private func inputTray(_ store: SkidStore, width: CGFloat) -> CGFloat {
        let session = store.selectedSession, sid = store.selectedSessionID
        guard session?.canCompose != false else { return 0 }
        let pending = session?.pendingInputs ?? []
        let local = model.draftStore.outbox.filter { $0.value.draft.sessionID == sid && $0.value.startedSessionID == nil }
        guard !pending.isEmpty || !local.isEmpty else { return 0 }
        let doc = controls.horizontal(14, 8, width - 28, 24), t = view.t
        var x: CGFloat = 0
        if let session, session.phase == .idle || (session.isTerminal && isWakeCandidate(session, hosts: store.hosts)),
           session.pendingInputs.contains(where: { $0.state == .queued }),
           !session.pendingInputs.contains(where: { $0.state == .dispatched }) {
            doc.button("paused · ▶ send next", x, 0, 134, 24, size: 12, weight: 550, fill: t.tint2,
                       enabled: model.hostOnline && store.connection == .connected) { [model] _ in model.drainQueue() }
            x += 140
        }
        func chip(_ badge: String, _ preview: String, _ color: NSColor, edit: (() -> Void)? = nil, remove: (() -> Void)? = nil) {
            let box = doc.box(x, 0, 0, 24, t.tint)
            let tag = box.label(badge, 8, 0, 0, 24, 12, 700, color)
            tag.sizeToFit()
            let label = box.label(preview, tag.frame.maxX + 6, 0, 0, 24, 12)
            label.sizeToFit()
            label.frame.size.width = min(200, label.frame.width)
            let end = label.frame.maxX + 8
            if let edit { box.button("", 0, 0, end, 24, help: preview, hover: t.tint) { _ in edit() } }
            if let remove { box.button("", end, 0, 20, 24, glyph: .cross, help: "discard") { _ in remove() } }
            box.frame.size.width = end + (remove == nil ? 0 : 20)
            x = box.frame.maxX + 6
        }
        for (id, entry) in local.sorted(by: { $0.key < $1.key }) where !pending.contains(where: { $0.inputID == id }) {
            let (badge, color): (String, NSColor) = if model.inFlightInputs.contains(id) { ("sending…", t.mid) }
                else if entry.localError != nil { ("not sent · restore", t.bad) }
                else { ("uncertain · may have arrived", .systemOrange) }
            chip(badge, entry.draft.buffer.preview, color,
                 edit: { [model] in model.editLocal(id) }, remove: { [model] in model.editLocal(id, discard: true) })
        }
        for input in pending {
            switch input.state {
            case .dispatched:
                chip(session?.phase == .working ? "interjecting…" : "sending…", input.preview, t.mid)
            case .queued, .withdrawn, .refused, .unknown:
                let badge = switch input.state {
                case .queued: "next"
                case .withdrawn: "withdrawn · restore"
                case .refused: "not sent"
                default: "uncertain · may have arrived"
                }
                let color = input.state == .unknown ? NSColor.systemOrange : input.state == .refused ? t.bad : t.ink
                chip(badge, input.preview, color, edit: { [model] in model.editInput(input) },
                     remove: { [model] in model.editInput(input, discard: true) })
            default: break
            }
        }
        doc.frame.size.width = x
        return 34
    }

    func status() {
        let w = line.bounds.width, t = line.t
        line.subviews = []
        if case .armedClose = model.overlay {
            let children = model.selectedSession.map { (model.sessionList.rollups[$0.sessionID]?.liveManaged ?? 0) > 0 } == true
            let warning = [model.selectedSession?.hasActiveTurn == true ? "interrupts the active turn" : "", children ? "closes live children" : model.unsettleChildren ? "clears child drafts" : ""]
                .filter { !$0.isEmpty }.joined(separator: " and ")
            let bar = line.box(0, 0, w, 16, t.ink)
            bar.label("close?  " + warning, 14, 0, w - 198, 16, 12, 550, t.paper).toolTip = warning
            bar.label("· ⌘⇧. again closes · esc keeps", w - 184, 0, 170, 16, 12, 400, t.paperMid, align: .right)
        } else if frame.dragging { line.label("drop to attach", 14, 0, w - 28, 16, 12, 400, t.mid) }
        else if case .error(let msg) = model.statusNotice { line.failure(msg, y: 0, width: w) }
        else if case .info(let msg) = model.statusNotice { line.label(msg, 14, 0, w - 28, 16, 12, 400, t.mid) }
        else if let store = model.store {
            var x: CGFloat = 14, end = w - 14
            if model.selectedSession == nil && store.connection == .connected && !model.blockers.isEmpty {
                line.box(14, 5, 6, 6, .clear, border: t.ink, line: t.bw)
                x += 11
            }
            if let id = store.selectedSessionID, let staged = model.staged, staged.hasUserChanges {
                let effort = staged.hasEffortChange ? (staged.effort.isEmpty ? "clear effort override" : staged.effort) : ""
                let diff = [staged.overrides.model, effort].filter { !$0.isEmpty }.joined(separator: " · ")
                end -= min(w - 40, 240)
                let verb = model.selectedSession?.phase == .working ? "queues with  " : "sends with  "
                line.label(verb + diff, end, 0, w - end - 34, 16, 12, 550, t.ink, align: .right).toolTip = diff
                line.button("", w - 30, 0, 16, 16, glyph: .cross, enabled: model.canEditSettings, help: "clear staged changes") { [model] _ in
                    model.sessionDrafts[id]?.stagedModel = ""
                    model.sessionDrafts[id]?.stagedEffort = nil
                    model.render()
                }
            }
            let reason = reason(store)
            line.label(reason, x, 0, end - x, 16, 12, 400, t.mid).toolTip = reason
        }
    }

    private func placeholder(_ store: SkidStore) -> String {
        guard let session = store.selectedSession else {
            let agent = model.activeProfile.map { providerName($0.provider) } ?? "the agent"
            let dir = model.newDraft.manifest.cwd
            let scope = dir.isEmpty ? "" : " in " + (dir as NSString).lastPathComponent
            return "what should \(agent) do\(scope)?"
        }
        if session.phase == .awaitingInteraction { return "⌥↩ queues behind this ask" }
        if session.phase == .working {
            return model.staged?.hasUserChanges == true ? "queues with staged settings · ↩" : "interject · ⌥↩ queues"
        }
        if session.isTerminal && isWakeCandidate(session, hosts: store.hosts) {
            return !session.pendingInputs.contains(where: { $0.state == .queued }) ? "wake it with a message" : "send next or withdraw to wake"
        }
        return "what next?"
    }

    private func reason(_ store: SkidStore) -> String {
        switch store.connection {
        case .connecting: return "connecting…"
        case .reconnecting(let error): return "reconnecting · " + error
        case .connected: break
        }
        if let session = store.selectedSession {
            if !session.canCompose { return session.phase == .closing ? "closing…" : "" }
            if !model.hostOnline { return "\(session.hostID) is offline" }
            if session.phase == .starting { return "starting…" }
            if session.isTerminal {
                if !isWakeCandidate(session, hosts: store.hosts) { return "\(session.profileKey) is unavailable" }
                if let (exit, atMs) = store.feed.lastExit {
                    let date = Date(timeIntervalSince1970: Double(atMs) / 1000)
                    let time = date.formatted(.dateTime.hour(.twoDigits(amPM: .omitted)).minute(.twoDigits))
                    return (session.phase == .failed ? "failed " : "ended ") + time + (exit.reason.isEmpty ? "" : " · " + exit.reason)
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

private final class InteractionCardView: Panel {
    let draft: InteractionDraft
    private let body = Panel(), scroll = Scroll(), chrome = Panel()
    private var expanded = false
    private let fields: [NSTextField?]

    init(_ draft: InteractionDraft) {
        self.draft = draft
        fields = draft.interaction.question.items.map { item in
            guard item.options.isEmpty || item.allowOther else { return nil }
            return item.secret ? NSSecureTextField() : NSTextField()
        }
        super.init(frame: .zero)
        addSubview(chrome)
        scroll.documentView = body
    }
    required init?(coder: NSCoder) { nil }

    func render(_ model: AppController, _ store: SkidStore, _ clock: NSTextField, _ limit: CGFloat) -> CGFloat {
        let draft = self.draft, card = draft.interaction, w = bounds.width, p = t.p14
        let enabled = model.answerableCard(draft), sending = draft.delivery.isSending
        let pending = sending ? "sending…" : store.connection != .connected ? "disconnected" :
            !model.hostOnline ? "\(model.selectedSession?.hostID ?? "") is offline" : ""
        chrome.subviews = []
        for view in body.subviews where !fields.contains(where: { $0 === view }) { view.removeFromSuperview() }
        var top: CGFloat = 0, y: CGFloat = 8
        var target: NSRect?
        let plan = if case .planExit = card.kind { true } else { false }
        let hasLoadedPage = store.selectedDocument?.hasOlder != nil
        let latestPlan = plan && hasLoadedPage ? model.mainWindow.transcript.root.targetFeed.latestOpenPlan(requestID: card.providerRequestID) : nil
        let inlinePlan = plan && hasLoadedPage && latestPlan == nil && !card.planExit.planMarkdown.allSatisfy(\.isWhitespace)
        let prompt = card.question, collision = hasCollidingItemIDs(prompt)
        if !plan {
            top = 24 - t.bw
            let head = chrome.box(0, 0, w, top, t.ink)
            var title = [waitingWord(for: card), card.permission.toolName]
            if let n = store.selectedSession?.pendingInteractions.count, n > 1 { title.append("1 of \(n)") }
            if prompt.items.count > 1 && !collision {
                let answered = prompt.items.count { item in
                    guard let answer = draft.answers[item.id] else { return false }
                    return item.options.isEmpty || answer.selected.contains(.other)
                        ? !answer.otherText.trimmingCharacters(in: .whitespacesAndNewlines).isEmpty : !answer.selected.isEmpty
                }
                title.append("\(answered) of \(prompt.items.count) answered")
            } else if let item = prompt.items.first, item.multiSelect { title.append("\(draft.answers[item.id]?.selected.count ?? 0) chosen") }
            var end = w - p
            if pending.isEmpty {
                end -= 96
                head.put(clock, end, 4, 96, 16).textColor = t.paperMid
                let raw = card.permission.rawInputJson
                if !["", "null", "{}", "[]"].contains(raw.trimmingCharacters(in: .whitespacesAndNewlines)) {
                    end -= 160
                    head.button("\(expanded ? "hide" : "show") input · \(raw.utf8.count) bytes", end, 0, 160, top, size: 12, color: t.paperMid) { [unowned self] _ in
                        expanded.toggle()
                        model.render()
                    }
                }
            } else { title.append(pending) }
            head.label(title.filter { !$0.isEmpty }.joined(separator: "   "), p, 0, end - p, top, 12, 550, t.paper)
        }

        func text(_ string: String, _ size: CGFloat, _ height: CGFloat, inset: CGFloat = 0) {
            let label = NSTextField(wrappingLabelWithString: string)
            var attrs = TypeStyle(size, height, size == 14 ? 550 : 400, mono: size != 14).attributes
            attrs[.foregroundColor] = t.ink
            label.attributedStringValue = NSAttributedString(string: string, attributes: attrs)
            label.isSelectable = true
            label.preferredMaxLayoutWidth = w - 2 * p - inset
            body.put(label, p, y, label.preferredMaxLayoutWidth, max(height, label.intrinsicContentSize.height))
            y = label.frame.maxY
        }
        if case .permission(let ask) = card.kind {
            text(ask.summary.isEmpty ? ask.toolName : ask.summary, 12.5, 20)
            if expanded {
                let ground = body.box(0, y + 8, w, 0, t.tint)
                y += 14
                text(ask.rawInputJson, 11, 16)
                ground.frame.size.height = y - ground.frame.minY + 6
            }
        } else if inlinePlan {
            text(card.planExit.planMarkdown, 12.5, 20)
        } else if collision { text("two fields share one key. dismiss, or answer from the cli.", 14, 22) }
        else {
            if !prompt.message.isEmpty { text(prompt.message, 14, 22); y += 6 }
            for (i, item) in prompt.items.enumerated() {
                let selection = draft.answers[item.id] ?? .init(), free = item.options.isEmpty
                let hint = item.secret ? "hidden as you type" : free ? "" : item.multiSelect ? "choose any · space" : "choose one · ↑ ↓"
                body.label(hint, w - 124 - p, y, 124, 22, 12, 400, t.mid, align: .right)
                text(item.header.isEmpty || item.header == item.prompt ? item.prompt : item.header + " · " + item.prompt,
                     14, 22, inset: hint.isEmpty ? 0 : 136)
                func option(_ index: Int?) {
                    let choice = index.map(QuestionItemSelection.Choice.option) ?? .other
                    let selected = selection.selected.contains(choice), focus = FocusTarget.question(itemIndex: i, optionIndex: index)
                    let row = body.button("", 0, y, index == nil ? p + 17 : w, 28, fill: selected || model.focus == focus ? t.tint : nil, enabled: !sending) { _ in
                        model.choose(choice, item: item, draft: draft)
                        if index != nil || draft.answers[item.id]?.selected.contains(.other) == true { model.focus = focus }
                        model.render()
                    }
                    row.checkbox(selected, p, 8)
                    if let index {
                        let entry = item.options[index]
                        row.label(entry.label, p + 20, 0, w - 2 * p - 20, 28, 13, selected ? 550 : 400)
                        row.toolTip = entry.description_p.isEmpty ? entry.label : entry.description_p
                        if model.focus == focus { target = row.frame }
                        y += 28
                    }
                }
                for index in item.options.indices { option(index) }
                if let field = fields[i] {
                    if !free { option(nil) }
                    let x = free ? p : p + 20, focus = FocusTarget.question(itemIndex: i, optionIndex: nil)
                    body.put(field, x, y + 4, w - p - x, 22)
                    model.bind(field, focus, selection.otherText, prompt: free ? "" : "other…", style: TypeStyle(14, 22))
                    field.isEditable = !sending
                    if model.focus == focus { target = field.frame }
                    y += free ? 32 : 28
                    body.box(x, y - t.bw, w - p - x, t.bw, t.ink)
                }
                y += 6
            }
        }
        let errorH: CGFloat = if case .failed = draft.delivery { 24 } else { 0 }
        let compactPlan = plan && !inlinePlan
        let bodyH = compactPlan ? 0 : max(0, min(y + 8, limit - top - errorH - 32 - t.bw))
        body.setFrameSize(.init(width: w, height: y + 8))
        put(scroll, 0, top, w, bodyH)
        if let target { body.scrollToVisible(target) }
        top += bodyH
        if case .failed(let message) = draft.delivery { chrome.failure(message, y: compactPlan ? 34 : top, width: w) }
        if !compactPlan { chrome.box(0, top + errorH, w, t.bw, t.ink); top += errorH + t.bw }
        let key = 3 * (40 + t.snap + t.bw), buttons = chrome.horizontal(0, top, plan ? w - key : w, 32)
        if case .permission(let permission) = card.kind {
            var x: CGFloat = 0
            for (index, option) in permission.options.enumerated() {
                let pressed = draft.delivery == .sending(optionIndex: index)
                let label = (index < 4 ? "⌘\(index + 1)   " : "") + option.label
                let width = max(w / CGFloat(permission.options.count), ceil(label.size(withAttributes: TypeStyle(13, 20, 550).attributes).width) + 2 * p)
                buttons.button(label, x, 0, width, 32, weight: pressed ? 550 : 400, color: pressed ? t.paper : nil,
                               fill: pressed ? t.ink : nil, enabled: enabled) { _ in model.answer(draft, optionIndex: index) }
                if index > 0 { buttons.box(x, 0, t.bw, 32, t.ink) }
                x += width
            }
            buttons.frame.size.width = x
        } else {
            let live = model.canSubmitAnswer(draft), filled = live || draft.delivery == .sending(optionIndex: nil)
            let end = max(w - key, plan ? 438 : 78)
            if plan {
                buttons.box(0, 0, 52, 32, t.ink).label("plan", 0, 0, 52, 32, 12, 550, t.paper, align: .center)
                let width = end - 172
                if pending.isEmpty, let latestPlan, !latestPlan.isLast {
                    buttons.button("ready · jump to plan", 52, 0, width, 32) { _ in
                        model.jumpToPlan(card.providerRequestID)
                    }
                } else {
                    let text = latestPlan != nil ? "ready. it is the last thing in the transcript." :
                        !hasLoadedPage ? "loading plan…" : "ready to approve"
                    buttons.label(pending.isEmpty ? text : pending, 64, 0, width - 12, 32)
                }
            }
            buttons.frame.size.width = end + (plan ? 0 : key)
            buttons.button(plan ? "keep planning" : "dismiss", plan ? end - 120 : 0, 0, plan ? 120 : 78, 32, enabled: enabled) { _ in model.answer(draft, cancel: true) }
            buttons.box(plan ? end - 120 : 78, 0, t.bw, 32, t.ink)
            if !collision {
                let parent = plan ? chrome : buttons, x = plan ? w - key : end, y = plan ? top : 0
                parent.button(plan ? "⌘↩   approve" : "⌘↩   answer", x, y, key, 32, weight: filled ? 550 : 400,
                              color: filled ? t.paper : t.mid, fill: filled ? t.ink : nil, enabled: live) { _ in model.answer(draft) }
                parent.box(x, y, t.bw, 32, t.ink)
            }
        }
        frame.size.height = top + 32 + (compactPlan ? errorH : 0)
        chrome.frame = bounds
        return bounds.height
    }
}
