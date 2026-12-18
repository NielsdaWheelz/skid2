import Foundation

public struct InlineRun: Equatable, Sendable {
    public let range: NSRange
    public let intent: InlinePresentationIntent
    public let link: URL?
}

public struct RenderedText: Equatable, Sendable {
    public let text: String
    public let runs: [InlineRun]
}

extension RenderedText {
    init(markdown source: String) {
        let value = (try? AttributedString(markdown: source, options: .init(interpretedSyntax: .inlineOnlyPreservingWhitespace)))
            ?? AttributedString(source)
        text = String(value.characters)
        runs = value.runs.compactMap { run in
            guard run.inlinePresentationIntent != nil || run.link != nil else { return nil }
            return InlineRun(range: NSRange(run.range, in: value),
                             intent: run.inlinePresentationIntent ?? [], link: run.link)
        }
    }
}

public enum PageBlock: Equatable, Sendable {
    case heading(RenderedText), leadIn(RenderedText), paragraph(RenderedText), quote(RenderedText)
    case listItem(depth: Int, marker: String, text: RenderedText)
    case code(language: String, text: String)
    case table(MarkdownTable)
}

public struct MarkdownTableColumn: Equatable, Sendable {
    public enum Alignment: Sendable { case left, center, right }
    public let header: RenderedText
    public let alignment: Alignment
}

public struct MarkdownTable: Equatable, Sendable {
    public let columns: [MarkdownTableColumn]
    public let rows: [[RenderedText]]

    public subscript(row: Int, column: Int) -> RenderedText {
        guard rows.indices.contains(row), rows[row].indices.contains(column) else { return RenderedText(text: "", runs: []) }
        return rows[row][column]
    }

    private static func cells(_ row: Substring, requirePipe: Bool = false) -> [String] {
        tableCellSlices(row, requirePipe: requirePipe).map { slice in
            guard slice.contains("\\") else { return String(slice) }
            var out = "", escaped = false
            for c in slice {
                if c == "|" && escaped { out.removeLast() }
                out.append(c)
                escaped = c == "\\" && !escaped
            }
            return out
        }
    }

