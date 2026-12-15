import SkidCore
import SwiftUI

struct InspectorView: View {
    let model: AppModel

    var body: some View {
        Group {
            if let store = model.store, let session = model.selectedSession {
                let online = store.hosts[session.hostID]?.online == true
                let meta = VStack(alignment: .leading, spacing: 10) {
                    LabeledContent("host") {
                        Circle().fill(online ? Color.green : .secondary).frame(width: 7, height: 7)
                        Text(session.hostID)
                    }
                    copyRow(session.worktreePath.isEmpty ? "cwd" : "worktree", session.effectiveDir, display: shortPath(session.effectiveDir))
                    let modelEffort = [session.model, session.effort].filter { !$0.isEmpty }.joined(separator: " · ")
                    if !modelEffort.isEmpty { LabeledContent("model", value: modelEffort) }
                    if !session.nativeID.isEmpty { copyRow("native id", session.nativeID, display: session.nativeID) }
                    if let usage = store.latestUsage { usageRow(usage) }
                    if let parent = store.sessions[session.parentID] { family("parent", [parent]) }
                    if !session.parentID.isEmpty {
                        family("siblings", store.children(of: session.parentID).filter { $0.sessionID != session.sessionID })
                    }
                    family("children", store.children(of: session.sessionID))
                }.padding(12)
                VStack(spacing: 0) {
                    ViewThatFits(in: .vertical) {
                        meta
                        ScrollView { meta }
                    }.frame(maxHeight: 260)
                    Divider()
                    GitDiff(model: model, store: store, session: session).id(session.effectiveDir)
                }
                .font(.callout)
                .id(session.sessionID)
            } else {
                Text("select a session").foregroundStyle(.secondary)
            }
        }
        .inspectorColumnWidth(min: 280, ideal: 360, max: 800)
    }

    private func copyRow(_ label: String, _ value: String, display: String) -> some View {
        LabeledContent(label) {
            Text(display).font(.caption.monospaced()).lineLimit(1).truncationMode(.middle).help(value)
            Button {
                NSPasteboard.general.clearContents()
                NSPasteboard.general.setString(value, forType: .string)
            } label: { Image(systemName: "doc.on.doc") }
                .buttonStyle(.plain).help("copy \(label)")
        }
    }

    @ViewBuilder private func usageRow(_ usage: Skid_V1_UsageUpdatedEvent) -> some View {
        let format = IntegerFormatStyle<Int64>.number.notation(.compactName)
        if usage.contextSize > 0 {
            LabeledContent("context") {
                ProgressView(value: max(0, min(1, Double(usage.contextUsed) / Double(usage.contextSize)))).controlSize(.small)
                Text("\(usage.contextUsed.formatted(format)) / \(usage.contextSize.formatted(format))").monospacedDigit()
            }
        } else if usage.contextSize == 0, usage.inputTokens > 0 || usage.outputTokens > 0 || usage.cachedTokens > 0 {
            let cached = usage.cachedTokens > 0 ? " · \(usage.cachedTokens.formatted(format)) cached" : ""
            LabeledContent("last turn", value: "\(usage.inputTokens.formatted(format)) in · \(usage.outputTokens.formatted(format)) out\(cached)")
        }
    }

    @ViewBuilder private func family(_ label: String, _ sessions: [Skid_V1_Session]) -> some View {
        if !sessions.isEmpty {
            Divider()
            Text(label).foregroundStyle(.secondary)
            ForEach(sessions, id: \.sessionID) { relative in
                Button(relative.displayTitle) { model.selectSession(relative.sessionID) }.buttonStyle(.link).lineLimit(1)
            }
        }
    }
}

private enum DiffLoad {
    case loading, loaded(Skid_V1_DiffPayload), failed(String)
}

private struct DiffKey: Equatable {
    let selectedFile: Data?
    let liveCompletionCount: UInt64
    let refreshToken: Int
    let connected, hostOnline: Bool
}

