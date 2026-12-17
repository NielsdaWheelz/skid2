import CoreGraphics
import Foundation

public enum Verb: String, Sendable {
    case read, search, run, edit, fetch, spawn, call

    public static func from(toolName: String) -> Verb {
        switch toolName.lowercased() {
        case "read": .read
        case "grep", "glob": .search
        case "bash": .run
        case "edit": .edit
        case "web": .fetch
        case "agent": .spawn
        default: .call
        }
    }
}

public func formatDuration(seconds: Double) -> String {
    let s = max(1, Int(seconds.rounded()))
    return s < 60 ? "\(s)s" : String(format: "%dm%02ds", s / 60, s % 60)
}

public extension Skid_V1_Interaction {
    var label: String {
        switch kind {
        case .permission(let p): p.summary
        case .question(let q): q.message.isEmpty ? q.items.first?.prompt ?? "" : q.message
        case .planExit: "ready to approve"
        case nil: ""
        }
    }
}

public extension Ask {
    var label: String { card.label }
}

public extension Tool {
    var verb: Verb { .from(toolName: name) }

    var path: (directory: String, basename: String)? {
        guard verb == .read || verb == .edit, !object.contains(where: \.isWhitespace), object.utf8.last != 0x2F else { return nil }
        let path = splitDiffPath(RawUTF8(object))
        guard !path.directory.isEmpty else { return nil }
        return (String(path.directory), String(path.filename))
    }
}

public extension Deed {
    func seconds(until nowMs: Int64) -> Double { Double(max(0, (endMs ?? nowMs) - startMs)) / 1000 }
    var verb: String {
        switch self { case .tool(let t): t.verb.rawValue; case .ask: "ask" }
    }
    var object: String {
        switch self {
        case .tool(let t):
            t.verb == .call ? [t.name, t.object].filter { !$0.isEmpty }.joined(separator: " ") : t.object
        case .ask(let a): a.label
        }
    }
    func active(pendingIDs: Set<RawUTF8>) -> Bool {
        switch self { case .tool(let t): t.state == .running; case .ask(let a): a.isPending(pendingIDs) }
    }
}

public struct StripMark: Equatable, Sendable {
    public enum Tone: Sendable { case ink, mid, good, bad, faint }
    public let rect: CGRect
    public let tone: Tone
    public let hollow: Bool
}

public struct StripLayout: Equatable, Sendable {
    public let marks: [StripMark]
    public let width, height: CGFloat
    public let penOrigin: CGPoint?

    public var firstRow: StripLayout {
        let row = marks.prefix { $0.rect.minY < 16 }
        return StripLayout(marks: Array(row), width: row.last?.rect.maxX ?? 0, height: 16, penOrigin: nil)
    }
}

public func layoutStrip(groups: [Beat], maxWidth: CGFloat, nowMs: Int64, pendingIDs: Set<RawUTF8> = [],
                        penGapSeconds: Double? = nil, trueDuration: Bool = false) -> StripLayout {
    func px(_ seconds: Double) -> CGFloat { (2 * sqrt(max(0, seconds))).rounded() }
    var x: CGFloat = 0, y: CGFloat = 0
    var marks: [StripMark] = []
    func advance(_ width: CGFloat, gap: CGFloat) -> CGFloat {
        if x > 0 && x + gap + width > maxWidth { y += 16; x = 0 }
        else { x += gap }
        defer { x += width }
        return x
    }
    for (g, beat) in groups.enumerated() {
        if g > 0 {
            let left = advance(5, gap: 3)
            marks.append(.init(rect: CGRect(x: left, y: y, width: 1, height: 16), tone: .faint, hollow: false))
        }
        for (i, deed) in beat.deeds.enumerated() {
            var end = deed.endMs ?? nowMs
            if case .ask(let a) = deed, a.endMs == nil && !a.isPending(pendingIDs) {
                end = a.startMs
            }
            if !trueDuration {
                if let closed = beat.closedMs {
                    if deed.runningAtBeatClose || deed.endMs == nil { end = closed }
                    if i == beat.deeds.count - 1 { end = min(end, closed) }
                }
                if i + 1 < beat.deeds.count {
                    let next = beat.deeds[i + 1].startMs
                    if next >= deed.startMs { end = min(end, next) }
                }
            }
            var width = max(2, px(Double(end - deed.startMs) / 1000))
            var height: CGFloat = 10, descender: CGFloat = 0
            var tone = StripMark.Tone.ink, hollow = false
            switch deed {
            case .ask:
                hollow = true
                width = min(24, max(4, width))
            case .tool(let tool) where tool.state == .stopped:
                hollow = true
                tone = .mid
                if trueDuration || !tool.runningAtBeatClose { width = max(4, width) }
            case .tool(let tool):
                switch tool.verb {
                case .run, .spawn: break
                case .edit: descender = 3
                default: height = 4; tone = .mid
                }
                if tool.state == .running { tone = .good }
                if tool.state == .failed { tone = .bad }
            }
            width = min(trueDuration ? 40 : max(1, maxWidth), width)
            let gap = i == 0 ? 0 : max(1, px(Double(deed.gapMs) / 1000))
            let rect = CGRect(x: advance(width, gap: gap), y: y + 12 - height, width: width, height: height + descender)
            marks.append(.init(rect: rect, tone: tone, hollow: hollow))
        }
        if !trueDuration, let white = beat.trailingWhiteMs { x = min(maxWidth, x + px(Double(white) / 1000)) }
    }
    let pen = penGapSeconds.map { CGPoint(x: advance(8, gap: max(2, px($0))), y: y + 10) }
    return StripLayout(marks: marks, width: x, height: y + 16, penOrigin: pen)
}

