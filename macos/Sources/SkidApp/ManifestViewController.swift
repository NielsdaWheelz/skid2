import AppKit
import SkidCore

extension Skid_V1_Session {
    var contextLabel: String? {
        guard contextSize > 0 else { return nil }
        let style = IntegerFormatStyle<Int64>.number.notation(.compactName)
        return "\(contextUsed.formatted(style)) / \(contextSize.formatted(style))".replacingOccurrences(of: "K", with: "k")
    }
}

extension AppController {
    fileprivate var chosenModel: String { staged?.model ?? draftModel?.id ?? "" }
    fileprivate var level: String { staged?.effort ?? draftEffort }
    var levels: [String] { activeProfile?.model(chosenModel)?.efforts ?? [] }

    func pickModel(_ m: Skid_V1_ModelInfo) {
        if let id = store?.selectedSessionID {
            var draft = sessionDrafts[id] ?? SessionComposer()
            draft.stagedModel = m.id
            if draft.stagedEffort != "" {
                let picked = m.preferredEffort(keeping: draft.stagedEffort ?? selectedSession?.effort ?? "")
                draft.stagedEffort = picked.isEmpty ? nil : picked
            }
            sessionDrafts[id] = draft
        } else {
            newDraft.manifest.model = m.id
            newDraft.manifest.effort = m.preferredEffort(keeping: newDraft.manifest.effort)
        }
    }

    func pickEffort(_ effort: String) {
        focus = .manifest(.effort)
        if let id = store?.selectedSessionID {
            sessionDrafts[id, default: .init()].stagedEffort = effort
        } else { newDraft.manifest.effort = effort }
    }

    func manifestKey(_ event: NSEvent, _ field: ManifestField) -> Bool {
        switch event.keyCode {
        case 49:
            switch field {
            case .worktree: newDraft.manifest.createWorktree.toggle()
            case .parent: newDraft.manifest.parentID = ""; focusComposer()
            case .terminal, .editor:
                guard let session = selectedSession else { return false }
                if field == .terminal { openTerminal(session) } else { openEditor(session) }
            default: menu(field); return true
            }
        case 123, 124:
            guard field == .effort else { return false }
            let steps = levels
            let index = steps.firstIndex { $0.utf8.elementsEqual(level.utf8) }
            let next = (index ?? -1) + (event.keyCode == 123 ? -1 : 1)
            if steps.indices.contains(next) { pickEffort(steps[next]) }
        default: return false
        }
        render()
        return true
    }

    func menu(_ field: ManifestField) {
        guard let store, canEditSettings else { return }
        focus = .manifest(field)
        render()
        guard let view = mainWindow.manifest.reveal(field) else { return }
        let menu = manifestMenu(field, store)
        if menu.items.isEmpty {
            statusNotice = .error("no \(field == .dir ? "recent directories" : "\(field)s")")
            return
        }
        menu.minimumWidth = view.bounds.width
        menu.popUp(positioning: nil, at: NSPoint(x: 0, y: view.bounds.maxY), in: view)
    }

