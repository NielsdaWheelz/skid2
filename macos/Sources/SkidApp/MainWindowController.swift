import AppKit
import SkidCore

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

extension AppController {
    var layout: PageShellLayout {
        PageShellLayout(mainWindow.root.bounds.size, leftWanted: leftWanted, rightWanted: rightWanted, narrowPane: narrowPane,
                        draftManifestForced: draftManifestForced, isFinderOpen: finderQuery != nil)
    }

    func toggleColumn(left: Bool) {
        let before = layout, next = left ? !before.leftOpen : !before.rightOpen
        if finderQuery != nil { dismissOverlay() }
        if !left || before.W < 1092 { draftManifestForced = false }
        if before.W < 1092 { narrowPane = next ? (left ? .left : .right) : .none }
        else if left { leftWanted = next }
        else { rightWanted = next }
        render()
    }

    func openModelPicker() {
        let before = layout
        if finderQuery != nil { dismissOverlay() }
        if !before.rightOpen {
            if before.W >= 1092 { rightWanted = true }
            else { draftManifestForced = false; narrowPane = .right }
        }
        menu(.model)
    }

    func dismissOverlay() {
        setOverlay(.none)
        focusComposer()
        render()
    }

    func commitFinder() {
        let target = highlightedID ?? listedIDs.first
        dismissOverlay()
        if let target, target != store?.selectedSessionID { selectSession(target) }
    }

    func moveMatch(_ delta: Int) {
        guard case .find(let query, let index) = overlay else { return }
        let activeScroll = showDiff ? mainWindow.diff.scroll : mainWindow.transcript.activeSurface.scroll
        guard !activeScroll.isNativeMotionActive else { return }
        let n = findCount
        guard n > 0 else { return }
        let next = index.map { ($0 + n + delta) % n } ?? (delta > 0 ? 0 : n - 1)
        setOverlay(.find(query: query, activeIndex: next))
        if showDiff { mainWindow.diff.render(self, revealActive: true) }
        else { mainWindow.transcript.reconcileFind() }
        mainWindow.strip.render(self, layout)
    }
}

private extension NSEvent {
    var keys: ModifierFlags { modifierFlags.intersection([.shift, .command, .control, .option]) }
    var closes: Bool { type == .keyDown && keys == [.command, .shift] && characters(byApplyingModifiers: []) == "." }
}

final class MainWindowController: NSWindow {
    unowned let controller: AppController
    let root = WindowContent(), strip = TitleStripView(), connect = ConnectView()
    let ledgerOverlay: UsageLedgerView
    let sessions: SessionListViewController, manifest: ManifestViewController
    let column: DropColumn, dock: ComposerDockViewController, transcript: TranscriptViewController
    let diff: DiffViewController

    init(_ controller: AppController) {
        self.controller = controller
        sessions = SessionListViewController(controller)
        ledgerOverlay = UsageLedgerView(sessions.footer)
        manifest = ManifestViewController(controller)
        transcript = TranscriptViewController(controller)
        dock = ComposerDockViewController(controller)
        column = DropColumn(controller)
        diff = DiffViewController(controller)
        super.init(contentRect: .init(x: 0, y: 0, width: 1240, height: 780),
                   styleMask: [.titled, .closable, .miniaturizable, .resizable, .fullSizeContentView], backing: .buffered, defer: false)
        isReleasedWhenClosed = false
        title = "Skid"
        titlebarAppearsTransparent = true
        titleVisibility = .hidden
        titlebarSeparatorStyle = .none
        contentMinSize = .init(width: 640, height: 480)
        contentView = root
        root.subviews = [sessions.view, column, manifest.view, ledgerOverlay, connect, strip]
        column.subviews = [transcript.view, diff.view, dock.view]
        center()
        delegate = controller
    }

