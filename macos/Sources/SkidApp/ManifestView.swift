import AppKit
import SkidCore
import SwiftUI

extension Skid_V1_Session {
    var contextLabel: String? {
        guard contextSize > 0 else { return nil }
        let style = IntegerFormatStyle<Int64>.number.notation(.compactName)
        return "\(contextUsed.formatted(style)) / \(contextSize.formatted(style))".replacingOccurrences(of: "K", with: "k")
    }
}

private struct FieldAnchor: NSViewRepresentable {
    let field: ManifestField
    func makeNSView(context: Context) -> NSView {
        let view = NSView()
        view.identifier = NSUserInterfaceItemIdentifier("manifest.\(field)")
        return view
    }
    func updateNSView(_ view: NSView, context: Context) {}
}

extension AppModel {
    fileprivate var chosenModel: String { staged?.model ?? draftModel?.id ?? "" }
    fileprivate var level: String { staged?.effort ?? draftEffort }
    var levels: [String] { activeProfile?.model(chosenModel)?.efforts ?? [] }

    fileprivate func profileNote(_ profile: Skid_V1_ProfileInfo) -> (text: String, isLow: Bool) {
        guard profile.unavailableReason.isEmpty else { return (profile.unavailableReason, false) }
        let quota = store?.quotas.first { $0.provider == profile.provider && $0.profileKey.utf8.elementsEqual(profile.key.utf8) }
        guard let row = quota.map(QuotaDisplayRow.init), row.percent != nil else { return ("usage unavailable", false) }
        return (row.value + " left", row.isLow)
    }

    fileprivate func pickEffort(_ effort: String) {
        focus = .manifest(.effort)
        if let id = store?.selectedSessionID {
            sessionDrafts[id, default: .init()].stagedModel = staged?.overrides.model ?? ""
            sessionDrafts[id]?.stagedEffort = effort
        } else { newDraft.manifest.effort = effort }
    }

    func manifestKey(_ event: NSEvent, _ field: ManifestField) -> Bool {
        switch event.keyCode {
        case 49:
            switch field {
            case .worktree: newDraft.manifest.createWorktree.toggle()
            case .parent:
                newDraft.manifest.parentID = ""
                focusComposer()
            case .terminal, .editor:
                guard let session = selectedSession else { return false }
                if field == .terminal { openTerminal(session) } else { openEditor(session) }
            default: menu(field)
            }
        case 123, 124:
            guard field == .effort else { return false }
            let steps = levels
            let index = steps.firstIndex { $0.utf8.elementsEqual(level.utf8) }
            let next = (index ?? -1) + (event.keyCode == 123 ? -1 : 1)
            if steps.indices.contains(next) { pickEffort(steps[next]) }
        default: return false
        }
        return true
    }

