import Foundation

public enum PageBlock: Equatable, Sendable {
    case heading(String), leadIn(String), paragraph(String), quote(String)
    case listItem(depth: Int, marker: String, text: String)
    case code(language: String, text: String, lineCount: Int)
    case table(MarkdownTable)

    public var hiddenLineCount: Int {
        if case .code(_, _, let count) = self { max(0, count - 16) } else { 0 }
    }
}

public struct MarkdownTableColumn: Equatable, Sendable {
    public enum Alignment: Sendable { case left, center, right }
    public let header: String
    public let alignment: Alignment
}

public struct MarkdownTable: Equatable, Sendable {
    public let columns: [MarkdownTableColumn]
    public let rows: [[String]]

    public subscript(row: Int, column: Int) -> String {
        guard rows.indices.contains(row), rows[row].indices.contains(column) else { return "" }
        return rows[row][column]
    }

    private static func cells(_ row: Substring, requirePipe: Bool = false) -> [String] {
        var fields = [""]
        var escaped = false
        for c in row {
            if c == "|" && !escaped {
                fields.append("")
            } else {
                if c == "|" { fields[fields.count - 1].removeLast() }
                fields[fields.count - 1].append(c)
            }
            escaped = c == "\\" && !escaped
        }
        if requirePipe && fields.count == 1 { return [] }
        var cells = fields.map { $0.trimmingCharacters(in: .whitespaces) }[...]
        if cells.first == "" { cells = cells.dropFirst() }
        if cells.last == "" { cells = cells.dropLast() }
        return Array(cells)
    }

    fileprivate init?(header: Substring, rest: inout ArraySlice<Substring>) {
        guard let delimiter = rest.first, delimiter.contains("-") else { return nil }
        let rules = Self.cells(delimiter)
        let rulePattern = /:?-+:?/
        guard !rules.isEmpty, rules.allSatisfy({ $0.wholeMatch(of: rulePattern) != nil }) else { return nil }
        let titles = Self.cells(header, requirePipe: !delimiter.contains("|"))
        guard titles.count == rules.count else { return nil }
        rest.removeFirst()
        var rows: [[String]] = []
        var numeric = [Bool?](repeating: nil, count: rules.count)
        let number = /[+−-]?(?:[0-9]+(?:,[0-9]{3})*(?:\.[0-9]+)?|\.[0-9]+)%?/
        while let row = rest.first, !row.allSatisfy(\.isWhitespace), !startsMarkdownBlock(row) {
            let cells = Array(Self.cells(row).prefix(rules.count))
            for (i, value) in cells.enumerated() where !value.isEmpty && numeric[i] != false {
                numeric[i] = value.wholeMatch(of: number) != nil
            }
            rows.append(cells)
            rest.removeFirst()
        }
        self.rows = rows
        columns = rules.indices.map { index in
            let rule = rules[index]
            let alignment: MarkdownTableColumn.Alignment
            if rule.hasPrefix(":") {
                alignment = rule.hasSuffix(":") ? .center : .left
            } else if rule.hasSuffix(":") || numeric[index] == true {
                alignment = .right
            } else {
                alignment = .left
            }
            return .init(header: titles[index], alignment: alignment)
        }
    }
}

private func indentWidth(_ prefix: Substring) -> Int {
    prefix.reduce(0) { $0 + ($1 == "\t" ? 4 - $0 % 4 : 1) }
}

private func stripIndent(_ line: Substring, columns: Int) -> Substring {
    var col = 0, i = line.startIndex
    while i < line.endIndex, col < columns {
        let ch = line[i]
        if ch == " " { col += 1; i = line.index(after: i) }
        else if ch == "\t" {
            let step = 4 - col % 4
            guard col + step <= columns else { break }
            col += step; i = line.index(after: i)
        } else { break }
    }
    return line[i...]
}

private func leadingSpaces(_ line: Substring) -> (count: Int, rest: Substring) {
    var count = 0, i = line.startIndex
    while i < line.endIndex, count < 3, line[i] == " " { count += 1; i = line.index(after: i) }
    return (count, line[i...])
}

private func matchFence(_ line: Substring) -> (spaces: Int, marks: Substring, info: Substring)? {
    let (spaces, rest) = leadingSpaces(line)
    guard let ch = rest.first, ch == "`" || ch == "~" else { return nil }
    let end = rest.firstIndex(where: { $0 != ch }) ?? rest.endIndex
    let marks = rest[..<end]
    let info = rest[end...]
    guard marks.count >= 3, ch == "~" || !info.contains("`") else { return nil }
    return (spaces, marks, info)
}