    var windowRenderable: Bool { !isMiniaturized && (isVisible || controller.isMainWindowKey) }
    var showSidebar: Bool { !sessions.view.isHidden }
    var marked: Bool { (firstResponder as? NSTextInputClient)?.hasMarkedText() == true }
    var editing: Bool { (firstResponder as? NSText)?.isEditable == true }
    override func performKeyEquivalent(with event: NSEvent) -> Bool {
        if !marked && attachedSheet == nil && RunLoop.current.currentMode != .eventTracking {
            if !event.closes { controller.disarmClose() }
            controller.statusNotice = nil
            let key = event.characters(byApplyingModifiers: [])
            if event.keys == .command {
                if key == "\r" && !controller.canRunCommand(.answer) { return true }
                if key == "." && !controller.canRunCommand(.stop) { return true }
                if event.keyCode == 125 && editing && !controller.canRunCommand(.tail) {
                    (firstResponder as? NSTextView)?.moveToEndOfDocument(nil)
                    return true
                }
            } else if event.keys == [.command, .shift], key == "r", controller.overlay == .none,
                      controller.selectedSession?.isOpen == false {
                controller.statusNotice = .error("ended sessions cannot be renamed")
                return true
            }
        }
        return super.performKeyEquivalent(with: event)
    }

    override func sendEvent(_ event: NSEvent) {
        if event.type == .flagsChanged, var hover = sessions.footer.hover {
            hover.optionHeld = event.modifierFlags.contains(.option)
            sessions.footer.track(hover)
        }
        let down = event.type == .keyDown
        if !(down && marked), down || [.leftMouseDown, .rightMouseDown, .otherMouseDown].contains(event.type) {
            if case .armedClose = controller.overlay, !event.closes {
                controller.disarmClose()
                if down && event.keyCode == 53 { controller.focusComposer(); return }
            }
            if attachedSheet == nil && RunLoop.current.currentMode != .eventTracking {
                controller.statusNotice = nil
                if down {
                    if controller.store != nil && controller.key(event) { return }
                } else if controller.finderQuery != nil && event.locationInWindow.x >= 272 &&
                          event.locationInWindow.y < contentLayoutRect.height - 40 {
                    controller.dismissOverlay()
                    return
                } else if event.type == .leftMouseDown, !transcript.activeSurface.scroll.isHidden,
                          root.hitTest(event.locationInWindow) === transcript.activeSurface.textView,
                          transcript.quietClick(at: event.locationInWindow) { return }
            }
        }
        super.sendEvent(event)
        if event.type == .scrollWheel,
           event.momentumPhase.contains(.ended) || event.momentumPhase.contains(.cancelled) {
            for scroll in [transcript.root.scroll, transcript.aux?.scroll, diff.scroll].compactMap({ $0 })
            where !scroll.isHiddenOrHasHiddenAncestor {
                scroll.endMomentum()
            }
        }
        if event.type == .leftMouseDown,
           let field = controller.fields.first(where: { $0.value.currentEditor() != nil }),
           controller.focus != field.key {
            controller.focus = field.key
            controller.render()
        }
    }

    func render(nav: SurfaceNav? = nil) {
        let c = controller, l = c.layout, h = l.H - 40
        root.paint(root.t.paper)
        c.fields.removeAll()
        strip.frame = NSRect(x: 0, y: 0, width: l.W, height: 40)
        connect.isHidden = c.store != nil
        column.isHidden = c.store == nil
        sessions.view.isHidden = c.store == nil || !l.leftOpen
        if !showSidebar { sessions.hideFooter() }
        let unfold = manifest.view.isHidden && l.rightOpen
        manifest.view.isHidden = c.store == nil || !l.rightOpen
        if let store = c.store {
            if unfold { c.invalidateDiff() }
            if l.leftOpen { root.put(sessions.view, 0, 40, 272, h); sessions.render(store) }
            if l.rightOpen { root.put(manifest.view, l.W - 272, 40, 272, h); manifest.render(store) }
            root.put(column, l.L, 40, l.freeW, h)
            renderColumn(store, l, nav: nav)
        } else {
            connect.frame = root.bounds
            connect.render(c, l)
        }
        strip.render(c, l)
        if let focus = c.focus {
            if let field = c.fields[focus] {
                if field.currentEditor() == nil { makeFirstResponder(field) }
            } else if focus == .composer {
                if firstResponder !== dock.editor { makeFirstResponder(dock.editor) }
            } else if editing { makeFirstResponder(nil) }
        }
    }

