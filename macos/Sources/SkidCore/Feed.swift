import Foundation

extension Skid_V1_SessionEvent {
    var affectsRootFeed: Bool {
        if case .scopeLifecycle = payload { return true }
        return scopeID.isEmpty && affectsFeed
    }

    fileprivate var affectsFeed: Bool {
        switch payload {
        case .message(let message): !message.partial
        case .usageUpdated, .titleUpdated, .nativeIDBound, .worktreeBound, nil: false
        default: true
        }
    }
}

public typealias Seq = Int64

public enum Row: Sendable {
    case turn(Turn), loose(Speech, Standing), scopeCard(Seq, ScopeCard)
    case exit(Seq, Skid_V1_SessionExitedEvent, ms: Int64), error(Seq, String)
}

public enum Standing: Equatable, Sendable { case waiting, idle, taken }

public enum End: Equatable, Sendable {
    case live, done(seq: Seq, ms: Int64), stopped(seq: Seq, ms: Int64), cut(seq: Seq, ms: Int64)

    public var seq: Seq? {
        switch self {
        case .live: nil
        case .done(let s, _), .stopped(let s, _), .cut(let s, _): s
        }
    }
    public var ms: Int64? {
        switch self {
        case .live: nil
        case .done(_, let t), .stopped(_, let t), .cut(_, let t): t
        }
    }
    public var isLive: Bool { self == .live }
}

private func trailingSaidSuffix(in speeches: [Speech]) -> ArraySlice<Speech> {
    let start = speeches.lastIndex { $0.voice != .said }.map { $0 + 1 } ?? 0
    return speeches[start...]
}

public struct Turn: Identifiable, Sendable {
    public let id: Seq
    public let turnID: RawUTF8?
    public let implicit: Bool
    public var prompt: [Speech]
    public var work: [Work] = []
    public var answer: [Speech] = []
    public var end: End = .live
    public let startMs: Int64

    public var openBeat: Beat? {
        if case .beat(let beat) = work.last, beat.closedMs == nil { return beat }
        return nil
    }

    public var provisionalAnswer: [Speech] {
        guard let beat = openBeat, beat.deeds.isEmpty else { return [] }
        return Array(trailingSaidSuffix(in: beat.said))
    }

    public var answerMarkdown: String { answer.map(\.text).joined(separator: "\n\n") }

    public var saidMarkdown: String {
        var texts: [String] = []
        for case .beat(let beat) in work {
            for speech in beat.said where speech.voice == .said { texts.append(speech.text) }
        }
        return (texts + answer.map(\.text)).joined(separator: "\n\n")
    }

    fileprivate mutating func closeBeat(at ms: Int64) {
        guard var beat = openBeat else { return }
        beat.closedMs = ms
        beat.trailingWhiteMs = beat.gap(at: ms)
        for i in beat.deeds.indices {
            switch beat.deeds[i] {
            case .tool(var tool) where tool.state == .running:
                tool.runningAtBeatClose = true
                beat.deeds[i] = .tool(tool)
            case .ask(var ask) where ask.status == .open:
                ask.runningAtBeatClose = true
                beat.deeds[i] = .ask(ask)
            default: break
            }
        }
        work[work.count - 1] = .beat(beat)
    }

    fileprivate mutating func editDeeds(_ edit: (inout Deed) -> Void) {
        for i in work.indices {
            guard case .beat(var beat) = work[i] else { continue }
            for j in beat.deeds.indices { edit(&beat.deeds[j]) }
            work[i] = .beat(beat)
        }
    }

    fileprivate mutating func editBeat(_ id: Seq, _ edit: (inout Beat) -> Void) {
        let i = work.lastIndex { $0.id == id }!
        guard case .beat(var beat) = work[i] else { preconditionFailure() }
        edit(&beat)
        work[i] = .beat(beat)
    }
}

public enum Work: Identifiable, Sendable {
    case beat(Beat), interjection(Speech), scopeCard(Seq, ScopeCard), error(Seq, String)
    case plan(Seq, requestID: RawUTF8, status: String)

    public var id: Seq {
        switch self {
        case .beat(let beat): beat.id
        case .interjection(let speech): speech.id
        case .scopeCard(let s, _), .error(let s, _), .plan(let s, _, _): s
        }
    }
}

public struct ScopeCard: Sendable {
    public let scopeID: String
    public fileprivate(set) var label, model: String
    public fileprivate(set) var status: Skid_V1_ScopeStatus
}

