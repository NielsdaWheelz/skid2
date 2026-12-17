import Foundation
import Observation

public enum ConnectionState: Sendable, Equatable {
    case connecting, connected
    case reconnecting(String)
}

public struct SkidNotice: Sendable, Equatable {
    public enum Kind: Sendable, Equatable {
        case interactionOpened(Skid_V1_Interaction)
        case turnCompleted
        case error(String)
        case sessionExited(ok: Bool, reason: String)
    }

    public let seq: Int64
    public let sessionID: String
    public let sessionTitle: String
    public let kind: Kind
}

public enum SkidStoreEvent: Sendable {
    case stateChanged(partialsOnly: Bool)
    case notice(SkidNotice)
    case sessionsChanged(oldSelected: Skid_V1_Session?, isSnapshot: Bool)
    case hostUpdated(Skid_V1_HostInfo)
}

extension Skid_V1_SessionEvent {
    func isAttention(isChild: Bool) -> Bool {
        switch payload {
        case .error, .interactionOpened: true
        case .sessionExited(let exit): !isChild || !exit.ok
        default: false
        }
    }
}

public enum History: Equatable, Sendable {
    case incomplete, loading(Task<Void, Never>), complete
}

public struct MarkReadKey: Equatable, Sendable {
    public let visitID: Int
    public let readSeq: Int64
    public let eligible: Bool
}

public struct LiveNarration: Equatable, Sendable {
    public let text: String
    public let isThought: Bool
}

@MainActor @Observable public final class SkidStore {
    public let client: SkidClient
    private let pageSize: UInt32
    private let reconnectDelay: Duration
    private let onEvent: @MainActor (SkidStoreEvent) -> Void

    public private(set) var connection: ConnectionState = .connecting
    public private(set) var hosts: [RawUTF8: Skid_V1_HostInfo] = [:]
    public private(set) var sessions: [String: Skid_V1_Session] = [:]
    public private(set) var liveNarration: [String: LiveNarration] = [:]
    public private(set) var quotas: [Skid_V1_ProfileQuota] = []
    public private(set) var selectedSessionID: String?
    public private(set) var visitID = 0
    @ObservationIgnored private(set) var streamSeq: Int64 = 0
    public private(set) var visitUnreadAnchor: Int64?
    public private(set) var selectedEvents: [Skid_V1_SessionEvent] = []
    public private(set) var selectedEventsRevision = 0
    public private(set) var selectedPartials: [Skid_V1_MessageRole: String] = [:]
    public private(set) var history = History.incomplete
    public private(set) var feed = TurnFeed()

    public init(client: SkidClient, pageSize: UInt32 = 500, reconnectDelay: Duration = .milliseconds(500),
                onEvent: @escaping @MainActor (SkidStoreEvent) -> Void) {
        self.client = client
        self.pageSize = pageSize
        self.reconnectDelay = reconnectDelay
        self.onEvent = onEvent
    }

    public var selectedSession: Skid_V1_Session? { selectedSessionID.flatMap { sessions[$0] } }
    public var sortedHosts: [Skid_V1_HostInfo] { hosts.values.sorted { $0.hostID.utf8.lexicographicallyPrecedes($1.hostID.utf8) } }

    public var unreadBelowCount: Int {
        guard let session = selectedSession, session.unread else { return 0 }
        return feed.unreadCount(after: session.readSeq, isChild: !session.parentID.isEmpty)
    }

    public var unreadDividerTarget: DividerTarget? {
        guard history == .complete, let session = selectedSession, let anchor = visitUnreadAnchor else { return nil }
        return feed.divider(after: anchor, isChild: !session.parentID.isEmpty)
    }

    public func markReadKey(isTranscriptVisible: Bool, isNearBottom: Bool, pendingScrollToDivider: Bool) -> MarkReadKey {
        let session = selectedSession
        let readSeq = session?.readSeq ?? 0
        // A migrated root can still be unread from pre-v4 commentary.
        let eligible = connection == .connected && history == .complete && session?.unread == true &&
            isTranscriptVisible && isNearBottom && !pendingScrollToDivider &&
            (feed.attentionSeq > readSeq || (session?.parentID.isEmpty == true &&
                (selectedEvents.last(where: { $0.scopeID.isEmpty })?.seq ?? 0) > readSeq))
        return MarkReadKey(visitID: visitID, readSeq: readSeq, eligible: eligible)
    }