private struct GitDiff: View {
    let model: AppModel
    let store: SkidStore
    let session: Skid_V1_Session
    private var prefs = SkidPrefs()
    @ViewState private var load = DiffLoad.loading
    @ViewState private var selectedFile: String?
    @ViewState private var refreshToken = 0

    var body: some View {
        let hostOnline = store.hosts[session.hostID]?.online == true
        let key = DiffKey(selectedFile: selectedFile.map { Data($0.utf8) },
                          liveCompletionCount: store.liveCompletionCount, refreshToken: refreshToken,
                          connected: store.connection == .connected, hostOnline: hostOnline)
        VStack {
            if !key.connected { Text("disconnected") }
            else if !hostOnline { Text("\(session.hostID) is offline") }
            else {
                switch load {
                case .loading: ProgressView("loading diff").controlSize(.small)
                case .loaded(let diff): changes(diff)
                case .failed(let message):
                    Text(message)
                    HStack {
                        if selectedFile != nil { Button("all files") { selectedFile = nil } }
                        Button("retry") { refreshToken += 1 }
                    }
                }
            }
        }
        .frame(maxWidth: .infinity, maxHeight: .infinity, alignment: .top)
        .padding(.top, 10)
        .task(id: key) {
            load = .loading
            guard key.connected, key.hostOnline else { return }
            let filter = selectedFile
            do {
                let response = try await store.client.getDiff(.with {
                    $0.sessionID = session.sessionID
                    $0.path = filter ?? ""
                })
                guard !Task.isCancelled else { return }
                if let filter, !response.diff.truncated,
                   !response.diff.files.contains(where: { $0.path.utf8.elementsEqual(filter.utf8) }) {
                    selectedFile = nil
                    return
                }
                load = .loaded(response.diff)
            } catch {
                guard !Task.isCancelled else { return }
                load = .failed(session.failure(error, action: .control))
            }
        }
    }

    @ViewBuilder private func changes(_ diff: Skid_V1_DiffPayload) -> some View {
        HStack {
            if diff.isGitRepo {
                Text(diff.branch.isEmpty ? "(detached)" : diff.branch).lineLimit(1)
                Text("\(diff.files.count) files").foregroundStyle(.secondary)
            }
            Spacer()
            if selectedFile != nil { Button("all files") { selectedFile = nil } }
            Button { refreshToken += 1 } label: { Image(systemName: "arrow.clockwise") }.help("refresh diff")
        }.buttonStyle(.borderless).padding(.horizontal, 12)
        if diff.truncated { Text("diff truncated").foregroundStyle(.orange) }
        if !diff.isGitRepo { Text("not a git repo") }
        else if diff.files.isEmpty && diff.unifiedDiff.isEmpty { Text("clean working tree") }
        else {
            let local = model.isLocal(session)
            let editor = prefs.activeEditor(in: model.editors)
            let icon = appIcon(at: editor?.appURL, fallback: "chevron.left.forwardslash.chevron.right")
            ScrollView {
                LazyVStack(spacing: 2) {
                    // A staged removal can also be untracked at the same path.
                    ForEach(diff.files.indices, id: \.self) { index in
                        let file = diff.files[index]
                        let selected = selectedFile.map { file.path.utf8.elementsEqual($0.utf8) } == true
                        HStack {
                            Button {
                                selectedFile = selected ? nil : file.path
                            } label: {
                                HStack {
                                    Text(verbatim: file.status).foregroundStyle(.secondary)
                                    Text(verbatim: file.path).lineLimit(1).truncationMode(.middle)
                                }.font(.caption.monospaced()).frame(maxWidth: .infinity, alignment: .leading).contentShape(Rectangle())
                            }.help(file.path)
                            Button {
                                model.openEditor(session, editor: editor, change: (diff.repoRoot, file))
                            } label: { icon.frame(width: 16, height: 16) }
                                .disabled(local && !file.canOpenLocally(root: diff.repoRoot, editor: editor))
                                .help(local ? "open file in editor" : "open remote project in JetBrains")
                        }
                        .buttonStyle(.plain).padding(4)
                        .background(selected ? Color.accentColor.opacity(0.2) : .clear, in: RoundedRectangle(cornerRadius: 4))
                    }
                }.padding(.horizontal, 8)
            }.frame(height: min(180, CGFloat(diff.files.count) * 26 + 4))
            Divider()
            if diff.unifiedDiff.isEmpty { Text(selectedFile == nil ? "empty diff" : "empty diff for selected file") }
            else { DiffTextView(text: diff.unifiedDiff) }
        }
    }
}

