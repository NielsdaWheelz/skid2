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
    case sessionsChanged(oldSelected: Skid_V1_Session?, isSnapshot: Bool)
    case hostsOrQuotasChanged(hostUpdated: Skid_V1_HostInfo?)
    case selectedDocumentChanged
    case userMessage(sessionID: String, inputID: String)
    case selectedPartialsChanged
    case connectionChanged
    case notice(SkidNotice)
}

public enum InitialPlacement: Equatable, Sendable {
    case tail
    case saved(fragmentID: FragmentID, offsetFraction: Double)
    case attention(seq: Int64)

    public var targetSeq: Int64? {
        switch self {
        case .tail: nil
        case .saved(let id, _): id.durableSeq
        case .attention(let s): s
        }
    }
}

enum SyncEvent: Sendable {
    case durable(Skid_V1_SessionEvent, activeBefore: String?)
    case partial(role: Skid_V1_MessageRole, text: String)
}

enum ActiveLoad {
    case sync(task: Task<Void, Never>, pendingLive: [SyncEvent])
    case older(Task<Bool, Never>)
}

public struct SelectedDocument {
    public let sessionID: String
    public let initialPlacement: InitialPlacement
    public internal(set) var events: [Skid_V1_SessionEvent] = []
    public internal(set) var startingPromptText: String?
    public internal(set) var hasOlder: Bool?
    var activeLoad: ActiveLoad?
    public internal(set) var syncedActiveTurnID: String = ""
}

@MainActor @Observable public final class SkidStore {
    public let client: SkidClient
    private let drafts: DraftStore?
    private let pageSize: UInt32
    private let reconnectDelay: Duration
    private let onEvent: @MainActor (SkidStoreEvent) -> Void

    public private(set) var connection: ConnectionState = .connecting
    public private(set) var hosts: [RawUTF8: Skid_V1_HostInfo] = [:]
    public private(set) var sessions: [String: Skid_V1_Session] = [:]
    @ObservationIgnored private var snapshotOmittedDraftIDs: Set<String> = []
    public private(set) var accounts: [Skid_V1_UsageAccount] = []
    public internal(set) var selectedDocument: SelectedDocument?
    public private(set) var visitID = 0
    @ObservationIgnored private(set) var streamSeq: Int64 = 0
    public private(set) var selectedPartials: [Skid_V1_MessageRole: String] = [:]
    public private(set) var partialGeneration = 0
    @ObservationIgnored private var partialClearSeqs: [(seq: Seq, role: Skid_V1_MessageRole?)] = []
    public private(set) var feed = TurnFeed()

    public init(client: SkidClient, drafts: DraftStore? = nil, pageSize: UInt32 = 500, reconnectDelay: Duration = .milliseconds(500),
                onEvent: @escaping @MainActor (SkidStoreEvent) -> Void) {
        self.client = client
        self.drafts = drafts
        self.pageSize = pageSize
        self.reconnectDelay = reconnectDelay
        self.onEvent = onEvent
    }

    public var selectedSessionID: String? { selectedDocument?.sessionID }
    public var selectedSession: Skid_V1_Session? { selectedSessionID.flatMap { sessions[$0] } }
    public var selectedEvents: [Skid_V1_SessionEvent] { selectedDocument?.events ?? [] }
    public var isSyncing: Bool { if case .sync = selectedDocument?.activeLoad { true } else { false } }
    public var sortedHosts: [Skid_V1_HostInfo] { hosts.values.sorted { $0.hostID.utf8.lexicographicallyPrecedes($1.hostID.utf8) } }

    public func firstPartialClearSeq(for role: Skid_V1_MessageRole, after seq: Seq) -> Seq? {
        partialClearSeqs.first { $0.seq > seq && ($0.role == nil || $0.role == role) }?.seq
    }

    public func children(of id: String) -> [Skid_V1_Session] {
        sessions.values.filter { $0.parentID == id }.sorted {
            ($0.createdAtUnixMs, $0.sessionID) < ($1.createdAtUnixMs, $1.sessionID)
        }
    }

