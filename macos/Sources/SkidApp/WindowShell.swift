import SkidCore
import SwiftUI
import UniformTypeIdentifiers

struct PageShellLayout {
    let W, H: CGFloat
    let leftOpen, rightOpen: Bool
    var L: CGFloat { leftOpen ? 272 : 0 }
    var R: CGFloat { rightOpen ? 272 : 0 }
    var freeW: CGFloat { W - L - R }
    var blockW: CGFloat { min(652, freeW - 44) }
    var blockX: CGFloat { min(max((W - blockW) / 2, L + 22), W - R - 22 - blockW) }

    init(_ size: CGSize, leftWanted: Bool, rightWanted: Bool, narrowPane: NarrowPane,
         draftManifestForced: Bool, isFinderOpen: Bool) {
        W = size.width
        H = size.height
        if W >= 1092 {
            leftOpen = leftWanted || isFinderOpen
            rightOpen = rightWanted || draftManifestForced
        } else if isFinderOpen || draftManifestForced {
            leftOpen = isFinderOpen
            rightOpen = !isFinderOpen
        } else {
            (leftOpen, rightOpen) = switch narrowPane {
            case .none: (false, false)
            case .left: (true, false)
            case .right: (false, true)
            case .auto: (W >= 820 && leftWanted, W >= 820 && !leftWanted && rightWanted)
            }
        }
    }
}

extension AppModel {
    func layout(in size: CGSize) -> PageShellLayout {
        PageShellLayout(size, leftWanted: leftWanted, rightWanted: rightWanted, narrowPane: narrowPane,
                        draftManifestForced: draftManifestForced, isFinderOpen: finderQuery != nil)
    }

    var layout: PageShellLayout { layout(in: mainWindow?.contentView?.bounds.size ?? CGSize(width: 1240, height: 780)) }

    func toggleColumn(left: Bool) {
        let before = layout
        let next = left ? !before.leftOpen : !before.rightOpen
        if finderQuery != nil { dismissOverlay() }
        if !left || before.W < 1092 { draftManifestForced = false }
        if before.W < 1092 { narrowPane = next ? (left ? .left : .right) : .none }
        else if left { leftWanted = next }
        else { rightWanted = next }
        normalizeFocus()
    }

    func openModelPicker() {
        let before = layout
        if finderQuery != nil { dismissOverlay() }
        if !before.rightOpen {
            if before.W >= 1092 { rightWanted = true }
            else { draftManifestForced = false; narrowPane = .right }
        }
        focus = .manifest(.model)
        DispatchQueue.main.async { self.menu(.model) }
    }

    func dismissOverlay() {
        setOverlay(.none)
        focusComposer()
    }

    func editFinder(_ query: String) {
        setOverlay(.finder(query: query, previewID: previewID))
        if let id = previewID, !listedIDs.contains(id) { setOverlay(.finder(query: query, previewID: nil)) }
    }

    func commitFinder() {
        let target = previewID ?? listedIDs.first
        dismissOverlay()
        if let target, target != store?.selectedSessionID { selectSession(target) }
    }

    func moveMatch(_ delta: Int) {
        guard case .find(let query, let index) = overlay else { return }
        let n = findCount
        if n > 0 { setOverlay(.find(query: query, activeIndex: (index + n + delta) % n)) }
    }
}

private struct WindowDragView: NSViewRepresentable {
    final class Strip: NSView {
        override func viewDidMoveToWindow() {
            guard let window else { return }
            window.styleMask = [.titled, .closable, .miniaturizable, .resizable, .fullSizeContentView]
            window.toolbar = nil
            window.titlebarAppearsTransparent = true
            window.titleVisibility = .hidden
            window.titlebarSeparatorStyle = .none
            window.isMovableByWindowBackground = false
            window.contentMinSize = NSSize(width: 640, height: 480)
        }
        override func mouseDown(with event: NSEvent) { window?.performDrag(with: event) }
    }
    func makeNSView(context: Context) -> Strip { Strip() }
    func updateNSView(_ view: Strip, context: Context) {}
}

struct MouseDownControl<Label: View>: View {
    @Environment(\.pageTheme) private var t
    @Environment(\.isEnabled) private var enabled
    @ViewState private var isHovered = false
    var ground: Color? = nil
    var hover: Color? = nil
    let action: (NSView) -> Void
    @ViewBuilder let label: () -> Label

    var body: some View {
        label().environment(\.isHovered, isHovered)
            .background(ground ?? (enabled && isHovered ? hover ?? t.tint : .clear), ignoresSafeAreaEdges: [])
            .overlay {
                MouseTarget(hover: $isHovered, action: action)
                    .allowsHitTesting(enabled)
            }
    }