private func matchHeading(_ line: Substring) -> (level: Int, title: String)? {
    let (_, rest) = leadingSpaces(line)
    guard rest.first == "#" else { return nil }
    let end = rest.firstIndex(where: { $0 != "#" }) ?? rest.endIndex
    let level = rest[..<end].count
    guard level <= 6 else { return nil }
    let tail = rest[end...]
    guard tail.isEmpty || tail.first == " " || tail.first == "\t" else { return nil }
    var title = tail.drop(while: { $0 == " " || $0 == "\t" })
    let noTrailSpace = title[..<(title.lastIndex(where: { $0 != " " && $0 != "\t" }).map { title.index(after: $0) } ?? title.startIndex)]
    let beforeHash = noTrailSpace[..<(noTrailSpace.lastIndex(where: { $0 != "#" }).map { noTrailSpace.index(after: $0) } ?? noTrailSpace.startIndex)]
    if beforeHash.endIndex < noTrailSpace.endIndex,
       beforeHash.isEmpty || beforeHash.last == " " || beforeHash.last == "\t" {
        title = beforeHash[..<(beforeHash.lastIndex(where: { $0 != " " && $0 != "\t" }).map { beforeHash.index(after: $0) } ?? beforeHash.startIndex)]
    }
    return (level, String(title))
}

private func matchQuote(_ line: Substring) -> Substring? {
    let (_, rest) = leadingSpaces(line)
    guard rest.first == ">" else { return nil }
    let after = rest.dropFirst()
    return after.first == " " ? after.dropFirst() : after
}

private func matchList(_ line: Substring) -> (marker: String, body: Substring, contentIndent: Int)? {
    let rest = line.drop(while: { $0 == " " || $0 == "\t" })
    guard let first = rest.first else { return nil }
    let marker: String
    let afterMarker: Substring
    if first == "-" || first == "*" || first == "+" {
        marker = "–"
        afterMarker = rest.dropFirst()
    } else if first >= "0" && first <= "9" {
        let digitsEnd = rest.firstIndex(where: { !($0 >= "0" && $0 <= "9") }) ?? rest.endIndex
        guard digitsEnd < rest.endIndex, rest[digitsEnd] == "." || rest[digitsEnd] == ")" else { return nil }
        marker = "\(rest[..<digitsEnd])."
        afterMarker = rest[rest.index(after: digitsEnd)...]
    } else { return nil }
    guard afterMarker.isEmpty || afterMarker.first == " " || afterMarker.first == "\t" else { return nil }
    let body = afterMarker.drop(while: { $0 == " " || $0 == "\t" })
    return (marker, body, indentWidth(line[..<body.startIndex]))
}

private func startsMarkdownBlock(_ line: Substring) -> Bool {
    matchFence(line) != nil || matchHeading(line) != nil || matchQuote(line) != nil || matchList(line) != nil
}

public func parsePageBlocks(_ text: String) -> [PageBlock] {
    var rest = text.split(omittingEmptySubsequences: false, whereSeparator: \.isNewline)[...]
    if rest.last == "" { rest.removeLast() }
    var blocks: [PageBlock] = []
    var paragraph: [Substring] = []
    var contentIndents: [Int] = []
    var afterBlank = false
    func flush() {
        if !paragraph.isEmpty {
            blocks.append(.paragraph(paragraph.joined(separator: "\n")))
            paragraph.removeAll()
        }
    }

    while let line = rest.popFirst() {
        if line.allSatisfy(\.isWhitespace) { flush(); afterBlank = true; continue }
        let indent = indentWidth(line.prefix(while: \.isWhitespace))
        while let last = contentIndents.last, last > indent { contentIndents.removeLast() }
        if let item = matchList(line) {
            flush()
            blocks.append(.listItem(depth: contentIndents.count, marker: item.marker, text: String(item.body)))
            contentIndents.append(item.contentIndent)
            afterBlank = false
            continue
        }
        let baseIndent = contentIndents.last ?? 0
        let local = baseIndent > 0 ? stripIndent(line, columns: baseIndent) : line
        let block: PageBlock
        if let open = matchFence(local) {
            let strip = baseIndent + open.spaces
            let end = rest.firstIndex { row in
                guard let close = matchFence(stripIndent(row, columns: baseIndent)) else { return false }
                return close.marks.hasPrefix(open.marks) && close.info.allSatisfy(\.isWhitespace)
            } ?? rest.endIndex
            let body = rest[..<end].lazy.map { stripIndent($0, columns: strip) }
            let language = open.info.split(whereSeparator: \.isWhitespace).first.map(String.init) ?? ""
            block = .code(language: language, text: body.joined(separator: "\n"), lineCount: body.count)
            rest = rest[end...].dropFirst()
        } else if let heading = matchHeading(local) {
            block = heading.level <= 2 ? .heading(heading.title) : .leadIn(heading.title)
        } else if let first = matchQuote(local) {
            var rows = [first]
            while let next = rest.first.flatMap({ matchQuote(stripIndent($0, columns: baseIndent)) }) {
                rows.append(next)
                rest.removeFirst()
            }
            block = .quote(rows.joined(separator: "\n"))
        } else if let table = MarkdownTable(header: local, rest: &rest) {
            block = .table(table)
        } else if !afterBlank, baseIndent > 0, case .listItem(let d, let m, let prev) = blocks.last {
            blocks[blocks.count - 1] = .listItem(depth: d, marker: m, text: prev + "\n" + local)
            continue
        } else {
            paragraph.append(line)
            afterBlank = false
            continue
        }
        flush()
        afterBlank = false
        blocks.append(block)
    }
    flush()
    return blocks
}

