import Foundation

public func providerName(_ provider: Skid_V1_Provider) -> String {
    switch provider {
    case .codex: "codex"
    case .claude: "claude"
    case .agy: "agy"
    default: "unknown"
    }
}

public func shortPath(_ path: String) -> String {
    for prefix in ["/Users/", "/home/"] where path.hasPrefix(prefix) {
        let rest = path.dropFirst(prefix.count)
        return "~" + rest.drop(while: { $0 != "/" })
    }
    return path
}

public func waitingWord(for interaction: Skid_V1_Interaction?) -> String {
    switch interaction?.kind {
    case .question: "question"
    case .planExit: "plan"
    default: "allow?"
    }
}

public func formatElapsed(seconds: Int) -> String {
    let seconds = max(0, seconds)
    return String(format: "%d:%02d", seconds / 60, seconds % 60)
}

public extension Skid_V1_SessionEvent {
    var affectsFeed: Bool {
        switch payload {
        case .message(let message): !message.partial
        case .usageUpdated, .titleUpdated, .nativeIDBound, .worktreeBound, nil: false
        default: true
        }
    }
}

public extension Skid_V1_Session {
    var pendingCard: Skid_V1_Interaction? { pendingInteractions.first(where: \.isBlocking) ?? pendingInteractions.first }
    var displayTitle: String { title.isEmpty ? sessionID : title }
    var isTerminal: Bool { phase == .ended || phase == .failed }
    var hasReusableCwd: Bool { !cwd.isEmpty && !(isTerminal && nativeID.isEmpty) }
    var isOpen: Bool { !isTerminal && phase != .closing }
    var hasActiveTurn: Bool { phase == .working || phase == .awaitingInteraction }
    var canCompose: Bool { isOpen || (isTerminal && !nativeID.isEmpty) }
    var canSendMessage: Bool { canCompose && phase != .starting }
    var canChangeSettings: Bool { provider == .claude || !hasActiveTurn }
}

public struct SessionTreeNode: Identifiable, Sendable {
    public let session: Skid_V1_Session
    public let parent: Skid_V1_Session?
    public let depth: Int
    public var id: String { session.sessionID }
}

public enum SidebarRow: Identifiable, Sendable {
    case session(SessionTreeNode)
    case finishedToggle(parentID: String, depth: Int, count: Int, expanded: Bool)

    public var id: String {
        switch self {
        case .session(let node): node.id
        case .finishedToggle(let parentID, _, _, _): "finished:\(parentID)"
        }
    }
}

public struct SessionTree: Sendable {
    public let rows: [SidebarRow]
    public let settledRootSessions: [Skid_V1_Session]
}

public func buildSessionTree(sessions: [Skid_V1_Session], selectedID: String?, expandedFinishedParents: Set<String>) -> SessionTree {
    let ordered = sessions.sorted { ($0.createdAtUnixMs, $0.sessionID) < ($1.createdAtUnixMs, $1.sessionID) }
    let liveIDs = Set(ordered.lazy.filter { !$0.isTerminal }.map(\.sessionID))
    let roots = ordered.filter { !liveIDs.contains($0.parentID) }
    let children = Dictionary(grouping: ordered, by: \.parentID)
    var rows: [SidebarRow] = []
    func append(_ session: Skid_V1_Session, parent: Skid_V1_Session?, depth: Int) {
        rows.append(.session(.init(session: session, parent: parent, depth: depth)))
        let id = session.sessionID
        guard liveIDs.contains(id), let family = children[id] else { return }
        let childDepth = depth + 1
        var finished: [Skid_V1_Session] = []
        for child in family {
            if liveIDs.contains(child.sessionID) || child.unread {
                append(child, parent: session, depth: childDepth)
            } else { finished.append(child) }
        }
        guard !finished.isEmpty else { return }
        let expanded = expandedFinishedParents.contains(id)
        rows.append(.finishedToggle(parentID: id, depth: childDepth, count: finished.count, expanded: expanded))
        for child in finished where expanded || child.sessionID == selectedID {
            append(child, parent: session, depth: childDepth)
        }
    }
    for root in roots where liveIDs.contains(root.sessionID) { append(root, parent: nil, depth: 0) }
    let settled = roots.filter { !liveIDs.contains($0.sessionID) }.sorted {
        if $0.updatedAtUnixMs != $1.updatedAtUnixMs { return $0.updatedAtUnixMs > $1.updatedAtUnixMs }
        return $0.sessionID < $1.sessionID
    }
    return SessionTree(rows: rows, settledRootSessions: settled)
}

