import CoreGraphics
import Foundation

public enum BandKind: Hashable, Sendable { case marks, scope, footer, exit, liveAnchor }

public enum FragmentID: Hashable, Sendable {
    case text(Seq, Int)
    case ledgerRow(Seq)
    case band(BandKind, Seq)
    case partial(Skid_V1_MessageRole)

    public var durableSeq: Seq? {
        switch self {
        case .text(let seq, _), .ledgerRow(let seq): seq
        case .band(let kind, let seq): kind == .liveAnchor ? nil : seq
        case .partial: nil
        }
    }
}

public enum TextStyle: Equatable, Sendable { case body, heading, leadIn, meta }

public enum BoxKind: Equatable, Sendable {
    case user, quote, code(language: String)
}

public enum MarginKind: Equatable, Sendable {
    case error, exit(stamp: String, wakeable: Bool)
    case ledger(StripMark, failedPrefix: Bool, dirLength: Int, objectLength: Int)
    case list(depth: Int, marker: String)
}

public enum BandDescriptor: Equatable, Sendable {
    case marks(StripLayout, StripReadout, foundCount: Int, manuallyOpen: Bool, opened: Bool, disclosureIDs: [Seq])
    case scope(id: String, title: String, status: Skid_V1_ScopeStatus)
    case footer(label: String, elapsed: String, hasAnswer: Bool)
    case exit(stamp: String, wakeable: Bool)
    case liveAnchor

    public static func == (lhs: Self, rhs: Self) -> Bool {
        switch (lhs, rhs) {
        case let (.marks(strip, readout, count, manual, opened, ids),
                  .marks(otherStrip, otherReadout, otherCount, otherManual, otherOpened, otherIDs)):
            strip == otherStrip && readout == otherReadout && count == otherCount &&
                manual == otherManual && opened == otherOpened && ids == otherIDs
        case let (.scope(id, title, status), .scope(otherID, otherTitle, otherStatus)):
            id.utf8.elementsEqual(otherID.utf8) && title.utf8.elementsEqual(otherTitle.utf8) && status == otherStatus
        case let (.footer(label, elapsed, answer), .footer(otherLabel, otherElapsed, otherAnswer)):
            label.utf8.elementsEqual(otherLabel.utf8) && elapsed.utf8.elementsEqual(otherElapsed.utf8) && answer == otherAnswer
        case let (.exit(stamp, wakeable), .exit(otherStamp, otherWakeable)):
            stamp.utf8.elementsEqual(otherStamp.utf8) && wakeable == otherWakeable
        case (.liveAnchor, .liveAnchor): true
        default: false
        }
    }
}

public struct TableCell: Equatable, Sendable {
    public let row, col, colSpan: Int
    public let alignment: MarkdownTableColumn.Alignment
    public let range: NSRange // Fragment-relative UTF-16, including the cell's terminating newline.
}

public struct ProjectedFragment: Equatable, Sendable {
    public let id: FragmentID
    public let turnID, tempLedgerID: Seq?
    public let text: String
    public let style: TextStyle
    public let runs: [InlineRun]
    public let tableCells: [TableCell]
    public let isWorking, isThought: Bool
    public let excludedSearchRange: NSRange?
    public let box: BoxKind?
    public private(set) var margin: MarginKind?
    public internal(set) var band: BandDescriptor?
    public let topGap: CGFloat

    // I7: ticking changes paint, never the identity or text of an emitted row.
    public mutating func tick(beat: Beat, deed: Deed, width: CGFloat, pending: Set<RawUTF8>, now: Int64, streaming: Bool) {
        if case .marks(_, _, let count, let manual, let opened, let ids) = band {
            let strip = beat.strip(width, pending, now, streaming)
            band = .marks(strip, beat.readout(pending: pending, now: now), foundCount: count,
                          manuallyOpen: manual, opened: opened, disclosureIDs: ids)
        } else if case .ledger(_, let failed, let dir, let object) = margin, deed.active(pendingIDs: pending) {
            margin = .ledger(deed.ledgerMark(pending, now), failedPrefix: failed, dirLength: dir, objectLength: object)
        }
    }

    public var isCode: Bool { if case .code = box { true } else { false } }
}

private extension Beat {
    func strip(_ width: CGFloat, _ pending: Set<RawUTF8>, _ now: Int64, _ streaming: Bool) -> StripLayout {
        let pen = closedMs == nil && !streaming && !deeds.contains { $0.active(pendingIDs: pending) }
        let white = Double(max(0, now - (deeds.last?.endMs ?? now))) / 1000
        return layoutStrip(beat: self, maxWidth: max(1, width - 160), nowMs: now,
                           pendingIDs: pending, penGapSeconds: pen ? white : nil)
    }
}

private extension Deed {
    func ledgerMark(_ pending: Set<RawUTF8>, _ now: Int64) -> StripMark {
        layoutStrip(beat: Beat(id: id, deeds: [self]), maxWidth: 40, nowMs: now,
                    pendingIDs: pending, trueDuration: true).marks[0]
    }
}

extension PageBlock {
    private var grounded: Bool { switch self { case .table, .quote, .code: true; default: false } }
    public func gap(after other: Self) -> CGFloat {
        switch (other, self) {
        case (.leadIn, _), (.listItem, .listItem): 0
        default: grounded || other.grounded ? 12 : 8
        }
    }
}

private extension InlineRun {
    func shifted(by offset: Int) -> Self {
        .init(range: NSRange(location: range.location + offset, length: range.length), intent: intent, link: link)
    }
}

private func livePartials(_ partials: [Skid_V1_MessageRole: String]) -> (thought: String?, answer: String?, hasPartials: Bool) {
    let thought = partials[.thought].flatMap { $0.isEmpty ? nil : $0 }
    let answer = partials[.assistant].flatMap { $0.isEmpty ? nil : $0 }
    return (thought, answer, thought != nil || answer != nil)
}