    private struct MouseTarget: NSViewRepresentable {
        @Binding var hover: Bool
        let action: (NSView) -> Void
        final class Target: NSView {
            var parent: MouseTarget
            init(_ parent: MouseTarget) {
                self.parent = parent
                super.init(frame: .zero)
                addTrackingArea(NSTrackingArea(rect: .zero, options: [.mouseEnteredAndExited, .activeInKeyWindow, .inVisibleRect],
                                               owner: self, userInfo: nil))
            }
            required init?(coder: NSCoder) { nil }
            override var mouseDownCanMoveWindow: Bool { false }
            override func mouseEntered(with event: NSEvent) { parent.hover = true }
            override func mouseExited(with event: NSEvent) { parent.hover = false }
            override func mouseDown(with event: NSEvent) {
                parent.hover = false
                parent.action(self)
            }
        }
        func makeNSView(context: Context) -> Target { Target(self) }
        func updateNSView(_ view: Target, context: Context) { view.parent = self }
    }
}

final class MenuItem: NSMenuItem {
    private let run: () -> Void
    init(_ title: String, checked: Bool = false, action: @escaping () -> Void) {
        run = action
        super.init(title: title, action: #selector(invoke), keyEquivalent: "")
        state = checked ? .on : .off
        target = self
    }
    required init(coder: NSCoder) { fatalError() }
    @objc private func invoke() { run() }
}

struct InlineField: View {
    @Environment(AppModel.self) private var model
    @Environment(\.pageTheme) private var t
    @Binding var text: String
    let prompt: String
    var target: FocusTarget? = nil
    var secret = false
    var style = TypeStyle(14, 20)
    var submit: () -> Void = {}

    var body: some View {
        Field(parent: self, focused: target == model.focus)
            .overlay(alignment: .leading) {
                if secret {
                    HStack(spacing: 4) {
                        ForEach(0..<text.count, id: \.self) { _ in Rectangle().fill(t.ink).frame(width: 5, height: 5) }
                    }.allowsHitTesting(false)
                }
            }.clipped()
    }

    private struct Field: NSViewRepresentable {
        let parent: InlineField
        let focused: Bool
        final class Input: NSTextField {
            override func becomeFirstResponder() -> Bool {
                guard super.becomeFirstResponder() else { return false }
                (delegate as? Field.Delegate)?.didFocus(self)
                return true
            }
        }
        final class Secret: NSSecureTextField {
            override func becomeFirstResponder() -> Bool {
                guard super.becomeFirstResponder() else { return false }
                (delegate as? Field.Delegate)?.didFocus(self)
                return true
            }
        }
        @MainActor final class Delegate: NSObject, NSTextFieldDelegate {
            var field: InlineField
            init(_ field: InlineField) { self.field = field }
            func didFocus(_ input: NSTextField) {
                field.model.focus = field.target
                (input.currentEditor() as? NSTextView)?.insertionPointColor = NSColor(field.t.ink)
            }
            func controlTextDidChange(_ obj: Notification) {
                if let input = obj.object as? NSTextField { field.text = input.stringValue }
            }
            func controlTextDidEndEditing(_ obj: Notification) {
                if field.model.focus == field.target { field.model.focus = nil }
                if field.target == .title, case .rename = field.model.overlay { field.model.commitRename() }
            }
            func control(_ control: NSControl, textView: NSTextView, doCommandBy selector: Selector) -> Bool {
                guard !textView.hasMarkedText() else { return false }
                if selector == #selector(NSResponder.insertNewline(_:)) {
                    field.submit()
                    return true
                }
                if selector == #selector(NSResponder.moveDown(_:)), field.target == .manifest(.dir) {
                    field.model.menu(.dir)
                    return true
                }
                return false
            }
        }
        func makeCoordinator() -> Delegate { Delegate(parent) }
        func makeNSView(context: Context) -> NSTextField {
            let view: NSTextField = parent.secret ? Secret() : Input()
            view.delegate = context.coordinator
            view.drawsBackground = false
            view.focusRingType = .none
            view.isBordered = false
            view.usesSingleLineMode = true
            view.lineBreakMode = .byClipping
            view.setContentCompressionResistancePriority(.defaultLow, for: .horizontal)
            return view
        }
        func updateNSView(_ view: NSTextField, context: Context) {
            context.coordinator.field = parent
            let font = parent.style.font as NSFont
            view.font = font
            view.textColor = parent.secret ? .clear : NSColor(parent.t.ink)
            view.isEditable = context.environment.isEnabled
            view.placeholderAttributedString = NSAttributedString(string: parent.prompt, attributes: [
                .foregroundColor: NSColor(parent.t.mid), .font: font
            ])
            if (view.currentEditor() as? NSTextView)?.hasMarkedText() != true && !view.stringValue.utf8.elementsEqual(parent.text.utf8) {
                view.stringValue = parent.text
            }
            if !focused, view.currentEditor() != nil { view.window?.makeFirstResponder(nil) }
            if focused && view.isEditable && view.currentEditor() == nil {
                DispatchQueue.main.async { [weak view, weak delegate = context.coordinator] in
                    guard let view, let field = delegate?.field, field.model.focus == field.target else { return }
                    view.window?.makeFirstResponder(view)
                }
            }
        }
    }
}

