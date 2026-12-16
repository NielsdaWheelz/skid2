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
    case notice(SkidNotice)
    case sessionsChanged(oldSelected: Skid_V1_Session?, isSnapshot: Bool)
    case hostUpdated(Skid_V1_HostInfo)
}

extension Skid_V1_SessionEvent {
    var isAttention: Bool {
        switch payload {
        case .error, .sessionExited, .interactionOpened: true
        case .message(let message): !message.partial && (message.role == .assistant || message.role == .childReport)
        default: false
        }
    }

    var isTranscriptAttention: Bool {
        if case .interactionOpened(let card) = payload { return !card.planExit.planMarkdown.isEmpty }
        return isAttention
    }
}

public enum ReadBoundary: Equatable, Sendable {
    case tracking(displayedThrough: Int64)
    case fixed(Int64)
}

public enum History: Equatable, Sendable {
    case incomplete(catchupFloor: Int64? = nil)
    case loading(Task<Void, Never>, catchupFloor: Int64?)
    case complete

    var catchupFloor: Int64? {
        switch self {
        case .incomplete(let floor), .loading(_, let floor): floor
        case .complete: nil
        }
    }
}

@MainActor @Observable public final class SkidStore {
    public let client: SkidClient
    private let pageSize: UInt32
    private let reconnectDelay: Duration
    private let onEvent: @MainActor (SkidStoreEvent) -> Void

    public private(set) var connection: ConnectionState = .connecting
    public private(set) var hosts: [RawUTF8: Skid_V1_HostInfo] = [:]
    public private(set) var sessions: [String: Skid_V1_Session] = [:]
    public private(set) var quotas: [Skid_V1_ProfileQuota] = []
    public private(set) var selectedSessionID: String?
    public private(set) var visitID = 0
    @ObservationIgnored private(set) var streamSeq: Int64 = 0
    public private(set) var readBoundary = ReadBoundary.tracking(displayedThrough: 0)
    public private(set) var selectedEvents: [Skid_V1_SessionEvent] = []
    public private(set) var selectedPartials: [Skid_V1_MessageRole: String] = [:]
    public private(set) var history = History.incomplete()
    public private(set) var feed = FeedProjection()

    public init(client: SkidClient, pageSize: UInt32 = 500, reconnectDelay: Duration = .milliseconds(500),
                onEvent: @escaping @MainActor (SkidStoreEvent) -> Void) {
        self.client = client
        self.pageSize = pageSize
        self.reconnectDelay = reconnectDelay
        self.onEvent = onEvent
    }

    public var selectedSession: Skid_V1_Session? { selectedSessionID.flatMap { sessions[$0] } }
    public var selectedInitialReadSeq: Int64? { if case .fixed(let seq) = readBoundary { seq } else { nil } }
    public var waitingCount: Int { sessions.values.count { $0.pendingCard != nil } }
    public var sortedHosts: [Skid_V1_HostInfo] { hosts.values.sorted { $0.hostID.utf8.lexicographicallyPrecedes($1.hostID.utf8) } }

    public var latestUsage: Skid_V1_UsageUpdatedEvent? {
        guard let session = selectedSession else { return nil }
        for event in selectedEvents.reversed() where session.isTerminal || event.incarnation == session.incarnation {
            if case .usageUpdated(let usage) = event.payload { return usage }
        }
        return nil
    }

    public var openTurn: Skid_V1_SessionEvent? {
        guard history == .complete, let turn = feed.openTurn, turn.incarnation == selectedSession?.incarnation else { return nil }
        return turn
    }

    public func children(of id: String) -> [Skid_V1_Session] {
        sessions.values.filter { $0.parentID == id }.sorted {
            ($0.createdAtUnixMs, $0.sessionID) < ($1.createdAtUnixMs, $1.sessionID)
        }
    }

