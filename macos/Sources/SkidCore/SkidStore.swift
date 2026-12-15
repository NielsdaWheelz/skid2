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

@MainActor @Observable public final class SkidStore {
    public let client: SkidClient
    public private(set) var connection: ConnectionState = .connecting
    public private(set) var hosts: [String: Skid_V1_HostInfo] = [:]
    public private(set) var sessions: [String: Skid_V1_Session] = [:]
    public private(set) var quotas: [Skid_V1_ProfileQuota] = []
    @ObservationIgnored private var latestSeq: Int64 = 0
    public private(set) var selectedSessionID: String?
    public private(set) var selectedInitialReadSeq: Int64?
    public private(set) var eventsVersion: UInt64 = 0
    public private(set) var liveCompletionCount: UInt64 = 0
    public private(set) var selectedEvents: [Skid_V1_SessionEvent] = []
    public var latestUsage: Skid_V1_UsageUpdatedEvent? {
        guard let id = selectedSessionID, let session = sessions[id] else { return nil }
        for event in selectedEvents.reversed() where session.isTerminal || event.incarnation == session.incarnation {
            if case .usageUpdated(let usage) = event.payload { return usage }
        }
        return nil
    }
    private var feed = buildFeed(orderedEvents: [])
    public var selectedFeedItems: [FeedItem] { feed.items }
    public var openTurn: Skid_V1_SessionEvent? {
        guard hasCompleteHistory, let turn = feed.openTurn, turn.incarnation == sessions[turn.sessionID]?.incarnation else { return nil }
        return turn
    }
    public private(set) var selectedPartials: [Skid_V1_MessageRole: String] = [:]
    private enum History { case incomplete, loading(Task<Void, Never>), complete }
    private var history = History.incomplete
    public var isLoadingHistory: Bool { if case .loading = history { true } else { false } }
    private var hasCompleteHistory: Bool { if case .complete = history { true } else { false } }

    @ObservationIgnored public var isForeground = false {
        didSet {
            guard isForeground != oldValue else { return }
            if isForeground {
                captureUnreadBoundary()
                markReadIfNeeded()
            } else { cancelMarkRead() }
        }
    }

    @ObservationIgnored public var onNotice: (@MainActor (SkidNotice) -> Void)?
    @ObservationIgnored public var onSessionsChanged: (@MainActor ([String: Skid_V1_Session]) -> Void)?
    @ObservationIgnored private let pageSize: UInt32
    @ObservationIgnored private let endedLimit: UInt32
    @ObservationIgnored private let reconnectDelay: Duration
    @ObservationIgnored private var markReadTask: Task<Void, Never>?
    @ObservationIgnored private(set) var lastMarkReadSent: Int64 = 0

    public init(client: SkidClient, pageSize: UInt32 = 500, endedLimit: UInt32 = 50, reconnectDelay: Duration = .milliseconds(500)) {
        self.client = client
        self.pageSize = pageSize
        self.endedLimit = endedLimit
        self.reconnectDelay = reconnectDelay
    }

    public var orderedPartials: [(role: Skid_V1_MessageRole, text: String)] {
        [.thought, .assistant].compactMap { role in
            selectedPartials[role].map { (role, $0) }
        }
    }

    public var sortedHosts: [Skid_V1_HostInfo] { hosts.values.sorted { $0.hostID < $1.hostID } }

    public var waitingCount: Int { sessions.values.count { $0.phase == .awaitingInteraction } }

    public var activeSessions: [Skid_V1_Session] {
        sessions.values.filter { !$0.isTerminal }.sorted {
            if $0.updatedAtUnixMs != $1.updatedAtUnixMs { return $0.updatedAtUnixMs > $1.updatedAtUnixMs }
            if $0.createdAtUnixMs != $1.createdAtUnixMs { return $0.createdAtUnixMs > $1.createdAtUnixMs }
            return $0.sessionID < $1.sessionID
        }
    }

    public func children(of id: String) -> [Skid_V1_Session] {
        sessions.values.filter { $0.parentID == id }.sorted {
            ($0.createdAtUnixMs, $0.sessionID) < ($1.createdAtUnixMs, $1.sessionID)
        }
    }