public func projectTranscript(feed: TurnFeed, partials: [Skid_V1_MessageRole: String], pendingIDs: Set<RawUTF8>,
                              openLedgers: Set<Seq>, includeClosedLedgers: Bool,
                              nowMs: Int64, blockWidth: CGFloat, isWakeable: Bool,
                              startingPromptText: String? = nil) -> [ProjectedFragment] {
    let (thoughtPartial, answerPartial, hasPartials) = livePartials(partials)
    var result: [ProjectedFragment] = []
    var turnID: Seq?
    var gap: CGFloat = 0

    func emit(_ id: FragmentID, _ text: String = "\u{FFFC}", runs: [InlineRun] = [], cells: [TableCell] = [],
              style: TextStyle = .body, working: Bool = false, thought: Bool = false, box: BoxKind? = nil, margin: MarginKind? = nil,
              band: BandDescriptor? = nil, temp: Seq? = nil, excluded: NSRange? = nil) {
        var before = gap
        if result.last?.box != nil { before += 10 }
        if box != nil { before += 10 }
        if case .code(let language) = box, !language.isEmpty { before += 14 }
        if case .user = box, case .text(let seq, _) = id {
            if case .text(seq, _) = result.last?.id { before = gap } // Same prompt box.
        }
        result.append(.init(id: id, turnID: turnID, tempLedgerID: temp, text: text + "\n", style: style, runs: runs,
                            tableCells: cells, isWorking: working, isThought: thought,
                            excludedSearchRange: excluded, box: box, margin: margin, band: band,
                            topGap: result.isEmpty ? 0 : before))
        gap = 14
    }

    func prompt(_ speech: Speech, working: Bool = false) {
        let (quote, body) = splitLeadingQuote(speech.text)
        if let quote {
            emit(.text(speech.id, -1), quote, working: working, box: .user)
            gap = 4
        }
        if !body.isEmpty {
            emit(.text(speech.id, 0), body, working: working, box: .user)
            gap = 6
        }
        if !speech.files.isEmpty {
            var text = "", runs: [InlineRun] = []
            for file in speech.files {
                if !text.isEmpty { text += "  " }
                let start = text.utf16.count
                text += file.filename
                runs.append(InlineRun(range: NSRange(location: start, length: file.filename.utf16.count), intent: [], link: nil))
            }
            emit(.text(speech.id, 1), text, runs: runs, working: working, box: .user)
        }
        gap = working ? 14 : 20
    }

    func scope(_ seq: Seq, _ card: ScopeCard) {
        let title = scopeTitle(card.label, card.model, fallback: card.scopeID)
        emit(.band(.scope, seq), working: turnID != nil,
             band: .scope(id: card.scopeID, title: title, status: card.status))
    }

    // Both kinds of table use the same sparse, row-major encoding.
    func table(_ id: FragmentID, rows: Range<Int>, alignments: [MarkdownTableColumn.Alignment],
               thought: Bool = false, working: Bool, margin: MarginKind? = nil, temp: Seq? = nil,
               running: Bool = false, values: (Int) -> [RenderedText]) {
        var text = "", cells: [TableCell] = [], runs: [InlineRun] = []
        for row in rows {
            let supplied = values(row)
            for col in 0..<max(1, supplied.count) {
                let value = supplied.isEmpty ? RenderedText(text: "", runs: []) : supplied[col]
                let offset = cells.last.map { NSMaxRange($0.range) } ?? 0
                let range = NSRange(location: offset, length: value.text.utf16.count + 1)
                cells.append(.init(row: row, col: col, colSpan: supplied.isEmpty ? alignments.count : 1,
                                   alignment: alignments[col], range: range))
                if offset > 0 { text += "\n" }
                text += value.text
                for run in value.runs { runs.append(run.shifted(by: offset)) }
            }
        }
        emit(id, text, runs: runs, cells: cells, working: working, thought: thought, margin: margin,
             temp: temp, excluded: running ? cells[2].range : nil)
    }

    func markdown(_ seq: Seq, working: Bool, thought: Bool = false) {
        let blocks = feed.blocks[seq]!
        for (i, block) in blocks.enumerated() {
            if i > 0 { gap = block.gap(after: blocks[i - 1]) }
            let id = FragmentID.text(seq, i)
            switch block {
            case .heading(let value):
                emit(id, value.text, runs: value.runs, style: .heading, working: working, thought: thought)
            case .leadIn(let value):
                emit(id, value.text, runs: value.runs, style: .leadIn, working: working, thought: thought)
            case .paragraph(let value):
                emit(id, value.text, runs: value.runs, working: working, thought: thought)
            case .quote(let value):
                emit(id, value.text, runs: value.runs, working: working, thought: thought, box: .quote)
            case .listItem(let depth, let marker, let value):
                let prefix = marker + " "
                emit(id, prefix + value.text, runs: value.runs.map { $0.shifted(by: prefix.utf16.count) },
                     working: working, thought: thought, margin: .list(depth: depth, marker: marker))
            case .code(let language, let text):
                emit(id, text, working: working, thought: thought, box: .code(language: language))
            case .table(let data):
                table(id, rows: 0..<(data.rows.count + 1), alignments: data.columns.map(\.alignment),
                      thought: thought, working: working) { $0 == 0 ? data.columns.map(\.header) : data.rows[$0 - 1] }
            }
        }
    }

    func marks(_ beat: Beat, start: Int64) {
        let key = beat.deeds[0].id, ids = beat.disclosureIDs
        let manual = ids.contains { openLedgers.contains($0) }
        let strip = beat.strip(blockWidth, pendingIDs, nowMs, hasPartials)
        emit(.band(.marks, key), working: true,
             band: .marks(strip, beat.readout(pending: pendingIDs, now: nowMs), foundCount: 0,
                          manuallyOpen: manual, opened: manual, disclosureIDs: ids))
        guard manual || includeClosedLedgers else { return }
        for (i, row) in coalesceLedgerRows(beat.deeds).enumerated() {
            gap = i == 0 ? 2 : 0
            let mark = row.deed.ledgerMark(pendingIDs, nowMs)
            let status = row.statusText(pending: pendingIDs, now: nowMs)
            let object = row.directory + row.object + (row.intent.isEmpty ? "" : " " + row.intent)
            let clock = row.endMs.map { formatElapsed(seconds: Int(($0 - start) / 1000)) } ?? ""
            let running = if case .tool(let tool) = row.deed { tool.state == .running } else { false }
            table(.ledgerRow(row.id), rows: i..<(i + 1), alignments: [.left, .left, .left, .right], working: true,
                  margin: .ledger(mark, failedPrefix: status.failedPrefix, dirLength: row.directory.utf16.count,
                                  objectLength: row.object.utf16.count), temp: manual ? nil : key, running: running) { _ in
                [row.deed.verb, object, status.text, clock].map { RenderedText(text: $0, runs: []) }
            }
        }
    }

    func liveTail(_ provisional: [Speech]) {
        if let thoughtPartial { emit(.partial(.thought), thoughtPartial, working: true, thought: true) }
        for speech in provisional { markdown(speech.id, working: false) }
        if let answerPartial { emit(.partial(.assistant), answerPartial) }
    }

    for (index, row) in feed.rows.enumerated() {
        gap = 28
        turnID = nil
        switch row {
        case .user(let speech): prompt(speech)
        case .scopeCard(let seq, let card): scope(seq, card)
        case .error(let seq, let message):
            emit(.text(seq, 0), message, margin: .error)
        case .exit(let seq, let exit, let ms):
            let last = index == feed.rows.count - 1, wake = last && isWakeable
            let date = Date(timeIntervalSince1970: Double(ms) / 1000)
            let stamp = (!exit.ok ? "failed " : "ended ") + date.formatted(.dateTime.hour(.twoDigits(amPM: .omitted)).minute(.twoDigits))
            if exit.reason.isEmpty { emit(.band(.exit, seq), band: .exit(stamp: stamp, wakeable: wake)) }
            else { emit(.text(seq, 0), exit.reason, margin: .exit(stamp: stamp, wakeable: wake)) }
        case .turn(let turn):
            turnID = turn.id
            for speech in turn.prompt { prompt(speech) }
            let provisional = turn.provisionalAnswer
            for work in turn.work {
                switch work {
                case .beat(let beat):
                    let said = beat.said.dropLast(beat.closedMs == nil ? provisional.count : 0)
                    for (i, speech) in said.enumerated() {
                        if i > 0 { gap = 8 }
                        markdown(speech.id, working: true, thought: speech.voice == .thought)
                    }
                    if !beat.deeds.isEmpty {
                        if !said.isEmpty { gap = 1 }
                        marks(beat, start: turn.startMs)
                    }
                case .interjection(let speech): prompt(speech, working: true)
                case .scopeCard(let seq, let card): scope(seq, card)
                case .error(let seq, let message): emit(.text(seq, 0), message, working: true, margin: .error)
                case .plan(let seq, _, let status):
                    emit(.text(seq, -1), status, style: .meta, working: true)
                    gap = 12
                    markdown(seq, working: true)
                }
            }
            if let end = turn.end.ms, let endSeq = turn.end.seq {
                let answered = !turn.answer.isEmpty
                for speech in turn.answer { markdown(speech.id, working: false) }
                let label = switch turn.end {
                case .stopped: "stopped"
                case .failed: "failed"
                default: answered ? "" : "ended"
                }
                let elapsed = formatElapsed(seconds: Int((end - turn.startMs) / 1000))
                if answered { gap = 0 }
                emit(.band(.footer, endSeq), band: .footer(label: label, elapsed: elapsed, hasAnswer: answered))
            } else {
                liveTail(provisional)
                if turn.openBeat == nil && !hasPartials && !turn.work.contains(where: { work in
                    switch work {
                    case .beat(let beat): beat.deeds.contains { $0.active(pendingIDs: pendingIDs) }
                    case .plan(_, let id, "plan"): !id.raw.isEmpty && pendingIDs.contains(id)
                    default: false
                    }
                }) {
                    emit(.band(.liveAnchor, turn.id), working: true, band: .liveAnchor)
                }
            }
        }
    }
    if feed.liveTurn == nil {
        turnID = nil
        gap = 28
        liveTail([])
    }
    if let prompt = startingPromptText, !prompt.isEmpty { emit(.partial(.user), prompt, box: .user) }
    return result
}

