import Foundation

extension Skid_V1_SessionEvent {
    var affectsFeed: Bool {
        switch payload {
        case .message(let message): !message.partial
        case .usageUpdated, .titleUpdated, .nativeIDBound, .worktreeBound, nil: false
        default: true
        }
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

public func advanceTailWatermark(seen: Int64?, tailSeq: Int64?, isVisible: Bool, isNearBottom: Bool, historyComplete: Bool) -> Int64? {
    guard isVisible, seen == nil || isNearBottom else { return seen }
    return tailSeq ?? (historyComplete ? 0 : seen)
}

public struct ToolStep: Identifiable, Sendable {
    public enum State: Sendable { case running, completed, failed, stopped }
    public let id, startedAtMs: Int64
    public fileprivate(set) var toolName = "", summary = ""
    public fileprivate(set) var state: State = .running
    public fileprivate(set) var finishedAtMs: Int64?
    public var elapsedSeconds: Int? { finishedAtMs.map { Int(max(0, $0 - startedAtMs) / 1000) } }

    fileprivate mutating func update(_ tool: Skid_V1_ToolCallEvent, at time: Int64) {
        if toolName.isEmpty { toolName = tool.toolName }
        if summary.isEmpty { summary = tool.summary }
        if tool.status == .completed || tool.status == .failed {
            state = tool.status == .completed ? .completed : .failed
            finishedAtMs = time
        }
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
    fileprivate mutating func resolve(_ steps: [Int64: ToolStep], stoppedAt: Int64?) {
        var positions: [String: Int] = [:]
        var end = finishedAtMs ?? startedAtMs
        var running = false
        if case .thought = entries.last { running = finishedAtMs == nil }
        for i in entries.indices {
            guard var step = steps[entries[i].id] else { continue }
            if step.state == .running, let stoppedAt {
                step.state = .stopped
                step.finishedAtMs = stoppedAt
                isStopped = true
            }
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

public struct FeedItem: Identifiable, Sendable {
    public enum Content: Sendable {
        case message(Skid_V1_MessageEvent), work(WorkRun), childReport(ChildReportRef)
        case plan(opening: Skid_V1_Interaction, status: String)
        case receipt(Receipt), error(String), exit(Skid_V1_SessionExitedEvent, atMs: Int64), turnFooter
    }
    public let id: Int64
    public fileprivate(set) var content: Content
    public fileprivate(set) var blocks: [PageBlock] = []
    public fileprivate(set) var elapsedSeconds: Int?
}

// Stable until the next rebuild, so find can reuse parsed spans across keystrokes.
public final class FeedProjection: Sendable {
    public let items: [FeedItem]
    public let openTurn: Skid_V1_SessionEvent?
    public let prompts: [(seq: Int64, text: String)]

    init(items: [FeedItem] = [], openTurn: Skid_V1_SessionEvent? = nil, prompts: [(Int64, String)] = []) {
        self.items = items
        self.openTurn = openTurn
        self.prompts = prompts
    }
}

public func buildFeed(orderedEvents events: [Skid_V1_SessionEvent]) -> FeedProjection {
    var items: [FeedItem] = []
    var openTurn: Skid_V1_SessionEvent?
    var prompts: [(Int64, String)] = []
    var firstToolSeq: [RawUTF8: Int64] = [:]
    var steps: [Int64: ToolStep] = [:]
    var turnIndex = 0
    var opened: [RawUTF8: (card: Skid_V1_Interaction, planIndex: Int?)] = [:]
    var run: WorkRun?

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
        firstToolSeq.removeAll()
        steps.removeAll()
    }

    for event in events where event.affectsFeed {
        let seq = event.seq, time = event.tsUnixMs
        switch event.payload {
        case .toolCall(let tool):
            let key = RawUTF8(event.itemID)
            if !event.itemID.isEmpty, let first = firstToolSeq[key] {
                steps[first]?.update(tool, at: time)
                continue
            }
            if !event.itemID.isEmpty { firstToolSeq[key] = seq }
            var step = ToolStep(id: seq, startedAtMs: time)
            step.update(tool, at: time)
            steps[seq] = step
            if run == nil { run = WorkRun(id: seq, startedAtMs: time) }
            run?.entries.append(.step(step))
        case .message(let message) where message.role == .thought:
            if run == nil { run = WorkRun(id: seq, startedAtMs: time) }
            run?.entries.append(.thought(id: seq, text: message.text))
        case .message(let message):
            flush(at: time)
            if message.role == .childReport, let ref = ChildReportRef(message.text) {
                items.append(.init(id: seq, content: .childReport(ref)))
            } else {
                if message.role == .user, !message.text.isEmpty { prompts.append((seq, message.text)) }
                let blocks = message.role == .assistant ? parsePageBlocks(message.text) : []
                items.append(.init(id: seq, content: .message(message), blocks: blocks))
            }
        case .interactionOpened(let card):
            var index: Int?
            if case .planExit(let plan) = card.kind, !plan.planMarkdown.isEmpty {
                flush(at: time)
                index = items.count
                items.append(.init(id: seq, content: .plan(opening: card, status: "plan"), blocks: parsePageBlocks(plan.planMarkdown)))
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
                items[index].content = .plan(opening: card, status: status)
            } else {
                flush(at: time)
                let question = card?.question
                let prompt = question?.message.isEmpty == false ? question?.message : question?.items.first?.prompt
                let receipt = Receipt(status: status, toolName: card?.permission.toolName ?? "", summary: prompt ?? card?.permission.summary ?? "")
                items.append(.init(id: seq, content: .receipt(receipt)))
            }
        case .turnLifecycle(let turn):
            if !turn.started, let start = openTurn, start.turnID != event.turnID { continue }
            finishWork(at: time)
            if turn.started { openTurn = event }
            else if let start = openTurn {
                let seconds = Int(max(0, time - start.tsUnixMs) / 1000)
                if let last = items.indices.last, items[last].id > start.seq,
                   case .message(let message) = items[last].content, message.role == .assistant {
                    items[last].elapsedSeconds = seconds
                } else { items.append(.init(id: seq, content: .turnFooter, elapsedSeconds: seconds)) }
                openTurn = nil
            }
        case .error(let error):
            flush(at: time)
            items.append(.init(id: seq, content: .error(error.message)))
        case .sessionExited(let exit):
            finishWork(at: time)
            opened.removeAll()
            openTurn = nil
            items.append(.init(id: seq, content: .exit(exit, atMs: time)))
        default: break
        }
    }
    finishWork(at: nil)
    return FeedProjection(items: items, openTurn: openTurn, prompts: prompts)
}
