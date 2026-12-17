import CoreGraphics
import Foundation

public enum BandKind: Hashable, Sendable { case marks, scope, footer, exit, liveAnchor }

public enum FragmentID: Hashable, Sendable {
    case text(Seq, Int)
    case ledgerRow(Seq)
    case band(BandKind, Seq)
    case partial(Skid_V1_MessageRole)
}

public enum TextStyle: Equatable, Sendable { case body, heading, leadIn, meta }

public enum BoxKind: Equatable, Sendable {
    case user(Standing), quote, code(language: String)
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
    public let isWorking, isThought, hasDivider: Bool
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
                              openLedgers: Set<Seq>, includeClosedLedgers: Bool, divider: DividerTarget?,
                              nowMs: Int64, blockWidth: CGFloat, isFailed: Bool, isWakeable: Bool) -> [ProjectedFragment] {
    let (thoughtPartial, answerPartial, hasPartials) = livePartials(partials)
    var result: [ProjectedFragment] = []
    var turnID: Seq?, target: DividerTarget?
    var gap: CGFloat = 0

    func emit(_ id: FragmentID, _ text: String = "\u{FFFC}", runs: [InlineRun] = [], cells: [TableCell] = [],
              style: TextStyle = .body, working: Bool = false, thought: Bool = false, box: BoxKind? = nil, margin: MarginKind? = nil,
              band: BandDescriptor? = nil, temp: Seq? = nil, excluded: NSRange? = nil) {
        let divided: Bool
        if case .partial = id { divided = false }
        else { divided = target != nil && target == divider; target = nil }
        var before = gap + (divided ? 28 : 0)
        if result.last?.box != nil { before += 10 }
        if box != nil { before += 10 }
        if case .code(let language) = box, !language.isEmpty { before += 14 }
        if case .user(let standing) = box, case .text(let seq, _) = id {
            if case .text(seq, _) = result.last?.id { before = gap } // Same prompt box.
            else if standing != .idle { before += 20 }
        }
        result.append(.init(id: id, turnID: turnID, tempLedgerID: temp, text: text + "\n", style: style, runs: runs,
                            tableCells: cells, isWorking: working, isThought: thought, hasDivider: divided,
                            excludedSearchRange: excluded, box: box, margin: margin, band: band,
                            topGap: result.isEmpty ? 0 : before))
        gap = 14
    }

    func prompt(_ speech: Speech, _ standing: Standing, working: Bool = false) {
        let (quote, body) = splitLeadingQuote(speech.text)
        if let quote {
            emit(.text(speech.id, -1), quote, working: working, box: .user(standing))
            gap = 4
        }
        if !body.isEmpty {
            emit(.text(speech.id, 0), body, working: working, box: .user(standing))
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
            emit(.text(speech.id, 1), text, runs: runs, working: working, box: .user(standing))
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
        case .loose(let speech, let standing): prompt(speech, standing)
        case .scopeCard(let seq, let card): scope(seq, card)
        case .error(let seq, let message):
            target = .row(seq)
            emit(.text(seq, 0), message, margin: .error)
        case .exit(let seq, let exit, let ms):
            target = .row(seq)
            let last = index == feed.rows.count - 1, wake = last && isWakeable
            let date = Date(timeIntervalSince1970: Double(ms) / 1000)
            let stamp = (last && isFailed ? "failed " : "ended ") + date.formatted(.dateTime.hour(.twoDigits(amPM: .omitted)).minute(.twoDigits))
            if exit.reason.isEmpty { emit(.band(.exit, seq), band: .exit(stamp: stamp, wakeable: wake)) }
            else { emit(.text(seq, 0), exit.reason, margin: .exit(stamp: stamp, wakeable: wake)) }
        case .turn(let turn):
            turnID = turn.id
            for speech in turn.prompt { prompt(speech, .idle) }
            let provisional = turn.provisionalAnswer
            for work in turn.work {
                target = .work(turnID: turn.id, workID: work.id)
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
                case .interjection(let speech): prompt(speech, .idle, working: true)
                case .scopeCard(let seq, let card): scope(seq, card)
                case .error(let seq, let message): emit(.text(seq, 0), message, working: true, margin: .error)
                case .plan(let seq, _, let status):
                    emit(.text(seq, -1), status, style: .meta, working: true)
                    gap = 12
                    markdown(seq, working: true)
                }
            }
            if let end = turn.end.ms {
                let answered = !turn.answer.isEmpty
                target = answered ? .answer(turnID: turn.id) : .receipt(turnID: turn.id)
                for speech in turn.answer { markdown(speech.id, working: false) }
                let label = if case .stopped = turn.end { "stopped" } else { answered ? "" : "ended" }
                let elapsed = formatElapsed(seconds: Int((end - turn.startMs) / 1000))
                if answered { gap = 0 }
                emit(.band(.footer, turn.id), band: .footer(label: label, elapsed: elapsed, hasAnswer: answered))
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
        if local.length > 0 {
            let needle = (oldText as NSString).substring(with: local)
            let text = newText as NSString
            let first = text.range(of: needle, options: .literal)
            if first.location != NSNotFound {
                let next = first.location + 1 // Overlapping hits count.
                let rest = NSRange(location: next, length: text.length - next)
                if text.range(of: needle, options: .literal, range: rest).location == NSNotFound {
                    return NSRange(location: newStart + first.location, length: first.length)
                }
            }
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

public func transcriptEdits(old: [EmittedFragment], new: [EmittedFragment]) -> (pairs: [Int?], hunks: [ReplacedHunk]) {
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
    for h in diffFragmentHunks(old: old.map(\.fragment.id), new: new.map(\.fragment.id)) {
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
                           hunks: [ReplacedHunk], newLength: Int) -> [NSRange] {
    guard let last = oldFragments.last, newLength > 0 else { return [NSRange(location: 0, length: 0)] }

    let newByID = Dictionary(newFragments.map { ($0.id, $0.range) }, uniquingKeysWith: { first, _ in first })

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
        return clamp(pos, isEnd: isEnd, oldStart: h.oldStart, oldUTF16: h.oldText.utf16[...],
                     newStart: h.newStart, newUTF16: h.newText.utf16[...])
    }

    func mapped(_ range: NSRange) -> [NSRange] {
        let start = range.location, end = NSMaxRange(range)
        let left = min(start, NSMaxRange(last.range) - 1), right = range.length == 0 ? left : end - 1
        let first = hunk(at: left), final = hunk(at: right)
        let oldL = oldFragments.last { $0.range.location <= left }!
        if let first, right < NSMaxRange(oldL.range), let info = movedInfo(oldL, in: hunks[first]) {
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
                return [hunks[first].relocate(range)]
            }
        } else {
            let dest = NSRange(location: a, length: b - a)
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
            if start < old.range.location, end > NSMaxRange(old.range) {
                pieces.append(new)
                continue
            }
            let info = hunk(at: part.location).flatMap { movedInfo(old, in: hunks[$0]) }
            let lower = start < old.range.location ? new.location
                : info.map { mapMovedEndpoint(start, isEnd: false, old: old, info: $0) } ?? a
            let upper = end > NSMaxRange(old.range) ? NSMaxRange(new)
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
        if let first, first == final { return [hunks[first].relocate(range)] }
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

public enum TailPill: Equatable, Sendable { case live(String), unread(Int) }

public func tailStatus(feed: TurnFeed, partials: [Skid_V1_MessageRole: String], pendingIDs: Set<RawUTF8>,
                       nowMs: Int64, unreadCount: Int) -> TailPill? {
    let live = feed.liveTurn
    let hasPartials = livePartials(partials).hasPartials
    guard live != nil || hasPartials else { return unreadCount > 0 ? .unread(unreadCount) : nil }
    let work = live?.work ?? []
    for item in work {
        switch item {
        case .plan(_, _, "plan"): return .live("plan")
        case .beat(let beat):
            for case .ask(let ask) in beat.deeds where ask.isPending(pendingIDs) {
                return .live(waitingWord(for: ask.card))
            }
        default: break
        }
    }
    for case .beat(let beat) in work {
        for deed in beat.deeds {
            if let label = deed.runningLabel(at: nowMs) {
                return .live("\(label.object.isEmpty ? deed.verb : label.object) · \(label.duration)")
            }
        }
    }
    for case .beat(let beat) in work.reversed() {
        if let speech = beat.said.last {
            let line = speech.text.drop(while: \.isWhitespace).prefix { !$0.isNewline }.trimmingCharacters(in: .whitespaces)
            if !line.isEmpty { return .live(line) }
        }
    }
    return .live("working")
}