struct WindowShell: View {
    @Environment(AppModel.self) private var model
    @Environment(\.colorScheme) private var scheme
    @ViewState private var dragTarget = DragTarget.none

    private var markReadSeq: Int64? {
        guard model.markReadEligible, let store = model.store, store.connection == .connected,
              store.history == .complete, store.selectedSession?.unread == true else { return nil }
        return store.selectedEvents.last?.seq
    }

    var body: some View {
        let t = PageTheme(scheme)
        GeometryReader { geo in
            let layout = model.layout(in: geo.size)
            let markReadSeq = self.markReadSeq
            let diffTaskID = diffTaskID(layout)
            ZStack(alignment: .topLeading) {
                if let store = model.store {
                    HStack(spacing: 0) {
                        if layout.leftOpen { SessionListView(store: store).frame(width: 272) }
                        centre(store, layout)
                        if layout.rightOpen { ManifestView(store: store).frame(width: 272) }
                    }
                    .padding(.top, 40)
                } else {
                    ConnectView(layout: layout)
                }
                WindowDragView().frame(height: 40)
                    .background {
                        if model.store != nil {
                            HStack(spacing: 0) {
                                if layout.leftOpen { t.tint.frame(width: 272).rule(.trailing, t.ink, t.bw) }
                                Spacer()
                                if layout.rightOpen { t.tint.frame(width: 272).rule(.leading, t.ink, t.bw) }
                            }.frame(maxHeight: .infinity).rule(.bottom, t.ink, t.bw)
                        }
                    }
                if let store = model.store { StripView(store: store, layout: layout) }
            }
            .task(id: markReadSeq) { if let markReadSeq { await markRead(markReadSeq) } }
            .task(id: diffTaskID) { if let diffTaskID { await model.loadDiff(diffTaskID) } }
            .onChange(of: geo.size.width) { old, width in
                if (old < 1092 && width >= 1092) || (old >= 820 && width < 820) { model.narrowPane = .auto }
                model.normalizeFocus()
            }
            .onChange(of: layout.rightOpen) { _, open in
                if open { model.unfoldManifest() }
                model.normalizeFocus()
            }
        }
        .frame(minWidth: 640, minHeight: 480)
        .background(t.paper).foregroundStyle(t.ink).tint(t.ink)
        .environment(\.pageTheme, t)
        .ignoresSafeArea()
        .transaction { $0.animation = nil }
    }

    private func diffTaskID(_ layout: PageShellLayout) -> Int? {
        guard model.store?.connection == .connected, model.selectedSession != nil, model.hostOnline else { return nil }
        let diff = model.activeDiff
        if case .loaded = diff.openFile?.load { return nil }
        return diff.openFile != nil || layout.rightOpen ? diff.generation : nil
    }

    private func markRead(_ seq: Int64) async {
        var delay = Duration.milliseconds(500)
        while !Task.isCancelled, markReadSeq == seq, let store = model.store, let sessionID = store.selectedSessionID {
            do {
                _ = try await store.client.markRead(.with { $0.sessionID = sessionID; $0.throughSeq = seq })
                return
            } catch SkidError.refusal { return }
            catch {
                try? await Task.sleep(for: delay)
                delay = min(delay * 2, .seconds(5))
            }
        }
    }

