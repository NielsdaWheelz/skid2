import Foundation

public extension Skid_V1_Session {
    var isHumanOwned: Bool { clientLaunchKey.isEmpty }
    var isWaiting: Bool { isHumanOwned && phase == .awaitingInteraction }
    var answerableCard: Skid_V1_Interaction? {
        guard isHumanOwned, isOpen else { return nil }
        return pendingInteractions.first(where: \.isBlocking) ?? pendingInteractions.first
    }
    var hasUnackedAttention: Bool { attentionSeq > ackSeq }
    var needsMe: Bool { isWaiting || hasUnackedAttention }
    var effectiveDir: String { worktreePath.isEmpty ? cwd : worktreePath }
    var displayTitle: String { title.isEmpty ? sessionID : title }
    var isTerminal: Bool { phase == .ended || phase == .failed }
    var hasReusableCwd: Bool { !cwd.isEmpty && !(isTerminal && nativeID.isEmpty) }
    var isOpen: Bool { !isTerminal && phase != .closing }
    var hasActiveTurn: Bool { phase == .working || phase == .awaitingInteraction }
    var isStartingBirth: Bool { phase == .starting && nativeID.isEmpty }
    var canCompose: Bool { isHumanOwned && !nativeID.isEmpty && phase != .closing }
    var canSendMessage: Bool { canCompose && phase != .starting }
}

public func isWakeCandidate(_ session: Skid_V1_Session, hosts: [RawUTF8: Skid_V1_HostInfo]) -> Bool {
    guard !session.nativeID.isEmpty, let host = hosts[RawUTF8(session.hostID)], host.online else { return false }
    return host.profiles.contains {
        $0.key.utf8.elementsEqual(session.profileKey.utf8) && $0.provider == session.provider && $0.unavailableReason.isEmpty
    }
}

public enum SessionListRow: Equatable, Sendable {
    case session(id: String, depth: Int, matches: [NSRange])
    case scope(parentID: String, scopeID: RawUTF8, title: String, depth: Int)
    case finishedToggle(parentID: String, depth: Int, count: Int, expanded: Bool)
    case blankDraft
    case settledToggle(count: Int, expanded: Bool)
}

public enum LiveMembership: Equatable, Sendable { case settled, stub, live }

public struct FamilyRollup: Sendable {
    public fileprivate(set) var liveManaged = 0, liveNative = 0, waiting = 0, failed = 0
    public fileprivate(set) var membership: LiveMembership = .settled
}

public struct SessionListProjection: Sendable {
    public let rollups: [String: FamilyRollup]
    public let rows: [SessionListRow]
    public let waitingSessionOrder: [String]
}

public func buildSessionList(sessions: [String: Skid_V1_Session], selectedSessionID: String? = nil,
                             pinnedInLiveList: Bool = false, expandedFinishedParents: Set<String> = [],
                             showSettled: Bool = false, filterQuery: String = "") -> SessionListProjection {
    let ordered = sessions.values.sorted { ($0.createdAtUnixMs, $0.sessionID) < ($1.createdAtUnixMs, $1.sessionID) }
    let roots = ordered.filter { $0.parentID.isEmpty }
    let children = Dictionary(grouping: ordered, by: \.parentID)
    let query = filterQuery.trimmingCharacters(in: .whitespacesAndNewlines)
    var selectedPath: Set<String> = []
    var rollups: [String: FamilyRollup] = [:]
    var waiting: [String] = []
    var rows: [SessionListRow] = []

    // Resolve independent live membership bottom-up. Ancestors of live descendants become stubs.
    func measure(_ session: Skid_V1_Session) -> FamilyRollup {
        let id = session.sessionID
        if id == selectedSessionID { selectedPath.insert(id) }
        var total = FamilyRollup()
        if session.isWaiting {
            waiting.append(id)
            total.waiting = 1
        }
        for child in children[id] ?? [] {
            let family = measure(child)
            total.liveManaged += family.liveManaged + (child.isTerminal ? 0 : 1)
            total.liveNative += family.liveNative
            total.waiting += family.waiting
            total.failed += family.failed
            if family.membership != .settled { total.membership = .stub }
            if selectedPath.contains(child.sessionID) { selectedPath.insert(id) }
        }
        if session.isOpen || session.needsMe || (session.isHumanOwned && !session.pendingInputs.isEmpty) ||
            (pinnedInLiveList && id == selectedSessionID) {
            total.membership = .live
            total.liveNative += session.activeScopes.count
            if session.phase == .failed { total.failed += 1 }
        }
        rollups[id] = total
        return total
    }
    for root in roots { _ = measure(root) }

    func inLiveTree(_ session: Skid_V1_Session) -> Bool { rollups[session.sessionID]?.membership != .settled }

    func append(_ session: Skid_V1_Session, depth: Int, expanded: Bool = false) {
        let id = session.sessionID
        let matches = matchRanges(in: session.displayTitle, query: query)
        if query.isEmpty || !matches.isEmpty { rows.append(.session(id: id, depth: depth, matches: matches)) }
        if query.isEmpty {
            for scope in session.activeScopes {
                rows.append(.scope(parentID: id, scopeID: RawUTF8(scope.scopeID),
                                   title: scopeTitle(scope.label, scope.model, fallback: scope.scopeID), depth: depth + 1))
            }
        }
        var finished: [Skid_V1_Session] = []
        for child in children[id] ?? [] {
            if inLiveTree(child) { append(child, depth: depth + 1) }
            else { finished.append(child) }
        }
        let show = inLiveTree(session) ? expandedFinishedParents.contains(id) : expanded
        if inLiveTree(session) && !finished.isEmpty && query.isEmpty {
            rows.append(.finishedToggle(parentID: id, depth: depth + 1, count: finished.count, expanded: show))
        }
        for child in finished where show || selectedPath.contains(child.sessionID) || !query.isEmpty {
            append(child, depth: depth + 1, expanded: show)
        }
    }

    for root in roots where inLiveTree(root) { append(root, depth: 0) }
    if query.isEmpty { rows.append(.blankDraft) }
    let settled = roots.filter { !inLiveTree($0) }.sorted {
        if $0.updatedAtUnixMs != $1.updatedAtUnixMs { return $0.updatedAtUnixMs > $1.updatedAtUnixMs }
        return $0.sessionID < $1.sessionID
    }
    if query.isEmpty && !settled.isEmpty { rows.append(.settledToggle(count: settled.count, expanded: showSettled)) }
    for root in settled where showSettled || selectedPath.contains(root.sessionID) || !query.isEmpty {
        append(root, depth: 0, expanded: showSettled)
    }
    return SessionListProjection(rollups: rollups, rows: rows, waitingSessionOrder: waiting)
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