public struct LedgerRow: Sendable {
    public let id: Seq
    public let deed: Deed
    public let directory, object, intent: String
    public let endMs: Int64?
}

public func coalesceLedgerRows(_ deeds: [Deed]) -> [LedgerRow] {
    func read(_ d: Deed) -> (directory: String, basename: String)? {
        guard case .tool(let t) = d, t.verb == .read, t.state == .done, !t.runningAtBeatClose, t.intent.isEmpty else { return nil }
        return t.path
    }
    var rows: [LedgerRow] = []
    var rest = deeds[...]
    while let first = rest.popFirst() {
        var longest = first, end = first.endMs
        var dir = "", object = first.object, intent = ""
        if case .tool(let tool) = first {
            intent = tool.intent
            if let path = tool.path { dir = path.directory; object = path.basename }
        }
        if let path = read(first) {
            var names = [(path.basename, 1)]
            for _ in 1..<6 {
                guard let next = rest.first, let file = read(next), file.directory.utf8.elementsEqual(dir.utf8) else { break }
                rest.removeFirst()
                if let i = names.firstIndex(where: { $0.0.utf8.elementsEqual(file.basename.utf8) }) { names[i].1 += 1 }
                else { names.append((file.basename, 1)) }
                if next.seconds(until: 0) > longest.seconds(until: 0) { longest = next }
                end = max(end!, next.endMs!)
            }
            object = names.map { $1 == 1 ? $0 : "\($0)×\($1)" }.joined(separator: ", ")
        }
        rows.append(.init(id: first.id, deed: longest, directory: dir, object: object, intent: intent, endMs: end))
    }
    return rows
}

public func mergedReadout(_ beats: [Beat]) -> String {
    let speeches = beats.flatMap(\.said), deeds = beats.flatMap(\.deeds)
    var failed = 0, files = Set<RawUTF8>()
    for case .tool(let tool) in deeds {
        if tool.state == .failed { failed += 1 }
        if tool.verb == .edit && tool.state == .done {
            for path in tool.object.components(separatedBy: ", ") where !path.isEmpty { files.insert(RawUTF8(path)) }
        }
    }
    func count(_ n: Int, _ word: String, suffix: String = "") -> String? {
        n == 0 ? nil : "\(n) " + word + (n == 1 ? "" : "s") + suffix
    }
    return [deeds.isEmpty ? nil : String(deeds.count), count(speeches.count { $0.voice == .thought }, "thought"),
            count(speeches.count { $0.voice == .said }, "note"), failed == 0 ? nil : "\(failed) failed",
            count(files.count, "file", suffix: " edited")].compactMap { $0 }.joined(separator: " · ")
}

public func buildReadoutExceptions(_ deeds: [Deed], pendingIDs: Set<RawUTF8>) -> [String] {
    func cut(_ text: String, _ n: Int) -> String { text.count <= n ? text : text.prefix(n - 1) + "…" }
    var failures: [String] = [], asks: [String] = [], edits: [String] = [], slow: [String] = []
    for deed in deeds {
        switch deed {
        case .ask(let ask):
            if ask.isPending(pendingIDs) { asks.append("\(waitingWord(for: ask.card)) \(cut(ask.label, 40))") }
        case .tool(let tool):
            let seconds = deed.seconds(until: tool.startMs), duration = formatDuration(seconds: seconds)
            if tool.state == .failed || tool.state == .stopped {
                let target = cut(deed.object, 36)
                let object = target.isEmpty ? "" : " " + target
                failures.append(tool.state == .failed ? "failed\(object) \(duration)" : "stopped\(object) after \(duration)")
            } else if tool.verb == .edit {
                for file in deed.object.components(separatedBy: ", ") where !file.isEmpty && file.utf8.last != 0x2F {
                    let name = splitDiffPath(RawUTF8(file)).filename
                    if !edits.contains(where: { $0.utf8.elementsEqual(name.utf8) }) { edits.append(String(name)) }
                }
            } else if seconds >= 8 {
                let target = cut(deed.object, 30)
                slow.append(target.isEmpty ? duration : "\(target) \(duration)")
            }
        }
    }
    var result = failures + asks
    if !edits.isEmpty {
        result.append("edit " + edits.prefix(3).joined(separator: ", ") + (edits.count > 3 ? " +\(edits.count - 3)" : ""))
    }
    result += slow
    return result.count <= 3 ? result : Array(result.prefix(3)) + ["+\(result.count - 3)"]
}