public func childDifferenceSubtitle(child: Skid_V1_Session, parent: Skid_V1_Session) -> String {
    [child.hostID != parent.hostID ? child.hostID : "", child.provider != parent.provider ? providerName(child.provider) : ""]
        .filter { !$0.isEmpty }.joined(separator: " · ")
}

public func sessionMatchesQuery(_ session: Skid_V1_Session, query: String) -> Bool {
    let query = query.trimmingCharacters(in: .whitespacesAndNewlines)
    return query.isEmpty || [session.title, session.hostID, session.profileKey, providerName(session.provider), session.cwd, session.worktreePath]
        .contains { $0.localizedCaseInsensitiveContains(query) }
}

public struct ToolStep: Identifiable, Sendable {
    public let id: Int64
    public private(set) var toolName = ""
    public private(set) var summary = ""
    public private(set) var inputJSON = ""
    public private(set) var outputJSON = ""
    public private(set) var status: Skid_V1_ToolCallStatus = .unspecified

    public var label: String {
        [toolName.isEmpty ? "tool" : toolName, summary].filter { !$0.isEmpty }.joined(separator: " ")
    }

    public var displayLabel: String { label + (status == .failed ? " · failed" : "") }

    fileprivate mutating func update(_ tool: Skid_V1_ToolCallEvent) {
        if toolName.isEmpty { toolName = tool.toolName }
        if summary.isEmpty { summary = tool.summary }
        status = tool.status
        if status == .completed || status == .failed {
            if !tool.detailJson.isEmpty { outputJSON = tool.detailJson }
        } else if !tool.detailJson.isEmpty { inputJSON = tool.detailJson }
    }
}

public struct WorkRun: Identifiable, Sendable {
    public let id: Int64
    public fileprivate(set) var steps: [ToolStep] = []
    public fileprivate(set) var thoughts: [String] = []
    public fileprivate(set) var isRunning = false

    public var summary: String {
        guard !steps.isEmpty else { return isRunning ? "thinking …" : "thinking" }
        let count = "\(steps.count) \(steps.count == 1 ? "step" : "steps")"
        if isRunning, let active = steps.last(where: { $0.status == .inProgress || $0.status == .pending }) {
            return "\(count) · running \(active.label)"
        }
        var names: [String] = []
        var counts: [String: Int] = [:]
        var failed = 0
        for step in steps {
            let name = step.toolName.isEmpty ? "tool" : step.toolName
            if counts[name] == nil { names.append(name) }
            counts[name, default: 0] += 1
            if step.status == .failed { failed += 1 }
        }
        var details = [count] + names.map { "\($0) \(counts[$0, default: 0])" }
        if failed > 0 { details.append("\(failed) failed") }
        return details.joined(separator: " · ")
    }
}

public struct ChildReportRef: Sendable {
    public let sessionID: String
    public let displayLabel: String

    fileprivate init?(_ text: String) {
        guard let match = text.wholeMatch(of: /session (\S+) \(([\s\S]*)\) (failed|ended)/) else { return nil }
        sessionID = String(match.1)
        displayLabel = "\(match.2.isEmpty ? sessionID : String(match.2)) · \(match.3)"
    }
}

public struct FeedItem: Identifiable, Sendable {
    public enum Content: Sendable {
        case message(Skid_V1_MessageEvent), work(WorkRun), childReport(ChildReportRef)
        case plan(markdown: String, status: String)
        case receipt(String), error(String), exit(Skid_V1_SessionExitedEvent), turnFooter
    }
    public let id: Int64
    public fileprivate(set) var content: Content
    public fileprivate(set) var elapsedSeconds: Int?
}

private func dispositionWord(_ disposition: Skid_V1_InteractionDisposition, plan: Bool = false) -> String {
    switch disposition {
    case .accepted: plan ? "approved" : "allowed"
    case .declined: plan ? "rejected" : "denied"
    case .answered: "answered"
    case .cancelled: "cancelled"
    case .expired: "expired"
    default: "pending"
    }
}

