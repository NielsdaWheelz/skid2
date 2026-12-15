import Foundation
import SwiftUI

public struct MarkdownBlock: Equatable, Sendable {
    public enum Kind: Equatable, Sendable { case heading(Int), paragraph, listItem(String), quote, code }
    public let kind: Kind
    public let text: String

    public var rendered: AttributedString {
        guard kind != .code else { return AttributedString(text) }
        return (try? AttributedString(markdown: text, options: .init(interpretedSyntax: .inlineOnlyPreservingWhitespace)))
            ?? AttributedString(text)
    }
}

public func parseMarkdownBlocks(_ text: String) -> [MarkdownBlock] {
    let lines = text.split(omittingEmptySubsequences: false, whereSeparator: \.isNewline)
    var rest = lines[...]
    var paragraphStart = rest.startIndex
    var blocks: [MarkdownBlock] = []
    func source(_ range: Range<Int>) -> String {
        guard let first = lines[range].first, let last = lines[range].last else { return "" }
        return String(text[first.startIndex..<last.endIndex])
    }
    func finishParagraph(at end: Int) {
        if paragraphStart < end { blocks.append(.init(kind: .paragraph, text: source(paragraphStart..<end))) }
        paragraphStart = rest.startIndex
    }

    let fence = /^ {0,3}(`{3,}|~{3,})(.*)$/
    let quote = /^ {0,3}> ?(.*)$/
    let tableSeparator = /^ {0,3}\|(?:\h*:?-+:?\h*\|)+\h*$/
    let pipeRow = /^ {0,3}\|.*\|\h*$/
    while let line = rest.popFirst() {
        let start = rest.startIndex - 1
        let block: MarkdownBlock
        if line.allSatisfy(\.isWhitespace) {
            finishParagraph(at: start)
            continue
        } else if let (_, marks, info) = line.wholeMatch(of: fence)?.output,
                  marks.first == "~" || !info.contains("`") {
            let end = rest.firstIndex { row in
                guard let (_, close, tail) = row.wholeMatch(of: fence)?.output else { return false }
                return close.hasPrefix(marks) && tail.allSatisfy(\.isWhitespace)
            } ?? rest.endIndex
            block = .init(kind: .code, text: source(rest.startIndex..<end))
            rest = rest[end...].dropFirst()
        } else if let match = line.wholeMatch(of: /^ {0,3}(#{1,6})(?:\s+|$)(.*)$/) {
            block = .init(kind: .heading(match.1.count), text: String(match.2))
        } else if let match = line.wholeMatch(of: /^ {0,3}[-*+](?:\s+|$)(.*)$/) {
            block = .init(kind: .listItem("•"), text: String(match.1))
        } else if let match = line.wholeMatch(of: /^ {0,3}([0-9]+)[.)](?:\s+|$)(.*)$/), let number = Int(match.1) {
            block = .init(kind: .listItem("\(number)."), text: String(match.2))
        } else if let match = line.wholeMatch(of: quote) {
            var rows = [match.1]
            while let next = rest.first?.wholeMatch(of: quote) {
                rows.append(next.1)
                rest.removeFirst()
            }
            block = .init(kind: .quote, text: rows.joined(separator: "\n"))
        } else if line.wholeMatch(of: pipeRow) != nil {
            rest = rest.drop { $0.wholeMatch(of: pipeRow) != nil }
            let rows = start..<rest.startIndex
            guard rows.count > 1, lines[rows].contains(where: { $0.wholeMatch(of: tableSeparator) != nil }) else { continue }
            block = .init(kind: .code, text: source(rows))
        } else { continue }
        finishParagraph(at: start)
        blocks.append(block)
    }
    finishParagraph(at: lines.endIndex)
    return blocks
}

public func httpURL(_ raw: String) -> URL? {
    guard let url = URL(string: raw.trimmingCharacters(in: .whitespacesAndNewlines), encodingInvalidCharacters: false),
          ["http", "https"].contains(url.scheme?.lowercased()), let host = url.host, !host.isEmpty else { return nil }
    return url
}

public extension Skid_V1_MessageEvent {
    var attachmentLabel: String { attachments.map(\.filename).joined(separator: " · ") }
}

public extension Skid_V1_SessionExitedEvent {
    var displayLabel: String { ok ? "ended" : (reason.isEmpty ? "failed" : "failed · \(reason)") }
}

public enum SearchSegment: Hashable, Sendable {
    public enum StepPart: Sendable { case label, input, output }
    case body, attachments, block(Int), thought(Int), step(Int64, StepPart)
}

public struct SearchMatch: Equatable, Sendable {
    public let itemID: Int64
    public let segment: SearchSegment
    public let range: NSRange

    public var workRowID: String? {
        switch segment {
        case .thought(let index): "t\(itemID).\(index)"
        case .step(let id, _): "s\(id)"
        default: nil
        }
    }
}

public struct SearchResults: Sendable {
    public let query: String
    public let matches: [SearchMatch]
    // One styled copy per matching segment, shared across every next/previous command.
    fileprivate let highlights: [Int64: [SearchSegment: AttributedString]]

    public func highlights(for itemID: Int64, active: SearchMatch?) -> [SearchSegment: AttributedString] {
        guard var segments = highlights[itemID] else { return [:] }
        if let active, active.itemID == itemID, let text = segments[active.segment],
           let range = Range(active.range, in: text) {
            segments[active.segment]?[range].backgroundColor = Color.accentColor.opacity(0.35)
        }
        return segments
    }
}