public struct Beat: Identifiable, Sendable {
    public let id: Seq
    public var said: [Speech] = []
    public var deeds: [Deed] = []
    public var closedMs, trailingWhiteMs: Int64?

    public init(id: Seq, said: [Speech] = [], deeds: [Deed] = [], closedMs: Int64? = nil, trailingWhiteMs: Int64? = nil) {
        self.id = id
        self.said = said
        self.deeds = deeds
        self.closedMs = closedMs
        self.trailingWhiteMs = trailingWhiteMs
    }

    public var disclosureIDs: [Seq] {
        deeds.flatMap { deed in
            switch deed {
            case .tool(let tool): tool.disclosureIDs
            case .ask(let ask): [ask.id] + (ask.held?.disclosureIDs ?? [])
            }
        }
    }

    fileprivate func gap(at ms: Int64) -> Int64 { deeds.last?.endMs.map { max(0, ms - $0) } ?? 0 }
}

public struct Speech: Identifiable, Sendable {
    public let id: Seq
    public let voice: Voice
    public let text: String
    public let ms: Int64
    public let files: [Skid_V1_AttachmentMeta]
}

public enum Voice: Equatable, Sendable { case thought, said, you }
public enum ToolState: Equatable, Sendable { case running, done, failed, stopped }
public enum AskStatus: Equatable, Sendable { case open, accepted, declined, answered, cancelled, expired }

public enum Deed: Identifiable, Sendable {
    case tool(Tool), ask(Ask)
    public var id: Seq { switch self { case .tool(let t): t.id; case .ask(let a): a.id } }
    public var startMs: Int64 { switch self { case .tool(let t): t.startMs; case .ask(let a): a.startMs } }
    public var endMs: Int64? { switch self { case .tool(let t): t.endMs; case .ask(let a): a.endMs } }
    public var gapMs: Int64 { switch self { case .tool(let t): t.gapMs; case .ask(let a): a.gapMs } }
    public var runningAtBeatClose: Bool {
        switch self { case .tool(let t): t.runningAtBeatClose; case .ask(let a): a.runningAtBeatClose }
    }
}

public struct Tool: Identifiable, Sendable {
    public let id: Seq
    public var aliasIDs: [Seq] = []
    fileprivate var disclosureIDs: [Seq] { [id] + aliasIDs }
    public var name = "", object = "", intent = ""
    public var state: ToolState = .running
    public var startMs: Int64
    public var endMs: Int64?
    public let gapMs: Int64
    public var runningAtBeatClose = false

    fileprivate mutating func update(_ call: Skid_V1_ToolCallEvent, seq: Seq, at ms: Int64) {
        if seq != id { aliasIDs.append(seq) }
        if name.isEmpty { name = call.toolName }
        if object.isEmpty { object = call.summary }
        if intent.isEmpty { intent = call.intent }
        switch call.status {
        case .completed: state = .done
        case .failed: state = .failed
        case .stopped: state = .stopped
        default: return
        }
        endMs = ms
    }

    fileprivate mutating func stop(at ms: Int64) {
        if state == .running { state = .stopped; endMs = ms }
    }
}

public struct Ask: Identifiable, Sendable {
    public let id: Seq
    public let card: Skid_V1_Interaction
    public var held: Tool?
    public var status: AskStatus = .open
    public let startMs: Int64
    public var endMs: Int64?
    public let gapMs: Int64
    public var runningAtBeatClose = false

    public func isPending(_ ids: Set<RawUTF8>) -> Bool {
        status == .open && !card.providerRequestID.isEmpty && ids.contains(RawUTF8(card.providerRequestID))
    }
}

public enum DividerTarget: Equatable, Sendable {
    case work(turnID: Seq, workID: Seq), answer(turnID: Seq), receipt(turnID: Seq), row(Seq)
}

public final class TurnFeed: Sendable {
    public let rows: [Row]
    public let blocks: [Seq: [PageBlock]]
    public let prompts: [(seq: Seq, text: String)]
    public let attentionSeq: Seq

    init(rows: [Row] = [], blocks: [Seq: [PageBlock]] = [:], prompts: [(Seq, String)] = [], attentionSeq: Seq = 0) {
        self.rows = rows
        self.blocks = blocks
        self.prompts = prompts
        self.attentionSeq = attentionSeq
    }