    public func run() async {
        defer {
            if case .loading(let task, let floor) = history {
                task.cancel()
                history = .incomplete(catchupFloor: floor)
            }
            if connection == .connected { connection = .reconnecting("connection reset") }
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
                        return
                    default: break
                    }
                }
            }
            selectedPartials.removeAll()
            if Task.isCancelled { break }
            connection = .reconnecting(reason)
            if !immediateReconnect { await waitForRetry(&backoff) }
        }
    }

    @discardableResult
    func receive(_ update: Skid_V1_SubscribeEventsResponse.OneOf_Update) -> String? {
        switch update {
        case .snapshot(let snap):
            let oldSelected = selectedSession
            streamSeq = snap.latestSeq
            hosts = Dictionary(uniqueKeysWithValues: snap.hosts.map { (RawUTF8($0.hostID), $0) })
            sessions = Dictionary(uniqueKeysWithValues: snap.sessions.map { ($0.sessionID, $0) })
            quotas = snap.quotas.sorted { $0.profileKey.utf8.lexicographicallyPrecedes($1.profileKey.utf8) }
            connection = .connected
            if selectedSession == nil { selectSession(nil) }
            onEvent(.sessionsChanged(oldSelected: oldSelected, isSnapshot: true))
            // The hook may have committed a just-started session and already begun its own load.
            guard let id = oldSelected?.sessionID, id == selectedSessionID, let session = sessions[id] else { break }
            let floor = Self.reconnectFloor(history.catchupFloor, boundary: readBoundary, session: session, streamSeq: streamSeq)
            startHistoryLoad(id: id, catchupFloor: floor)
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
        case .event(let event): receive(event)
        case .resyncRequired(let resync): return resync.reason
        }
        return nil
    }

    private func receive(_ event: Skid_V1_SessionEvent) {
        let selected = event.sessionID == selectedSessionID
        if case .message(let message) = event.payload, message.partial {
            if selected { selectedPartials[message.role, default: ""] += message.text }
            return
        }
        streamSeq = event.seq
        let session = sessions[event.sessionID]
        if event.isAttention, let session, event.seq > session.readSeq { sessions[event.sessionID]?.unread = true }
        let staleTurnEnd: Bool = {
            guard selected, case .turnLifecycle(let turn) = event.payload, !turn.started,
                  let start = feed.openTurn else { return false }
            return start.turnID != event.turnID
        }()
        if selected {
            if !staleTurnEnd {
                switch event.payload {
                case .message(let message): selectedPartials.removeValue(forKey: message.role)
                case .toolCall, .turnLifecycle, .sessionExited, .error: selectedPartials.removeAll()
                default: break
                }
            }
            mergeSelectedEvents([event])
        }
        let kind: SkidNotice.Kind
        switch event.payload {
        case .interactionOpened(let interaction): kind = .interactionOpened(interaction)
        case .turnLifecycle(let turn) where !turn.started && !staleTurnEnd: kind = .turnCompleted
        case .error(let error): kind = .error(error.message)
        case .sessionExited(let exit): kind = .sessionExited(ok: exit.ok, reason: exit.reason)
        default: return
        }
        onEvent(.notice(SkidNotice(seq: event.seq, sessionID: event.sessionID, sessionTitle: session?.title ?? event.sessionID, kind: kind)))
    }

    public func recordDisplayedTail() {
        if case .tracking = readBoundary, let tail = selectedEvents.last?.seq {
            readBoundary = .tracking(displayedThrough: tail)
        }
    }

    public func captureUnreadBoundary() {
        guard case .tracking(let displayed) = readBoundary, let session = selectedSession else { return }
        let boundary = max(session.readSeq, displayed)
        if boundary > 0, selectedEvents.lazy.reversed().prefix(while: { $0.seq > boundary }).contains(where: \.isTranscriptAttention) {
            readBoundary = .fixed(boundary)
        }
    }

    private nonisolated static func reconnectFloor(_ existing: Int64?, boundary: ReadBoundary,
                                                   session: Skid_V1_Session, streamSeq: Int64) -> Int64? {
        guard session.unread else { return nil }
        guard case .tracking(let displayed) = boundary else { return existing }
        let base = max(displayed, session.readSeq)
        return existing ?? (base > 0 && streamSeq > base ? base : nil)
    }

    private nonisolated static func lowered(_ boundary: ReadBoundary, readSeq: Int64, predecessor: Int64) -> ReadBoundary {
        switch boundary {
        case .tracking(let displayed): .fixed(max(readSeq, min(displayed, predecessor)))
        case .fixed(let previous): .fixed(min(previous, max(readSeq, predecessor)))
        }
    }

    public func selectSession(_ id: String?) {
        guard selectedSessionID != id else { return }
        if case .loading(let task, _) = history { task.cancel() }
        selectedSessionID = id
        visitID &+= 1
        readBoundary = .tracking(displayedThrough: 0)
        let floor = selectedSession.flatMap { $0.unread && $0.readSeq > 0 ? $0.readSeq : nil }
        history = .incomplete(catchupFloor: floor)
        selectedEvents = []
        feed = FeedProjection()
        selectedPartials = [:]
        if let id, connection == .connected { startHistoryLoad(id: id, catchupFloor: floor) }
    }

    private func startHistoryLoad(id: String, catchupFloor: Int64?) {
        if case .loading(let task, _) = history { task.cancel() }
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
                    mergeSelectedEvents(page.events, catchupFloor: catchupFloor)
                    guard page.hasMore_p, let next = page.events.first?.seq else {
                        history = .complete
                        return
                    }
                    before = next
                } catch SkidError.refusal {
                    if !Task.isCancelled { history = .incomplete(catchupFloor: catchupFloor) }
                    return
                } catch { await waitForRetry(&retryWait) }
            }
        }, catchupFloor: catchupFloor)
    }

    private func waitForRetry(_ delay: inout Duration) async {
        guard delay > .zero else { return }
        try? await Task.sleep(for: delay)
        delay = min(delay * 2, .seconds(5))
    }

    func mergeSelectedEvents(_ page: [Skid_V1_SessionEvent], catchupFloor: Int64? = nil) {
        guard let first = page.first, let last = page.last else { return }
        // A page contains every durable event for this session between its two cursors.
        let lower = selectedEvents.lastIndex { $0.seq < first.seq }.map { $0 + 1 } ?? 0
        let upper = selectedEvents[lower...].firstIndex { $0.seq > last.seq } ?? selectedEvents.endIndex
        let old = selectedEvents[lower..<upper]
        guard !old.elementsEqual(page) else { return }
        if let floor = catchupFloor, let session = selectedSession {
            let existing = Set(old.map(\.seq))
            if let event = page.first(where: { $0.seq > max(floor, session.readSeq) && $0.isTranscriptAttention && !existing.contains($0.seq) }) {
                let predecessor = selectedEvents.last { $0.seq < event.seq }?.seq ?? 0
                readBoundary = Self.lowered(readBoundary, readSeq: session.readSeq, predecessor: predecessor)
            }
        }
        let changed = !old.lazy.filter(\.affectsFeed).elementsEqual(page.lazy.filter(\.affectsFeed))
        selectedEvents.replaceSubrange(lower..<upper, with: page)
        if changed { feed = buildFeed(orderedEvents: selectedEvents) }
    }
}