    func renderColumn(_ store: SkidStore, _ l: PageShellLayout, nav: SurfaceNav? = nil) {
        let c = controller, h = column.bounds.height
        if c.inspectedScope != nil { column.unregisterDraggedTypes() }
        else if dock.view.isHidden { column.registerForDraggedTypes([.fileURL]) }
        dock.view.isHidden = c.inspectedScope != nil
        let dockH = dock.view.isHidden ? 0 : dock.render(store, l)
        column.put(dock.view, l.blockX - l.L, h - dockH, l.blockW, dockH)
        column.put(transcript.view, 0, 0, l.freeW, h - dockH)
        transcript.reconcile(l, nav: nav)
        diff.view.isHidden = !c.showDiff
        if c.showDiff {
            column.put(diff.view, l.blockX - l.L, 0, l.blockW, h - dockH)
            diff.render(c, revealActive: nav == .find)
        } else {
            diff.scroll.isHidden = true
        }
    }
}

final class WindowContent: Panel {
    override func viewDidChangeBackingProperties() {
        super.viewDidChangeBackingProperties()
        (window?.delegate as? AppController)?.render()
    }
    override func viewDidChangeEffectiveAppearance() { (window?.delegate as? AppController)?.render() }
    override func setFrameSize(_ size: NSSize) {
        let old = bounds.width
        super.setFrameSize(size)
        guard let app = window?.delegate as? AppController else { return }
        if (old < 1092 && size.width >= 1092) || (old >= 820 && size.width < 820) { app.narrowPane = .auto }
        app.render()
    }
}