    private func centre(_ store: SkidStore, _ layout: PageShellLayout) -> some View {
        ScrollViewReader { proxy in
            VStack(spacing: 0) {
                ZStack {
                    PageView(store: store, layout: layout, proxy: proxy).id(store.visitID)
                        .presentationHidden(model.previewID != nil || model.showDiff)
                    if let file = model.activeDiff.openFile {
                        DiffPageView(load: file.load, layout: layout).id(model.activeDiff.generation)
                            .presentationHidden(model.previewID != nil)
                    }
                    if let pid = model.previewID {
                        PreviewPageView(sessionID: pid, store: store, layout: layout).id(pid).allowsHitTesting(false)
                    }
                }.frame(maxWidth: .infinity, maxHeight: .infinity)
                ComposerAndDockView(store: store, layout: layout, dragTarget: $dragTarget, proxy: proxy)
                    .padding(.leading, layout.blockX - layout.L)
                    .frame(width: layout.freeW, alignment: .leading)
            }
        }
        .frame(width: layout.freeW)
        .dropDestination(for: URL.self) { urls, _ in
            dragTarget = .none
            return model.drop(urls)
        } isTargeted: { inside in
            if inside { dragTarget = .column }
            else if dragTarget == .column { dragTarget = .none }
        }
    }
}

private extension View {
    func presentationHidden(_ hidden: Bool) -> some View {
        opacity(hidden ? 0 : 1).allowsHitTesting(!hidden).accessibilityHidden(hidden)
    }
}

private struct ConnectView: View {
    @Environment(AppModel.self) private var model
    @Environment(\.pageTheme) private var t
    let layout: PageShellLayout
    var body: some View {
        @Bindable var model = model
        let url = httpURL(model.hubURL)
        let connect = { if let url { model.connect(url) } }
        VStack(alignment: .leading, spacing: 0) {
            Text("skid").tracking(-3.84).type(96, 96, 300).frame(height: 96).padding(.leading, -5)
            HStack(spacing: 0) {
                InlineField(text: $model.hubURL, prompt: "hub url", style: TypeStyle(14, 22), submit: connect)
                MouseDownControl(action: { _ in connect() }) { Glyph(.send).frame(width: 24, height: 24) }
                    .disabled(url == nil)
            }
            .frame(height: 34).rule(.bottom, t.ink, t.bw).padding(.top, 28)
            Text("skid talks to one hub over tailscale.").type(12, 16).foregroundStyle(t.mid).padding(.top, 10)
            if !model.hubURL.isEmpty && url == nil {
                Text("enter a full http or https hub url.").type(12, 16).foregroundStyle(t.bad)
            } else if let failure = model.statusNotice {
                Text(verbatim: failure).type(12, 16).foregroundStyle(t.bad)
            }
        }
        .frame(width: 360, alignment: .leading)
        .offset(x: min(308, (layout.W - 360) / 2), y: min(236, max(72, (layout.H - 184) / 2)))
    }
}

extension Notification.Name {
    static let jumpToTail = Notification.Name("Skid.jumpToTail")
}

enum SkidCommand: String, CaseIterable {
    case blank = "New Session", child = "New Child Session", stop = "Stop Turn", close = "Close Session"
    case jump = "Next Ask", first = "Answer Option 1", second = "Answer Option 2"
    case third = "Answer Option 3", fourth = "Answer Option 4", answer = "Submit Answer / Approve Plan"
    case finder = "Find Session", find = "Find in Session", next = "Find Next", previous = "Find Previous"
    case forward = "Next Session", backward = "Previous Session", rename = "Rename Session"
    case attach = "Attach Files…", model = "Choose Model", left = "Toggle Sessions"
    case right = "Toggle Manifest", tail = "Return to Tail"

    var key: KeyEquivalent {
        switch self {
        case .blank, .child: "n"
        case .stop, .close: "."
        case .jump: "j"
        case .first: "1"
        case .second: "2"
        case .third: "3"
        case .fourth: "4"
        case .answer: .return
        case .finder: "k"
        case .find: "f"
        case .next, .previous: "g"
        case .forward: "]"
        case .backward: "["
        case .rename: "r"
        case .attach: "a"
        case .model: "m"
        case .left: "s"
        case .right: "i"
        case .tail: .downArrow
        }
    }
    var modifiers: EventModifiers {
        switch self {
        case .left, .right: [.control, .command]
        case .child, .close, .previous, .forward, .backward, .rename, .attach, .model: [.shift, .command]
        default: .command
        }
    }
    var option: Int? {
        switch self { case .first: 0; case .second: 1; case .third: 2; case .fourth: 3; default: nil }
    }
}

struct SkidCommands: Commands {
    let model: AppModel
    @Binding var themeChoice: ThemeChoice

    private func shortcut(_ command: SkidCommand) -> some View {
        Button(command.rawValue) { if model.canRunCommand(command) { model.run(command) } }
            .keyboardShortcut(command.key, modifiers: command.modifiers)
            .disabled(!model.canRunCommand(command))
    }