    public func children(of id: String) -> [Skid_V1_Session] {
        sessions.values.filter { $0.parentID == id }.sorted {
            ($0.createdAtUnixMs, $0.sessionID) < ($1.createdAtUnixMs, $1.sessionID)
        }
    }

    public func run() async {
        defer {
            if case .loading(let task) = history {
                task.cancel()
                history = .incomplete
                onEvent(.stateChanged(partialsOnly: false))
            }
        }
        var request = Skid_V1_SubscribeEventsRequest()
        request.snapshot.includeEnded = true
        request.snapshot.endedLimit = 200
        var backoff = reconnectDelay
        while !Task.isCancelled {
            var reason = "event stream ended"
            var immediateReconnect = false
            do {
                for try await frame in client.subscribeEvents(request) {
                    if Task.isCancelled { break }
                    guard let update = frame.update else { continue }
                    if case .snapshot = update { backoff = reconnectDelay }
                    if let resync = receive(update) {
                        reason = resync
                        immediateReconnect = true
                        break
                    }
                }
            } catch {
                reason = error.localizedDescription
                // A rejected initial hub belongs back in the URL field. A lost stream keeps its visit.
                if connection == .connecting {
                    switch error {
                    case SkidError.refusal, SkidError.rpc("unauthenticated", _), SkidError.rpc("permission_denied", _),
                         SkidError.http(401, _), SkidError.http(403, _), SkidError.http(404, _):
                        connection = .reconnecting(reason)
                        onEvent(.stateChanged(partialsOnly: false))
                        return
                    default: break
                    }
                }
            }
            connection = .reconnecting(reason)
            selectedPartials.removeAll()
            onEvent(.stateChanged(partialsOnly: false))
            if Task.isCancelled { break }
            if !immediateReconnect { await waitForRetry(&backoff) }
        }
    }

    @discardableResult
    func receive(_ update: Skid_V1_SubscribeEventsResponse.OneOf_Update) -> String? {
        switch update {
        case .snapshot(let snap):
            let oldSelected = selectedSession
            liveNarration.removeAll()
            streamSeq = snap.latestSeq
            hosts = Dictionary(uniqueKeysWithValues: snap.hosts.map { (RawUTF8($0.hostID), $0) })
            sessions = Dictionary(uniqueKeysWithValues: snap.sessions.map { ($0.sessionID, $0) })
            quotas = snap.quotas.sorted { $0.profileKey.utf8.lexicographicallyPrecedes($1.profileKey.utf8) }
            connection = .connected
            if selectedSession == nil {
                if selectedSessionID != nil { clearSelection(to: nil) }
            } else if let id = selectedSessionID {
                refoldIfChanged(from: oldSelected)
                startHistoryLoad(id: id)
            }
            onEvent(.sessionsChanged(oldSelected: oldSelected, isSnapshot: true))
        case .hostUpdated(let host):
            hosts[RawUTF8(host.hostID)] = host
            quotas.removeAll { quota in
                !hosts.values.contains { host in
                    host.profiles.contains {
                        $0.key.utf8.elementsEqual(quota.profileKey.utf8) && $0.provider == quota.provider && $0.unavailableReason.isEmpty
                    }
                }
            }
            onEvent(.hostUpdated(host))
        case .quotaUpdated(let quota):
            quotas.removeAll { $0.profileKey.utf8.elementsEqual(quota.profileKey.utf8) }
            quotas.append(quota)
            quotas.sort { $0.profileKey.utf8.lexicographicallyPrecedes($1.profileKey.utf8) }
        case .sessionUpsert(let session):
            let oldSelected = selectedSession
            sessions[session.sessionID] = session
            refoldIfChanged(from: oldSelected)
            onEvent(.sessionsChanged(oldSelected: oldSelected, isSnapshot: false))
        case .readUpdated(let read):
            if var session = sessions[read.sessionID] {
                let oldSelected = selectedSession
                let changed = session.unread != read.unread
                session.readSeq = read.readSeq
                session.unread = read.unread
                sessions[read.sessionID] = session
                if changed { onEvent(.sessionsChanged(oldSelected: oldSelected, isSnapshot: false)) }
            }
        case .event(let event):
            receive(event)
            return nil
        case .resyncRequired(let resync): return resync.reason
        }
        onEvent(.stateChanged(partialsOnly: false))
        return nil
    }