extension AppController: NSTextFieldDelegate {
    var canCompose: Bool { inspectedScope == nil && store != nil && (selectedSession?.canCompose ?? true) }
    func focusComposer() {
        focus = canCompose ? .composer : nil
        mainWindow.makeFirstResponder(canCompose ? mainWindow.dock.editor : nil)
    }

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
        case .none where !showDiff && inspectedScope == nil && selectedSession != nil: targets.append(.title)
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
        if store == nil { focus = .hub; return }
        guard focus != nil && index(in: ring) == nil else { return }
        if finderQuery != nil { focus = .finder } else { focusComposer() }
    }

    func key(_ event: NSEvent) -> Bool {
        let flags = event.keys
        if event.keyCode == 53 {
            if overlay != .none { dismissOverlay() }
            else if showDiff { exitDiff() }
            else if inspectedScope != nil { exitScope() }
            else { goBack() }
            return true
        }
        if event.keyCode == 48 && (flags.isEmpty || flags == .shift) {
            let targets = ring
            guard !targets.isEmpty else { return true }
            let step = flags.isEmpty ? 1 : -1, current = index(in: targets) ?? (step > 0 ? -1 : 0)
            let next = targets[(current + targets.count + step) % targets.count]
            if next != focus {
                mainWindow.makeFirstResponder(nil)
                focus = next
                render()
                if case .manifest(let field) = next { mainWindow.manifest.reveal(field) }
            }
            return true
        }
        if let query = finderQuery, focus == .finder, flags.isEmpty, event.keyCode == 125 || event.keyCode == 126 {
            let ids = listedIDs
            guard !ids.isEmpty else { return true }
            let step = event.keyCode == 125 ? 1 : -1
            let i = highlightedID.flatMap { ids.firstIndex(of: $0) } ?? (step > 0 ? -1 : ids.count)
            let id = ids[min(ids.count - 1, max(0, i + step))]
            setOverlay(.finder(query: query, highlightedID: id))
            mainWindow.sessions.reveal(id)
            return true
        }
        guard !mainWindow.editing, flags.intersection([.control, .command]).isEmpty else { return false }
        if flags.isEmpty && !showDiff && (overlay == .none || isFindOpen) && (event.keyCode == 115 || event.keyCode == 119) {
            mainWindow.transcript.navigateEdge(end: event.keyCode == 119)
            return true
        }
        if case .manifest(let field) = focus, manifestFields.contains(field), manifestKey(event, field) { return true }
        if case .question = focus, questionKey(event) { return true }
        if focus == .title && (event.keyCode == 36 || event.keyCode == 49), canRunCommand(.rename) { run(.rename); return true }
        guard focus == nil, overlay == .none, canCompose, activeBuffer.delivery != .sending,
              let first = event.characters?.unicodeScalars.first, first != " ", !CharacterSet.controlCharacters.contains(first),
              !(0xf700...0xf8ff).contains(first.value) else { return false }
        focusComposer()
        return false
    }

    func bind(_ field: NSTextField, _ target: FocusTarget, _ value: String, prompt: String = "", style: TypeStyle = TypeStyle(14, 20)) {
        fields[target] = field
        field.delegate = self
        field.isBordered = false
        field.drawsBackground = false
        field.focusRingType = .none
        field.usesSingleLineMode = true
        field.font = style.font
        field.textColor = field.t.ink
        field.placeholderAttributedString = NSAttributedString(string: prompt, attributes: [.font: style.font, .foregroundColor: field.t.mid])
        if (field.currentEditor() as? NSTextView)?.hasMarkedText() != true && !field.stringValue.utf8.elementsEqual(value.utf8) {
            field.stringValue = value
        }
    }
    func controlTextDidEndEditing(_ obj: Notification) {
        guard let target = fields.first(where: { $0.value === obj.object as? NSTextField })?.key else { return }
        if focus == target { focus = nil }
        if target == .title { commitRename() }
    }
    func controlTextDidChange(_ obj: Notification) {
        guard let field = obj.object as? NSTextField else { return }
        let value = field.stringValue
        switch fields.first(where: { $0.value === field })?.key {
        case .hub: hubURL = value
        case .finder: setOverlay(.finder(query: value, highlightedID: highlightedID))
        case .title:
            if case .rename(_, let original) = overlay { setOverlay(.rename(text: value, original: original)) }
            else {
                let activeScroll = showDiff ? mainWindow.diff.scroll : mainWindow.transcript.activeSurface.scroll
                if activeScroll.isNativeMotionActive {
                    setOverlay(.find(query: value, activeIndex: nil))
                    mainWindow.strip.render(self, layout)
                } else {
                    setOverlay(.find(query: value, activeIndex: 0))
                    render(nav: .find)
                }
                return
            }
        case .manifest(.dir): newDraft.manifest.cwd = value
        case .question(let i, _): editAnswer(i, value)
        default: return
        }
        render()
    }
    func control(_ control: NSControl, textView: NSTextView, doCommandBy selector: Selector) -> Bool {
        guard !textView.hasMarkedText() else { return false }
        let target = fields.first { $0.value === control }?.key
        if selector == #selector(NSResponder.moveDown(_:)), target == .manifest(.dir) { menu(.dir); return true }
        guard selector == #selector(NSResponder.insertNewline(_:)) else { return false }
        switch target {
        case .hub: if let url = httpURL(hubURL) { connect(url) }
        case .finder: commitFinder()
        case .title: if isFindOpen { moveMatch(1) } else { commitRename() }
        case .manifest(.dir): focusComposer()
        default: break
        }
        return true
    }
}

final class ConnectView: Panel {
    private let url = NSTextField()
    func render(_ c: AppController, _ l: PageShellLayout) {
        subviews = subviews.filter { $0 === url }
        let x = min(308, (l.W - 360) / 2), y = min(236, max(72, (l.H - 184) / 2))
        let logo = label("skid", x - 5, y, 360, 96, 96, 300)
        logo.attributedStringValue = NSAttributedString(string: "skid", attributes: [.font: TypeStyle(96, 96, 300).font, .kern: -3.84, .foregroundColor: t.ink])
        put(url, x, y + 130, 330, 22)
        c.bind(url, .hub, c.hubURL, prompt: "hub url")
        let address = httpURL(c.hubURL)
        button("", x + 336, y + 129, 24, 24, glyph: .send, enabled: address != nil) { _ in if let address { c.connect(address) } }
        box(x, y + 158, 360, t.bw, t.ink)
        label("skid talks to one hub over tailscale.", x, y + 168, 360, 16, 12, 400, t.mid)
        let reason = !c.hubURL.isEmpty && address == nil ? "enter a full http or https hub url." : c.statusNotice?.text
        if let reason { label(reason, x, y + 184, 360, 16, 12, 400, t.bad).toolTip = reason }
    }
}