    var body: some Commands {
        CommandGroup(replacing: .newItem) { shortcut(.blank); shortcut(.child) }
        CommandGroup(after: .appInfo) { Button("Disconnect Hub") { model.disconnect() }.disabled(model.store == nil) }
        CommandGroup(after: .sidebar) {
            shortcut(.left)
            shortcut(.right)
            Menu("Theme") {
                ForEach([ThemeChoice.system, .light, .dark], id: \.self) { choice in
                    if choice == .light { Divider() }
                    Toggle(choice.rawValue.capitalized, isOn: Binding(get: { themeChoice == choice }, set: { _ in themeChoice = choice }))
                }
            }
        }
        CommandMenu("Session") {
            ForEach(SkidCommand.allCases.filter { ![.blank, .child, .left, .right].contains($0) }, id: \.self) { command in
                if [.jump, .finder, .forward, .rename].contains(command) { Divider() }
                shortcut(command)
            }
        }
    }
}

extension AppModel {
    private var canCompose: Bool { store != nil && (selectedSession?.canCompose ?? true) }
    func focusComposer() { focus = canCompose ? .composer : nil }

    var manifestFields: [ManifestField] {
        var fields: [ManifestField] = selectedSession?.effectiveDir.isEmpty == false ? [.terminal, .editor] : []
        guard layout.rightOpen else { return fields }
        if selectedSession == nil && newDraft.buffer.delivery != .sending { fields += [.host, .profile, .dir, .worktree] }
        if canEditSettings {
            fields.append(.model)
            if !levels.isEmpty { fields.append(.effort) }
        }
        if selectedSession == nil && !newDraft.manifest.parentID.isEmpty && newDraft.buffer.delivery != .sending { fields.append(.parent) }
        return fields
    }

    private var ring: [FocusTarget] {
        if finderQuery != nil { return [.finder] }
        var targets: [FocusTarget] = canCompose ? [.composer] : []
        if case .question(let prompt) = activeCard?.interaction.kind, !hasCollidingItemIDs(prompt) {
            for (i, item) in prompt.items.enumerated() {
                targets.append(.question(itemIndex: i, optionIndex: item.options.isEmpty ? nil : 0))
            }
        }
        targets += manifestFields.map(FocusTarget.manifest)
        switch overlay {
        case .find, .rename: targets.append(.title)
        case .none where !showDiff && selectedSession != nil: targets.append(.title)
        default: break
        }
        return targets
    }

    private func index(in ring: [FocusTarget]) -> Int? {
        ring.firstIndex { target in
            if case .question(let i, _) = target, case .question(let j, _) = focus { return i == j }
            return target == focus
        }
    }

    func normalizeFocus() {
        if focus != nil && index(in: ring) == nil {
            if finderQuery != nil { focus = .finder } else { focusComposer() }
        }
    }

    private var marked: Bool { (mainWindow?.firstResponder as? NSTextInputClient)?.hasMarkedText() == true }
    private var editing: Bool { (mainWindow?.firstResponder as? NSText)?.isEditable == true }

    func canRunCommand(_ command: SkidCommand) -> Bool {
        guard isMainWindowKey, !marked, mainWindow?.attachedSheet == nil, let store else { return false }
        switch command {
        case .left, .right, .finder, .blank: return true
        case .find:
            if case .rename = overlay { return true }
            return overlay == .none && selectedSession != nil
        case .model: return canEditSettings && (overlay == .none || finderQuery != nil)
        case .next, .previous:
            if case .find = overlay { return findCount > 0 }
            return false
        case .close:
            if case .armedClose = overlay { return true }
            return overlay == .none && store.connection == .connected && selectedSession?.isOpen == true
        default: break
        }
        guard overlay == .none else { return false }
        switch command {
        case .child: return selectedSession?.isOpen == true && newDraft.buffer.delivery != .sending
        case .stop: return cancellableTurn != nil
        case .rename: return !showDiff && selectedSession?.isOpen == true
        case .jump: return waitingCount > 0
        case .answer: return activeCard.map(canSubmitAnswer) == true
        case .first, .second, .third, .fourth:
            guard let draft = activeCard, let index = command.option, case .permission(let p) = draft.interaction.kind else { return false }
            return answerableCard(draft) && p.options.indices.contains(index)
        case .attach: return canCompose && activeBuffer.delivery != .sending
        case .tail: return !showDiff && (!editing || (mainWindow?.firstResponder as? PasteDropTextView)?.caretAtEnd == true)
        case .forward, .backward: return !store.sessions.isEmpty
        default: return false
        }
    }