func matchRanges(in text: String, query: String) -> [NSRange] {
    guard !query.isEmpty else { return [] }
    let source = text as NSString
    var ranges: [NSRange] = []
    var offset = 0
    while offset < source.length {
        let remaining = NSRange(location: offset, length: source.length - offset)
        let hit = source.range(of: query, options: .caseInsensitive, range: remaining)
        guard hit.length > 0 else { break }
        ranges.append(hit)
        offset = NSMaxRange(hit)
    }
    return ranges
}

public func formatQuotedReply(quote: String, body: String) -> String {
    let lines = quote.split(omittingEmptySubsequences: false, whereSeparator: \.isNewline)
    return lines.map { "> " + $0 }.joined(separator: "\n") + "\n\n" + body
}

public func firstAnswerPreview(_ markdown: String) -> String {
    for line in markdown.split(whereSeparator: \.isNewline) where matchHeading(line) == nil {
        let text = String(matchQuote(line) ?? matchList(line)?.body ?? line).trimmingCharacters(in: .whitespaces)
        guard !text.isEmpty else { continue }
        let plain = try? AttributedString(markdown: text, options: .init(interpretedSyntax: .inlineOnly))
        return plain.map { String($0.characters) } ?? text
    }
    return ""
}

public func splitLeadingQuote(_ text: String) -> (quote: String?, body: String) {
    var rest = text[...], lines: [Substring] = []
    while !rest.isEmpty {
        let line = rest.prefix { !$0.isNewline }
        guard let quote = matchQuote(line) else { break }
        lines.append(quote)
        rest = rest[line.endIndex...].dropFirst()
    }
    guard !lines.isEmpty else { return (nil, text) }
    return (lines.joined(separator: " "), String(rest.drop(while: \.isNewline)))
}

// A span key survives prepends. Ranges address the rendered string, never the markdown source.
public struct FindItem: Sendable {
    public let key, text: String
    public let turnID, ledgerID: Seq?
    public init(_ key: String, _ text: String, turnID: Seq? = nil, ledgerID: Seq? = nil) {
        self.key = key
        self.text = text
        self.turnID = turnID
        self.ledgerID = ledgerID
    }
}

public struct FindHit: Equatable, Sendable {
    public let key: String
    public let range: NSRange
    public let turnID, ledgerID: Seq?
}

public struct TurnFindResult: Sendable {
    public let matches: [FindHit]
    public let ledgerHits, turnHits: [Seq: Int]
}

public func findTaggedMatches(in items: [FindItem], query: String) -> TurnFindResult {
    var matches: [FindHit] = [], ledgers: [Seq: Int] = [:], turns: [Seq: Int] = [:]
    for item in items {
        let ranges = matchRanges(in: item.text, query: query)
        guard !ranges.isEmpty else { continue }
        matches += ranges.map { FindHit(key: item.key, range: $0, turnID: item.turnID, ledgerID: item.ledgerID) }
        if let id = item.ledgerID { ledgers[id, default: 0] += ranges.count }
        if let id = item.turnID { turns[id, default: 0] += ranges.count }
    }
    return TurnFindResult(matches: matches, ledgerHits: ledgers, turnHits: turns)
}
