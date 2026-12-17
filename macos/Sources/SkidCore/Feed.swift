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

public struct ToolStep: Identifiable, Sendable {
    public enum State: Sendable { case running, completed, failed, stopped }
    public let id, startedAtMs: Int64
    public let itemID: RawUTF8?
    public fileprivate(set) var toolName = "", summary = ""
    public fileprivate(set) var state: State = .running
    public fileprivate(set) var finishedAtMs: Int64?
    public var elapsedSeconds: Int? { finishedAtMs.map { Int(max(0, $0 - startedAtMs) / 1000) } }

    public func isWaiting(in pending: [Skid_V1_Interaction]) -> Bool {
        guard state == .running, let itemID else { return false }
        return pending.contains {
            if case .permission(let prompt) = $0.kind { RawUTF8(prompt.toolCallID) == itemID } else { false }
        }
    }

    fileprivate mutating func update(_ tool: Skid_V1_ToolCallEvent, at time: Int64) {
        if toolName.isEmpty { toolName = tool.toolName }
        if summary.isEmpty { summary = tool.summary }
        switch tool.status {
        case .completed: state = .completed
        case .failed: state = .failed
        case .stopped: state = .stopped
        default: return
        }
        finishedAtMs = time
    }
}

public enum WorkEntry: Identifiable, Sendable {
    case thought(id: Int64, text: String)
    case step(ToolStep)

    public var id: Int64 {
        switch self {
        case .thought(let id, _): id
        case .step(let step): step.id
        }
    }
}

public struct WorkRun: Identifiable, Sendable {
    public let id, startedAtMs: Int64
    public fileprivate(set) var entries: [WorkEntry] = []
    public fileprivate(set) var finishedAtMs: Int64?
    public var elapsedSeconds: Int? { finishedAtMs.map { Int(max(0, $0 - startedAtMs) / 1000) } }
    public var isLive: Bool { finishedAtMs == nil }
    public fileprivate(set) var isStopped = false
    public fileprivate(set) var failedCount = 0
    public fileprivate(set) var toolCounts: [(name: String, count: Int)] = []
    public var stepCount: Int { toolCounts.reduce(0) { $0 + $1.count } }

    // A tool can finish after another run or a message. Resolve each entry once, in opening order.
    fileprivate mutating func resolve(_ steps: [RawUTF8: ToolStep], stoppedAt: Int64?) {
        var positions: [String: Int] = [:]
        var end = finishedAtMs ?? startedAtMs
        var running = false
        if case .thought = entries.last { running = finishedAtMs == nil }
        for i in entries.indices {
            guard case .step(var step) = entries[i] else { continue }
            if let key = step.itemID, let updated = steps[key] { step = updated }
            if step.state == .running, let stoppedAt {
                step.state = .stopped
                step.finishedAtMs = stoppedAt
            }
            if step.state == .stopped { isStopped = true }
            entries[i] = .step(step)
            let name = step.toolName.isEmpty ? "tool" : step.toolName
            if let position = positions[name] { toolCounts[position].count += 1 }
            else {
                positions[name] = toolCounts.count
                toolCounts.append((name, 1))
            }
            if step.state == .failed { failedCount += 1 }
            if let time = step.finishedAtMs { end = max(end, time) } else { running = true }
        }
        if !toolCounts.isEmpty { finishedAtMs = running ? nil : end }
    }
}

public struct Receipt: Sendable {
    public let status, toolName, summary: String
}

public struct ScopeCard: Sendable {
    public let scopeID: String
    public fileprivate(set) var label, model: String
    public fileprivate(set) var status: Skid_V1_ScopeStatus
}