public struct TranscriptHit: Equatable, Sendable {
    public let fragment: FragmentID
    public let range: NSRange
    public let tempLedgerID: Seq?
}

public struct TranscriptFindResult: Sendable {
    public let matches: [TranscriptHit]
    public let ledgerHits: [Seq: Int]

    public func displayed(in projected: [ProjectedFragment], activeTempLedger: Seq?) -> [ProjectedFragment] {
        projected.compactMap { fragment in
            if let key = fragment.tempLedgerID, key != activeTempLedger { return nil }
            guard case .band(.marks, let key) = fragment.id,
                  case .marks(let strip, let readout, _, let manual, _, let ids) = fragment.band else { return fragment }
            let opened = manual || key == activeTempLedger
            let count = opened ? 0 : (ledgerHits[key] ?? 0)
            var copy = fragment
            copy.band = .marks(strip, readout, foundCount: count, manuallyOpen: manual, opened: opened, disclosureIDs: ids)
            return copy
        }
    }
}

public func findTranscriptMatches(in projected: [ProjectedFragment], query: String) -> TranscriptFindResult {
    var matches: [TranscriptHit] = [], counts: [Seq: Int] = [:]
    for fragment in projected {
        switch fragment.id {
        case .band, .partial: continue
        case .text, .ledgerRow: break
        }
        for range in matchRanges(in: fragment.text, query: query) {
            if let excluded = fragment.excludedSearchRange, NSIntersectionRange(excluded, range).length > 0 { continue }
            matches.append(.init(fragment: fragment.id, range: range, tempLedgerID: fragment.tempLedgerID))
            if let key = fragment.tempLedgerID { counts[key, default: 0] += 1 }
        }
    }
    return .init(matches: matches, ledgerHits: counts)
}

public struct FragmentHunk: Equatable, Sendable {
    public let oldIndices, newIndices: Range<Int>
}

public func diffFragmentHunks(old: [FragmentID], new: [FragmentID]) -> [FragmentHunk] {
    diffHunks(old: old, new: new)
}

