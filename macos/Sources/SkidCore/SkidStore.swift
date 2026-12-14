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
    public private(set) var latestSeq: Int64 = 0
    public private(set) var selectedSessionID: String?
    public private(set) var selectedInitialReadSeq: Int64?
    public private(set) var eventsVersion: UInt64 = 0
    public private(set) var selectedEvents: [Skid_V1_SessionEvent] = [] {
        didSet {
            selectedFeedItems = buildFeedItems(orderedEvents: selectedEvents)
            eventsVersion &+= 1
        }
    }
    public private(set) var selectedFeedItems: [FeedItem] = []
    public private(set) var selectedPartials: [Skid_V1_MessageRole: String] = [:]
    public private(set) var isLoadingHistory = false
    public var isForeground = true {
        didSet {
            if isForeground && !oldValue {
                captureUnreadBoundary()
                markReadIfNeeded()
            }
        }
    }

    @ObservationIgnored public var onNotice: (@MainActor (SkidNotice) -> Void)?
    @ObservationIgnored public var onSessionsChanged: (@MainActor ([String: Skid_V1_Session]) -> Void)?
    @ObservationIgnored private let pageSize: UInt32
    @ObservationIgnored private let endedLimit: UInt32
    @ObservationIgnored private let reconnectDelay: Duration
    @ObservationIgnored private var historyTask: Task<Void, Never>?
    @ObservationIgnored private var markReadTask: Task<Void, Never>?
    @ObservationIgnored private var selectionGen: UInt64 = 0
    @ObservationIgnored private var oldestLoadedComplete = false
    @ObservationIgnored private var lastMarkReadSent: (String, Int64)?

    public init(client: SkidClient, pageSize: UInt32 = 500, endedLimit: UInt32 = 50, reconnectDelay: Duration = .milliseconds(500)) {
        self.client = client
        self.pageSize = pageSize
        self.endedLimit = endedLimit
        self.reconnectDelay = reconnectDelay
    }

    public var orderedPartials: [(role: Skid_V1_MessageRole, text: String)] {
        let priority: [Skid_V1_MessageRole: Int] = [.thought: 0, .assistant: 1]
        func order(_ role: Skid_V1_MessageRole) -> (Int, Int) { (priority[role] ?? 2, role.rawValue) }
        return selectedPartials.filter { !$0.value.isEmpty }
            .sorted { order($0.key) < order($1.key) }
            .map { ($0.key, $0.value) }
    }

    public var waitingCount: Int { sessions.values.count { $0.phase == .awaitingInteraction } }

    public var activeSessions: [Skid_V1_Session] {
        sessions.values.filter { !$0.isTerminal }.sorted {
            if $0.updatedAtUnixMs != $1.updatedAtUnixMs { return $0.updatedAtUnixMs > $1.updatedAtUnixMs }
            if $0.createdAtUnixMs != $1.createdAtUnixMs { return $0.createdAtUnixMs > $1.createdAtUnixMs }
            return $0.sessionID < $1.sessionID
        }
    }

    public func parent(of id: String) -> Skid_V1_Session? {
        sessions[id].flatMap { sessions[$0.parentID] }
    }

    public func children(of id: String) -> [Skid_V1_Session] {
        sessions.values.filter { !$0.parentID.isEmpty && $0.parentID == id }.sorted {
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
        guard sessions[session.sessionID] == nil else { return }
        sessions[session.sessionID] = session
        onSessionsChanged?(sessions)
    }

    public func run() async {
        defer {
            historyTask?.cancel()
            markReadTask?.cancel()
            selectedPartials.removeAll()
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
                        selectedPartials.removeAll()
                        lastMarkReadSent = nil
                        hosts = Dictionary(uniqueKeysWithValues: snap.hosts.map { ($0.hostID, $0) })
                        sessions = Dictionary(uniqueKeysWithValues: snap.sessions.map { ($0.sessionID, $0) })
                        quotas = snap.quotas.sorted { $0.profileKey < $1.profileKey }
                        latestSeq = max(latestSeq, snap.latestSeq)
                        if let id = selectedSessionID {
                            if sessions[id] != nil {
                                startHistoryLoad(id: id, forwardOnly: oldestLoadedComplete && !selectedEvents.isEmpty)
                            } else {
                                selectSession(nil)
                            }
                        }
                        onSessionsChanged?(sessions)
                    case .hostUpdated(let host): hosts[host.hostID] = host
                    case .quotaUpdated(let quota):
                        quotas.removeAll { $0.profileKey == quota.profileKey }
                        quotas.append(quota)
                        quotas.sort { $0.profileKey < $1.profileKey }
                    case .sessionUpsert(let session):
                        sessions[session.sessionID] = session
                        if session.sessionID == selectedSessionID {
                            if session.isTerminal { selectedPartials.removeAll() }
                            if session.unread { markReadIfNeeded() }
                        }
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
            if Task.isCancelled { break }
            selectedPartials.removeAll()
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
        guard event.seq > 0 else { return }
        latestSeq = max(latestSeq, event.seq)
        if selected {
            switch event.payload {
            case .message(let message): selectedPartials.removeValue(forKey: message.role)
            case .toolCall, .turnLifecycle, .error, .sessionExited: selectedPartials.removeAll()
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
        selectedInitialReadSeq = nil
        captureUnreadBoundary()
        selectionGen &+= 1
        historyTask?.cancel()
        markReadTask?.cancel()
        selectedEvents = []
        selectedPartials = [:]
        oldestLoadedComplete = false
        isLoadingHistory = false
        lastMarkReadSent = nil
        if let id { startHistoryLoad(id: id, forwardOnly: false) }
    }

    private func startHistoryLoad(id: String, forwardOnly: Bool) {
        selectionGen &+= 1
        let gen = selectionGen
        historyTask?.cancel()
        isLoadingHistory = true
        // Pin the cursor before live events can append beyond the gap.
        var cursor = forwardOnly ? selectedEvents.last?.seq ?? 0 : Int64.max
        oldestLoadedComplete = false
        historyTask = Task {
            defer { if selectionGen == gen { isLoadingHistory = false } }
            var retryWait = reconnectDelay
            while !Task.isCancelled && selectionGen == gen {
                do {
                    let page = try await client.getEvents(.with {
                        $0.sessionID = id
                        $0.limit = pageSize
                        if forwardOnly { $0.afterSeq = cursor } else { $0.beforeSeq = cursor }
                    })
                    guard !Task.isCancelled, selectionGen == gen else { return }
                    retryWait = reconnectDelay
                    mergeSelectedEvents(page.events)
                    markReadIfNeeded()
                    let next = forwardOnly ? page.events.last?.seq : page.events.first?.seq
                    guard page.hasMore_p, let next, forwardOnly ? next > cursor : next < cursor else {
                        oldestLoadedComplete = true
                        return
                    }
                    cursor = next
                } catch SkidError.refusal { return }
                catch {
                    guard !Task.isCancelled, selectionGen == gen else { return }
                    await waitForRetry(&retryWait)
                }
            }
        }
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
        selectedEvents.replaceSubrange(lower..<upper, with: page)
    }

    private func captureUnreadBoundary() {
        if let id = selectedSessionID, let s = sessions[id], s.unread, s.readSeq > 0 {
            selectedInitialReadSeq = s.readSeq
        }
    }

    private func markReadIfNeeded() {
        guard isForeground, let id = selectedSessionID, let s = sessions[id], s.unread else { return }
        let target = max(latestSeq, selectedEvents.last?.seq ?? 0)
        guard target > s.readSeq else { return }
        if let last = lastMarkReadSent, last.0 == id && last.1 >= target { return }
        lastMarkReadSent = (id, target)
        markReadTask?.cancel()
        markReadTask = Task {
            do {
                _ = try await client.markRead(.with {
                    $0.sessionID = id
                    $0.throughSeq = target
                })
            } catch {
                if !Task.isCancelled, let last = lastMarkReadSent, last == (id, target) { lastMarkReadSent = nil }
            }
        }
    }
}