public struct FeedItem: Identifiable, Sendable {
    public enum Content: Sendable {
        case message(Skid_V1_MessageEvent), work(WorkRun), scopeCard(ScopeCard)
        case plan(requestID: String, status: String)
        case receipt(Receipt), error(String), exit(Skid_V1_SessionExitedEvent, atMs: Int64), turnFooter
    }
    public let id: Int64
    public fileprivate(set) var content: Content
    public fileprivate(set) var blocks: [PageBlock] = []
    public fileprivate(set) var elapsedSeconds: Int?
    public fileprivate(set) var endSeq: Int64?
    public var attentionSeq: Int64 { endSeq ?? id }
    var isAssistantMessage: Bool {
        if case .message(let message) = content { message.role == .assistant } else { false }
    }

    public func isAttention(isChild: Bool) -> Bool {
        switch content {
        case .plan, .error: true
        case .exit(let exit, _): !isChild || !exit.ok
        case .turnFooter: !isChild
        case .message: !isChild && endSeq != nil
        default: false
        }
    }
}

// Stable until the next rebuild, so find can reuse parsed spans across keystrokes.
public final class FeedProjection: Sendable {
    public let items: [FeedItem]
    public let prompts: [(seq: Int64, text: String)]
    let attentionSeq: Int64

    init(items: [FeedItem] = [], prompts: [(Int64, String)] = [], attentionSeq: Int64 = 0) {
        self.attentionSeq = attentionSeq
        self.items = items
        self.prompts = prompts
    }
}