    func menu(_ field: ManifestField) {
        func anchor(in view: NSView) -> NSView? {
            if view.identifier?.rawValue == "manifest.\(field)" { return view }
            for child in view.subviews {
                if let found = anchor(in: child) { return found }
            }
            return nil
        }
        guard let store, let view = mainWindow?.contentView.flatMap(anchor), canEditSettings else { return }
        focus = .manifest(field)
        view.scrollToVisible(view.bounds)
        let menu = NSMenu()
        menu.autoenablesItems = false
        menu.minimumWidth = view.bounds.width
        let draft = newDraft.manifest
        let capturedID = store.selectedSessionID
        func menuChoice(_ title: String, checked: Bool, action: @escaping () -> Void) -> MenuItem {
            MenuItem(title, checked: checked) { [self] in
                guard self.store === store, store.selectedSessionID == capturedID, canEditSettings else { return }
                action()
            }
        }
        switch field {
        case .host:
            for host in store.sortedHosts {
                let note = host.online ? (isLocal(host.hostID) ? " · this mac" : "") : " · offline"
                let current = host.hostID.utf8.elementsEqual(draft.hostID.utf8)
                let item = menuChoice(host.hostID + note, checked: current) { [self] in
                    if current { return }
                    let available = host.profiles.filter { $0.unavailableReason.isEmpty }
                    let profile = available.first { $0.key.utf8.elementsEqual(draft.profileKey.utf8) } ?? available.first
                    newDraft.manifest.hostID = host.hostID
                    newDraft.manifest.cwd = ""
                    newDraft.manifest.profileKey = profile?.key ?? ""
                    newDraft.manifest.model = ""
                    newDraft.manifest.effort = ""
                }
                item.isEnabled = host.online
                menu.addItem(item)
            }
        case .profile:
            for profile in activeHost?.profiles ?? [] {
                let title = profile.displayLabel + " · " + profileNote(profile).text
                let current = profile.key.utf8.elementsEqual(draft.profileKey.utf8)
                let item = menuChoice(title, checked: current) { [self] in
                    if current { return }
                    newDraft.manifest.profileKey = profile.key
                    newDraft.manifest.model = ""
                    newDraft.manifest.effort = ""
                }
                item.isEnabled = profile.unavailableReason.isEmpty
                menu.addItem(item)
            }
        case .dir:
            var seen: Set<RawUTF8> = []
            let recent = store.sessions.values.filter { $0.hasReusableCwd && $0.hostID.utf8.elementsEqual(draft.hostID.utf8) }
                .sorted { ($0.updatedAtUnixMs, $0.sessionID) > ($1.updatedAtUnixMs, $1.sessionID) }
            for session in recent where seen.insert(RawUTF8(session.cwd)).inserted {
                menu.addItem(menuChoice(shortPath(session.cwd), checked: session.cwd.utf8.elementsEqual(draft.cwd.utf8)) {
                    self.newDraft.manifest.cwd = session.cwd
                })
            }
        case .model:
            for choice in activeProfile?.models ?? [] {
                let label = choice.label.isEmpty ? choice.id : choice.label
                menu.addItem(menuChoice(label, checked: choice.id.utf8.elementsEqual(chosenModel.utf8)) { [self] in
                    if let id = capturedID {
                        sessionDrafts[id, default: .init()].stagedModel = choice.id
                    } else {
                        newDraft.manifest.model = choice.id
                        newDraft.manifest.effort = choice.preferredEffort(keeping: draft.effort)
                    }
                })
            }
        case .effort:
            let capturedModel = chosenModel
            for effort in levels {
                menu.addItem(menuChoice(effort, checked: effort.utf8.elementsEqual(level.utf8)) {
                    guard self.chosenModel.utf8.elementsEqual(capturedModel.utf8) else { return }
                    self.pickEffort(effort)
                })
            }
        default: return
        }
        if menu.items.isEmpty {
            statusNotice = "no \(field == .dir ? "recent directories" : "\(field)s")"
            return
        }
        menu.popUp(positioning: nil, at: NSPoint(x: 0, y: view.isFlipped ? view.bounds.maxY : 0), in: view)
    }
}

private struct ManifestRow<Content: View>: View {
    @Environment(AppModel.self) private var model
    @Environment(\.pageTheme) private var t
    let label: String
    var field: ManifestField?
    var isEditable = false
    var isNeeded = false
    var staged = false
    @ViewBuilder let content: () -> Content

    var body: some View {
        HStack(spacing: 0) {
            Text(label).type(12, 16).foregroundStyle(t.mid).frame(width: 72, alignment: .leading)
                .overlay(alignment: .leading) {
                    if isNeeded { Color.clear.frame(width: 6, height: 6).border(t.ink, width: t.bw).offset(x: -11) }
                }
            HStack(spacing: 6, content: content).frame(width: 170, alignment: .leading)
                .padding(.horizontal, 6).frame(height: 26).lineLimit(1)
                .background {
                    if let field {
                        FieldAnchor(field: field).allowsHitTesting(false).id(field)
                        if model.focus == .manifest(field) { t.tint2Side }
                    }
                }
                .rule(.bottom, isEditable ? t.ink : .clear, t.bw, dashed: staged)
                .padding(.horizontal, -6)
        }.frame(height: 28)
    }
}

private struct CopyID: View {
    @Environment(\.isHovered) private var hovered
    let id: String
    var body: some View {
        HStack(spacing: 6) {
            Text(verbatim: "\(id.prefix(8))…\(id.suffix(4))").type(12, 18, mono: true)
            Spacer(minLength: 0)
            Glyph(.copy).opacity(hovered ? 1 : 0)
        }.frame(height: 26)
    }
}