    func run(_ command: SkidCommand) {
        statusNotice = nil
        switch command {
        case .blank, .child: blankDraft(child: command == .child)
        case .stop: cancelTurn()
        case .close: closeSession()
        case .jump: jumpWaiting()
        case .first, .second, .third, .fourth, .answer:
            if let draft = activeCard { answer(draft, optionIndex: command.option) }
        case .finder:
            commitRename()
            setOverlay(.finder(query: finderQuery ?? "", previewID: previewID))
            focus = .finder
        case .find:
            commitRename()
            setOverlay(.find(query: "", activeIndex: 0))
            focus = .title
        case .next, .previous: moveMatch(command == .next ? 1 : -1)
        case .forward, .backward:
            let ids = listedIDs
            guard !ids.isEmpty else { return }
            let delta = command == .forward ? 1 : -1
            let index = store?.selectedSessionID.flatMap { ids.firstIndex(of: $0) } ?? (delta > 0 ? -1 : 0)
            selectSession(ids[(index + ids.count + delta) % ids.count])
        case .rename: beginRename()
        case .attach: chooseAttachments()
        case .model: openModelPicker()
        case .left, .right: toggleColumn(left: command == .left)
        case .tail: NotificationCenter.default.post(name: .jumpToTail, object: nil)
        }
    }

    // Return true only for events consumed here. Text editing stays with the field editor.
    func handle(_ event: NSEvent) -> Bool {
        let keyDown = event.type == .keyDown
        if keyDown && marked { return false }
        let flags = event.modifierFlags.intersection([.shift, .command, .control, .option])
        let char = keyDown ? event.specialKey.map { Character($0.unicodeScalar) } ?? event.characters(byApplyingModifiers: [])?.first : nil
        if case .armedClose = overlay, !(char == "." && flags == [.command, .shift]) {
            disarmClose()
            if keyDown && event.keyCode == 53 { focusComposer(); return true }
        }
        guard let window = mainWindow, event.window === window, window.attachedSheet == nil,
              RunLoop.current.currentMode != .eventTracking else { return false }
        statusNotice = nil
        guard keyDown else {
            let point = event.locationInWindow
            if finderQuery != nil, point.x >= 272, point.y < window.contentLayoutRect.height - 40 {
                dismissOverlay()
            }
            return false
        }
        guard store != nil else { return false }
        if flags.contains(.command), !flags.contains(.option) {
            var modifiers: EventModifiers = .command
            if flags.contains(.shift) { modifiers.insert(.shift) }
            if flags.contains(.control) { modifiers.insert(.control) }
            if let command = SkidCommand.allCases.first(where: { $0.key.character == char && $0.modifiers == modifiers }) {
                if canRunCommand(command) { run(command); return true }
                if command == .tail && editing {
                    (window.firstResponder as? NSTextView)?.moveToEndOfDocument(nil)
                    return true
                }
                if command == .rename && overlay == .none && selectedSession?.isOpen == false {
                    statusNotice = "ended sessions cannot be renamed"
                }
                return command == .answer
            }
        }
        if event.keyCode == 53 {
            if overlay != .none { dismissOverlay() }
            else if showDiff { exitDiff() }
            else { goBack() }
            return true
        }
        if event.keyCode == 48 && (flags.isEmpty || flags == .shift) {
            let targets = ring
            guard !targets.isEmpty else { return true }
            let step = flags.isEmpty ? 1 : -1
            let current = index(in: targets) ?? (step > 0 ? -1 : 0)
            let next = targets[(current + targets.count + step) % targets.count]
            if next != focus {
                window.makeFirstResponder(nil)
                focus = next
            }
            return true
        }
        if let query = finderQuery, focus == .finder, flags.isEmpty, event.keyCode == 125 || event.keyCode == 126 {
            let ids = listedIDs
            guard !ids.isEmpty else { return true }
            let step = event.keyCode == 125 ? 1 : -1
            let i = previewID.flatMap { ids.firstIndex(of: $0) } ?? (step > 0 ? -1 : ids.count)
            setOverlay(.finder(query: query, previewID: ids[min(ids.count - 1, max(0, i + step))]))
            return true
        }
        guard !editing, flags.intersection([.control, .command]).isEmpty else { return false }
        if case .manifest(let field) = focus, manifestFields.contains(field), manifestKey(event, field) { return true }
        if case .question = focus, questionKey(event) { return true }
        if focus == .title && (event.keyCode == 36 || char == " "), canRunCommand(.rename) { run(.rename); return true }
        guard focus == nil, overlay == .none, canCompose, activeBuffer.delivery != .sending,
              let first = event.characters?.unicodeScalars.first, !CharacterSet.controlCharacters.contains(first),
              !(0xf700...0xf8ff).contains(first.value) else { return false }
        focusComposer()
        if let composer = window.contentView?.composer { window.makeFirstResponder(composer) }
        return false
    }
}