@concurrent public func findMatches(in items: [FeedItem], query: String) async -> SearchResults {
    var matches: [SearchMatch] = []
    var highlights: [Int64: [SearchSegment: AttributedString]] = [:]
    let key = NSAttributedString.Key(AttributeScopes.SwiftUIAttributes.BackgroundColorAttribute.name)
    let color = Color.accentColor.opacity(0.16)
    for item in items {
        if Task.isCancelled || query.isEmpty { break }
        func collect(_ source: AttributedString, _ segment: SearchSegment = .body) {
            let text = String(source.characters) as NSString
            let first = matches.count
            var start = 0
            while start < text.length {
                let hit = text.range(of: query, options: .caseInsensitive, range: NSRange(location: start, length: text.length - start))
                guard hit.location != NSNotFound, hit.length > 0 else { break }
                matches.append(.init(itemID: item.id, segment: segment, range: hit))
                start = NSMaxRange(hit)
            }
            guard matches.count > first else { return }
            let result = NSMutableAttributedString(attributedString: NSAttributedString(source))
            result.beginEditing()
            for hit in matches[first...] { result.addAttribute(key, value: color, range: hit.range) }
            result.endEditing()
            highlights[item.id, default: [:]][segment] = AttributedString(result)
        }
        func collectMarkdown(_ text: String) {
            for (index, block) in parseMarkdownBlocks(text).enumerated() {
                collect(block.rendered, .block(index))
            }
        }
        switch item.content {
        case .message(let message):
            if message.role == .assistant { collectMarkdown(message.text) }
            else { collect(AttributedString(message.text)) }
            collect(AttributedString(message.attachmentLabel), .attachments)
        case .plan(let markdown, _): collectMarkdown(markdown)
        case .work(let run):
            for (index, thought) in run.thoughts.enumerated() { collect(AttributedString(thought), .thought(index)) }
            for step in run.steps {
                collect(AttributedString(step.displayLabel), .step(step.id, .label))
                collect(AttributedString(step.inputJSON), .step(step.id, .input))
                collect(AttributedString(step.outputJSON), .step(step.id, .output))
            }
        case .childReport(let ref): collect(AttributedString(ref.displayLabel))
        case .receipt(let text), .error(let text): collect(AttributedString(text))
        case .exit(let exit): collect(AttributedString(exit.displayLabel))
        case .turnFooter: break
        }
    }
    return SearchResults(query: query, matches: matches, highlights: highlights)
}

public enum QuotaTone: Equatable, Sendable { case neutral, low, empty }

public extension Skid_V1_QuotaMeter {
    var percent: Double? {
        if hasUsablePercent { return Double(usablePercent) }
        guard case .sharePercent(let share) = balance.kind, share.isFinite else { return nil }
        return share
    }

    private func roundsToZero(_ percent: Double) -> Bool { percent < 0.05 }

    var value: String {
        guard let percent else {
            if case .disabled = balance.kind { return "off" }
            return "—"
        }
        let format = FloatingPointFormatStyle<Double>.number.locale(Locale(identifier: "en_US_POSIX"))
            .precision(.fractionLength(0...1)).rounded(rule: .toNearestOrAwayFromZero)
        return roundsToZero(percent) ? "0%" : percent.formatted(format) + "%"
    }

    var tone: QuotaTone {
        guard let percent, percent <= 25 else { return .neutral }
        return roundsToZero(percent) ? .empty : .low
    }
}

public extension Skid_V1_ProfileQuota {
    var displayLabel: String { label.isEmpty ? profileKey : label }
    var tightest: Skid_V1_QuotaMeter? {
        guard state != .unavailable else { return nil }
        return meters.first { !tightestID.isEmpty && $0.id == tightestID }
            ?? meters.min { ($0.percent ?? .infinity) < ($1.percent ?? .infinity) }
    }
}

public func meterTitle(_ meter: Skid_V1_QuotaMeter) -> String {
    if meter.id == "5h" { return "5 hours" }
    if meter.id == "7d" { return "week" }
    let window: String
    switch meter.durationMinutes {
    case 0: return meter.id.isEmpty ? "meter" : meter.id.replacingOccurrences(of: ":", with: " · ")
    case 10_080: window = "week"
    case let minutes where minutes.isMultiple(of: 60): window = "\(minutes / 60)h"
    case let minutes: window = "\(minutes)m"
    }
    return meter.poolTag.isEmpty ? window : "\(window) · \(meter.poolTag)"
}

public func formatRefill(unixMs: Int64, nowMs: Int64) -> String {
    guard unixMs > nowMs else { return "" }
    let (delta, overflow) = unixMs.subtractingReportingOverflow(nowMs)
    if !overflow && delta < 86_400_000 {
        let minutes = max(1, delta / 60_000)
        return minutes < 60 ? "in \(minutes)m" : "in \(minutes / 60)h \(minutes % 60)m"
    }
    let hour = Date.FormatStyle.Symbol.VerbatimHour.twoDigits(clock: .twentyFourHour, hourCycle: .zeroBased)
    let style = Date.VerbatimFormatStyle(format: "\(weekday: .abbreviated) \(hour: hour):\(minute: .twoDigits)",
                                         locale: Locale(identifier: "en_US_POSIX"), timeZone: .current, calendar: Calendar(identifier: .gregorian))
    return Date(timeIntervalSince1970: Double(unixMs) / 1_000).formatted(style).lowercased()
}