private struct DirField: View {
    @Environment(AppModel.self) private var model
    @Environment(\.pageTheme) private var t
    @ViewState private var hovered = false
    let hostID: String

    var body: some View {
        @Bindable var model = model
        HStack(spacing: 0) {
            InlineField(text: $model.newDraft.manifest.cwd, prompt: hostID.isEmpty ? "a directory" : "a directory on \(hostID)",
                        target: .manifest(.dir), style: TypeStyle(12, 18, mono: true), submit: model.focusComposer)
            if hovered {
                MouseDownControl(hover: .clear, action: { _ in
                    hovered = false
                    model.menu(.dir)
                }) { Glyph(.down).frame(width: 16, height: 26) }.help("recent directories")
            }
        }
        .padding(.horizontal, 6).frame(height: 26)
        .background(hovered && model.focus != .manifest(.dir) ? t.tint2Side : .clear)
        .padding(.horizontal, -6)
        .onHover { hovered = $0 }
        .onReceive(NotificationCenter.default.publisher(for: NSMenu.didBeginTrackingNotification)) { _ in hovered = false }
    }
}

struct ManifestView: View {
    @Environment(AppModel.self) private var model
    @Environment(\.pageTheme) private var t
    let store: SkidStore

    private var session: Skid_V1_Session? { model.selectedSession }
    private var draft: DraftManifest { model.newDraft.manifest }
    private var editing: Bool { session == nil && model.canEditSettings }
    private var issues: Set<DraftValidation> { session == nil ? model.blockers : [] }
    private var separator: some View { Rectangle().fill(t.faint).frame(height: 1).padding(.top, 8).padding(.bottom, 7) }

    var body: some View {
        ScrollViewReader { proxy in
            ScrollView {
                VStack(spacing: 0) {
                    VStack(spacing: 0) {
                        location
                        separator
                        settings
                        details
                        if let session {
                            let live = computeLiveIDs(sessions: store.sessions, selectedSessionID: store.selectedSessionID,
                                                      pinnedInLiveList: model.pinnedInLiveList)
                            let parent = store.sessions[session.parentID]
                            let children = store.children(of: session.sessionID).filter { live.contains($0.sessionID) }
                            let siblings = session.parentID.isEmpty ? [] : store.children(of: session.parentID)
                                .filter { $0.sessionID != session.sessionID && live.contains($0.sessionID) }
                            if parent != nil || !children.isEmpty || !siblings.isEmpty { separator }
                            if let parent { family("parent", [parent]) }
                            family("children", children)
                            family("siblings", siblings)
                        } else if !draft.parentID.isEmpty {
                            separator
                            ManifestRow(label: "parent", field: .parent, isNeeded: issues.contains(.closedParent)) {
                                HStack(spacing: 2) {
                                    Text(verbatim: store.sessions[draft.parentID]?.displayTitle ?? draft.parentID).type(13, 18)
                                    if editing {
                                        MouseDownControl(hover: model.focus == .manifest(.parent) ? .clear : t.tint2Side, action: { _ in
                                            model.newDraft.manifest.parentID = ""
                                            model.focusComposer()
                                        }) { Glyph(.cross).foregroundStyle(t.mid).frame(width: 16, height: 18) }
                                    }
                                }.padding(.leading, 6).padding(.trailing, 2).frame(height: 22).background(t.tint).padding(.leading, -6)
                            }
                        }
                    }.padding(.leading, 16).padding(.trailing, 14).padding(.vertical, 8)
                    changes.rule(.top, t.ink, t.bw)
                }
            }
            .overlayPreferenceValue(ChangesBounds.self) { anchor in
                if let anchor, case .loaded(let listing) = model.activeDiff.listing {
                    GeometryReader { viewport in
                        let files = viewport[anchor]
                        let extra = files.maxY - viewport.size.height
                        if extra > 0 && files.minY < viewport.size.height {
                            let count = min(listing.files.count, Int(ceil(extra / 24)) + 1)
                            MouseDownControl(ground: t.tint, action: { _ in }) {
                                note("+ \(count)\(listing.truncated ? "+" : "") more \(listing.hasUntrackedDirs ? "paths" : "files")")
                            }.background(t.paper).frame(maxHeight: .infinity, alignment: .bottom)
                        }
                    }
                }
            }
            .onChange(of: model.focus) {
                if case .manifest(let field) = model.focus { proxy.scrollTo(field) }
            }
            .frame(width: 272).background(t.tint).rule(.leading, t.ink, t.bw)
        }
    }

