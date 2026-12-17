import AppKit
import SkidCore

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

enum SkidCommand: Int {
    case blank, child, stop, close, jump, first, second, third, fourth, answer, finder, find, next, previous
    case forward, backward, rename, attach, model, left, right, tail, copyTurn, quoteSelection
    var option: Int? { switch self { case .first: 0; case .second: 1; case .third: 2; case .fourth: 3; default: nil } }
}

@MainActor final class MainMenu: NSMenu {
    init(_ controller: AppController) {
        super.init(title: "")
        func submenu(_ title: String, in parent: NSMenu) -> NSMenu {
            let menu = NSMenu(title: title)
            parent.addItem(withTitle: title, action: nil, keyEquivalent: "").submenu = menu
            return menu
        }
        let app = submenu("Skid", in: self)
        app.addItem(withTitle: "About Skid", action: #selector(NSApplication.orderFrontStandardAboutPanel(_:)), keyEquivalent: "")
        app.addItem(withTitle: "Disconnect Hub", action: #selector(AppController.disconnectHub), keyEquivalent: "").target = controller
        app.addItem(.separator())
        app.addItem(withTitle: "Hide Skid", action: #selector(NSApplication.hide(_:)), keyEquivalent: "h")
        app.addItem(withTitle: "Quit Skid", action: #selector(NSApplication.terminate(_:)), keyEquivalent: "q")
        let edit = submenu("Edit", in: self)
        for (name, key) in [("Undo","z"), ("Redo","Z"), ("Cut","x"), ("Copy","c"), ("Paste","v"), ("Select All","a")] {
            let action = name == "Select All" ? "selectAll:" : name.lowercased() + ":"
            let item = edit.addItem(withTitle: name, action: Selector(action), keyEquivalent: key)
            if name == "Redo" { item.keyEquivalentModifierMask = [.command, .shift] }
        }
        let view = submenu("View", in: self), session = submenu("Session", in: self)
        // AppKit compares the produced character, including shifted punctuation.
        func add(_ command: SkidCommand, _ title: String, _ key: String, _ modifier: NSEvent.ModifierFlags = []) {
            let menu = command == .copyTurn || command == .quoteSelection ? edit : modifier == .control ? view : session
            let item = menu.addItem(withTitle: title, action: #selector(AppController.performCommand), keyEquivalent: key)
            item.target = controller
            item.tag = command.rawValue
            item.keyEquivalentModifierMask = modifier.union(.command)
        }
        add(.copyTurn, "Copy Turn", "C", .shift)
        add(.quoteSelection, "Quote Selection", "'")
        add(.left, "Toggle Sessions", "s", .control)
        add(.right, "Toggle Manifest", "i", .control)
        add(.blank, "New Session", "n")
        add(.child, "New Child Session", "N", .shift)
        add(.stop, "Stop Turn", ".")
        add(.close, "Close Session", ">", .shift)
        session.addItem(.separator())
        add(.jump, "Next Ask", "j")
        for (i, option) in [SkidCommand.first, .second, .third, .fourth].enumerated() {
            add(option, "Answer Option \(i + 1)", String(i + 1))
        }
        add(.answer, "Submit Answer / Approve Plan", "\r")
        session.addItem(.separator())
        add(.finder, "Find Session", "k")
        add(.find, "Find in Session", "f")
        add(.next, "Find Next", "g")
        add(.previous, "Find Previous", "G", .shift)
        add(.forward, "Next Session", "}", .shift)
        add(.backward, "Previous Session", "{", .shift)
        session.addItem(.separator())
        add(.rename, "Rename Session", "R", .shift)
        add(.attach, "Attach Files…", "A", .shift)
        add(.model, "Choose Model", "M", .shift)
        add(.tail, "Return to Tail", "\u{f701}")
        let theme = submenu("Theme", in: view)
        for choice in [ThemeChoice.system, .light, .dark] {
            theme.addItem(withTitle: choice.rawValue.capitalized, action: #selector(AppController.setTheme), keyEquivalent: "").target = controller
        }
        let window = submenu("Window", in: self)
        window.addItem(withTitle: "Close", action: #selector(NSWindow.performClose(_:)), keyEquivalent: "w")
        window.addItem(withTitle: "Minimize", action: #selector(NSWindow.performMiniaturize(_:)), keyEquivalent: "m")
        NSApp.windowsMenu = window
    }
    required init(coder: NSCoder) { fatalError() }
}

extension AppController: NSMenuItemValidation {
    private var theme: ThemeChoice { ThemeChoice(rawValue: UserDefaults.standard.string(forKey: "themeChoice") ?? "") ?? .system }
    @objc func setTheme(_ item: NSMenuItem?) {
        if let item { UserDefaults.standard.set(item.title.lowercased(), forKey: "themeChoice") }
        NSApp.appearance = theme == .system ? nil : NSAppearance(named: theme == .dark ? .darkAqua : .aqua)
    }
    @objc func disconnectHub(_ item: NSMenuItem) { disconnect() }
    @objc func performCommand(_ item: NSMenuItem) { if let command = SkidCommand(rawValue: item.tag) { run(command) } }
    func validateMenuItem(_ item: NSMenuItem) -> Bool {
        switch item.action {
        case #selector(setTheme): item.state = item.title.lowercased() == theme.rawValue ? .on : .off; return true
        case #selector(disconnectHub): return store != nil
        default: return SkidCommand(rawValue: item.tag).map(canRunCommand) == true
        }
    }
    func canRunCommand(_ command: SkidCommand) -> Bool {
        guard isMainWindowKey, !mainWindow.marked, mainWindow.attachedSheet == nil, let store else { return false }
        switch command {
        case .left, .right, .finder, .blank: return true
        case .find:
            if case .rename = overlay { return true }
            return overlay == .none && selectedSession != nil
        case .model: return canEditSettings && (overlay == .none || finderQuery != nil)
        case .copyTurn: return (overlay == .none || isFindOpen) && !showDiff && mainWindow.transcript.copyableTurn != nil
        case .quoteSelection:
            return (overlay == .none || isFindOpen) && !showDiff && canCompose && activeBuffer.delivery != .sending &&
                !mainWindow.transcript.selectedPlainText().isEmpty
        case .next, .previous: return isFindOpen && findCount > 0
        case .close:
            if case .armedClose = overlay { return true }
            return inspectedScope == nil && overlay == .none && store.connection == .connected && selectedSession?.isOpen == true
        default: break
        }
        guard overlay == .none else { return false }
        switch command {
        case .child: return selectedSession?.isOpen == true && newDraft.buffer.delivery != .sending
        case .stop: return inspectedScope == nil && cancellableTurn != nil
        case .rename: return inspectedScope == nil && !showDiff && selectedSession?.isOpen == true
        case .jump: return waitingCount > 0
        case .answer: return activeCard.map(canSubmitAnswer) == true
        case .first, .second, .third, .fourth:
            guard let draft = activeCard, let index = command.option, case .permission(let p) = draft.interaction.kind else { return false }
            return answerableCard(draft) && p.options.indices.contains(index)
        case .attach: return canCompose && activeBuffer.delivery != .sending
        case .tail: return !showDiff && (!mainWindow.editing || (mainWindow.firstResponder as? PasteDropTextView)?.caretAtEnd == true)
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
            setOverlay(.finder(query: finderQuery ?? "", highlightedID: highlightedID))
            focus = .finder
            render()
        case .find:
            commitRename()
            setOverlay(.find(query: "", activeIndex: 0))
            focus = .title
            render()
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
        case .copyTurn:
            if let turn = mainWindow.transcript.copyableTurn {
                NSPasteboard.general.writePlain(turn.saidMarkdown)
                statusNotice = .info("copied turn")
            }
        case .quoteSelection:
            let text = formatQuoteInReply(mainWindow.transcript.selectedPlainText(), existingDraft: activeBuffer.text)
            activeBuffer.edit(text: activeBuffer.text + text)
            if let id = store?.selectedSessionID { sessionDrafts[id]?.recallCursor = nil }
            if isFindOpen { setOverlay(.none) }
            focusComposer()
            render()
        case .tail: mainWindow.transcript.jumpToTail()
        }
    }
}

@main enum SkidAppEntry {
    @MainActor static func main() {
        let app = NSApplication.shared, controller = AppController()
        app.setActivationPolicy(.regular)
        app.delegate = controller
        controller.setTheme(nil)
        app.mainMenu = MainMenu(controller)
        withExtendedLifetime(controller) { app.run() }
    }
}
