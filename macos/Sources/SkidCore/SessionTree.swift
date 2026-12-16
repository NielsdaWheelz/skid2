import Foundation

public extension Skid_V1_Session {
    var pendingCard: Skid_V1_Interaction? {
        guard isOpen else { return nil }
        return pendingInteractions.first(where: \.isBlocking) ?? pendingInteractions.first
    }
    var effectiveDir: String { worktreePath.isEmpty ? cwd : worktreePath }
    var displayTitle: String { title.isEmpty ? sessionID : title }
    var isTerminal: Bool { phase == .ended || phase == .failed }
    var hasReusableCwd: Bool { !cwd.isEmpty && !(isTerminal && nativeID.isEmpty) }
    var isOpen: Bool { !isTerminal && phase != .closing }
    var hasActiveTurn: Bool { phase == .working || phase == .awaitingInteraction }
    var canCompose: Bool { isOpen || (isTerminal && !nativeID.isEmpty) }
    var canSendMessage: Bool { canCompose && phase != .starting }
    var canChangeSettings: Bool { provider == .claude || !hasActiveTurn }
}

public func hasLiveDescendants(of sessionID: String, in sessions: [String: Skid_V1_Session]) -> Bool {
    sessions.values.contains { child in
        child.parentID == sessionID && (!child.isTerminal || hasLiveDescendants(of: child.sessionID, in: sessions))
    }
}

public func computeLiveIDs(sessions: [String: Skid_V1_Session], selectedSessionID: String?,
                           pinnedInLiveList: Bool) -> Set<String> {
    var live = Set(sessions.values.lazy.filter { !$0.isTerminal || ($0.phase == .failed && $0.unread) }.map(\.sessionID))
    if pinnedInLiveList, let selectedSessionID, sessions[selectedSessionID] != nil { live.insert(selectedSessionID) }
    for _ in 0..<4 {
        let count = live.count
        for s in sessions.values where s.unread && live.contains(s.parentID) { live.insert(s.sessionID) }
        if count == live.count { break }
    }
    return live
}

public func isWakeCandidate(_ session: Skid_V1_Session, hosts: [RawUTF8: Skid_V1_HostInfo]) -> Bool {
    guard !session.nativeID.isEmpty, let host = hosts[RawUTF8(session.hostID)], host.online else { return false }
    return host.profiles.contains {
        $0.key.utf8.elementsEqual(session.profileKey.utf8) && $0.provider == session.provider && $0.unavailableReason.isEmpty
    }
}

public enum SessionListRow: Equatable, Sendable {
    case session(id: String, depth: Int, matches: [NSRange])
    case finishedToggle(parentID: String, depth: Int, count: Int, expanded: Bool)
    case blankDraft
    case settledToggle(count: Int, expanded: Bool)
}

public struct SessionListProjection: Sendable {
    public let liveIDs: Set<String>
    public let rows: [SessionListRow]
    public let waitingSessionOrder: [String]
}

public func buildSessionList(sessions: [String: Skid_V1_Session], selectedSessionID: String? = nil,
                             pinnedInLiveList: Bool = false, expandedFinishedParents: Set<String> = [],
                             showSettled: Bool = false, filterQuery: String = "") -> SessionListProjection {
    let live = computeLiveIDs(sessions: sessions, selectedSessionID: selectedSessionID, pinnedInLiveList: pinnedInLiveList)
    let ordered = sessions.values.sorted { ($0.createdAtUnixMs, $0.sessionID) < ($1.createdAtUnixMs, $1.sessionID) }
    let roots = ordered.filter { !live.contains($0.parentID) }
    let children = Dictionary(grouping: ordered, by: \.parentID)
    let query = filterQuery.trimmingCharacters(in: .whitespacesAndNewlines)
    var rows: [SessionListRow] = []
    var waiting: [String] = []

    func append(_ session: Skid_V1_Session, depth: Int) {
        let id = session.sessionID
        if session.pendingCard != nil { waiting.append(id) }
        let matches = matchRanges(in: session.displayTitle, query: query)
        if query.isEmpty || !matches.isEmpty {
            rows.append(.session(id: id, depth: depth, matches: matches))
        }
        // Filtering hides a row, never its subtree or its place in the waiting cycle.
        guard live.contains(id), let family = children[id] else { return }
        for child in family where live.contains(child.sessionID) { append(child, depth: depth + 1) }
        let finished = family.filter { !live.contains($0.sessionID) }
        guard !finished.isEmpty else { return }
        let expanded = expandedFinishedParents.contains(id)
        if query.isEmpty {
            rows.append(.finishedToggle(parentID: id, depth: depth + 1, count: finished.count, expanded: expanded))
        }
        for child in finished where expanded || child.sessionID == selectedSessionID || !query.isEmpty {
            append(child, depth: depth + 1)
        }
    }

    for root in roots where live.contains(root.sessionID) { append(root, depth: 0) }
    if query.isEmpty { rows.append(.blankDraft) }
    let settled = roots.filter { !live.contains($0.sessionID) }.sorted {
        if $0.updatedAtUnixMs != $1.updatedAtUnixMs { return $0.updatedAtUnixMs > $1.updatedAtUnixMs }
        return $0.sessionID < $1.sessionID
    }
    if query.isEmpty && !settled.isEmpty { rows.append(.settledToggle(count: settled.count, expanded: showSettled)) }
    for root in settled where showSettled || root.sessionID == selectedSessionID || !query.isEmpty {
        append(root, depth: 0)
    }
    return SessionListProjection(liveIDs: live, rows: rows, waitingSessionOrder: waiting)
}

public enum ReturnOrigin: Equatable, Sendable {
    case session(String)
    case draft(originID: String?)
}

public func enterBlankDraft(selectedSessionID: String?, returnOrigin: ReturnOrigin?) -> ReturnOrigin? {
    selectedSessionID.map(ReturnOrigin.session) ?? returnOrigin
}

public func jumpToWaiting(selectedSessionID: String?, nextID: String, returnOrigin: ReturnOrigin?) -> ReturnOrigin? {
    guard let selectedSessionID else {
        if case .session(let origin) = returnOrigin { return .draft(originID: origin) }
        return .draft(originID: nil)
    }
    if selectedSessionID == nextID { return returnOrigin }
    if returnOrigin == .session(nextID) { return nil }
    return returnOrigin ?? .session(selectedSessionID)
}

public func escapeReturn(selectedSessionID: String?, returnOrigin: ReturnOrigin?, draftIsEmpty: Bool)
    -> (selectedSessionID: String?, returnOrigin: ReturnOrigin?)? {
    switch returnOrigin {
    case .session(let id) where selectedSessionID != nil || draftIsEmpty: return (id, nil)
    case .draft(let id): return (nil, id.map(ReturnOrigin.session))
    default: return nil
    }
}

public func reconcileReturnOrigin(_ origin: ReturnOrigin?, selectedSessionID: String?,
                                  sessions: [String: Skid_V1_Session]) -> ReturnOrigin? {
    switch origin {
    case .session(let id): return sessions[id] == nil ? nil : origin
    case .draft(let id) where selectedSessionID != nil:
        return .draft(originID: id.flatMap { sessions[$0]?.sessionID })
    default: return nil
    }
}