private func diffHunks<T: Hashable>(old: [T], new: [T]) -> [FragmentHunk] {
    let diff = new.difference(from: old)
    var removals = diff.removals[...], insertions = diff.insertions[...]
    var result: [FragmentHunk] = []
    var i = 0, j = 0
    while !removals.isEmpty || !insertions.isEmpty {
        let a = i, b = j
        while case .remove(i, _, _) = removals.first { removals.removeFirst(); i += 1 }
        while case .insert(j, _, _) = insertions.first { insertions.removeFirst(); j += 1 }
        if a == i && b == j { i += 1; j += 1 } // Surviving pair.
        else { result.append(.init(oldIndices: a..<i, newIndices: b..<j)) }
    }
    return result
}

public func trimUTF16Diff(old: String, new: String) -> (old: NSRange, new: NSRange) {
    let a = Array(old.utf16), b = Array(new.utf16)
    var start = 0, i = a.count, j = b.count
    while start < min(i, j), a[start] == b[start] { start += 1 }
    // In well-formed UTF-16 a shared high surrogate or low surrogate implies the cut splits both strings.
    if start > 0, (0xD800...0xDBFF).contains(a[start - 1]) { start -= 1 }
    while i > start, j > start, a[i - 1] == b[j - 1] { i -= 1; j -= 1 }
    if i < a.count, (0xDC00...0xDFFF).contains(a[i]) { i += 1; j += 1 }
    return (NSRange(location: start, length: i - start), NSRange(location: start, length: j - start))
}

public typealias EmittedRange = (id: FragmentID, range: NSRange)
public typealias EmittedFragment = (fragment: ProjectedFragment, range: NSRange)

private func uniqueLiteralRange(of needle: String, in text: NSString) -> NSRange? {
    guard !needle.isEmpty else { return nil }
    let first = text.range(of: needle, options: .literal)
    guard first.location != NSNotFound else { return nil }
    let next = first.location + 1 // Overlapping hits count.
    let rest = NSRange(location: next, length: text.length - next)
    return text.range(of: needle, options: .literal, range: rest).location == NSNotFound ? first : nil
}

private func uniqueAlignedRange(of raw: String, stripTerminator: Bool, in ns: NSString) -> NSRange? {
    let strip = stripTerminator && raw.hasSuffix("\n")
    let needle = strip ? String(raw.dropLast()) : raw
    guard let hit = uniqueLiteralRange(of: needle, in: ns) else { return nil }
    let end = NSMaxRange(hit)
    let len = hit.length + (strip && end < ns.length && ns.character(at: end) == 10 ? 1 : 0)
    return NSRange(location: hit.location, length: len)
}

public struct ReplacedHunk: Sendable {
    public let oldStart, newStart: Int
    public let oldText, newText: String
    public init(oldStart: Int, oldText: String, newStart: Int, newText: String) {
        self.oldStart = oldStart
        self.oldText = oldText
        self.newStart = newStart
        self.newText = newText
    }
    var oldEnd: Int { oldStart + oldText.utf16.count }
    var newEnd: Int { newStart + newText.utf16.count }

    func relocate(_ range: NSRange) -> NSRange {
        let local = NSRange(location: range.location - oldStart, length: range.length)
        if local.length > 0,
           let first = uniqueLiteralRange(of: (oldText as NSString).substring(with: local), in: newText as NSString) {
            return NSRange(location: newStart + first.location, length: first.length)
        }
        let nearer = local.location <= oldEnd - NSMaxRange(range) ? newStart : newEnd
        return NSRange(location: nearer, length: 0)
    }
}

public func emittedFragments(_ doc: [ProjectedFragment]) -> [EmittedFragment] {
    var offset = 0
    return doc.map { f in
        let range = NSRange(location: offset, length: f.text.utf16.count)
        offset += range.length
        return (f, range)
    }
}

private enum DiffKey: Hashable {
    case fragment(FragmentID), stalePartial(Skid_V1_MessageRole)
}

public func transcriptEdits(old: [EmittedFragment], new: [EmittedFragment],
                            partialOutcomes: [Skid_V1_MessageRole: PartialOutcome] = [:]) -> (pairs: [Int?], hunks: [ReplacedHunk]) {
    // I4: pair unchanged ids in order. Every edit still addresses the old storage.
    var pairs = [Int?](repeating: nil, count: new.count), edits: [ReplacedHunk] = []
    var i = 0, j = 0
    func survivors(to end: Int) {
        while j < end {
            pairs[j] = i
            let a = old[i].fragment.text, b = new[j].fragment.text
            if !a.utf8.elementsEqual(b.utf8) {
                let (x, y) = trimUTF16Diff(old: a, new: b)
                edits.append(.init(oldStart: old[i].range.location + x.location, oldText: (a as NSString).substring(with: x),
                                   newStart: new[j].range.location + y.location, newText: (b as NSString).substring(with: y)))
            }
            i += 1; j += 1
        }
    }
    let oldKeys: [DiffKey] = old.map { item in
        if case .partial(let role) = item.fragment.id, let outcome = partialOutcomes[role], outcome != .surviving {
            return .stalePartial(role)
        }
        return .fragment(item.fragment.id)
    }
    for h in diffHunks(old: oldKeys, new: new.map { .fragment($0.fragment.id) }) {
        survivors(to: h.newIndices.lowerBound)
        edits.append(.init(oldStart: i == 0 ? 0 : NSMaxRange(old[i - 1].range),
                           oldText: old[h.oldIndices].map(\.fragment.text).joined(),
                           newStart: j == 0 ? 0 : NSMaxRange(new[j - 1].range),
                           newText: new[h.newIndices].map(\.fragment.text).joined()))
        i = h.oldIndices.upperBound; j = h.newIndices.upperBound
    }
    survivors(to: new.count)
    return (pairs, edits)
}