    public func run() async {
        defer { cancelActiveLoad() }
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
                        onEvent(.connectionChanged)
                        return
                    default: break
                    }
                }
            }
            cancelActiveLoad()
            connection = .reconnecting(reason)
            selectedPartials.removeAll()
            onEvent(.connectionChanged)
            if Task.isCancelled { break }
            if !immediateReconnect { await waitForRetry(&backoff) }
        }
    }

    private func sameSession(_ a: Skid_V1_Session?, _ b: Skid_V1_Session) -> Bool {
        guard let a, let lhs = try? a.serializedData(), let rhs = try? b.serializedData() else { return false }
        return lhs == rhs
    }

    private func cancelActiveLoad() {
        switch selectedDocument?.activeLoad {
        case .sync(let task, _):
            task.cancel()
            selectedDocument?.activeLoad = nil
        case .older(let task):
            task.cancel()
            selectedDocument?.activeLoad = nil
        case nil: break
        }
    }

    public func insertIfAbsent(_ session: Skid_V1_Session) {
        guard sessions[session.sessionID] == nil else { return }
        let old = selectedSession
        sessions[session.sessionID] = session
        onEvent(.sessionsChanged(oldSelected: old, isSnapshot: false))
    }

    // Follow parent links through both the live window and the fallback rows.
    private func draftRows(from fallback: [String: Skid_V1_Session], refreshing: Set<String> = []) -> [String: Skid_V1_Session] {
        var rows: [String: Skid_V1_Session] = [:], seen = Set<String>()
        func include(_ id: String) {
            guard !id.isEmpty, seen.insert(id).inserted else { return }
            if sessions[id] == nil || refreshing.contains(id) { rows[id] = fallback[id] }
            if let row = rows[id] ?? sessions[id] { include(row.parentID) }
        }
        for id in drafts?.referencedSessionIDs ?? [] { include(id) }
        return rows
    }

    public func hydrateDraftSessions() async throws {
        guard !snapshotOmittedDraftIDs.isEmpty || (drafts?.referencedSessionIDs.contains { sessions[$0] == nil } == true) else { return }
        let generation = partialGeneration
        let full = try await client.getSnapshot(.with { $0.includeEnded = true; $0.endedLimit = .max })
        guard generation == partialGeneration else { return }
        let fallback = Dictionary(uniqueKeysWithValues: full.sessions.map { ($0.sessionID, $0) })
        let rows = draftRows(from: fallback, refreshing: snapshotOmittedDraftIDs)
        guard !rows.isEmpty else { return }
        let old = selectedSession
        sessions.merge(rows) { _, fresh in fresh }
        snapshotOmittedDraftIDs.subtract(rows.keys)
        if let id = selectedSessionID, rows[id] != nil { updateStartingPrompt(previous: old) }
        onEvent(.sessionsChanged(oldSelected: old, isSnapshot: false))
    }

    private func observeMessage(_ event: Skid_V1_SessionEvent) {
        guard event.scopeID.isEmpty, event.message.role == .user, !event.message.partial, !event.message.inputID.isEmpty else { return }
        onEvent(.userMessage(sessionID: event.sessionID, inputID: event.message.inputID))
    }

    @discardableResult
    func receive(_ update: Skid_V1_SubscribeEventsResponse.OneOf_Update) -> String? {
        switch update {
        case .snapshot(let snap):
            let oldSelected = selectedSession
            let hadSelection = selectedDocument != nil
            streamSeq = snap.latestSeq
            hosts = Dictionary(uniqueKeysWithValues: snap.hosts.map { (RawUTF8($0.hostID), $0) })
            let previous = sessions
            let incoming = Set(snap.sessions.map(\.sessionID))
            sessions = Dictionary(uniqueKeysWithValues: snap.sessions.map { ($0.sessionID, $0) })
            let carried = draftRows(from: previous)
            sessions.merge(carried) { live, _ in live }
            snapshotOmittedDraftIDs = (drafts?.referencedSessionIDs ?? []).subtracting(incoming).union(carried.keys)
            accounts = snap.usage.accounts
            connection = .connected
            partialGeneration &+= 1
            let clearedBySnapshot = hadSelection && selectedSession == nil
            if selectedSession == nil {
                if hadSelection { clearSelection(to: nil, initialPlacement: .tail) }
            } else {
                updateStartingPrompt(previous: oldSelected, reload: true)
                startSync(forVisit: visitID)
            }
            onEvent(.hostsOrQuotasChanged(hostUpdated: nil))
            onEvent(.connectionChanged)
            onEvent(.sessionsChanged(oldSelected: oldSelected, isSnapshot: true))
            if clearedBySnapshot && selectedDocument == nil { onEvent(.selectedDocumentChanged) }
        case .hostUpdated(let host):
            hosts[RawUTF8(host.hostID)] = host
            onEvent(.hostsOrQuotasChanged(hostUpdated: host))
        case .usageReplaced(let usage):
            accounts = usage.accounts
            onEvent(.hostsOrQuotasChanged(hostUpdated: nil))
        case .sessionUpsert(let session):
            snapshotOmittedDraftIDs.remove(session.sessionID)
            guard !sameSession(sessions[session.sessionID], session) else { return nil }
            let oldSelected = selectedSession
            sessions[session.sessionID] = session
            if session.sessionID == selectedSessionID { updateStartingPrompt(previous: oldSelected) }
            var refolded = false
            if session.sessionID == selectedSessionID && !isSyncing {
                selectedDocument?.syncedActiveTurnID = session.activeTurnID
                refolded = refoldIfChanged(from: oldSelected)
            }
            onEvent(.sessionsChanged(oldSelected: oldSelected, isSnapshot: false))
            if refolded { onEvent(.selectedDocumentChanged) }
        case .event(let event):
            receive(event)
        case .resyncRequired(let resync): return resync.reason
        }
        return nil
    }

    private func applyPartialClear(event: Skid_V1_SessionEvent, activeBefore: String?) {
        guard event.scopeID.isEmpty else { return }
        switch event.payload {
        case .message(let message) where message.role == .assistant || message.role == .thought:
            selectedPartials.removeValue(forKey: message.role)
            partialClearSeqs.append((seq: event.seq, role: message.role))
        case .turnLifecycle(let turn) where !event.turnID.isEmpty:
            let staleTurnEnd = !turn.started && activeBefore.map { !$0.utf8.elementsEqual(event.turnID.utf8) } == true
            let implicitMatch = !turn.started && (activeBefore?.isEmpty != false) && feed.rows.contains(where: {
                guard case .turn(let t) = $0, t.implicit else { return false }
                switch t.end {
                case .done(event.seq, _), .stopped(event.seq, _), .failed(event.seq, _): return true
                default: return false
                }
            })
            if !staleTurnEnd || implicitMatch {
                selectedPartials.removeAll()
                partialClearSeqs.append((seq: event.seq, role: nil))
            }
        case .sessionExited:
            selectedPartials.removeAll()
            partialClearSeqs.append((seq: event.seq, role: nil))
        default: break
        }
    }

    private func receive(_ event: Skid_V1_SessionEvent) {
        let selected = event.sessionID == selectedSessionID
        if !event.scopeID.isEmpty {
            if event.message.partial { return }
            streamSeq = event.seq
            if selected {
                if case .sync(let task, var pending) = selectedDocument?.activeLoad {
                    pending.append(.durable(event, activeBefore: nil))
                    selectedDocument?.activeLoad = .sync(task: task, pendingLive: pending)
                } else if mergeSelectedEvents([event]) {
                    onEvent(.selectedDocumentChanged)
                }
            }
            return
        }
        if case .message(let message) = event.payload, message.partial {
            if selected {
                if case .sync(let task, var pending) = selectedDocument?.activeLoad {
                    pending.append(.partial(role: message.role, text: message.text))
                    selectedDocument?.activeLoad = .sync(task: task, pendingLive: pending)
                } else {
                    selectedPartials[message.role, default: ""] += message.text
                    onEvent(.selectedPartialsChanged)
                }
            }
            return
        }
        streamSeq = event.seq
        if !selected || isSyncing { observeMessage(event) }
        let session = sessions[event.sessionID]
        let activeBefore = session?.activeTurnID
        var staleTurnEnd = false, completedTurn = false
        if case .turnLifecycle(let turn) = event.payload, !event.turnID.isEmpty {
            staleTurnEnd = !turn.started && session.map { !$0.activeTurnID.utf8.elementsEqual(event.turnID.utf8) } == true
            completedTurn = !turn.started && !staleTurnEnd
            if !staleTurnEnd {
                sessions[event.sessionID]?.activeTurnID = turn.started ? event.turnID : ""
                sessions[event.sessionID]?.activeTurnStartedAtUnixMs = turn.started ? max(0, event.tsUnixMs) : 0
            }
        }
        if case .sessionExited = event.payload {
            sessions[event.sessionID]?.activeTurnID = ""
            sessions[event.sessionID]?.activeTurnStartedAtUnixMs = 0
        }
        if selected {
            if case .sync(let task, var pending) = selectedDocument?.activeLoad {
                pending.append(.durable(event, activeBefore: activeBefore))
                selectedDocument?.activeLoad = .sync(task: task, pendingLive: pending)
            } else {
                selectedDocument?.syncedActiveTurnID = sessions[event.sessionID]?.activeTurnID ?? ""
                if mergeSelectedEvents([event]) {
                    applyPartialClear(event: event, activeBefore: activeBefore)
                } else {
                    _ = refoldIfChanged(from: session)
                }
                onEvent(.selectedDocumentChanged)
            }
        }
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

    private func clearSelection(to id: String?, initialPlacement: InitialPlacement) {
        cancelActiveLoad()
        selectedDocument = id.map { SelectedDocument(sessionID: $0, initialPlacement: initialPlacement) }
        visitID &+= 1
        feed = TurnFeed()
        selectedPartials = [:]
        partialClearSeqs = []
    }

    private func updateStartingPrompt(previous: Skid_V1_Session?, reload: Bool = false) {
        guard let s = selectedSession, s.isHumanOwned, s.isStartingBirth else {
            selectedDocument?.startingPromptText = nil
            return
        }
        let inputID = s.pendingInputs.first { $0.state == .queued }?.inputID
        if let previous {
            if !previous.isStartingBirth || previous.incarnation != s.incarnation ||
                previous.pendingInputs.first(where: { $0.state == .queued })?.inputID != inputID {
                selectedDocument?.startingPromptText = nil
            } else if !reload { return }
        }
        guard selectedDocument?.startingPromptText == nil, let inputID else { return }
        if let buffer = drafts?.outbox[inputID]?.draft.buffer {
            selectedDocument?.startingPromptText = buffer.startingPromptText
            return
        }
        let visit = visitID
        Task {
            guard let reply = try? await client.getInput(.with {
                $0.inputID = inputID; $0.sessionID = s.sessionID; $0.includePayload = true
            }), reply.hasPayload, reply.inputID == inputID, visit == visitID,
               let current = selectedSession, current.isStartingBirth, current.incarnation == s.incarnation,
               current.pendingInputs.first(where: { $0.state == .queued })?.inputID == inputID else { return }
            selectedDocument?.startingPromptText = ComposerBuffer(text: reply.payload.text, attachments: reply.payload.attachments).startingPromptText
            onEvent(.selectedDocumentChanged)
        }
    }

    public func selectSession(_ id: String?, initialPlacement: InitialPlacement = .tail, startingPromptText: String? = nil) {
        guard selectedSessionID != id else { return }
        clearSelection(to: id, initialPlacement: initialPlacement)
        if selectedSession?.isStartingBirth == true {
            selectedDocument?.startingPromptText = startingPromptText
            updateStartingPrompt(previous: nil)
        }
        if id != nil && connection == .connected { startSync(forVisit: visitID) }
        onEvent(.selectedDocumentChanged)
    }

    private func needsOlderForInitialSync(buffer: [Skid_V1_SessionEvent], placement: InitialPlacement) -> Bool {
        guard let firstSeq = buffer.first?.seq else { return false }
        if let target = placement.targetSeq, firstSeq > target { return true }
        guard case .attention(let seq) = placement,
              let endIdx = buffer.lastIndex(where: { $0.seq == seq }),
              buffer[endIdx].scopeID.isEmpty,
              case .turnLifecycle(let life) = buffer[endIdx].payload,
              !life.started, !buffer[endIdx].turnID.isEmpty else { return false }
        let targetTurnID = buffer[endIdx].turnID
        for ev in buffer[..<endIdx].reversed() where ev.scopeID.isEmpty {
            if case .sessionExited = ev.payload { return false }
            if case .turnLifecycle(let start) = ev.payload, start.started,
               ev.turnID.utf8.elementsEqual(targetTurnID.utf8) { return false }
        }
        return true
    }

    private func startSync(forVisit visit: Int) {
        guard let doc = selectedDocument else { return }
        cancelActiveLoad()
        selectedPartials.removeAll()
        let id = doc.sessionID
        let isGap = doc.hasOlder != nil
        let after = isGap ? (doc.events.last?.seq ?? 0) : 0
        let placement = doc.initialPlacement
        var before = streamSeq + 1
        let task = Task {
            var retryWait = reconnectDelay
            var chunks: [[Skid_V1_SessionEvent]] = []
            var finalHasOlder = false
            while !Task.isCancelled {
                do {
                    let page = try await client.getEvents(.with {
                        $0.sessionID = id
                        $0.limit = pageSize
                        $0.afterSeq = after
                        $0.beforeSeq = before
                    })
                    guard !Task.isCancelled, visitID == visit else { return }
                    retryWait = reconnectDelay
                    if !page.events.isEmpty { chunks.append(page.events) }
                    if isGap {
                        if page.hasMore_p, let next = page.events.first?.seq {
                            before = next
                            continue
                        }
                        break
                    } else {
                        if placement != .tail, page.hasMore_p, let next = page.events.first?.seq,
                           needsOlderForInitialSync(buffer: chunks.reversed().flatMap { $0 }, placement: placement) {
                            before = next
                            continue
                        }
                        finalHasOlder = page.hasMore_p
                        break
                    }
                } catch SkidError.refusal {
                    guard !Task.isCancelled, visitID == visit else { return }
                    selectedDocument?.activeLoad = nil
                    onEvent(.selectedDocumentChanged)
                    return
                } catch {
                    await waitForRetry(&retryWait)
                }
            }
            guard !Task.isCancelled, visitID == visit, var doc = selectedDocument,
                  case .sync(_, let pendingLive) = doc.activeLoad else { return }
            doc.activeLoad = nil
            let fetched = chunks.reversed().flatMap { $0 }
            let gapActiveStart = doc.syncedActiveTurnID
            if isGap {
                doc.events.append(contentsOf: fetched)
            } else {
                doc.events = fetched
                doc.hasOlder = finalHasOlder
            }
            for item in pendingLive {
                if case .durable(let ev, _) = item {
                    doc.events.append(ev)
                }
            }
            doc.syncedActiveTurnID = sessions[id]?.activeTurnID ?? ""
            selectedDocument = doc
            refold()
            if isGap {
                var active = gapActiveStart
                for ev in fetched where ev.scopeID.isEmpty {
                    applyPartialClear(event: ev, activeBefore: active)
                    if case .turnLifecycle(let t) = ev.payload, !ev.turnID.isEmpty {
                        if t.started { active = ev.turnID }
                        else if active.utf8.elementsEqual(ev.turnID.utf8) { active = "" }
                    } else if case .sessionExited = ev.payload {
                        active = ""
                    }
                }
            }
            for item in pendingLive {
                switch item {
                case .partial(let role, let text):
                    selectedPartials[role, default: ""] += text
                case .durable(let ev, let activeBefore):
                    applyPartialClear(event: ev, activeBefore: activeBefore)
                }
            }
            for event in fetched { observeMessage(event) }
            onEvent(.selectedDocumentChanged)
        }
        selectedDocument?.activeLoad = .sync(task: task, pendingLive: [])
    }

    public func waitForInitialSync(forVisit expectedVisit: Int) async {
        while visitID == expectedVisit, selectedDocument?.hasOlder == nil,
              case .sync(let task, _) = selectedDocument?.activeLoad {
            await task.value
        }
    }

    @discardableResult
    public func loadOlder(forVisit expectedVisit: Int) async -> Bool {
        while visitID == expectedVisit, case .sync(let task, _) = selectedDocument?.activeLoad {
            await task.value
        }
        guard visitID == expectedVisit, let doc = selectedDocument else { return false }
        if case .older(let task) = doc.activeLoad { return await task.value }
        guard doc.hasOlder == true, let before = doc.events.first?.seq else { return false }
        let id = doc.sessionID
        let task = Task<Bool, Never> {
            var retryWait = reconnectDelay
            while !Task.isCancelled {
                do {
                    let page = try await client.getEvents(.with {
                        $0.sessionID = id
                        $0.limit = pageSize
                        $0.beforeSeq = before
                    })
                    guard !Task.isCancelled, visitID == expectedVisit, selectedDocument != nil else { return false }
                    selectedDocument?.activeLoad = nil
                    selectedDocument?.hasOlder = page.hasMore_p
                    let merged = mergeSelectedEvents(page.events)
                    if merged || !page.hasMore_p { onEvent(.selectedDocumentChanged) }
                    return merged
                } catch SkidError.refusal {
                    if !Task.isCancelled, visitID == expectedVisit { selectedDocument?.activeLoad = nil }
                    return false
                } catch {
                    await waitForRetry(&retryWait)
                }
            }
            return false
        }
        selectedDocument?.activeLoad = .older(task)
        return await task.value
    }

    private func waitForRetry(_ delay: inout Duration) async {
        guard delay > .zero else { return }
        try? await Task.sleep(for: delay)
        delay = min(delay * 2, .seconds(5))
    }

    @discardableResult
    func mergeSelectedEvents(_ page: [Skid_V1_SessionEvent]) -> Bool {
        guard var doc = selectedDocument, let first = page.first, let last = page.last else { return false }
        // A page contains every durable event for this session between its two cursors.
        let lower = doc.events.lastIndex { $0.seq < first.seq }.map { $0 + 1 } ?? 0
        let upper = doc.events[lower...].firstIndex { $0.seq > last.seq } ?? doc.events.endIndex
        let old = doc.events[lower..<upper]
        guard !old.elementsEqual(page) else { return false }
        let prior = lower > 0 ? doc.events[lower - 1].incarnation : first.incarnation
        let changed = page.contains { $0.incarnation != prior } ||
            !old.lazy.filter(\.affectsRootFeed).elementsEqual(page.lazy.filter(\.affectsRootFeed))
        doc.events.replaceSubrange(lower..<upper, with: page)
        selectedDocument = doc
        if changed { refold() }
        for event in page { observeMessage(event) }
        return true
    }

    @discardableResult
    private func refoldIfChanged(from old: Skid_V1_Session?) -> Bool {
        guard old.map({ RawUTF8($0.activeTurnID) }) != selectedSession.map({ RawUTF8($0.activeTurnID) }) else { return false }
        refold()
        return true
    }

    private func refold() {
        feed = fold(events: selectedEvents, activeTurnID: selectedSession?.activeTurnID ?? "", reusing: feed)
    }
}