    public func nextAttentionSessionID() -> String? {
        let active = activeSessions
        let candidates = active.filter { $0.phase == .awaitingInteraction } + active.filter { $0.unread && $0.phase != .awaitingInteraction }
        guard let index = candidates.firstIndex(where: { $0.sessionID == selectedSessionID }) else { return candidates.first?.sessionID }
        guard candidates.count > 1 else { return nil }
        return candidates[(index + 1) % candidates.count].sessionID
    }

    public func acceptStarted(_ session: Skid_V1_Session) {
        if let current = sessions[session.sessionID],
           current.phase != .starting || current.incarnation != session.incarnation { return }
        sessions[session.sessionID] = session
    }

    public func run() async {
        defer {
            if case .loading(let task) = history { task.cancel(); history = .incomplete }
            if connection == .connected { connection = .reconnecting("connection reset") }
        }
        var request = Skid_V1_SubscribeEventsRequest()
        request.snapshot.includeEnded = true
        request.snapshot.endedLimit = endedLimit
        var backoff = reconnectDelay
        while !Task.isCancelled {
            var reason = "event stream ended"
            var immediateReconnect = false
            do {
                updates: for try await frame in client.subscribeEvents(request) {
                    if Task.isCancelled { break }
                    switch frame.update {
                    case .snapshot(let snap):
                        backoff = reconnectDelay
                        connection = .connected
                        hosts = Dictionary(snap.hosts.map { ($0.hostID, $0) }, uniquingKeysWith: { _, new in new })
                        sessions = Dictionary(snap.sessions.map { ($0.sessionID, $0) }, uniquingKeysWith: { _, new in new })
                        quotas = snap.quotas.sorted { $0.profileKey < $1.profileKey }
                        latestSeq = max(latestSeq, snap.latestSeq)
                        if let id = selectedSessionID {
                            if sessions[id] != nil {
                                if selectedInitialReadSeq == nil { captureUnreadBoundary() }
                                startHistoryLoad(id: id)
                            } else {
                                selectSession(nil)
                            }
                        }
                        onSessionsChanged?(sessions)
                    case .hostUpdated(let host):
                        hosts[host.hostID] = host
                        quotas.removeAll { q in !hosts.values.contains { $0.profiles.contains { $0.key == q.profileKey && $0.provider == q.provider && $0.unavailableReason.isEmpty } } }
                    case .quotaUpdated(let quota):
                        quotas.removeAll { $0.profileKey == quota.profileKey }
                        quotas.append(quota)
                        quotas.sort { $0.profileKey < $1.profileKey }
                    case .sessionUpsert(let session):
                        sessions[session.sessionID] = session
                        if session.sessionID == selectedSessionID { markReadIfNeeded() }
                        onSessionsChanged?(sessions)
                    case .readUpdated(let read):
                        if var session = sessions[read.sessionID] {
                            session.readSeq = read.readSeq
                            session.unread = read.unread
                            sessions[read.sessionID] = session
                        }
                    case .event(let event): receive(event)
                    case .resyncRequired(let resync):
                        reason = resync.reason
                        immediateReconnect = true
                        break updates
                    case nil: break
                    }
                }
            } catch { reason = error.localizedDescription }
            selectedPartials.removeAll()
            cancelMarkRead()
            if Task.isCancelled { break }
            connection = .reconnecting(reason)
            if !immediateReconnect { await waitForRetry(&backoff) }
        }
    }