public func remapSelection(oldRanges: [NSRange], oldFragments: [EmittedRange], newFragments: [EmittedRange],
                           hunks: [ReplacedHunk], newLength: Int,
                           partialOutcomes: [Skid_V1_MessageRole: PartialOutcome] = [:]) -> [NSRange] {
    guard let last = oldFragments.last, newLength > 0 else { return [NSRange(location: 0, length: 0)] }

    var newByID = Dictionary(newFragments.map { ($0.id, $0.range) }, uniquingKeysWith: { first, _ in first })
    for (role, outcome) in partialOutcomes {
        switch outcome {
        case .surviving: break
        case .replaced(let durableSeq):
            var span: NSRange?
            for f in newFragments {
                guard case .text(durableSeq, _) = f.id else { continue }
                span = span.map { NSUnionRange($0, f.range) } ?? f.range
            }
            newByID[.partial(role)] = span
        case .cleared:
            newByID.removeValue(forKey: .partial(role))
        }
    }
    func isClearedPartial(_ id: FragmentID) -> Bool {
        if case .partial(let role) = id { partialOutcomes[role] == .cleared } else { false }
    }

    func hunk(at position: Int) -> Int? {
        hunks.firstIndex { $0.oldStart <= position && position < $0.oldEnd }
    }

    let moved: [(old: NSRange, new: NSRange)] = oldFragments.compactMap { old in
        guard let index = hunk(at: old.range.location), NSMaxRange(old.range) <= hunks[index].oldEnd,
              let new = newByID[old.id],
              hunks.contains(where: { $0.newStart <= new.location && NSMaxRange(new) <= $0.newEnd })
        else { return nil }
        return (old.range, new)
    }

    func surviving(_ position: Int, at probe: Int) -> Int {
        let old = oldFragments.last { $0.range.location <= probe }!
        let new = newByID[old.id]!
        var offset = position - old.range.location
        // A trimmed edit before this character moves the surviving suffix within its fragment.
        for h in hunks where h.oldStart >= old.range.location && h.oldEnd <= probe && h.newStart >= new.location {
            offset += h.newText.utf16.count - h.oldText.utf16.count
        }
        return new.location + offset
    }

    typealias MovedInfo = (new: NSRange, before: String, after: String, trim: (old: NSRange, new: NSRange))

    func movedInfo(_ old: EmittedRange, in h: ReplacedHunk) -> MovedInfo? {
        guard h.oldStart <= old.range.location, NSMaxRange(old.range) <= h.oldEnd,
              let new = newByID[old.id],
              let ins = hunks.first(where: { $0.newStart <= new.location && NSMaxRange(new) <= $0.newEnd })
        else { return nil }
        let before = (h.oldText as NSString).substring(with: NSRange(location: old.range.location - h.oldStart, length: old.range.length))
        let after = (ins.newText as NSString).substring(with: NSRange(location: new.location - ins.newStart, length: new.length))
        if case .partial(let role) = old.id, case .replaced = partialOutcomes[role] {
            let ns = after as NSString
            if let aligned = uniqueAlignedRange(of: before, stripTerminator: true, in: ns) {
                let alignedNew = NSRange(location: new.location + aligned.location, length: aligned.length)
                let alignedAfter = ns.substring(with: aligned)
                return (alignedNew, before, alignedAfter, trimUTF16Diff(old: before, new: alignedAfter))
            }
        }
        return (new, before, after, trimUTF16Diff(old: before, new: after))
    }

    func clamp(_ pos: Int, isEnd: Bool, oldStart: Int, oldUTF16: String.UTF16View.SubSequence,
               newStart: Int, newUTF16: String.UTF16View.SubSequence) -> Int {
        if isEnd {
            let tail = oldUTF16.prefix(pos - oldStart)
            return newStart + (newUTF16.prefix(tail.count).elementsEqual(tail) ? tail.count : 0)
        }
        let head = oldUTF16.dropFirst(pos - oldStart)
        return newStart + newUTF16.count - (newUTF16.suffix(head.count).elementsEqual(head) ? head.count : 0)
    }

    func mapMovedEndpoint(_ pos: Int, isEnd: Bool, old: EmittedRange, info: MovedInfo) -> Int {
        let local = pos - old.range.location, base = info.new.location
        let (ot, nt) = info.trim
        if local < ot.location || (isEnd && local == ot.location) { return base + local }
        if local > NSMaxRange(ot) || (!isEnd && local == NSMaxRange(ot)) {
            return base + local + (nt.length - ot.length)
        }
        return clamp(local, isEnd: isEnd, oldStart: ot.location, oldUTF16: info.before.utf16.dropFirst(ot.location).prefix(ot.length),
                     newStart: base + nt.location, newUTF16: info.after.utf16.dropFirst(nt.location).prefix(nt.length))
    }

    func hunkEndpoint(_ pos: Int, probe: Int, isEnd: Bool, in index: Int?) -> Int {
        guard let index else { return surviving(pos, at: probe) }
        let h = hunks[index]
        if let frag = oldFragments.last(where: { $0.range.location <= probe }), isClearedPartial(frag.id) {
            return isEnd ? h.newStart : h.newEnd
        }
        return clamp(pos, isEnd: isEnd, oldStart: h.oldStart, oldUTF16: h.oldText.utf16[...],
                     newStart: h.newStart, newUTF16: h.newText.utf16[...])
    }

    func relocateOrCollapse(_ h: ReplacedHunk, _ range: NSRange) -> NSRange {
        if oldFragments.contains(where: {
            isClearedPartial($0.id) && (range.length == 0 ? NSLocationInRange(range.location, $0.range) : NSIntersectionRange(range, $0.range).length > 0)
        }) {
            let nearer = (range.location - h.oldStart) <= (h.oldEnd - NSMaxRange(range)) ? h.newStart : h.newEnd
            return NSRange(location: nearer, length: 0)
        }
        return h.relocate(range)
    }

    func mapped(_ range: NSRange) -> [NSRange] {
        let start = range.location, end = NSMaxRange(range)
        let left = min(start, NSMaxRange(last.range) - 1), right = range.length == 0 ? left : end - 1
        let first = hunk(at: left), final = hunk(at: right)
        let oldL = oldFragments.last { $0.range.location <= left }!
        func replacedSlice(_ part: NSRange, in old: EmittedRange, info: MovedInfo) -> NSRange? {
            guard part.length > 0, case .partial(let role) = old.id, case .replaced = partialOutcomes[role] else { return nil }
            let local = NSRange(location: part.location - old.range.location, length: part.length)
            let raw = (info.before as NSString).substring(with: local)
            guard let hit = uniqueAlignedRange(of: raw, stripTerminator: NSMaxRange(part) == NSMaxRange(old.range),
                                               in: info.after as NSString) else { return nil }
            return NSRange(location: info.new.location + hit.location, length: hit.length)
        }
        if let first, right < NSMaxRange(oldL.range), let info = movedInfo(oldL, in: hunks[first]) {
            if let hit = replacedSlice(range, in: oldL, info: info) { return [hit] }
            let (ot, nt) = info.trim, trimOldStart = oldL.range.location + ot.location
            if trimOldStart <= left, right < trimOldStart + ot.length {
                return [ReplacedHunk(oldStart: trimOldStart, oldText: (info.before as NSString).substring(with: ot),
                                     newStart: info.new.location + nt.location,
                                     newText: (info.after as NSString).substring(with: nt)).relocate(range)]
            }
            let a = mapMovedEndpoint(start, isEnd: false, old: oldL, info: info)
            if range.length == 0 { return [NSRange(location: a, length: 0)] }
            return [NSRange(location: a, length: mapMovedEndpoint(end, isEnd: true, old: oldL, info: info) - a)]
        }

        lazy var a = hunkEndpoint(start, probe: left, isEnd: false, in: first)
        lazy var b = hunkEndpoint(end, probe: right, isEnd: true, in: final)
        if let first, first == final {
            if !moved.contains(where: { NSIntersectionRange(range, $0.old).length > 0 }) {
                return [relocateOrCollapse(hunks[first], range)]
            }
        } else {
            let dest = NSRange(location: a, length: max(0, b - a))
            let hasMove = moved.contains {
                NSIntersectionRange(range, $0.old).length > 0 || NSIntersectionRange(dest, $0.new).length > 0
            }
            if !hasMove { return [dest] }
        }

        // A move can put unselected text between the endpoints. Map only the selected slices.
        var pieces: [NSRange] = []
        for old in oldFragments {
            let part = NSIntersectionRange(range, old.range)
            guard part.length > 0, let new = newByID[old.id] else { continue }
            let info = hunk(at: part.location).flatMap { movedInfo(old, in: hunks[$0]) }
            if let info, let hit = replacedSlice(part, in: old, info: info) {
                pieces.append(hit)
                continue
            }
            let target = info?.new ?? new
            let lower = start < old.range.location ? target.location
                : info.map { mapMovedEndpoint(start, isEnd: false, old: old, info: $0) } ?? a
            let upper = end > NSMaxRange(old.range) ? NSMaxRange(target)
                : info.map { mapMovedEndpoint(end, isEnd: true, old: old, info: $0) } ?? b
            if upper > lower { pieces.append(NSRange(location: lower, length: upper - lower)) }
        }
        let oldR = oldFragments.last { $0.range.location <= right }!
        if let first, first != final, newByID[oldL.id] == nil, hunks[first].newEnd > a {
            pieces.append(NSRange(location: a, length: hunks[first].newEnd - a))
        }
        if let final, final != first, newByID[oldR.id] == nil, b > hunks[final].newStart {
            pieces.append(NSRange(location: hunks[final].newStart, length: b - hunks[final].newStart))
        }
        if !pieces.isEmpty { return pieces }
        if let first, first == final { return [relocateOrCollapse(hunks[first], range)] }
        return [NSRange(location: a, length: 0)]
    }

    let ranges = oldRanges.flatMap(mapped).sorted { $0.location < $1.location }
    var result: [NSRange] = []
    for range in ranges where range.length > 0 {
        if let last = result.last, NSMaxRange(last) >= range.location {
            result[result.count - 1] = NSUnionRange(last, range)
        } else { result.append(range) }
    }
    if !result.isEmpty { return result }
    return [NSRange(location: min(ranges.first?.location ?? 0, newLength), length: 0)]
}