    func manifestMenu(_ field: ManifestField, _ store: SkidStore) -> NSMenu {
        let menu = NSMenu()
        menu.autoenablesItems = false
        let draft = newDraft.manifest, id = store.selectedSessionID, model = chosenModel
        @discardableResult func choice(_ title: String, _ value: String, _ current: String, enabled: Bool = true, action: @escaping () -> Void) -> NSMenuItem {
            let item = MenuItem(title, checked: value.utf8.elementsEqual(current.utf8)) { [self] in
                guard self.store === store, store.selectedSessionID == id, canEditSettings else { return }
                action()
                render()
            }
            item.isEnabled = enabled
            menu.addItem(item)
            return item
        }
        switch field {
        case .host:
            for host in store.sortedHosts {
                let note = host.online ? (isLocal(host.hostID) ? " · this mac" : "") : " · offline"
                choice(host.hostID + note, host.hostID, draft.hostID, enabled: host.online) { [self] in
                    if host.hostID.utf8.elementsEqual(draft.hostID.utf8) { return }
                    let available = host.profiles.filter { $0.unavailableReason.isEmpty }
                    let profile = available.first { $0.key.utf8.elementsEqual(draft.profileKey.utf8) } ?? available.first
                    newDraft.manifest.hostID = host.hostID
                    newDraft.manifest.cwd = ""
                    newDraft.manifest.profileKey = profile?.key ?? ""
                    newDraft.manifest.model = ""
                    newDraft.manifest.effort = ""
                }
            }
        case .profile:
            let profiles = (activeHost?.profiles ?? []).map { p in
                (profile: p, label: canonicalLabel(for: p.key, provider: p.provider, accounts: store.accounts, fallback: p.displayLabel))
            }.sorted { a, b in
                compareUsageAccount(a.profile.provider, a.label, RawUTF8(a.profile.key), b.profile.provider, b.label, RawUTF8(b.profile.key))
            }
            for (p, label) in profiles {
                let title = p.unavailableReason.isEmpty ? label : label + " · " + p.unavailableReason
                let item = choice(title, p.key, draft.profileKey, enabled: p.unavailableReason.isEmpty) { [self] in
                    if p.key.utf8.elementsEqual(draft.profileKey.utf8) { return }
                    newDraft.manifest.profileKey = p.key
                    newDraft.manifest.model = ""
                    newDraft.manifest.effort = ""
                }
                item.image = providerMarkImage(p.provider)
            }
        case .dir:
            var seen: Set<RawUTF8> = []
            let recent = store.sessions.values.filter { $0.hasReusableCwd && $0.hostID.utf8.elementsEqual(draft.hostID.utf8) }
                .sorted { ($0.updatedAtUnixMs, $0.sessionID) > ($1.updatedAtUnixMs, $1.sessionID) }
            for s in recent where seen.insert(RawUTF8(s.cwd)).inserted {
                choice(shortPath(s.cwd), s.cwd, draft.cwd) { self.newDraft.manifest.cwd = s.cwd }
            }
        case .model:
            for m in activeProfile?.models ?? [] {
                choice(m.label.isEmpty ? m.id : m.label, m.id, model) { self.pickModel(m) }
            }
        case .effort:
            for effort in levels {
                choice(effort, effort, level) {
                    if self.chosenModel.utf8.elementsEqual(model.utf8) { self.pickEffort(effort) }
                }
            }
        default: break
        }
        return menu
    }
}

@MainActor final class ManifestViewController {
    let view = Panel(), dir = NSTextField()
    private let scroll = Scroll(), document = Panel(), files = Panel(), more = Panel()
    private unowned let app: AppController
    private var fields: [ManifestField: Panel] = [:]

    init(_ controller: AppController) {
        app = controller
        scroll.documentView = document
    }
    @discardableResult func reveal(_ field: ManifestField) -> Panel? {
        guard let row = fields[field] else { return nil }
        row.scrollToVisible(row.bounds)
        return row
    }