final class TitleStripView: Panel {
    private let field = NSTextField()
    override func mouseDown(with event: NSEvent) { window?.performDrag(with: event) }
    func render(_ c: AppController, _ l: PageShellLayout) {
        subviews = subviews.filter { $0 === field }
        switch c.overlay { case .find, .rename: field.isHidden = false; default: field.isHidden = true }
        guard let store = c.store else { return }
        if l.leftOpen { box(0, 0, 272, 40, t.tint); box(272 - t.bw, 0, t.bw, 40, t.ink) }
        if l.rightOpen { box(l.W - 272, 0, 272, 40, t.tint); box(l.W - 272, 0, t.bw, 40, t.ink) }
        box(0, 40 - t.bw, l.W, t.bw, t.ink)
        button("", 78, 8, 24, 24, glyph: .left(l.leftOpen), help: "toggle sessions") { _ in c.toggleColumn(left: true) }
        // I5, I6: keep the field and scoped notice visible before allocating the waiting shortcut.
        let end = l.W - (l.rightOpen ? 308 : 111), n = c.findCount
        let countW = min(100, max(44, CGFloat(String(n).count * 14 + 28)))
        var right = end - (c.isFindOpen ? 32 : 0)
        let available = right - 60 - (c.isFindOpen ? countW + 8 : 0)
        var x = max(l.blockX + 14, 114)
        if c.waitingCount > 0 {
            let text = "\(c.waitingCount) waiting   ⌘J"
            let width = ceil(text.size(withAttributes: [.font: TypeStyle(11, 14, 550).font]).width) + 16
            if 126 + width <= available - (c.inspectedScope == nil ? 0 : 76) {
                button(text, 114, 8, width, 24, size: 11, weight: 550, color: t.paper, fill: t.ink) { _ in c.jumpWaiting() }
                x = max(x, 126 + width)
            }
        }
        let s = c.selectedSession, enabled = s?.effectiveDir.isEmpty == false
        let hover = l.rightOpen ? t.tint2Side : t.tint
        button("", l.W - 99, 8, 24, 24, fill: c.focus == .manifest(.terminal) ? hover : nil, glyph: .terminal,
               enabled: enabled, help: "open terminal") { _ in if let s { c.openTerminal(s) } }
        button("", l.W - 71, 8, 24, 24, fill: c.focus == .manifest(.editor) ? hover : nil, glyph: .editor,
               enabled: enabled, help: "open editor") { _ in if let s { c.openEditor(s) } }
        button("", l.W - 47, 8, 10, 24, glyph: .down, enabled: enabled, help: "choose editor", action: c.editorMenu)
        button("", l.W - 33, 8, 24, 24, glyph: .right(l.rightOpen), help: "toggle manifest") { _ in c.toggleColumn(left: false) }
        let width = end - x
        if c.inspectedScope != nil, let notice = c.statusNotice {
            let w = min(available - x, ceil(notice.text.size(withAttributes: TypeStyle(12, 16).attributes).width) + 6)
            let color = if case .error = notice { t.bad } else { t.mid }
            label(notice.text, right - w, 8, w, 24, 12, 400, color, align: .right).toolTip = notice.text
            right -= w + 4
        }
        switch c.overlay {
        case .find(let q, let index):
            put(field, x, 10, right - x - countW - 4, 20)
            c.bind(field, .title, q, prompt: "find in session")
            let active = index
            label("\(n > 0 ? active.map { $0 % n + 1 } ?? 0 : 0) of \(n)", right - countW, 8, countW, 24, 12, 400, t.mid, align: .right)
            button("esc", end - 26, 8, 26, 24, size: 11, color: t.mid) { _ in c.dismissOverlay() }
        case .rename(let value, _):
            put(field, x - 6, 10, min(300, width), 20)
            c.bind(field, .title, value, style: TypeStyle(14, 20, 700))
            field.drawsBackground = true
            field.backgroundColor = t.tint2
        default:
            if let file = c.activeDiff.openFile {
                let back = button("    transcript", x - 6, 8, 102, 24, fill: t.tint) { _ in c.exitDiff() }
                back.icon(.back, 6, 6)
                if s?.hasUnackedAttention == true { back.box(90, 9, 6, 6, t.ink) }
                let facts = NSMutableAttributedString()
                func fact(_ value: String, _ color: NSColor) {
                    facts.append(NSAttributedString(string: value, attributes: [.foregroundColor: color, .font: TypeStyle(12, 16).font]))
                }
                if case .loaded(let patch) = file.load, case .loaded(let listing) = c.activeDiff.listing {
                    if let file = listing.files.first(where: { $0.path == file.path }) { fact(file.badge.rawValue + " · ", t.mid) }
                    if patch.isTruncated { fact("truncated", t.mid) }
                    else { fact("+\(patch.additions) ", t.good); fact("−\(patch.deletions)", t.bad) }
                    if let i = listing.ordinal(of: file.path) { fact(" · \(i) of \(listing.files.count)", t.mid) }
                }
                let w = ceil(facts.size().width) + 4
                label("", end - w, 8, w, 24, 12).attributedStringValue = facts
                let path = label(file.path.raw, x + 106, 8, width - 112 - w, 24, 12.5, 400, t.mid, mono: true)
                path.lineBreakMode = .byTruncatingHead
                let text = NSMutableAttributedString(attributedString: path.attributedStringValue)
                let start = splitDiffPath(file.path).directory.utf16.count
                text.addAttributes([.font: TypeStyle(12.5, 20, 700, mono: true).font, .foregroundColor: t.ink], range: NSRange(location: start, length: text.length - start))
                path.attributedStringValue = text
                return
            }
            guard let s else {
                label(c.draftTitle, x, 8, width, 24, 14, 400, t.mid)
                return
            }
            func crumb(_ name: String, back: Bool = false, _ action: @escaping (NSView) -> Void) {
                let w = min(width / 2, ceil(name.size(withAttributes: [.font: TypeStyle(13, 18).font]).width) + 14)
                let b = button(name, x - 6, 8, w, 24, fill: t.tint, action: action)
                if back { b.icon(.back, 6, 6) }
                x += w + 10
            }
            if let scope = c.inspectedScope {
                let card = store.feed.scopeCard(id: scope.raw)
                let active = s.activeScopes.first { RawUTF8($0.scopeID) == scope }
                let label = [active?.label, card?.label].compactMap { $0 }.first { !$0.isEmpty } ?? scope.raw
                let model = [active?.model, card?.model].compactMap { $0 }.first { !$0.isEmpty } ?? ""
                let title = "← \(s.displayTitle) · native \(providerName(s.provider)) · \(scopeTitle(label, model))"
                button(title, x, 8, right - x, 24, size: 12, fill: t.tint, help: title) { _ in c.exitScope() }
                return
            }
            if let origin = c.returnOrigin {
                let name = switch origin { case .session(let id): store.sessions[id]?.displayTitle ?? id; case .draft: "new session" }
                crumb("      \(name)  esc", back: true) { _ in c.goBack() }
            } else if let parent = store.sessions[s.parentID] {
                crumb(parent.displayTitle) { _ in c.selectSession(parent.sessionID) }
                label("/", x - 8, 8, 12, 24, 13, 400, t.mid)
                x += 10
            }
            let w = min(end - x, ceil(s.displayTitle.size(withAttributes: [.font: TypeStyle(14, 20, 700).font]).width) + 4)
            button(s.displayTitle, x, 8, w, 24, size: 14, weight: 700, fill: c.focus == .title ? t.tint : nil) { _ in c.beginRename() }
            if !l.rightOpen && end - x - w >= 164 {
                let dir = s.effectiveDir.split(separator: "/").last.map { "…/" + $0 } ?? ""
                var parts = [s.hostID, dir, [s.model, s.effort].filter { !$0.isEmpty }.joined(separator: " "), s.contextLabel ?? ""]
                if store.connection == .connected && c.hostOnline, case .loaded(let meta) = c.activeDiff.listing,
                   meta.isGitRepo && !meta.truncated && !meta.hasUntrackedDirs && !meta.files.isEmpty {
                    parts.append(meta.files.count == 1 ? "1 file" : "\(meta.files.count) files")
                }
                let text = parts.filter { !$0.isEmpty }.joined(separator: " · ")
                label(text, x + w + 24, 8, end - x - w - 24, 24, 12, 400, t.mid, align: .right).lineBreakMode = .byTruncatingHead
            }
        }
    }
}