private extension NSView {
    var composer: PasteDropTextView? {
        if let text = self as? PasteDropTextView { return text }
        for child in subviews { if let text = child.composer { return text } }
        return nil
    }
}

private struct StripView: View {
    @Environment(AppModel.self) private var model
    @Environment(\.pageTheme) private var t
    let store: SkidStore
    let layout: PageShellLayout

    private var waiting: String { "\(model.waitingCount) waiting" }
    private var chipWidth: CGFloat {
        func width(_ text: String, _ weight: Int) -> CGFloat {
            (text as NSString).size(withAttributes: [.font: TypeStyle(11, 14, weight).font]).width
        }
        return ceil(width(waiting, 550) + width("⌘J", 400)) + 24
    }

    var body: some View {
        let hover = layout.leftOpen ? t.tint2Side : t.tint
        let rightHover = layout.rightOpen ? t.tint2Side : t.tint
        let chipEnd = model.waitingCount > 0 ? 114 + chipWidth : 102
        let start = max(layout.blockX + 14, layout.leftOpen ? layout.L + 36 : chipEnd + 12)
        let end = layout.W - (layout.rightOpen ? layout.R + 36 : 111)
        let width = max(0, end - start)
        ZStack(alignment: .leading) {
            MouseDownControl(hover: hover, action: { _ in model.toggleColumn(left: true) }) {
                Glyph(.left(layout.leftOpen)).frame(width: 24, height: 24)
            }.offset(x: 78).help("toggle sessions")
            if model.waitingCount > 0 {
                MouseDownControl(ground: t.ink, action: { _ in model.jumpWaiting() }) {
                    HStack(spacing: 8) {
                        Text(verbatim: waiting).type(11, 14, 550).foregroundStyle(t.paper)
                        Text("⌘J").type(11, 14).foregroundStyle(t.paperMid)
                    }.frame(width: chipWidth, height: 24)
                }.offset(x: 114)
            }
            centre(width).frame(width: width, alignment: .leading)
                .padding(.leading, 6).clipped().offset(x: start - 6)
            HStack(spacing: 4) {
                MouseDownControl(ground: model.focus == .manifest(.terminal) ? rightHover : nil, hover: rightHover, action: { _ in
                    if let s = model.selectedSession { model.openTerminal(s) }
                }) { Glyph(.terminal).frame(width: 24, height: 24) }.help("open terminal")
                HStack(spacing: 0) {
                    MouseDownControl(ground: model.focus == .manifest(.editor) ? rightHover : nil, hover: rightHover, action: { _ in
                        if let s = model.selectedSession { model.openEditor(s) }
                    }) { Glyph(.editor).frame(width: 24, height: 24) }.help("open editor")
                    MouseDownControl(hover: rightHover, action: model.editorMenu) {
                        Glyph(.down).frame(width: 10, height: 24, alignment: .leading)
                    }.help("choose editor")
                }
            }.disabled(model.selectedSession?.effectiveDir.isEmpty != false).offset(x: layout.W - 99)
            MouseDownControl(hover: rightHover, action: { _ in model.toggleColumn(left: false) }) {
                Glyph(.right(layout.rightOpen)).frame(width: 24, height: 24)
            }.offset(x: layout.W - 33).help("toggle manifest")
        }.frame(width: layout.W, height: 40, alignment: .leading).lineLimit(1)
    }