public func buildFeedItems(events: [Skid_V1_SessionEvent]) -> [FeedItem] {
    buildFeed(orderedEvents: events.sorted { $0.seq < $1.seq }).items
}

func buildFeed(orderedEvents events: [Skid_V1_SessionEvent]) -> (items: [FeedItem], openTurn: Skid_V1_SessionEvent?) {
    // An approval or a prose message can separate a tool's input from its output.
    var firstToolSeq: [String: Int64] = [:]
    var steps: [Int64: ToolStep] = [:]
    var lastTurnBoundary: Int64 = 0
    for event in events {
        switch event.payload {
        case .toolCall(let tool):
            let seq = event.itemID.isEmpty ? event.seq : firstToolSeq[event.itemID] ?? event.seq
            if !event.itemID.isEmpty { firstToolSeq[event.itemID] = seq }
            steps[seq, default: ToolStep(id: seq)].update(tool)
        case .turnLifecycle, .sessionExited:
            firstToolSeq.removeAll()
            lastTurnBoundary = event.seq
        default: break
        }
    }
    var items: [FeedItem] = []
    var run: WorkRun?
    var opened: [String: (index: Int, details: [String])] = [:]
    var turnStart: Skid_V1_SessionEvent?
    func flush() {
        if let run { items.append(.init(id: run.id, content: .work(run))) }
        run = nil
    }
    for event in events where event.affectsFeed {
        let content: FeedItem.Content
        switch event.payload {
        case .toolCall:
            guard let step = steps[event.seq] else { continue }
            if run == nil { run = WorkRun(id: event.seq) }
            run?.steps.append(step)
            if event.seq > lastTurnBoundary && (step.status == .inProgress || step.status == .pending) { run?.isRunning = true }
            continue
        case .message(let message) where message.role == .thought:
            if run == nil { run = WorkRun(id: event.seq) }
            run?.thoughts.append(message.text)
            continue
        default: break
        }
        flush()
        switch event.payload {
        case .message(let message):
            if message.role == .childReport, let ref = ChildReportRef(message.text) { content = .childReport(ref) }
            else { content = .message(message) }
        case .interactionOpened(let prompt):
            let details = [prompt.permission.toolName, prompt.permission.summary].filter { !$0.isEmpty }
            opened[prompt.providerRequestID] = (items.count, details)
            if case .planExit(let plan) = prompt.kind, !plan.planMarkdown.isEmpty {
                content = .plan(markdown: plan.planMarkdown, status: "plan")
            } else { content = .receipt(([waitingWord(for: prompt)] + details).joined(separator: " · ")) }
        case .interactionResolved(let resolution):
            let word = dispositionWord(resolution.disposition)
            if let open = opened.removeValue(forKey: resolution.providerRequestID) {
                if case .plan(let markdown, _) = items[open.index].content {
                    items[open.index].content = .plan(markdown: markdown, status: dispositionWord(resolution.disposition, plan: true))
                } else { items[open.index].content = .receipt(([word] + open.details).joined(separator: " · ")) }
                continue
            }
            content = .receipt(word)
        case .turnLifecycle(let turn):
            if turn.started { turnStart = event }
            else if let start = turnStart, start.turnID == event.turnID {
                let seconds = Int(max(0, event.tsUnixMs - start.tsUnixMs) / 1000)
                if case .message(let msg) = items.last?.content, msg.role == .assistant,
                   let last = items.indices.last, items[last].id > start.seq {
                    items[last].elapsedSeconds = seconds
                } else { items.append(.init(id: event.seq, content: .turnFooter, elapsedSeconds: seconds)) }
                turnStart = nil
            }
            continue
        case .error(let error): content = .error(error.message)
        case .sessionExited(let exit):
            opened.removeAll()
            turnStart = nil
            content = .exit(exit)
        default: continue
        }
        items.append(.init(id: event.seq, content: content))
    }
    if let tail = run, tail.steps.isEmpty, tail.id > lastTurnBoundary { run?.isRunning = true }
    flush()
    return (items, turnStart)
}