    @ViewBuilder private func picker<Label: View>(_ field: ManifestField, enabled: Bool, @ViewBuilder _ label: () -> Label) -> some View {
        let row = HStack(spacing: 6) {
            label()
            Spacer(minLength: 0)
            if enabled { Glyph(.down) }
        }
        if enabled {
            MouseDownControl(hover: model.focus == .manifest(field) ? .clear : t.tint2Side, action: { _ in model.menu(field) }) {
                row.padding(.horizontal, 6).frame(height: 26)
            }.padding(.horizontal, -6)
        } else { row }
    }

    @ViewBuilder private var location: some View {
        let hostID = session?.hostID ?? draft.hostID
        ManifestRow(label: "host", field: .host, isEditable: editing,
                    isNeeded: issues.contains(.missingHost) || issues.contains(.offlineHost)) {
            picker(.host, enabled: editing) {
                Text(verbatim: hostID.isEmpty ? "choose host" : hostID).type(12, 18, mono: true)
                    .foregroundStyle(model.hostOnline ? t.ink : t.mid)
                if !hostID.isEmpty && !model.hostOnline { Text("offline").type(13, 18).foregroundStyle(t.mid) }
            }
        }
        ManifestRow(label: "profile", field: .profile, isEditable: editing,
                    isNeeded: issues.contains(.missingProfile) || issues.contains(.unavailableProfile)) {
            picker(.profile, enabled: editing) {
                if let profile = model.activeProfile {
                    Text(verbatim: profile.displayLabel).type(13, 18)
                    let note = model.profileNote(profile)
                    Text(verbatim: note.text).type(13, 18, note.isLow ? 550 : 400).foregroundStyle(t.mid).help(note.text)
                } else {
                    let key = session?.profileKey ?? draft.profileKey
                    Text(verbatim: key.isEmpty ? "choose profile" : key).type(13, 18).foregroundStyle(t.mid)
                }
            }
        }
        ManifestRow(label: "dir", field: .dir, isEditable: editing,
                    isNeeded: issues.contains(.emptyCwd) || issues.contains(.invalidCwd)) {
            if editing { DirField(hostID: hostID) }
            else {
                let cwd = session?.cwd ?? draft.cwd
                Text(verbatim: shortPath(cwd)).type(12, 18, mono: true).truncationMode(.middle).help(cwd)
            }
        }
        ManifestRow(label: "worktree", field: .worktree) {
            if let session {
                if session.worktreePath.isEmpty { Text("none").type(13, 18).foregroundStyle(t.mid) }
                else { Text(verbatim: shortPath(session.worktreePath)).type(12, 18, mono: true).truncationMode(.middle).help(session.worktreePath) }
            } else {
                MouseDownControl(hover: model.focus == .manifest(.worktree) ? .clear : t.tint2Side, action: { _ in
                    model.focus = .manifest(.worktree)
                    model.newDraft.manifest.createWorktree.toggle()
                }) {
                    HStack(spacing: 6) {
                        Glyph(.check).opacity(draft.createWorktree ? 1 : 0).frame(width: 12, height: 12).border(t.ink, width: t.bw)
                        Text("isolate in a git worktree").type(13, 18)
                    }.frame(height: 26)
                }.disabled(!editing)
            }
        }
    }