    @ViewBuilder private func centre(_ width: CGFloat) -> some View {
        switch model.overlay {
        case .find(let query, let index):
            let count = model.findCount
            HStack(spacing: 12) {
                InlineField(text: Binding(get: { query }, set: { model.setOverlay(.find(query: $0, activeIndex: 0)) }),
                            prompt: "find in session", target: .title, submit: { model.moveMatch(1) })
                Text("\(count == 0 ? 0 : index % count + 1) of \(count)").type(12, 16).fixedSize()
                MouseDownControl(action: { _ in model.dismissOverlay() }) { Text("esc").type(11, 14) }
            }.foregroundStyle(t.mid)
        case .rename(let text, let original):
            InlineField(text: Binding(get: { text }, set: { model.setOverlay(.rename(text: $0, original: original)) }),
                        prompt: "", target: .title, style: TypeStyle(14, 20, 700), submit: model.commitRename)
                .padding(.leading, 6).padding(.trailing, 8).frame(width: min(300, width), height: 24)
                .background(t.tint2, ignoresSafeAreaEdges: []).padding(.leading, -6)
        default:
            if model.showDiff, let file = model.activeDiff.openFile {
                HStack(spacing: 10) {
                    MouseDownControl(ground: t.tint, action: { _ in model.exitDiff() }) {
                        HStack(spacing: 6) {
                            Glyph(.back)
                            Text("transcript").type(13, 18)
                            if model.selectedSession?.unread == true { Rectangle().frame(width: 6, height: 6) }
                        }.padding(.leading, 6).padding(.trailing, 8).frame(height: 24)
                    }.padding(.leading, -6).fixedSize()
                    let path = splitDiffPath(file.path)
                    HStack(spacing: 0) {
                        Text(verbatim: String(path.directory)).type(12.5, 20, mono: true).foregroundStyle(t.mid).truncationMode(.head)
                        Text(verbatim: String(path.filename)).type(12.5, 20, 700, mono: true).layoutPriority(1)
                    }.frame(maxWidth: .infinity, alignment: .leading)
                    if case .loaded(let diff) = file.load { facts(file.path, diff).layoutPriority(1) }
                }
            } else {
                HStack(spacing: 0) {
                    HStack(spacing: 0) { title }.layoutPriority(1)
                    if !layout.rightOpen, let session = model.selectedSession, model.previewID == nil {
                        ViewThatFits(in: .horizontal) {
                            Text(verbatim: summary(session)).type(12, 16).foregroundStyle(t.mid)
                                .truncationMode(.head).frame(minWidth: 140, maxWidth: .infinity, alignment: .trailing)
                                .padding(.leading, 24).allowsHitTesting(false)
                            Color.clear.frame(width: 0)
                        }
                    }
                }
            }
        }
    }

    @ViewBuilder private var title: some View {
        if let s = model.previewID.flatMap({ store.sessions[$0] }) ?? model.selectedSession {
            if let origin = model.returnOrigin, model.previewID == nil {
                let name = switch origin {
                case .session(let id): store.sessions[id]?.displayTitle ?? id
                case .draft: "new session"
                }
                MouseDownControl(ground: t.tint, action: { _ in model.goBack() }) {
                    HStack(spacing: 6) {
                        Glyph(.back)
                        Text(verbatim: name).type(13, 18)
                        Text("esc").type(11, 14).foregroundStyle(t.mid)
                    }.padding(.leading, 6).padding(.trailing, 8).frame(height: 24)
                }.padding(.leading, -6).padding(.trailing, 10)
            } else if let parent = store.sessions[s.parentID] {
                MouseDownControl(ground: t.tint, action: { _ in model.selectSession(parent.sessionID) }) {
                    Text(verbatim: parent.displayTitle).type(13, 18).padding(.horizontal, 6).frame(height: 22)
                }.padding(.leading, -6)
                Text("/").type(13, 18).foregroundStyle(t.mid).padding(.horizontal, 10)
            }
            MouseDownControl(ground: model.focus == .title ? t.tint : nil, action: { _ in model.beginRename() }) {
                Text(verbatim: s.displayTitle).type(14, 20, 700)
            }.disabled(model.previewID != nil)
        } else {
            Text(verbatim: model.draftTitle).type(14, 20).foregroundStyle(t.mid).allowsHitTesting(false)
        }
    }

    private func facts(_ path: RawUTF8, _ diff: ParsedDiff) -> some View {
        HStack(spacing: 4) {
            if case .loaded(let meta) = model.activeDiff.listing, let file = meta.files.first(where: { $0.path == path }) {
                Text("\(file.badge.rawValue) ·")
            }
            if diff.isTruncated { Text("truncated") }
            else {
                Text("+\(diff.additions)").foregroundStyle(t.good)
                Text("−\(diff.deletions)").foregroundStyle(t.bad)
            }
            if case .loaded(let meta) = model.activeDiff.listing, let i = meta.ordinal(of: path) {
                Text("· \(i) of \(meta.files.count)")
            }
        }.type(12, 16).foregroundStyle(t.mid)
    }

    private func summary(_ s: Skid_V1_Session) -> String {
        let dir = s.effectiveDir.split(separator: "/").last.map { "…/" + $0 } ?? ""
        var parts = [s.hostID, dir, [s.model, s.effort].filter { !$0.isEmpty }.joined(separator: " ")]
        if let label = store.latestUsage?.contextLabel { parts.append(label) }
        if store.connection == .connected && model.hostOnline, case .loaded(let meta) = model.activeDiff.listing,
           meta.isGitRepo && !meta.truncated && !meta.hasUntrackedDirs && !meta.files.isEmpty {
            parts.append(meta.files.count == 1 ? "1 file" : "\(meta.files.count) files")
        }
        return parts.filter { !$0.isEmpty }.joined(separator: " · ")
    }
}