private final class DiffScrollView: NSScrollView {
    var requiredWidth: CGFloat = 0

    override func layout() {
        super.layout()
        guard let view = documentView as? NSTextView else { return }
        let width = max(contentSize.width, requiredWidth)
        if abs(view.frame.width - width) > 0.5 { view.frame.size.width = width }
        if abs(view.minSize.height - contentSize.height) > 0.5 { view.minSize.height = contentSize.height }
    }
}

private struct DiffTextView: NSViewRepresentable {
    let text: String

    final class Coordinator {
        var lastRenderedKey: String?
    }

    func makeCoordinator() -> Coordinator { Coordinator() }

    func makeNSView(context: Context) -> DiffScrollView {
        let scroll = DiffScrollView()
        scroll.hasVerticalScroller = true
        scroll.hasHorizontalScroller = true
        let view = NSTextView(usingTextLayoutManager: true)
        view.isEditable = false
        view.isHorizontallyResizable = false
        view.autoresizingMask = []
        view.maxSize = NSSize(width: CGFloat.greatestFiniteMagnitude, height: .greatestFiniteMagnitude)
        scroll.documentView = view
        return scroll
    }

    func updateNSView(_ scroll: DiffScrollView, context: Context) {
        guard context.coordinator.lastRenderedKey != text else { return }
        context.coordinator.lastRenderedKey = text
        guard let view = scroll.documentView as? NSTextView else { return }
        let attributes: [NSAttributedString.Key: Any] = [
            .font: NSFont.monospacedSystemFont(ofSize: 11, weight: .regular),
            .foregroundColor: NSColor.labelColor
        ]
        let storage = NSTextStorage(string: text, attributes: attributes)
        var widestLine = ""
        var widestScore = 0
        var combined = false
        storage.beginEditing()
        (text as NSString).enumerateSubstrings(in: NSRange(location: 0, length: storage.length), options: .byLines) { line, range, _, _ in
            guard let line else { return }
            let score = line.utf8.reduce(0) { $0 + ($1 == 9 ? 6 : 1) }
            if score > widestScore { widestScore = score; widestLine = line }
            let color: NSColor
            if line.hasPrefix("diff --git") { combined = false; color = .systemBlue }
            else if line.hasPrefix("diff --cc") || line.hasPrefix("diff --combined") { combined = true; color = .systemBlue }
            else if line.hasPrefix("@@") { color = .systemPurple }
            else if (line.hasPrefix("+") && !line.hasPrefix("+++")) || (combined && line.hasPrefix(" +")) { color = .systemGreen }
            else if (line.hasPrefix("-") && !line.hasPrefix("---")) || (combined && line.hasPrefix(" -")) { color = .systemRed }
            else { return }
            storage.addAttribute(.foregroundColor, value: color, range: range)
        }
        storage.endEditing()
        let padding = view.textContainer?.lineFragmentPadding ?? 5
        let measured = widestLine.isEmpty ? 0 : (widestLine as NSString).size(withAttributes: attributes).width
        scroll.requiredWidth = ceil(measured) + 2 * padding
        view.frame.size.width = max(scroll.contentSize.width, scroll.requiredWidth)
        view.textContentStorage?.textStorage = storage
        view.scroll(.zero)
    }
}