    @ViewBuilder private var settings: some View {
        let current = model.chosenModel, level = model.level, levels = model.levels
        let staged = model.staged
        let modelChanged = staged?.hasModelChange == true
        let effortChanged = staged?.hasEffortChange == true
        let modelLabel = current.isEmpty ? (session?.isOpen == true ? "default" : "no models") : current
        let editable = model.canEditSettings
        let scale = editable && !levels.isEmpty
        ManifestRow(label: "model", field: .model, isEditable: editable, staged: modelChanged) {
            picker(.model, enabled: editable) {
                Text(verbatim: modelLabel).type(12, 18, mono: true)
                    .foregroundStyle(current.isEmpty ? t.mid : t.ink).help(current)
                if let session, session.canSendMessage && !session.canChangeSettings {
                    Text("fixed until idle").type(13, 18).foregroundStyle(t.mid).fixedSize()
                } else if modelChanged {
                    Text("on next send").type(13, 18).foregroundStyle(t.mid).fixedSize()
                }
            }
        }
        ManifestRow(label: "effort", field: .effort, isEditable: scale, staged: effortChanged) {
            MouseDownControl(hover: model.focus == .manifest(.effort) ? .clear : t.tint2Side, action: { _ in model.menu(.effort) }) {
                HStack(spacing: 6) {
                    Text(verbatim: level.isEmpty ? "—" : level).type(13, 18)
                    if effortChanged { Text("on next send").type(13, 18).foregroundStyle(t.mid) }
                    Spacer(minLength: 0)
                }.frame(height: 26)
            }.disabled(!scale)
            let target = levels.firstIndex { $0.utf8.elementsEqual(level.utf8) } ?? -1
            let previous = levels.firstIndex { $0.utf8.elementsEqual((session?.effort ?? level).utf8) } ?? target
            HStack(spacing: 0) {
                ForEach(levels.indices, id: \.self) { index in
                    MouseDownControl(hover: .clear, action: { _ in model.pickEffort(levels[index]) }) {
                        let delta = (index <= target) != (index <= previous)
                        Rectangle().fill(delta ? Color.clear : index <= target ? t.ink : t.faint)
                            .frame(width: 7, height: 7).border(delta ? t.ink : .clear, width: 1)
                            .frame(width: 10, height: 26)
                    }.disabled(!scale).help(levels[index])
                }
            }.fixedSize().padding(.trailing, -1.5)
        }
    }

    @ViewBuilder private var details: some View {
        ManifestRow(label: "context") {
            if let session, let label = session.contextLabel {
                Text(verbatim: label).type(13, 18)
                Spacer(minLength: 0)
                let ratio = min(1, max(0, Double(session.contextUsed) / Double(session.contextSize)))
                Rectangle().fill(t.mid).frame(width: (60 * ratio).rounded(), height: 6)
                    .frame(width: 60, alignment: .leading).background(t.faint)
            } else { Text("—").type(13, 18).foregroundStyle(t.mid) }
        }
        ManifestRow(label: "id") {
            if let id = session?.sessionID {
                MouseDownControl(hover: t.tint2Side, action: { _ in
                    NSPasteboard.general.clearContents()
                    if !NSPasteboard.general.setString(id, forType: .string) { model.statusNotice = "could not copy session id" }
                }) { CopyID(id: id) }.help("copy \(id)")
            } else { Text("assigned at start").type(13, 18).foregroundStyle(t.mid) }
        }
    }

    private func family(_ label: String, _ sessions: [Skid_V1_Session]) -> some View {
        ForEach(sessions, id: \.sessionID) { relative in
            ManifestRow(label: sessions.first?.sessionID == relative.sessionID ? label : "") {
                HStack(spacing: 0) {
                    MouseDownControl(hover: t.tint2Side, action: { _ in model.selectSession(relative.sessionID) }) {
                        Text(verbatim: relative.displayTitle).type(13, 18).padding(.horizontal, 6).frame(height: 22)
                    }.background(t.tint).padding(.leading, -6)
                    Spacer(minLength: 6)
                    if let card = relative.pendingCard {
                        InkTag(waitingWord(for: card))
                    } else if relative.phase == .failed { BadTag("failed") }
                    else if relative.phase == .working || relative.phase == .starting { UnderscoreMark().offset(y: 6) }
                    else if relative.unread { Rectangle().fill(t.ink).frame(width: 6, height: 6) }
                }
            }
        }
    }