public func serializeClipboard(storageText: NSString, ranges: [NSRange], fragments: [EmittedFragment]) -> String {
    ranges.compactMap { range -> String? in
        var units: [UInt16] = []
        var endsAtTerminator = false
        for (fragment, span) in fragments where fragment.band == nil {
            let part = NSIntersectionRange(range, span)
            guard part.length > 0 else { continue }
            let base = units.count - part.location
            units.append(contentsOf: storageText.substring(with: part).utf16)
            let cells = fragment.tableCells
            for (cell, next) in zip(cells, cells.dropFirst()) where cell.row == next.row {
                let newline = span.location + NSMaxRange(cell.range) - 1
                if NSLocationInRange(newline, part) { units[base + newline] = 9 }
            }
            endsAtTerminator = NSMaxRange(part) == NSMaxRange(span)
        }
        if endsAtTerminator { units.removeLast() }
        return units.isEmpty ? nil : String(decoding: units, as: UTF16.self)
    }.joined(separator: "\n")
}

public func formatQuoteInReply(_ selected: String, existingDraft: String) -> String {
    let prefix = !existingDraft.isEmpty && !existingDraft.hasSuffix("\n") ? "\n" : ""
    return prefix + "> " + selected.replacingOccurrences(of: "\n", with: "\n> ") + "\n\n"
}

public func tailStatus(feed: TurnFeed, partials: [Skid_V1_MessageRole: String], pendingIDs: Set<RawUTF8>,
                       nowMs: Int64) -> String? {
    let live = feed.liveTurn
    let hasPartials = livePartials(partials).hasPartials
    guard live != nil || hasPartials else { return nil }
    let work = live?.work ?? []
    for item in work {
        switch item {
        case .plan(_, _, "plan"): return "plan"
        case .beat(let beat):
            for case .ask(let ask) in beat.deeds where ask.isPending(pendingIDs) {
                return waitingWord(for: ask.card)
            }
        default: break
        }
    }
    for case .beat(let beat) in work {
        for deed in beat.deeds {
            if let label = deed.runningLabel(at: nowMs) {
                return "\(label.object.isEmpty ? deed.verb : label.object) · \(label.duration)"
            }
        }
    }
    for case .beat(let beat) in work.reversed() {
        if let speech = beat.said.last {
            let line = speech.text.drop(while: \.isWhitespace).prefix { !$0.isNewline }.trimmingCharacters(in: .whitespaces)
            if !line.isEmpty { return line }
        }
    }
    return "working"
}