    fileprivate init?(header: Substring, rest: inout ArraySlice<Substring>) {
        guard let delimiter = rest.first, delimiter.contains("-") else { return nil }
        let rules = Self.cells(delimiter)
        let rulePattern = /:?-+:?/
        guard !rules.isEmpty, rules.allSatisfy({ $0.wholeMatch(of: rulePattern) != nil }) else { return nil }
        let titles = Self.cells(header, requirePipe: !delimiter.contains("|"))
        guard titles.count == rules.count else { return nil }
        rest.removeFirst()
        var rows: [[RenderedText]] = []
        var numeric = [Bool?](repeating: nil, count: rules.count)
        let number = /[+−-]?(?:[0-9]+(?:,[0-9]{3})*(?:\.[0-9]+)?|\.[0-9]+)%?/
        while let row = rest.first, !row.allSatisfy(\.isWhitespace), !startsMarkdownBlock(row) {
            let cells = Array(Self.cells(row).prefix(rules.count))
            for (i, value) in cells.enumerated() where !value.isEmpty && numeric[i] != false {
                numeric[i] = value.wholeMatch(of: number) != nil
            }
            rows.append(cells.map(RenderedText.init(markdown:)))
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
            return .init(header: RenderedText(markdown: titles[index]), alignment: alignment)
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

private func matchHeading(_ line: Substring) -> (level: Int, title: Substring)? {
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
    return (level, title)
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

enum SourceBlock {
    case lines([Substring], prefixUTF16: Int)
    case code([Substring])
    case table(header: Substring, delimiter: Substring, body: [Substring], colCount: Int)
}

func tableCellSlices(_ row: Substring, requirePipe: Bool = false) -> [Substring] {
    var slices: [Substring] = []
    var segStart = row.startIndex, i = row.startIndex, escaped = false
    while i < row.endIndex {
        let c = row[i]
        if c == "|" && !escaped {
            slices.append(row[segStart..<i])
            segStart = row.index(after: i)
        }
        escaped = c == "\\" && !escaped
        i = row.index(after: i)
    }
    slices.append(row[segStart..<row.endIndex])
    if requirePipe && slices.count == 1 { return [] }
    var trimmed = slices.map { slice -> Substring in
        var s = slice.startIndex, e = slice.endIndex
        while s < e, slice[s].isWhitespace { s = slice.index(after: s) }
        while e > s, slice[slice.index(before: e)].isWhitespace { e = slice.index(before: e) }
        return slice[s..<e]
    }[...]
    if trimmed.first?.isEmpty == true { trimmed = trimmed.dropFirst() }
    if trimmed.last?.isEmpty == true { trimmed = trimmed.dropLast() }
    return Array(trimmed)
}

public func parsePageBlocks(_ text: String) -> [PageBlock] {
    parseBlocks(text, onSource: nil)
}

func parseSourceBlocks(_ text: String) -> [(span: Range<String.Index>, kind: SourceBlock)] {
    var sources: [(span: Range<String.Index>, kind: SourceBlock)] = []
    _ = parseBlocks(text) { sources.append(($0, $1)) }
    return sources
}

private func parseBlocks(_ text: String, onSource: ((Range<String.Index>, SourceBlock) -> Void)?) -> [PageBlock] {
    var rest = text.split(omittingEmptySubsequences: false, whereSeparator: \.isNewline)[...]
    if rest.last == "" { rest.removeLast() }
    var blocks: [PageBlock] = []
    var paragraph: [Substring] = []
    var paragraphStart: String.Index?
    var contentIndents: [Int] = []
    var marker: String?
    func flush() {
        guard !paragraph.isEmpty else { return }
        let rendered = RenderedText(markdown: paragraph.joined(separator: "\n"))
        let span = (paragraphStart ?? paragraph[0].startIndex)..<paragraph.last!.endIndex
        if let bullet = marker {
            blocks.append(.listItem(depth: contentIndents.count - 1, marker: bullet, text: rendered))
            onSource?(span, .lines(paragraph, prefixUTF16: (bullet + " ").utf16.count))
            marker = nil
        } else {
            blocks.append(.paragraph(rendered))
            onSource?(span, .lines(paragraph, prefixUTF16: 0))
        }
        paragraph.removeAll()
        paragraphStart = nil
    }

    while let line = rest.popFirst() {
        if line.allSatisfy(\.isWhitespace) { flush(); continue }
        let indent = indentWidth(line.prefix(while: \.isWhitespace))
        while let last = contentIndents.last, last > indent {
            if marker != nil { flush() }
            contentIndents.removeLast()
        }
        if let item = matchList(line) {
            flush()
            marker = item.marker
            paragraphStart = line.startIndex
            paragraph.append(item.body)
            contentIndents.append(item.contentIndent)
            continue
        }
        let baseIndent = contentIndents.last ?? 0
        let local = baseIndent > 0 ? stripIndent(line, columns: baseIndent) : line
        let block: PageBlock
        let sourceEntry: (Range<String.Index>, SourceBlock)?
        if let open = matchFence(local) {
            let strip = baseIndent + open.spaces
            let end = rest.firstIndex { row in
                guard let close = matchFence(stripIndent(row, columns: baseIndent)) else { return false }
                return close.marks.hasPrefix(open.marks) && close.info.allSatisfy(\.isWhitespace)
            } ?? rest.endIndex
            let body = rest[..<end].map { stripIndent($0, columns: strip) }
            let language = open.info.split(whereSeparator: \.isWhitespace).first.map(String.init) ?? ""
            block = .code(language: language, text: body.joined(separator: "\n"))
            let closeEnd = end < rest.endIndex ? rest[end].endIndex : (body.last?.endIndex ?? line.endIndex)
            sourceEntry = onSource == nil ? nil : (line.startIndex..<closeEnd, .code(body))
            rest = rest[end...].dropFirst()
        } else if let heading = matchHeading(local) {
            let title = RenderedText(markdown: String(heading.title))
            block = heading.level <= 2 ? .heading(title) : .leadIn(title)
            sourceEntry = onSource == nil ? nil : (line.startIndex..<line.endIndex, .lines([heading.title], prefixUTF16: 0))
        } else if let first = matchQuote(local) {
            var rows = [first], lastEnd = line.endIndex
            while let nextLine = rest.first, let next = matchQuote(stripIndent(nextLine, columns: baseIndent)) {
                rows.append(next)
                lastEnd = nextLine.endIndex
                rest.removeFirst()
            }
            block = .quote(RenderedText(markdown: rows.joined(separator: "\n")))
            sourceEntry = onSource == nil ? nil : (line.startIndex..<lastEnd, .lines(rows, prefixUTF16: 0))
        } else {
            let beforeTable = rest
            if let table = MarkdownTable(header: local, rest: &rest) {
                block = .table(table)
                if onSource != nil {
                    let delim = beforeTable.first!
                    let body = Array(beforeTable.dropFirst().prefix(table.rows.count))
                    let lastEnd = body.last?.endIndex ?? delim.endIndex
                    sourceEntry = (line.startIndex..<lastEnd, .table(header: local, delimiter: delim, body: body, colCount: table.columns.count))
                } else { sourceEntry = nil }
            } else {
                if paragraph.isEmpty { paragraphStart = line.startIndex }
                paragraph.append(marker == nil ? line : local)
                continue
            }
        }
        flush()
        blocks.append(block)
        if let entry = sourceEntry { onSource?(entry.0, entry.1) }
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