    func render(_ store: SkidStore) {
        let t = view.t, app = app, s = store.selectedSession, m = app.newDraft.manifest
        let editable = app.canEditSettings, draft = s == nil && editable, issues = s == nil ? app.blockers : []
        scroll.onScroll = nil
        view.paint(t.tint)
        view.subviews = view.subviews.filter { $0 === scroll }
        view.box(0, 0, t.bw, view.bounds.height, t.ink)
        document.subviews = [fields[.dir]].compactMap { $0 }
        var y: CGFloat = 8
        func rule() { document.box(16, y + 8, 242, 1, t.faint); y += 16 }
        func row(_ label: String, _ field: ManifestField? = nil, needed: Bool = false, enabled: Bool = false,
                 changed: Bool = false) -> NSView {
            document.label(label, 16, y, 72, 28, 12, 400, t.mid)
            if needed { document.box(5, y + 11, 6, 6, .clear, border: t.ink, line: t.bw) }
            defer { y += 28 }
            let focused = field.map { app.focus == .manifest($0) } == true
            let body = document.put(field == .dir ? fields[.dir] ?? Panel() : Panel(), 82, y + 1, 182, 26)
            body.subviews = body.subviews.filter { $0 === dir }
            body.paint(focused ? t.tint2Side : .clear)
            if let field { fields[field] = body }
            if enabled, let field {
                if changed {
                    let dashes = CAShapeLayer(), path = CGMutablePath()
                    path.move(to: .init(x: 0, y: 26 - t.bw / 2))
                    path.addLine(to: .init(x: 182, y: 26 - t.bw / 2))
                    dashes.path = path
                    dashes.strokeColor = t.ink.cgColor
                    dashes.lineDashPattern = [4, 3]
                    dashes.lineWidth = t.bw
                    body.layer?.addSublayer(dashes)
                } else { body.box(0, 26 - t.bw, 182, t.bw, t.ink) }
                if field != .dir {
                    let button = body.button("", 0, 0, 182, 26, hover: focused ? .clear : t.tint2Side) { _ in app.menu(field) }
                    if field != .effort { button.icon(.down, 164, 7) }
                    return button
                }
            }
            return body
        }
        func value(_ row: NSView, _ text: String, mono: Bool = false, muted: Bool = false, hint: String = "", provider: Skid_V1_Provider? = nil) {
            let end: CGFloat = row is Press ? 157 : 176
            let w = hint.isEmpty ? 0 : min(110, 4 + ceil(hint.size(withAttributes: [.font: TypeStyle(13, 18, 400).font]).width))
            let x: CGFloat = provider == nil ? 6 : 25
            if let provider {
                let mark = row.put(NSImageView(image: providerMarkImage(provider)), 6, 6, 14, 14)
                mark.contentTintColor = t.ink
            }
            row.label(text, x, 0, end - x - (w == 0 ? 0 : w + 6), 26, mono ? 12 : 13, 400, muted ? t.mid : t.ink, mono: mono)
            if w > 0 { row.label(hint, end - w, 0, w, 26, 13, 400, t.mid) }
            row.toolTip = [text, hint].filter { !$0.isEmpty }.joined(separator: " · ")
        }
        let host = s?.hostID ?? m.hostID
        let hostRow = row("host", .host, needed: !issues.isDisjoint(with: [.missingHost, .offlineHost]), enabled: draft)
        value(hostRow, host.isEmpty ? "choose host" : host, mono: true, muted: !app.hostOnline, hint: host.isEmpty || app.hostOnline ? "" : "offline")
        let profile = row("profile", .profile, needed: !issues.isDisjoint(with: [.missingProfile, .unavailableProfile]), enabled: draft)
        let p = app.activeProfile, key = s?.profileKey ?? m.profileKey
        if let provider = s?.provider ?? p?.provider {
            let name = canonicalLabel(for: key, provider: provider, accounts: store.accounts, fallback: p?.displayLabel ?? key)
            value(profile, name, hint: p?.unavailableReason ?? "", provider: provider)
        } else {
            value(profile, key.isEmpty ? "choose profile" : key, muted: true)
        }
        let cwd = row("dir", .dir, needed: !issues.isDisjoint(with: [.emptyCwd, .invalidCwd]), enabled: draft)
        dir.isHidden = !draft
        if draft {
            cwd.toolTip = nil
            cwd.put(dir, 6, 4, 150, 18)
            app.bind(dir, .manifest(.dir), m.cwd, prompt: host.isEmpty ? "a directory" : "a directory on \(host)", style: TypeStyle(12, 18, mono: true))
            cwd.button("", 160, 0, 20, 26, glyph: .down, help: "recent directories", hover: t.tint2Side) { _ in app.menu(.dir) }
        } else { path(cwd, s?.cwd ?? m.cwd) }
        let work = row("worktree", .worktree)
        if let s {
            if s.worktreePath.isEmpty { value(work, "none", muted: true) } else { path(work, s.worktreePath) }
        } else {
            let check = work.button("", 0, 0, 182, 26, enabled: draft, hover: t.tint2Side) { _ in
                app.focus = .manifest(.worktree)
                app.newDraft.manifest.createWorktree.toggle()
                app.render()
            }
            check.checkbox(m.createWorktree, 6, 7)
            check.label("isolate in a git worktree", 24, 0, 152, 26)
        }
        rule()
        let staged = app.staged, model = app.chosenModel, level = app.level, levels = app.levels
        let modelChange = staged?.hasModelChange == true, effortChange = staged?.hasEffortChange == true
        let modelRow = row("model", .model, enabled: editable, changed: modelChange)
        let hint = s?.hasActiveTurn == true ? "on next queued turn" : "on next send"
        value(modelRow, model.isEmpty ? "default" : model, mono: true, muted: model.isEmpty,
              hint: modelChange ? hint : "")
        let scale = row("effort", .effort, enabled: editable && !levels.isEmpty, changed: effortChange)
        let target = levels.firstIndex { $0.utf8.elementsEqual(level.utf8) } ?? -1
        let previous = levels.firstIndex { $0.utf8.elementsEqual((s?.effort ?? level).utf8) } ?? target
        scale.label((level.isEmpty ? "—" : level) + (effortChange ? " · " + hint : ""), 6, 0, 164 - CGFloat(10 * levels.count), 26)
        for (i, name) in levels.enumerated() {
            let delta = (i <= target) != (i <= previous)
            let step = fields[.effort]?.button("", 178 - CGFloat(10 * (levels.count - i)), 0, 10, 26, enabled: editable, help: name) { _ in
                app.pickEffort(name)
                app.render()
            }
            step?.box(1.5, 9.5, 7, 7, delta ? .clear : i <= target ? t.ink : t.faint, border: delta ? t.ink : nil)
        }
        let context = row("context")
        if let s, let label = s.contextLabel {
            context.label(label, 6, 0, 104, 26)
            let ratio = min(1, max(0, Double(s.contextUsed) / Double(s.contextSize)))
            context.box(116, 10, 60, 6, t.faint).box(0, 0, (60 * ratio).rounded(), 6, t.mid)
        } else { value(context, "—", muted: true) }
        let idRow = row("id")
        if let s {
            let id = s.sessionID
            let copy = idRow.button("", 0, 0, 182, 26, glyph: .copy, help: "copy \(id)", hover: t.tint2Side) { _ in
                NSPasteboard.general.clearContents()
                if !NSPasteboard.general.setString(id, forType: .string) { app.statusNotice = .error("could not copy session id") }
            }
            copy.label("\(id.prefix(8))…\(id.suffix(4))", 6, 0, 150, 26, 12, mono: true)
            let rollups = app.sessionList.rollups
            let children = store.children(of: id).filter { rollups[$0.sessionID]?.membership != .settled }
            let siblings = s.parentID.isEmpty ? [] : store.children(of: s.parentID).filter { $0.sessionID != id && rollups[$0.sessionID]?.membership != .settled }
            let parent = [store.sessions[s.parentID]].compactMap { $0 }
            if !children.isEmpty || !siblings.isEmpty || !parent.isEmpty { rule() }
            for (name, family) in [("parent", parent), ("children", children), ("siblings", siblings)] {
                for (i, r) in family.enumerated() {
                    let line = row(i == 0 ? name : "")
                    let badge = r.isWaiting ? waitingWord(for: r.answerableCard) : (r.phase == .failed ? "failed" : "")
                    line.button(r.displayTitle, 0, 2, badge.isEmpty ? 158 : 110, 22, fill: t.tint) { _ in app.selectSession(r.sessionID) }
                    if !badge.isEmpty {
                        let bad = !r.isWaiting
                        line.box(116, 3, 60, 20, bad ? .clear : t.ink, border: bad ? t.bad : nil).label(badge, 0, 0, 60, 20, 11, 550, bad ? t.bad : t.paper, align: .center)
                    } else if r.phase == .working || r.phase == .starting { line.box(168, 18, 8, 2, t.good) }
                    else if r.hasUnackedAttention { line.box(170, 10, 6, 6, t.ink) }
                }
            }
        } else {
            value(idRow, "assigned at start", muted: true)
            if !m.parentID.isEmpty {
                rule()
                let parent = row("parent", .parent, needed: issues.contains(.closedParent))
                parent.label(store.sessions[m.parentID]?.displayTitle ?? m.parentID, 6, 0, 150, 26)
                parent.button("", 160, 0, 16, 26, glyph: .cross, enabled: draft) { _ in
                    app.newDraft.manifest.parentID = ""
                    app.focusComposer()
                    app.render()
                }
            }
        }
        y += 8
        document.box(0, y, 272, t.bw, t.ink)
        document.label("changes", 16, y, 56, 32, 13, 550)
        var count = "", branch = "", note = "", refresh = false
        if s == nil { count = "after start" }
        else if store.connection != .connected { count = "disconnected" }
        else if !app.hostOnline { note = "\(host) is offline" }
        else {
            switch app.activeDiff.listing {
            case .loading: count = "reading…"
            case .failed(let error): refresh = true; note = error
            case .loaded(let listing):
                refresh = true
                branch = listing.branch
                if !listing.isGitRepo { note = "not a git repository" }
                else if listing.files.isEmpty { note = listing.truncated ? "truncated" : "clean working tree" }
                else if let s {
                    count = "\(listing.files.count)\(listing.truncated ? "+" : "") " + (listing.hasUntrackedDirs ? "paths" : "files")
                    document.put(files, 0, y + 32, 272, CGFloat(listing.files.count) * 24)
                    scroll.onScroll = { [weak self] in self?.visibleFiles(listing, s) }
                }
            }
        }
        document.label(branch, 76, y, count.isEmpty ? 158 : 84, 32, 12, 400, t.mid, mono: true).toolTip = branch
        document.label(count, 156, y, refresh ? 80 : 102, 32, 12, 400, t.mid, align: .right)
        if refresh { document.button("", 239, y + 4, 24, 24, glyph: .refresh, help: "refresh") { _ in app.refreshDiff() } }
        if !note.isEmpty { document.label(note, 16, y + 32, 242, 24, 12, 400, t.mid).toolTip = note }
        document.frame = NSRect(x: 0, y: 0, width: 272, height: files.superview == nil ? y + 56 : files.frame.maxY)
        view.put(scroll, 0, 0, 272, view.bounds.height)
        scroll.onScroll?()
    }