public func resolveFragmentIndex(forEventSeq seq: Seq, preferAttention: Bool, feed: TurnFeed,
                                 fragments: [EmittedFragment]) -> Int? {
    if preferAttention {
        for case .turn(let turn) in feed.rows {
            if case .done(seq, _) = turn.end, let firstAnswer = turn.answer.first,
               let idx = fragments.firstIndex(where: { $0.fragment.id == .text(firstAnswer.id, 0) }) {
                return idx
            }
        }
    }
    if let idx = fragments.firstIndex(where: { item in
        switch item.fragment.id {
        case .text(seq, _), .band(.exit, seq), .band(.scope, seq): true
        case .band(.marks, _):
            if case .marks(_, _, _, _, _, let ids) = item.fragment.band { ids.contains(seq) } else { false }
        default: false
        }
    }) { return idx }
    if let idx = fragments.firstIndex(where: { $0.fragment.id == .band(.footer, seq) }) { return idx }
    if let idx = fragments.firstIndex(where: { if let s = $0.fragment.id.durableSeq { s >= seq } else { false } }) {
        return idx
    }
    return fragments.lastIndex(where: { $0.fragment.id.durableSeq != nil })
}

private struct WordToken {
    let range: NSRange
    let text: String
}

private func tokenizeWords(_ s: String) -> [WordToken] {
    var tokens: [WordToken] = []
    var i = s.startIndex, utf16Pos = 0
    while i < s.endIndex {
        let ch = s[i]
        if ch.isLetter || ch.isNumber {
            let start = i, startU16 = utf16Pos
            while i < s.endIndex, s[i].isLetter || s[i].isNumber {
                utf16Pos += s[i].utf16.count
                i = s.index(after: i)
            }
            tokens.append(.init(range: NSRange(location: startU16, length: utf16Pos - startU16), text: String(s[start..<i])))
        } else {
            let len = ch.utf16.count
            tokens.append(.init(range: NSRange(location: utf16Pos, length: len), text: String(ch)))
            utf16Pos += len
            i = s.index(after: i)
        }
    }
    return tokens
}

private func mapUTF16Offset(_ offset: Int, raw: [UInt16], rendered: [UInt16]) -> Int {
    guard !raw.isEmpty, !rendered.isEmpty else { return 0 }
    let clamped = min(max(0, offset), raw.count)
    let diff = rendered.difference(from: raw)
    var removed = Set<Int>(), inserted = Set<Int>()
    for change in diff {
        switch change {
        case .remove(let i, _, _): removed.insert(i)
        case .insert(let j, _, _): inserted.insert(j)
        }
    }
    var i = 0, j = 0
    while i < clamped {
        if removed.contains(i) { i += 1 }
        else if inserted.contains(j) { j += 1 }
        else { i += 1; j += 1 }
    }
    if clamped < raw.count && !removed.contains(clamped) {
        while j < rendered.count, inserted.contains(j) { j += 1 }
    }
    return min(j, rendered.count)
}

func mapRawOffsetByWords(_ offset: Int, raw: String, rendered: String) -> Int {
    let clamped = min(max(0, offset), raw.utf16.count)
    guard !rendered.isEmpty else { return 0 }
    if raw.utf8.elementsEqual(rendered.utf8) { return clamped }
    let rawTokens = tokenizeWords(raw), rendTokens = tokenizeWords(rendered)
    let diff = rendTokens.map(\.text).difference(from: rawTokens.map(\.text))
    var removed = Set<Int>(), inserted = Set<Int>()
    for change in diff {
        switch change {
        case .remove(let i, _, _): removed.insert(i)
        case .insert(let j, _, _): inserted.insert(j)
        }
    }
    var prevRawEnd = 0, prevRendEnd = 0
    var i = 0, j = 0
    while i < rawTokens.count || j < rendTokens.count {
        if i < rawTokens.count, removed.contains(i) { i += 1 }
        else if j < rendTokens.count, inserted.contains(j) { j += 1 }
        else if i < rawTokens.count, j < rendTokens.count {
            let rawTok = rawTokens[i], rendTok = rendTokens[j]
            if clamped < rawTok.range.location {
                let rawGap = Array((raw as NSString).substring(with: NSRange(location: prevRawEnd, length: rawTok.range.location - prevRawEnd)).utf16)
                let rendGap = Array((rendered as NSString).substring(with: NSRange(location: prevRendEnd, length: rendTok.range.location - prevRendEnd)).utf16)
                return prevRendEnd + mapUTF16Offset(clamped - prevRawEnd, raw: rawGap, rendered: rendGap)
            }
            if clamped < NSMaxRange(rawTok.range) {
                let local = clamped - rawTok.range.location
                if rawTok.text.utf8.elementsEqual(rendTok.text.utf8) {
                    return rendTok.range.location + local
                }
                let mapped = mapUTF16Offset(local, raw: Array(rawTok.text.utf16), rendered: Array(rendTok.text.utf16))
                return rendTok.range.location + min(mapped, max(0, rendTok.range.length - 1))
            }
            prevRawEnd = NSMaxRange(rawTok.range)
            prevRendEnd = NSMaxRange(rendTok.range)
            i += 1; j += 1
        } else { break }
    }
    let rawTail = Array((raw as NSString).substring(with: NSRange(location: prevRawEnd, length: raw.utf16.count - prevRawEnd)).utf16)
    let rendTail = Array((rendered as NSString).substring(with: NSRange(location: prevRendEnd, length: rendered.utf16.count - prevRendEnd)).utf16)
    return min(prevRendEnd + mapUTF16Offset(clamped - prevRawEnd, raw: rawTail, rendered: rendTail), rendered.utf16.count)
}