    private func receive(_ event: Skid_V1_SessionEvent) {
        let selected = event.sessionID == selectedSessionID
        if !event.scopeID.isEmpty {
            if event.message.partial { return }
            streamSeq = event.seq
            if selected, mergeSelectedEvents([event]) { onEvent(.stateChanged(partialsOnly: false)) }
            return
        }
        if case .message(let message) = event.payload, message.partial {
            if selected {
                selectedPartials[message.role, default: ""] += message.text
                onEvent(.stateChanged(partialsOnly: true))
            }
            return
        }
        if case .message(let message) = event.payload, message.role == .thought || message.role == .assistant,
           !message.text.allSatisfy(\.isWhitespace) {
            liveNarration[event.sessionID] = LiveNarration(text: message.text, isThought: message.role == .thought)
        }
        streamSeq = event.seq
        let session = sessions[event.sessionID]
        var staleTurnEnd = false, completedTurn = false
        if case .turnLifecycle(let turn) = event.payload {
            staleTurnEnd = !turn.started && session.map { !$0.activeTurnID.utf8.elementsEqual(event.turnID.utf8) } == true
            completedTurn = !turn.started && !event.turnID.isEmpty && !staleTurnEnd
            if turn.started || completedTurn { liveNarration.removeValue(forKey: event.sessionID) }
            if !event.turnID.isEmpty && !staleTurnEnd {
                sessions[event.sessionID]?.activeTurnID = turn.started ? event.turnID : ""
                sessions[event.sessionID]?.activeTurnStartedAtUnixMs = turn.started ? max(0, event.tsUnixMs) : 0
            }
        }
        if case .sessionExited = event.payload {
            liveNarration.removeValue(forKey: event.sessionID)
            sessions[event.sessionID]?.activeTurnID = ""
            sessions[event.sessionID]?.activeTurnStartedAtUnixMs = 0
        }
        if let session, event.seq > session.readSeq,
           (completedTurn && session.parentID.isEmpty) || event.isAttention(isChild: !session.parentID.isEmpty) {
            sessions[event.sessionID]?.unread = true
        }
        if selected {
            if !mergeSelectedEvents([event]) { refoldIfChanged(from: session) }
            switch event.payload {
            case .message(let message): selectedPartials.removeValue(forKey: message.role)
            case .turnLifecycle where !event.turnID.isEmpty:
                if !staleTurnEnd || (session?.activeTurnID.isEmpty != false && feed.rows.contains(where: {
                    if case .turn(let turn) = $0 { turn.implicit && turn.end.seq == event.seq } else { false }
                })) { selectedPartials.removeAll() }
            case .sessionExited: selectedPartials.removeAll()
            default: break
            }
        }
        onEvent(.stateChanged(partialsOnly: false))
        let kind: SkidNotice.Kind
        switch event.payload {
        case .interactionOpened(let interaction): kind = .interactionOpened(interaction)
        case .turnLifecycle where completedTurn: kind = .turnCompleted
        case .error(let error): kind = .error(error.message)
        case .sessionExited(let exit): kind = .sessionExited(ok: exit.ok, reason: exit.reason)
        default: return
        }
        onEvent(.notice(SkidNotice(seq: event.seq, sessionID: event.sessionID, sessionTitle: session?.title ?? event.sessionID, kind: kind)))
    }

    private var unreadAnchor: Int64? {
        selectedSession.flatMap { $0.unread && $0.readSeq > 0 ? $0.readSeq : nil }
    }