    public var liveTurn: Turn? {
        for case .turn(let turn) in rows.reversed() { return turn.end.isLive ? turn : nil }
        return nil
    }

    public func scopeCard(id: String) -> ScopeCard? {
        for row in rows.reversed() {
            switch row {
            case .scopeCard(_, let card) where card.scopeID.utf8.elementsEqual(id.utf8): return card
            case .turn(let turn):
                for case .scopeCard(_, let card) in turn.work.reversed() where card.scopeID.utf8.elementsEqual(id.utf8) {
                    return card
                }
            default: break
            }
        }
        return nil
    }

    public var lastExit: (Skid_V1_SessionExitedEvent, Int64)? {
        for case .exit(_, let exit, let ms) in rows.reversed() { return (exit, ms) }
        return nil
    }

    public func latestOpenPlan(requestID: String) -> (id: Seq, isLast: Bool)? {
        guard !requestID.isEmpty else { return nil }
        for case .turn(let turn) in rows {
            for case .plan(let id, let key, "plan") in turn.work where key == RawUTF8(requestID) {
                if case .turn(let last) = rows.last, last.id == turn.id, turn.end.isLive, turn.work.last?.id == id {
                    return (id, true)
                }
                return (id, false)
            }
        }
        return nil
    }

    // Attention is counted once per row. Placement can precede that event, even in an earlier beat.
    func unreadCount(after cursor: Seq, isChild: Bool) -> Int {
        rows.count { row in
            switch row {
            case .turn(let turn):
                if !isChild && !turn.implicit {
                    switch turn.end {
                    case .done(let s, _), .stopped(let s, _): if s > cursor { return true }
                    default: break
                    }
                }
                return turn.work.contains { ($0.attentionSeq ?? 0) > cursor }
            case .error(let s, _): return s > cursor
            case .exit(let s, let exit, _): return s > cursor && (!isChild || !exit.ok)
            default: return false
            }
        }
    }

    func divider(after anchor: Seq, isChild: Bool) -> DividerTarget? {
        for row in rows {
            switch row {
            case .turn(let turn):
                for work in turn.work {
                    var seq = work.attentionSeq
                    if !isChild, case .beat(let beat) = work {
                        let raw = max(beat.id, seq ?? beat.id)
                        seq = min(raw, turn.end.seq ?? raw)
                    }
                    if let seq, seq > anchor { return .work(turnID: turn.id, workID: work.id) }
                }
                if !isChild, let s = turn.end.seq, s > anchor {
                    return turn.answer.isEmpty ? .receipt(turnID: turn.id) : .answer(turnID: turn.id)
                }
            case .error(let s, _) where s > anchor: return .row(s)
            case .exit(let s, let exit, _) where s > anchor && (!isChild || !exit.ok): return .row(s)
            default: break
            }
        }
        return nil
    }
}

private extension Work {
    var attentionSeq: Seq? {
        switch self {
        case .beat(let beat): beat.deeds.compactMap { if case .ask(let a) = $0 { a.id } else { nil } }.max()
        case .error, .plan: id
        default: nil
        }
    }
}

private enum ToolSlot {
    case awaiting(reqID: RawUTF8), active(beatID: Seq, toolID: Seq), suppressed
}

private enum AskTarget {
    case beatAsk(turnID: Seq, beatID: Seq, askID: Seq, toolCallID: RawUTF8?)
    case plan(turnID: Seq, planID: Seq)
}