public func buildFeed(orderedEvents events: [Skid_V1_SessionEvent], scopeID: String = "", isChild: Bool = false,
                      reusing previous: FeedProjection? = nil) -> FeedProjection {
    var items: [FeedItem] = []
    var scopes: [RawUTF8: Int] = [:]
    var attentionSeq: Int64 = 0
    var turnStart: (id: String, seq: Int64, time: Int64)?
    var prompts: [(Int64, String)] = []
    var steps: [RawUTF8: ToolStep] = [:]
    var turnIndex = 0
    var opened: [RawUTF8: (card: Skid_V1_Interaction, planIndex: Int?)] = [:]
    var run: WorkRun?
    let previousItems = previous?.items ?? []
    var cursor = previousItems.startIndex

    func blocks(at seq: Int64, markdown: String) -> [PageBlock] {
        while cursor < previousItems.endIndex, previousItems[cursor].id < seq { cursor += 1 }
        if cursor < previousItems.endIndex, previousItems[cursor].id == seq { return previousItems[cursor].blocks }
        return parsePageBlocks(markdown)
    }

    func flush(at time: Int64?) {
        if var work = run {
            if case .thought = work.entries.last { work.finishedAtMs = time }
            items.append(.init(id: work.id, content: .work(work)))
            run = nil
        }
    }

    func finishWork(at time: Int64?) {
        flush(at: time)
        for i in turnIndex..<items.count {
            if case .work(var work) = items[i].content {
                work.resolve(steps, stoppedAt: time)
                items[i].content = .work(work)
            }
        }
        turnIndex = items.count
        steps.removeAll()
    }

    func settle(_ index: Int, _ status: Skid_V1_ScopeStatus) {
        if case .scopeCard(var card) = items[index].content {
            card.status = status
            items[index].content = .scopeCard(card)
        }
    }

    for event in events where scopeID.isEmpty ? event.affectsRootFeed : event.affectsFeed {
        let seq = event.seq, time = event.tsUnixMs
        if scopeID.isEmpty && event.scopeID.isEmpty && event.isAttention(isChild: isChild) { attentionSeq = seq }
        if !scopeID.isEmpty && !event.scopeID.utf8.elementsEqual(scopeID.utf8) {
            if event.scopeID.isEmpty, case .sessionExited = event.payload { finishWork(at: time) }
            continue
        }
        switch event.payload {
        case .scopeLifecycle(let life):
            let key = RawUTF8(event.scopeID)
            if !scopeID.isEmpty {
                if life.status != .running { finishWork(at: time) }
            } else if life.status == .running {
                if let i = scopes[key], case .scopeCard(var card) = items[i].content {
                    card.label = life.label
                    card.model = life.model
                    items[i].content = .scopeCard(card)
                } else {
                    flush(at: time)
                    scopes[key] = items.count
                    let card = ScopeCard(scopeID: event.scopeID, label: life.label, model: life.model, status: .running)
                    items.append(.init(id: seq, content: .scopeCard(card)))
                }
            } else if let i = scopes.removeValue(forKey: key) { settle(i, life.status) }
        case .toolCall(let tool):
            let key = event.itemID.isEmpty ? nil : RawUTF8(event.itemID)
            if let key, steps[key] != nil {
                steps[key]?.update(tool, at: time)
                continue
            }
            var step = ToolStep(id: seq, startedAtMs: time, itemID: key)
            step.update(tool, at: time)
            if let key { steps[key] = step }
            if run == nil { run = WorkRun(id: seq, startedAtMs: time) }
            run?.entries.append(.step(step))
        case .message(let message) where message.role == .thought:
            if run == nil { run = WorkRun(id: seq, startedAtMs: time) }
            run?.entries.append(.thought(id: seq, text: message.text))
        case .message(let message):
            flush(at: time)
            if message.role == .user, !message.text.isEmpty { prompts.append((seq, message.text)) }
            items.append(.init(id: seq, content: .message(message),
                               blocks: message.role == .assistant ? blocks(at: seq, markdown: message.text) : []))
        case .interactionOpened(let card):
            var index: Int?
            if case .planExit(let plan) = card.kind, !plan.planMarkdown.isEmpty {
                flush(at: time)
                index = items.count
                items.append(.init(id: seq, content: .plan(requestID: card.providerRequestID, status: "plan"),
                                   blocks: blocks(at: seq, markdown: plan.planMarkdown)))
            }
            opened[RawUTF8(card.providerRequestID)] = (card, index)
        case .interactionResolved(let resolution):
            let opening = opened.removeValue(forKey: RawUTF8(resolution.providerRequestID))
            let card = opening?.card
            let isPlan = if case .planExit = card?.kind { true } else { false }
            let status: String
            switch resolution.disposition {
            case .accepted: status = isPlan ? "approved" : "allowed"
            case .declined: status = isPlan ? "rejected" : "denied"
            case .answered: status = "answered"
            case .cancelled: status = "cancelled"
            case .expired: status = "expired"
            default: continue
            }
            if let card, let index = opening?.planIndex {
                items[index].content = .plan(requestID: card.providerRequestID, status: status)
            } else {
                flush(at: time)
                let question = card?.question
                let prompt = question?.message.isEmpty == false ? question?.message : question?.items.first?.prompt
                let receipt = Receipt(status: status, toolName: card?.permission.toolName ?? "", summary: prompt ?? card?.permission.summary ?? "")
                items.append(.init(id: seq, content: .receipt(receipt)))
            }
        case .turnLifecycle(let turn) where !event.turnID.isEmpty:
            if !turn.started, let start = turnStart, !start.id.utf8.elementsEqual(event.turnID.utf8) { continue }
            finishWork(at: time)
            if turn.started { turnStart = (event.turnID, seq, time) }
            else if let start = turnStart {
                if scopeID.isEmpty && !isChild { attentionSeq = seq }
                let seconds = Int(max(0, time - start.time) / 1000)
                if let last = items.indices.last, items[last].id > start.seq, items[last].isAssistantMessage {
                    items[last].elapsedSeconds = seconds
                    items[last].endSeq = seq
                } else { items.append(.init(id: seq, content: .turnFooter, elapsedSeconds: seconds)) }
                turnStart = nil
            }
        case .error(let error):
            flush(at: time)
            items.append(.init(id: seq, content: .error(error.message)))
        case .sessionExited(let exit):
            for i in scopes.values { settle(i, exit.ok ? .cancelled : .failed) }
            scopes.removeAll()
            finishWork(at: time)
            opened.removeAll()
            turnStart = nil
            items.append(.init(id: seq, content: .exit(exit, atMs: time)))
        default: break
        }
    }
    finishWork(at: nil)
    return FeedProjection(items: items, prompts: prompts, attentionSeq: attentionSeq)
}