    private func validatedUnreadAnchor(_ anchor: Int64?) -> Int64? {
        if let anchor, history == .complete, feed.attentionSeq <= anchor { return nil }
        return anchor
    }

    public func onTranscriptBecameVisible() {
        let anchor = validatedUnreadAnchor(visitUnreadAnchor ?? unreadAnchor)
        guard anchor != visitUnreadAnchor else { return }
        visitUnreadAnchor = anchor
        onEvent(.stateChanged(partialsOnly: false))
    }

    private func clearSelection(to id: String?) {
        if case .loading(let task) = history { task.cancel() }
        selectedSessionID = id
        visitID &+= 1
        visitUnreadAnchor = unreadAnchor
        history = .incomplete
        selectedEvents = []
        feed = TurnFeed()
        selectedPartials = [:]
    }

    public func selectSession(_ id: String?) {
        guard selectedSessionID != id else { return }
        clearSelection(to: id)
        if let id, connection == .connected { startHistoryLoad(id: id) }
        onEvent(.stateChanged(partialsOnly: false))
    }

    private func startHistoryLoad(id: String) {
        if case .loading(let task) = history { task.cancel() }
        // Only complete history permits skipping the prefix. Both walks stop at the stream watermark.
        let after = history == .complete ? selectedEvents.last?.seq ?? 0 : 0
        var before = min(streamSeq, Int64.max - 1) + 1
        history = .loading(Task {
            var retryWait = reconnectDelay
            while !Task.isCancelled {
                do {
                    let page = try await client.getEvents(.with {
                        $0.sessionID = id
                        $0.limit = pageSize
                        $0.afterSeq = after
                        $0.beforeSeq = before
                    })
                    guard !Task.isCancelled else { return }
                    retryWait = reconnectDelay
                    let merged = mergeSelectedEvents(page.events)
                    guard page.hasMore_p, let next = page.events.first?.seq else {
                        history = .complete
                        visitUnreadAnchor = validatedUnreadAnchor(visitUnreadAnchor)
                        onEvent(.stateChanged(partialsOnly: false))
                        return
                    }
                    if merged { onEvent(.stateChanged(partialsOnly: false)) }
                    before = next
                } catch SkidError.refusal {
                    if !Task.isCancelled {
                        history = .incomplete
                        onEvent(.stateChanged(partialsOnly: false))
                    }
                    return
                } catch { await waitForRetry(&retryWait) }
            }
        })
    }

    private func waitForRetry(_ delay: inout Duration) async {
        guard delay > .zero else { return }
        try? await Task.sleep(for: delay)
        delay = min(delay * 2, .seconds(5))
    }

    @discardableResult
    func mergeSelectedEvents(_ page: [Skid_V1_SessionEvent]) -> Bool {
        guard let first = page.first, let last = page.last else { return false }
        // A page contains every durable event for this session between its two cursors.
        let lower = selectedEvents.lastIndex { $0.seq < first.seq }.map { $0 + 1 } ?? 0
        let upper = selectedEvents[lower...].firstIndex { $0.seq > last.seq } ?? selectedEvents.endIndex
        let old = selectedEvents[lower..<upper]
        guard !old.elementsEqual(page) else { return false }
        let prior = lower > 0 ? selectedEvents[lower - 1].incarnation : first.incarnation
        let changed = page.contains { $0.incarnation != prior } ||
            !old.lazy.filter(\.affectsRootFeed).elementsEqual(page.lazy.filter(\.affectsRootFeed))
        selectedEvents.replaceSubrange(lower..<upper, with: page)
        selectedEventsRevision &+= 1
        if changed { refold() }
        return true
    }

    private func refoldIfChanged(from old: Skid_V1_Session?) {
        if old.map({ RawUTF8($0.activeTurnID) }) != selectedSession.map({ RawUTF8($0.activeTurnID) }) { refold() }
    }

    private func refold() {
        feed = fold(events: selectedEvents, activeTurnID: selectedSession?.activeTurnID ?? "",
                    isChild: selectedSession?.parentID.isEmpty == false, reusing: feed)
    }
}