public func fold(events: [Skid_V1_SessionEvent], activeTurnID: String = "", scopeID: String = "",
                 isChild: Bool = false, reusing previous: TurnFeed? = nil) -> TurnFeed {
    var rows: [Row] = [], blocks: [Seq: [PageBlock]] = [:], prompts: [(Seq, String)] = []
    var attention: Seq = 0
    var open: Turn?
    var last: (seq: Seq, ms: Int64) = (0, 0)
    var currentIncarnation: Int64?
    var fenceSeq: Seq = .min
    var turns: [RawUTF8: Seq] = [:], took: [RawUTF8: Seq] = [:]
    var adoptedOnly: Set<Seq> = []
    var trail: [Speech] = [], looseIDs: [Seq: RawUTF8] = [:]
    var toolSlots: [RawUTF8: ToolSlot] = [:], asksByID: [RawUTF8: AskTarget] = [:]
    var scopes: [RawUTF8: (turn: Seq?, card: Seq)] = [:]

    func key(_ id: String) -> RawUTF8? { id.isEmpty ? nil : RawUTF8(id) }

    func begin(_ event: Skid_V1_SessionEvent, implicit: Bool, prompt: [Speech] = []) {
        let id = key(event.turnID)
        open = Turn(id: event.seq, turnID: id, implicit: implicit, prompt: prompt, startMs: event.tsUnixMs)
        if let id, turns[id] == nil { turns[id] = event.seq }
        last = (event.seq, event.tsUnixMs)
    }

    // Insertions before a turn can move it. Only opening sequences survive the move.
    func rowIndex(_ id: Seq) -> Int {
        if open?.id == id { return rows.endIndex }
        return rows.lastIndex { if case .turn(let t) = $0 { t.id == id } else { false } }!
    }

    func editTurn(_ id: Seq, _ edit: (inout Turn) -> Void) {
        if open?.id == id { edit(&open!); return }
        let i = rowIndex(id)
        guard case .turn(var turn) = rows[i] else { preconditionFailure() }
        edit(&turn)
        rows[i] = .turn(turn)
    }

    func append(_ work: Work, at ms: Int64) {
        adoptedOnly.remove(open!.id)
        open!.closeBeat(at: ms)
        open!.work.append(work)
        last = (work.id, ms)
    }

    func takeBeat(_ event: Skid_V1_SessionEvent, narration: Bool = false) -> Beat {
        if open == nil { begin(event, implicit: true) }
        adoptedOnly.remove(open!.id)
        last = (event.seq, event.tsUnixMs)
        if let beat = open!.openBeat {
            if !narration || beat.deeds.isEmpty {
                open!.work.removeLast()
                return beat
            }
            open!.closeBeat(at: event.tsUnixMs)
        }
        return Beat(id: event.seq)
    }

    func settle(_ end: End) {
        guard var turn = open else { return }
        open = nil
        let ms = end.ms!
        turn.editDeeds { deed in
            switch deed {
            case .tool(var tool):
                tool.stop(at: ms)
                deed = .tool(tool)
            case .ask(var ask):
                ask.held?.stop(at: ms)
                deed = .ask(ask)
                if ask.status == .accepted, let req = key(ask.card.providerRequestID),
                   case .beatAsk(_, _, ask.id, _) = asksByID[req] {
                    asksByID[req] = nil
                }
            }
        }
        toolSlots.removeAll()
        turn.closeBeat(at: ms)
        if case .done = end, case .beat(var beat) = turn.work.last, beat.deeds.isEmpty {
            turn.answer = Array(trailingSaidSuffix(in: beat.said))
            beat.said.removeLast(turn.answer.count)
            turn.work.removeLast()
            if !beat.said.isEmpty { turn.work.append(.beat(beat)) }
        }
        turn.end = end
        rows.append(.turn(turn))
    }

    func cut(at boundary: Skid_V1_SessionEvent? = nil) {
        guard let open else { return }
        if !open.implicit, let boundary { settle(.cut(seq: boundary.seq, ms: boundary.tsUnixMs)) }
        else { settle(.cut(seq: last.seq, ms: last.ms)) }
    }

    func giveUp(before seq: Seq? = nil, at index: Int) {
        let prefix = trail.prefix { m in seq.map { m.id < $0 } ?? true }
        rows.insert(contentsOf: prefix.map { .loose($0, .idle) }, at: index)
        trail.removeFirst(prefix.count)
    }

    func reclaim(_ ids: Set<RawUTF8>) -> [Speech] {
        var result: [Speech] = []
        func take(_ m: Speech) -> Bool {
            guard let id = looseIDs[m.id], ids.contains(id) else { return false }
            looseIDs[m.id] = nil
            result.append(m)
            return true
        }
        rows.removeAll { if case .loose(let m, .idle) = $0 { take(m) } else { false } }
        trail.removeAll(where: take)
        return result.sorted { $0.id < $1.id }
    }

    func placeUser(_ m: Speech, _ id: RawUTF8?) {
        if let id {
            if let owner = turns[id] {
                var prompt = false
                editTurn(owner) { turn in
                    if !turn.implicit && (turn.prompt.isEmpty || adoptedOnly.contains(owner)) {
                        turn.prompt.append(m)
                        adoptedOnly.remove(owner)
                        prompt = true
                    }
                }
                if prompt {
                    giveUp(before: m.id, at: rowIndex(owner))
                    if owner == open?.id { last = (m.id, m.ms) }
                } else if owner == open?.id { append(.interjection(m), at: m.ms) }
                else { rows.append(.loose(m, .idle)) }
            } else if let owner = took[id] {
                var i = rowIndex(owner) + 1
                while i < rows.count, case .loose(_, .taken) = rows[i] { i += 1 }
                rows.insert(.loose(m, .taken), at: i)
            } else {
                looseIDs[m.id] = id
                trail.append(m)
            }
        } else if let turn = open {
            if turn.work.isEmpty {
                open!.prompt.append(m)
                last = (m.id, m.ms)
            } else { append(.interjection(m), at: m.ms) }
        } else { trail.append(m) }
    }

    func updateScope(_ key: RawUTF8, _ edit: (inout ScopeCard) -> Void) {
        let target = scopes[key]!
        if let owner = target.turn {
            editTurn(owner) { turn in
                let i = turn.work.lastIndex { $0.id == target.card }!
                if case .scopeCard(let s, var card) = turn.work[i] {
                    edit(&card)
                    turn.work[i] = .scopeCard(s, card)
                }
            }
        } else {
            let i = rows.lastIndex { if case .scopeCard(target.card, _) = $0 { true } else { false } }!
            if case .scopeCard(let s, var card) = rows[i] {
                edit(&card)
                rows[i] = .scopeCard(s, card)
            }
        }
    }

    func resetScopesAndIDs(_ status: Skid_V1_ScopeStatus) {
        for id in scopes.keys { updateScope(id) { $0.status = status } }
        giveUp(at: rows.endIndex)
        scopes.removeAll()
        turns.removeAll()
        took.removeAll()
        adoptedOnly.removeAll()
        looseIDs.removeAll()
        for case .plan(let owner, let plan) in asksByID.values {
            editTurn(owner) { turn in
                let i = turn.work.lastIndex { $0.id == plan }!
                turn.work[i] = .plan(plan, requestID: RawUTF8(""), status: "plan")
            }
        }
        asksByID.removeAll()
    }

    // Permission and tool events can arrive in either order. The ask owns the call until both are present.
    func updateAsk(_ req: RawUTF8, at event: Skid_V1_SessionEvent, _ update: (inout Ask) -> Bool) {
        guard case .beatAsk(let owner, let beatID, let askID, let cid) = asksByID[req] else { preconditionFailure() }
        let current = owner == open?.id, seq = event.seq
        editTurn(owner) { turn in
            let i = turn.work.lastIndex { $0.id == beatID }!
            guard case .beat(var beat) = turn.work[i] else { preconditionFailure() }
            let j = beat.deeds.firstIndex { $0.id == askID }!
            guard case .ask(var ask) = beat.deeds[j] else { preconditionFailure() }
            guard update(&ask) else { return }
            defer {
                beat.deeds[j] = .ask(ask)
                turn.work[i] = .beat(beat)
            }
            if current { last = (seq, event.tsUnixMs) }
            if ask.status == .open { return }
            if ask.status == .accepted, var tool = ask.held {
                ask.held = nil
                tool.startMs = min(tool.endMs ?? .max, max(tool.startMs, ask.endMs!))
                if beat.closedMs == nil {
                    beat.deeds.insert(.tool(tool), at: j + 1)
                } else {
                    tool.runningAtBeatClose = true
                    let extra = Beat(id: seq, deeds: [.tool(tool)], closedMs: tool.startMs, trailingWhiteMs: 0)
                    var k = i + 1
                    while k < turn.work.count, case .beat(let next) = turn.work[k], next.said.isEmpty { k += 1 }
                    turn.work.insert(.beat(extra), at: k)
                }
                if current, let cid { toolSlots[cid] = .active(beatID: beat.closedMs == nil ? beatID : seq, toolID: tool.id) }
            } else if current, let cid {
                if ask.status == .accepted { return } // The first tool event still needs this ask.
                toolSlots[cid] = .suppressed
            }
            asksByID[req] = nil
        }
    }

    for event in events {
        let stale = event.incarnation < (currentIncarnation ?? event.incarnation)
        if stale {
            guard case .message(let message) = event.payload, message.role == .user else { continue }
        } else {
            if let currentIncarnation, event.incarnation > currentIncarnation {
                cut()
                resetScopesAndIDs(.cancelled)
                fenceSeq = event.seq - 1
            }
            currentIncarnation = event.incarnation
        }
        let seq = event.seq, ms = event.tsUnixMs, id = key(event.turnID)
        if scopeID.isEmpty {
            guard event.affectsRootFeed else { continue }
            if event.isAttention(isChild: isChild) { attention = seq }
        } else if !event.scopeID.utf8.elementsEqual(scopeID.utf8) {
            guard event.scopeID.isEmpty, case .sessionExited = event.payload else { continue }
        } else if !event.affectsFeed { continue }
        switch event.payload {
        case .scopeLifecycle(let life):
            guard let scope = key(event.scopeID) else { continue }
            if !scopeID.isEmpty {
                if life.status != .running { settle(.cut(seq: seq, ms: ms)) }
                else if open == nil, let id { turns[id] = nil }
            } else if let target = scopes[scope] {
                updateScope(scope) { card in
                    if life.status == .running { card.label = life.label; card.model = life.model }
                    card.status = life.status
                }
                if let owner = target.turn, owner == open?.id { last = (seq, ms) }
                if life.status != .running { scopes[scope] = nil }
            } else if life.status == .running {
                let card = ScopeCard(scopeID: event.scopeID, label: life.label, model: life.model, status: .running)
                scopes[scope] = (open?.id, seq)
                if open != nil { append(.scopeCard(seq, card), at: ms) }
                else { rows.append(.scopeCard(seq, card)) }
            }

        case .message(let message):
            if message.role == .user {
                let speech = Speech(id: seq, voice: .you, text: message.text, ms: ms, files: message.attachments)
                if !message.text.isEmpty { prompts.append((seq, message.text)) }
                if stale { rows.append(.loose(speech, .idle)) }
                else { placeUser(speech, id) }
                continue
            }
            guard !message.text.allSatisfy(\.isWhitespace), message.role == .thought || message.role == .assistant else { continue }
            var beat = takeBeat(event, narration: true)
            beat.said.append(Speech(id: seq, voice: message.role == .thought ? .thought : .said, text: message.text, ms: ms, files: []))
            open!.work.append(.beat(beat))
            blocks[seq] = previous?.blocks[seq] ?? parsePageBlocks(message.text)

        case .toolCall(let call):
            if let id, let owner = turns[id], owner != open?.id { continue }
            let cid = key(event.itemID)
            let terminal = call.status == .completed || call.status == .failed || call.status == .stopped
            if terminal && open == nil { continue }
            switch cid.flatMap({ toolSlots[$0] }) {
            case .suppressed: continue
            case .active(let beatID, let toolID):
                open!.editBeat(beatID) { beat in
                    let i = beat.deeds.lastIndex { $0.id == toolID }!
                    guard case .tool(var tool) = beat.deeds[i], tool.endMs == nil else { return }
                    tool.update(call, seq: seq, at: ms)
                    beat.deeds[i] = .tool(tool)
                    last = (seq, ms)
                }
            case .awaiting(let req):
                updateAsk(req, at: event) { ask in
                    var tool = ask.held ?? Tool(id: seq, startMs: terminal ? .min : ms, gapMs: 0)
                    guard tool.endMs == nil else { return false }
                    tool.update(call, seq: seq, at: ms)
                    ask.held = tool
                    return true
                }
            case nil:
                var beat = takeBeat(event)
                var tool = Tool(id: seq, startMs: ms, gapMs: beat.gap(at: ms))
                tool.update(call, seq: seq, at: ms)
                beat.deeds.append(.tool(tool))
                open!.work.append(.beat(beat))
                if let cid { toolSlots[cid] = .active(beatID: beat.id, toolID: seq) }
            }

        case .interactionOpened(let card):
            let req = key(card.providerRequestID).flatMap { asksByID[$0] == nil ? $0 : nil }
            if case .planExit(let plan) = card.kind, !plan.planMarkdown.allSatisfy(\.isWhitespace) {
                if open == nil { begin(event, implicit: true) }
                append(.plan(seq, requestID: req ?? RawUTF8(""), status: "plan"), at: ms)
                blocks[seq] = previous?.blocks[seq] ?? parsePageBlocks(plan.planMarkdown)
                if let req { asksByID[req] = .plan(turnID: open!.id, planID: seq) }
                continue
            }
            var beat = takeBeat(event)
            var index = beat.deeds.count, gap = beat.gap(at: ms)
            var joined: RawUTF8?, held: Tool?
            if let req, let cid = key(card.permission.toolCallID) {
                switch toolSlots[cid] {
                case .active(beat.id, let toolID):
                    index = beat.deeds.firstIndex { $0.id == toolID }!
                    guard case .tool(let tool) = beat.deeds.remove(at: index) else { preconditionFailure() }
                    gap = tool.gapMs
                    held = Tool(id: tool.id, aliasIDs: tool.aliasIDs, name: tool.name, object: tool.object, intent: tool.intent, state: tool.state,
                                startMs: tool.startMs, endMs: tool.endMs, gapMs: 0)
                    joined = cid
                case nil: joined = cid
                default: break
                }
                if joined != nil { toolSlots[cid] = .awaiting(reqID: req) }
            }
            let ask = Ask(id: seq, card: card, held: held, startMs: ms, gapMs: gap)
            beat.deeds.insert(.ask(ask), at: index)
            open!.work.append(.beat(beat))
            if let req { asksByID[req] = .beatAsk(turnID: open!.id, beatID: beat.id, askID: seq, toolCallID: joined) }

        case .interactionResolved(let resolution):
            guard let req = key(resolution.providerRequestID), let target = asksByID[req] else { continue }
            let status: AskStatus, label: String
            switch resolution.disposition {
            case .accepted: (status, label) = (.accepted, "approved")
            case .declined: (status, label) = (.declined, "rejected")
            case .answered: (status, label) = (.answered, "answered")
            case .cancelled: (status, label) = (.cancelled, "cancelled")
            case .expired: (status, label) = (.expired, "expired")
            default: continue
            }
            switch target {
            case .plan(let owner, let plan):
                editTurn(owner) { turn in
                    let i = turn.work.lastIndex { $0.id == plan }!
                    turn.work[i] = .plan(plan, requestID: req, status: label)
                }
                if owner == open?.id { last = (seq, ms) }
                asksByID[req] = nil
            case .beatAsk:
                updateAsk(req, at: event) { ask in
                    guard ask.status == .open else { return false }
                    ask.status = status
                    ask.endMs = ms
                    return true
                }
            }

        case .error(let error):
            if open != nil { append(.error(seq, error.message), at: ms) }
            else { rows.append(.error(seq, error.message)) }

        case .turnLifecycle(let life) where life.started:
            guard let id else { continue }
            cut(at: event)
            var prompt = reclaim([id])
            if prompt.isEmpty {
                prompt = trail.filter { looseIDs[$0.id] == nil }
                trail.removeAll { looseIDs[$0.id] == nil }
                if !prompt.isEmpty { adoptedOnly.insert(seq) }
            }
            if let newest = prompt.last { giveUp(before: newest.id, at: rows.endIndex) }
            begin(event, implicit: false, prompt: prompt)

        case .turnLifecycle(let life):
            guard let id, let turn = open, turn.turnID == nil || turn.turnID == id else { continue }
            if scopeID.isEmpty && !turn.implicit && !isChild { attention = seq }
            settle(life.stopped ? .stopped(seq: seq, ms: ms) : .done(seq: seq, ms: ms))
            let ids = Set(life.took.compactMap(key))
            for id in ids { took[id] = turn.id }
            if !ids.isEmpty { rows += reclaim(ids).map { .loose($0, .taken) } }

        case .sessionExited(let exit):
            if scopeID.isEmpty { cut(at: event) }
            else { settle(.cut(seq: seq, ms: ms)) }
            // An anonymous ask has no registry entry. Expire the rows themselves, back to the fence.
            for i in rows.indices.reversed() {
                guard case .turn(var turn) = rows[i] else { continue }
                if turn.id <= fenceSeq { break }
                turn.editDeeds { deed in
                    if case .ask(var ask) = deed, ask.status == .open {
                        ask.status = .expired
                        deed = .ask(ask)
                    }
                }
                rows[i] = .turn(turn)
            }
            resetScopesAndIDs(exit.ok ? .cancelled : .failed)
            if scopeID.isEmpty { rows.append(.exit(seq, exit, ms: ms)) }
            fenceSeq = seq
        default: break
        }
    }
    if let turn = open, turn.implicit, turn.turnID == nil || turn.turnID != key(activeTurnID) { cut() }
    if let open { rows.append(.turn(open)) }
    rows += trail.map { .loose($0, open == nil ? .idle : .waiting) }
    return TurnFeed(rows: rows, blocks: blocks, prompts: prompts, attentionSeq: attention)
}