    private var changes: some View {
        VStack(spacing: 0) {
            if let session {
                if store.connection != .connected { header("disconnected") }
                else if !model.hostOnline {
                    header("")
                    note("\(session.hostID) is offline")
                } else {
                    switch model.activeDiff.listing {
                    case .loading: header("reading…")
                    case .failed(let reason):
                        header("", refresh: true)
                        note(reason).help(reason)
                    case .loaded(let listing):
                        let noun = listing.hasUntrackedDirs ? "paths" : "files"
                        let count = "\(listing.files.count)\(listing.truncated ? "+" : "") \(noun)"
                        header(listing.files.isEmpty ? "" : count, branch: listing.branch, refresh: true)
                        if !listing.isGitRepo { note("not a git repository") }
                        else if listing.files.isEmpty { note(listing.truncated ? "truncated" : "clean working tree") }
                        else {
                            LazyVStack(spacing: 0) {
                                ForEach(listing.files, id: \.path) { file in
                                    fileRow(file, in: session, root: listing.repoRoot)
                                }
                            }.anchorPreference(key: ChangesBounds.self, value: .bounds) { $0 }
                        }
                    }
                }
            } else { header("after start") }
        }
    }

    private func header(_ count: String, branch: String = "", refresh: Bool = false) -> some View {
        HStack(spacing: 8) {
            Text("changes").type(13, 20, 550).fixedSize()
            if !branch.isEmpty { Text(verbatim: branch).type(12, 18, mono: true).foregroundStyle(t.mid).help(branch) }
            Spacer(minLength: 0)
            HStack(spacing: 4) {
                Text(verbatim: count).type(12, 16).foregroundStyle(t.mid)
                if refresh {
                    MouseDownControl(hover: t.tint2Side, action: { _ in model.refreshDiff() }) {
                        Glyph(.refresh).frame(width: 24, height: 24)
                    }.help("refresh")
                }
            }.fixedSize()
        }.lineLimit(1).padding(.leading, 16).padding(.trailing, refresh ? 9 : 14).frame(height: 32)
    }

    private func note(_ text: String) -> some View {
        Text(verbatim: text).type(12, 16).lineLimit(1).foregroundStyle(t.mid)
            .padding(.leading, 16).padding(.trailing, 14).frame(maxWidth: .infinity, minHeight: 24, alignment: .leading)
    }

    private func fileRow(_ file: GroupedDiffFile, in session: Skid_V1_Session, root: String) -> some View {
        let selected = file.path == model.activeDiff.openFile?.path
        let (dir, name) = splitDiffPath(file.path)
        let tone = file.badge.tone
        let path = Text(verbatim: String(dir)).foregroundColor(selected ? t.ink : t.mid)
            + Text(verbatim: String(name)).strikethrough(file.isDeleted)
        return HStack(spacing: 0) {
            MouseDownControl(hover: selected ? .clear : t.tint2Side, action: { _ in model.openDiff(file.path) }) {
                HStack(spacing: 0) {
                    Text(verbatim: file.badge.rawValue).type(11.5, 16, 550, mono: true)
                        .foregroundStyle(tone == .good ? t.good : tone == .bad ? t.bad : t.ink)
                        .frame(width: 16, alignment: .leading)
                    path.type(11.5, 16, mono: true).lineLimit(1)
                    Spacer(minLength: 0)
                }.padding(.leading, 16).frame(height: 24)
            }.disabled(file.isUntrackedDir).help(file.isUntrackedDir ? "untracked directory" : file.path.raw)
            if selected && file.canOpenInEditor {
                MouseDownControl(hover: .clear, action: { _ in model.openEditor(session, change: (root, file)) }) {
                    Glyph(.open).frame(width: 16, height: 24)
                }.help("open in editor")
            }
        }.padding(.trailing, 14).background(selected ? t.tint2Side : .clear)
    }
}

private struct ChangesBounds: PreferenceKey {
    static var defaultValue: Anchor<CGRect>? { nil }
    static func reduce(value: inout Anchor<CGRect>?, nextValue: () -> Anchor<CGRect>?) { value = nextValue() ?? value }
}