public func mapMarkdownSourceOffset(_ rawOffset: Int, in markdown: String,
                                    emittedBlocks: [(index: Int, fragment: ProjectedFragment)]) -> (index: Int, charOffset: Int)? {
    guard !emittedBlocks.isEmpty else { return nil }
    let sourceBlocks = parseSourceBlocks(markdown)
    guard !sourceBlocks.isEmpty else { return (emittedBlocks[0].index, 0) }
    let clampedRaw = min(max(0, rawOffset), markdown.utf16.count)
    let targetIdx = markdown.utf16.index(markdown.utf16.startIndex, offsetBy: clampedRaw)
    let blockIdx = min(sourceBlocks.firstIndex { targetIdx <= $0.span.upperBound } ?? (sourceBlocks.count - 1),
                       emittedBlocks.count - 1)
    let (span, kind) = sourceBlocks[blockIdx]
    let emitted = emittedBlocks[blockIdx]
    let maxChar = max(0, emitted.fragment.text.utf16.count - 1)
    if targetIdx <= span.lowerBound { return (emitted.index, 0) }

    let mapped: Int
    switch kind {
    case .code(let bodyLines):
        if bodyLines.isEmpty || targetIdx < bodyLines[0].startIndex {
            mapped = 0
        } else {
            var pos = 0, found: Int?
            for line in bodyLines {
                if targetIdx <= line.endIndex {
                    let local = max(0, markdown.utf16.distance(from: line.startIndex, to: targetIdx))
                    found = pos + min(local, line.utf16.count)
                    break
                }
                pos += line.utf16.count + 1
            }
            mapped = found ?? maxChar
        }
    case .lines(let sourceLines, let prefixUTF16):
        let lineIdx = sourceLines.firstIndex { targetIdx <= $0.endIndex } ?? max(0, sourceLines.count - 1)
        let sourceLine = sourceLines[lineIdx]
        let localRaw = max(0, min(sourceLine.utf16.count, markdown.utf16.distance(from: sourceLine.startIndex, to: targetIdx)))
        let nsText = emitted.fragment.text as NSString
        let bodyLen = max(0, nsText.length - 1 - prefixUTF16)
        let bodyStr = bodyLen > 0 ? nsText.substring(with: NSRange(location: prefixUTF16, length: bodyLen)) : ""
        let renderedLines = bodyStr.split(omittingEmptySubsequences: false, whereSeparator: \.isNewline)
        let rIdx = min(lineIdx, max(0, renderedLines.count - 1))
        let renderedLineStart = prefixUTF16 + renderedLines[..<rIdx].reduce(0) { $0 + $1.utf16.count + 1 }
        let renderedLine = renderedLines.indices.contains(rIdx) ? String(renderedLines[rIdx]) : ""
        mapped = renderedLineStart + mapRawOffsetByWords(localRaw, raw: String(sourceLine), rendered: renderedLine)
    case .table(let header, let delimiter, let bodyLines, let colCount):
        let row: Int, col: Int, rawSlice: Substring?, localRaw: Int
        if targetIdx <= header.endIndex {
            row = 0
            let slices = tableCellSlices(header, requirePipe: !delimiter.contains("|"))
            let idx = slices.firstIndex { targetIdx <= $0.endIndex } ?? max(0, slices.count - 1)
            col = min(idx, max(0, colCount - 1))
            rawSlice = slices.indices.contains(col) ? slices[col] : nil
            localRaw = rawSlice.map { max(0, min($0.utf16.count, markdown.utf16.distance(from: $0.startIndex, to: targetIdx))) } ?? 0
        } else if targetIdx <= delimiter.endIndex {
            row = 1
            col = 0
            rawSlice = nil
            localRaw = 0
        } else {
            let r = bodyLines.firstIndex { targetIdx <= $0.endIndex } ?? max(0, bodyLines.count - 1)
            row = r + 1
            let slices = bodyLines.indices.contains(r) ? tableCellSlices(bodyLines[r]) : []
            let idx = slices.firstIndex { targetIdx <= $0.endIndex } ?? max(0, slices.count - 1)
            col = min(idx, max(0, colCount - 1))
            rawSlice = slices.indices.contains(col) ? slices[col] : nil
            localRaw = rawSlice.map { max(0, min($0.utf16.count, markdown.utf16.distance(from: $0.startIndex, to: targetIdx))) } ?? 0
        }
        let cells = emitted.fragment.tableCells
        let rowCells = cells.filter { $0.row == row }
        let cell = (!rowCells.isEmpty ? (rowCells.first { $0.col == col } ?? rowCells.last) : nil)
            ?? cells.first { $0.row > row } ?? cells.last
        if let cell {
            let cellLen = max(0, cell.range.length - 1)
            if let rawSlice, cell.row == row, cell.col == col, cellLen > 0 {
                let renderedCell = (emitted.fragment.text as NSString).substring(with: NSRange(location: cell.range.location, length: cellLen))
                mapped = cell.range.location + min(mapRawOffsetByWords(localRaw, raw: String(rawSlice), rendered: renderedCell), cellLen)
            } else {
                mapped = cell.range.location
            }
        } else { mapped = 0 }
    }
    return (emitted.index, min(max(0, mapped), maxChar))
}

public func resolveTailFragment(role: Skid_V1_MessageRole, charOffset: Int, displayedPartialRaw: String,
                                afterEventSeq: Seq, outcome: PartialOutcome, feed: TurnFeed,
                                fragments: [EmittedFragment]) -> (index: Int, charOffset: Int)? {
    switch outcome {
    case .surviving:
        guard let i = fragments.firstIndex(where: { $0.fragment.id == .partial(role) }) else { return nil }
        return (i, min(max(0, charOffset), max(0, fragments[i].range.length - 1)))
    case .cleared:
        guard let i = fragments.firstIndex(where: { if let s = $0.fragment.id.durableSeq { s > afterEventSeq } else { false } }) else {
            return nil
        }
        return (i, 0)
    case .replaced(let durableSeq):
        guard let speechText = feed.speechText(forSeq: durableSeq) else { return nil }
        let clampedPartial = min(max(0, charOffset), displayedPartialRaw.utf16.count)
        let durableRawOffset: Int
        if !displayedPartialRaw.isEmpty {
            let found = (speechText as NSString).range(of: displayedPartialRaw, options: [.literal, .backwards])
            if found.location != NSNotFound {
                durableRawOffset = found.location + clampedPartial
            } else {
                durableRawOffset = mapRawOffsetByWords(clampedPartial, raw: displayedPartialRaw, rendered: speechText)
            }
        } else {
            durableRawOffset = 0
        }
        let emitted: [(index: Int, fragment: ProjectedFragment)] = fragments.enumerated().compactMap { i, item in
            if case .text(durableSeq, _) = item.fragment.id { (i, item.fragment) } else { nil }
        }
        return mapMarkdownSourceOffset(durableRawOffset, in: speechText, emittedBlocks: emitted)
    }
}