    private func path(_ row: NSView, _ path: String) {
        row.label(shortPath(path), 6, 0, 170, 26, 12, mono: true).lineBreakMode = .byTruncatingMiddle
        row.toolTip = path
    }

    private func visibleFiles(_ listing: DiffListingMetadata, _ session: Skid_V1_Session) {
        more.removeFromSuperview()
        files.subviews = []
        let app = app, t = view.t, visible = files.visibleRect.intersection(files.bounds)
        if !visible.isEmpty {
            let start = max(0, Int(visible.minY / 24))
            let end = min(listing.files.count, Int(ceil(visible.maxY / 24)))
            for i in start..<end {
                let file = listing.files[i], selected = app.activeDiff.openFile?.path == file.path
                let tone = file.badge.tone, y = CGFloat(i * 24), open = selected && file.canOpenInEditor
                let line = files.button("", 0, y, open ? 242 : 272, 24, fill: selected ? t.tint2Side : nil,
                                        enabled: !file.isUntrackedDir, help: file.isUntrackedDir ? "untracked directory" : file.path.raw,
                                        hover: t.tint2Side) { _ in app.openDiff(file.path) }
                line.label(file.badge.rawValue, 16, 0, 16, 24, 11.5, 550, tone == .good ? t.good : tone == .bad ? t.bad : t.ink, mono: true)
                let (dir, name) = splitDiffPath(file.path)
                let path = NSMutableAttributedString(string: file.path.raw, attributes: [.font: TypeStyle(11.5, 16, mono: true).font, .foregroundColor: t.ink])
                path.addAttribute(.foregroundColor, value: selected ? t.ink : t.mid, range: NSRange(location: 0, length: dir.utf16.count))
                if file.isDeleted { path.addAttribute(.strikethroughStyle, value: 1, range: NSRange(location: dir.utf16.count, length: name.utf16.count)) }
                let label = line.label("", 32, 0, open ? 210 : 226, 24, 11.5, mono: true)
                label.attributedStringValue = path
                label.lineBreakMode = .byTruncatingHead
                if open {
                    files.button("", 242, y, 20, 24, glyph: .open, help: "open in editor") { _ in app.openEditor(session, change: (listing.repoRoot, file)) }
                }
            }
        }
        let clipped = files.frame.maxY - max(files.frame.minY, document.visibleRect.maxY)
        if clipped > 0 {
            let count = min(listing.files.count, Int(ceil(clipped / 24)) + (visible.isEmpty ? 0 : 1))
            let text = "+ \(count)\(listing.truncated ? "+" : "") more " + (listing.hasUntrackedDirs ? "paths" : "files")
            view.put(more, 2, view.bounds.height - 24, 270, 24)
            more.paint(t.paper)
            more.subviews = []
            more.button(text, 0, 0, 270, 24, size: 12, color: t.mid, fill: t.tint) { [document] _ in
                document.scroll(NSPoint(x: 0, y: document.visibleRect.maxY - 24))
            }
        }
    }
}