    private func receive(_ event: Skid_V1_SessionEvent) {
        let selected = event.sessionID == selectedSessionID
        if case .message(let message) = event.payload, message.partial {
            if selected { selectedPartials[message.role, default: ""] += message.text }
            return
        }
        latestSeq = max(latestSeq, event.seq)
        if selected {
            switch event.payload {
            case .message(let message): selectedPartials.removeValue(forKey: message.role)
            case .turnLifecycle where !event.turnLifecycle.started, .sessionExited:
                liveCompletionCount &+= 1
                fallthrough
            case .toolCall, .turnLifecycle, .error: selectedPartials.removeAll()
            default: break
            }
            mergeSelectedEvents([event])
            markReadIfNeeded()
        }
        let session = sessions[event.sessionID]
        let kind: SkidNotice.Kind
        switch event.payload {
        case .interactionOpened(let interaction): kind = .interactionOpened(interaction)
        case .turnLifecycle(let turn) where !turn.started: kind = .turnCompleted
        case .error(let error): kind = .error(error.message)
        case .sessionExited(let exit) where session?.phase != .closing: kind = .sessionExited(ok: exit.ok, reason: exit.reason)
        default: return
        }
        onNotice?(SkidNotice(seq: event.seq, sessionID: event.sessionID, sessionTitle: session?.title ?? event.sessionID, kind: kind))
    }

    public func selectSession(_ id: String?) {
        guard selectedSessionID != id else { return }
        selectedSessionID = id
        liveCompletionCount = 0
        captureUnreadBoundary()
        if case .loading(let task) = history { task.cancel() }
        history = .incomplete
        cancelMarkRead()
        selectedEvents = []
        feed = buildFeed(orderedEvents: [])
        selectedPartials = [:]
        if let id, connection == .connected { startHistoryLoad(id: id) }
    }

    private func startHistoryLoad(id: String) {
        // Only a complete previous load gives us a gap-free forward cursor.
        let forwardOnly = hasCompleteHistory
        if case .loading(let task) = history { task.cancel() }
        var cursor = forwardOnly ? selectedEvents.last?.seq ?? 0 : Int64.max
        history = .loading(Task {
            var retryWait = reconnectDelay
            while !Task.isCancelled {
                do {
                    let page = try await client.getEvents(.with {
                        $0.sessionID = id
                        $0.limit = pageSize
                        if forwardOnly { $0.afterSeq = cursor } else { $0.beforeSeq = cursor }
                    })
                    guard !Task.isCancelled else { return }
                    retryWait = reconnectDelay
                    mergeSelectedEvents(page.events)
                    guard page.hasMore_p, let next = (forwardOnly ? page.events.last?.seq : page.events.first?.seq) else {
                        history = .complete
                        markReadIfNeeded()
                        return
                    }
                    cursor = next
                } catch SkidError.refusal {
                    if !Task.isCancelled { history = .incomplete }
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

    func mergeSelectedEvents(_ page: [Skid_V1_SessionEvent]) {
        guard let first = page.first, let last = page.last else { return }
        // A hub page contains every durable event for this session between its two cursors.
        let lower = selectedEvents.lastIndex { $0.seq < first.seq }.map { $0 + 1 } ?? 0
        let upper = selectedEvents[lower...].firstIndex { $0.seq > last.seq } ?? selectedEvents.endIndex
        let old = selectedEvents[lower..<upper]
        guard !old.elementsEqual(page) else { return }
        let changed = !old.lazy.filter(\.affectsFeed).elementsEqual(page.lazy.filter(\.affectsFeed))
        selectedEvents.replaceSubrange(lower..<upper, with: page)
        if changed {
            feed = buildFeed(orderedEvents: selectedEvents)
            eventsVersion &+= 1
        }
    }

    private func captureUnreadBoundary() {
        selectedInitialReadSeq = selectedSessionID.flatMap { sessions[$0] }.flatMap {
            $0.unread && $0.readSeq > 0 ? $0.readSeq : nil
        }
    }

    private func cancelMarkRead() {
        markReadTask?.cancel()
        lastMarkReadSent = 0
    }

    private func markReadIfNeeded() {
        guard isForeground, connection == .connected, hasCompleteHistory,
              let id = selectedSessionID, let s = sessions[id], s.unread else { return }
        let target = max(latestSeq, selectedEvents.last?.seq ?? 0)
        guard target > max(s.readSeq, lastMarkReadSent) else { return }
        lastMarkReadSent = target
        markReadTask?.cancel()
        markReadTask = Task {
            do {
                try Task.checkCancellation()
                _ = try await client.markRead(.with {
                    $0.sessionID = id
                    $0.throughSeq = target
                })
            } catch {
                if !Task.isCancelled { lastMarkReadSent = 0 }
            }
        }
    }
}
