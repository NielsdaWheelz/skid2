import Foundation
@testable import SkidCore
import Testing

struct ThemeTests {
    @Test func cssTokens() {
        // Frozen tokens-*.css values survive removal of the design directory.
        let palettes: [(ThemePalette, String, Bool)] = [
            (.light,    "#ffffff #141414 #0f6b30 #b3261e #515151 #c2c2c2", false),
            (.dark,     "#000000 #e8e8e8 #3ddc6f #ff5f56 #acacac #3c3c3c", true),
        ]
        for (p, css, dark) in palettes {
            let t = ThemeTokens(p)
            let colors = [p.paper, p.ink, p.good, p.bad, t.mid, t.paperMid].map { color in
                "#" + [color.red, color.green, color.blue].map { String(format: "%02x", Int($0)) }.joined()
            }
            #expect(colors.joined(separator: " ") == css)
            #expect(t.isDark == dark)
            #expect([t.faint, t.tint, t.tint2, t.hueTint] == (dark ? [0.30, 0.10, 0.18, 0.22] : [0.22, 0.09, 0.16, 0.13]))
            #expect(t.tint2Side == (dark ? 0.089 : 0.077))
            let geometry = [t.bw, t.p14, t.p11, t.keyH, t.snap]
            #expect(geometry == (dark ? [1, 13, 10, 43, 0] : [1.5, 12.5, 9.5, 42.5, 0.5]))
        }
    }
}

private func plain(_ text: String) -> RenderedText { RenderedText(text: text, runs: []) }

@Test func blockGrammar() {
    let text = """
    # first
    ## second ##
    ### third
    ###### sixth
    ####### text
    continued

    - one
      3) two
          + three
      * four
    5. five
    > quote
    > next
    """
    #expect(parsePageBlocks(text) == [
        .heading(plain("first")), .heading(plain("second")), .leadIn(plain("third")), .leadIn(plain("sixth")),
        .paragraph(plain("####### text\ncontinued")),
        .listItem(depth: 0, marker: "–", text: plain("one")), .listItem(depth: 1, marker: "3.", text: plain("two")),
        .listItem(depth: 2, marker: "–", text: plain("three")), .listItem(depth: 1, marker: "–", text: plain("four")),
        .listItem(depth: 0, marker: "5.", text: plain("five")), .quote(plain("quote\nnext")),
    ])
    #expect(parsePageBlocks("- parent\n  continued\n  - child") == [
        .listItem(depth: 0, marker: "–", text: plain("parent\ncontinued")),
        .listItem(depth: 1, marker: "–", text: plain("child")),
    ])
    #expect(parsePageBlocks("  - nested\n    ```go\n    x()\n    ```") == [
        .listItem(depth: 0, marker: "–", text: plain("nested")),
        .code(language: "go", text: "x()"),
    ])
    #expect(parsePageBlocks("  ~~~swift\n    a\n b\nc\n  ~~~") == [.code(language: "swift", text: "  a\nb\nc")])
}

@Test func tablesAndDelimiters() throws {
    let blocks = parsePageBlocks("""
    name | count | note | delta
    :--- | ---: | :---: | ---
    | a\\|b | 2 | ok | −2.5% |
    c | 3 | ok | 1,200 | ignored
    d | 4
    # next
    """)
    try #require(blocks.count == 2)
    guard case .table(let table) = blocks[0] else { Issue.record("missing table"); return }
    #expect(table.columns.map(\.header.text) == ["name", "count", "note", "delta"])
    #expect(table.columns.map(\.alignment) == [.left, .right, .center, .right])
    #expect(table.rows.map { $0.map(\.text) } == [["a|b", "2", "ok", "−2.5%"], ["c", "3", "ok", "1,200"], ["d", "4"]])
    #expect(table[2, 1] == plain("4") && table[2, 3] == plain(""))
    #expect(blocks[1] == .heading(plain("next")))
    let bareHash = parsePageBlocks("a | b\n--- | ---\n1 | 2\n#\nafter")
    try #require(bareHash.count == 3)
    guard case .table(let t2) = bareHash[0] else { Issue.record("missing bare-hash table"); return }
    #expect(t2.rows.map { $0.map(\.text) } == [["1", "2"]])
    #expect(bareHash[1] == .heading(plain("")) && bareHash[2] == .paragraph(plain("after")))
    for bad in ["a | b\n--- | --- | ---", "| a | b |\n| --- | x |", "pipe | prose\njust | words"] {
        #expect(parsePageBlocks(bad) == [.paragraph(plain(bad))])
    }
    #expect(parsePageBlocks("a \\| b\n------") == [.paragraph(plain("a | b\n------"))])
}

@Test func raggedTableScalesWithSuppliedCells() {
    let size = 16_384
    let text = String(repeating: "h|", count: size) + "\n" + String(repeating: "---|", count: size)
        + String(repeating: "\n1", count: size)
    let began = ContinuousClock.now
    let feed = fold(events: [start(), say(2, .assistant, text)])
    guard case .table(let table) = feed.blocks[2]?.first else { Issue.record("missing table"); return }
    let elapsed = began.duration(to: .now)
    #expect(elapsed < .milliseconds(400))
    #expect(table.columns.count == size && table.rows.count == size)
    #expect(table.rows.allSatisfy { $0.count == 1 })
    #expect(table.columns.first?.alignment == .right && table.columns.last?.alignment == .left)
    #expect(table[size - 1, size - 1] == plain(""))
    let projected = project(feed)
    let cells = projected[0].tableCells
    #expect(cells.count == size * 2 && cells[size - 1].col == size - 1)
    #expect(cells.last?.row == size && cells.last?.col == 0)
    #expect(clipboard(projected) == String(repeating: "h\t", count: size - 1) + "h" + String(repeating: "\n1", count: size))
}

@Test func codeLanguageAndContents() throws {
    let code = (1...17).map(String.init).joined(separator: "\n")
    let block = try #require(parsePageBlocks("~~~~swift extra\n\(code)\n~~~~~").first)
    #expect(block == .code(language: "swift", text: code))
    let open = "````"
    let short = "```"
    #expect(parsePageBlocks("\(open)\n\(short)\n\n# code\n\(open)") == [
        .code(language: "", text: "\(short)\n\n# code"),
    ])
    #expect(parsePageBlocks("~~~go\nx\n") == [.code(language: "go", text: "x")])
    #expect(parsePageBlocks("~~~\n~~~") == [.code(language: "", text: "")])
}

@Test func searchInReadingOrder() {
    var first = call(3), second = call(5)
    first.toolCall.summary = "hit hit"
    second.toolCall.summary = "hit HIT"
    let doc = project(fold(events: [start(), say(2, .assistant, "# 𝄞Hit"), first, say(4, .assistant, "hit"),
                                    second, say(6, .assistant, "~~~\nhit\n~~~")]), closed: true)
    let result = findTranscriptMatches(in: doc, query: "hit")
    #expect(result.matches.map(\.fragment) == [.text(2, 0), .ledgerRow(3), .ledgerRow(3), .text(4, 0),
                                               .ledgerRow(5), .ledgerRow(5), .text(6, 0)])
    #expect(result.matches.map(\.range) == [2, 5, 9, 0, 5, 9, 0].map { r($0, 3) })
    #expect(result.ledgerHits == [3: 2, 5: 2])
    #expect(findTranscriptMatches(in: doc, query: "").matches.isEmpty)
}

private let nfc = "é", nfd = "e\u{301}"

private func file(_ path: String, _ status: String, deleted: Bool = false, dir: Bool = false) -> Skid_V1_DiffFile {
    .with { $0.path = path; $0.status = status; $0.isDeleted = deleted; $0.isDir = dir }
}

@Test func bytewiseGroupingAndOrdinals() {
    #expect(nfc == nfd)
    #expect(Set([RawUTF8(nfc), RawUTF8(nfd), RawUTF8(nfc)]).count == 2)
    var payload = Skid_V1_DiffPayload.with {
        $0.isGitRepo = true; $0.repoRoot = "/repo"; $0.branch = "main"; $0.unifiedDiff = "discard"
        $0.files = [file(nfd, "D ", deleted: true), file("a", "A "), file(nfc, " M"), file(nfd, "??")]
    }
    let listing = DiffListingMetadata(payload)
    payload.unifiedDiff = "also discard"
    #expect(listing == DiffListingMetadata(payload))
    #expect(listing.isGitRepo && listing.repoRoot == "/repo" && listing.branch == "main")
    #expect(listing.files.map(\.path) == [RawUTF8(nfd), RawUTF8("a"), RawUTF8(nfc)])
    #expect(listing.files.map(\.badge.rawValue) == ["D?", "A", "M"])
    #expect(listing.files.map(\.badge.tone) == [.bad, .good, .neutral])
    #expect(!listing.files[0].isDeleted && listing.files[0].canOpenInEditor)
    #expect(listing.ordinal(of: RawUTF8(nfc)) == 3)
    #expect(listing.ordinal(of: RawUTF8("gone")) == nil)
    payload.truncated = true
    payload.files = [file("cached", "D "), file("gone", " D", deleted: true)]
    let partial = DiffListingMetadata(payload)
    #expect(partial.ordinal(of: RawUTF8("cached")) == nil)
    #expect(partial.files.map(\.badge.rawValue) == ["D", "D"])
    #expect(partial.files.map(\.isDeleted) == [false, true])
    #expect(partial.files.map(\.canOpenInEditor) == [true, false])
}

@Test func porcelainPriorityAndDirectories() {
    let conflicts = ["DD", "AU", "UD", "UA", "DU", "AA", "UU"]
    let listing = DiffListingMetadata(.with {
        $0.files = conflicts.map { file($0, $0, deleted: true) } +
            [file("u/", "??", dir: true), file("sub", " M", dir: true), file("new", "??"),
             file("copied", "C "), file("renamed", "RA"), file("lost", " M", deleted: true)]
    })
    #expect(listing.files.prefix(7).allSatisfy { $0.badge == .unmerged && $0.badge.tone == .bad })
    let rest = Array(listing.files.dropFirst(7))
    #expect(rest.map(\.badge.rawValue) == ["?", "M", "?", "R", "R", "D"])
    #expect(rest[0].badge.tone == .good && rest[0].isUntrackedDir)
    #expect(!rest[1].isUntrackedDir)
    #expect(!rest[0].canOpenInEditor && !rest[1].canOpenInEditor && rest[2].canOpenInEditor)
    #expect(listing.ordinal(of: RawUTF8("sub")) == nil)
}

@Test func unifiedDiffHunksAndSearch() {
    let patch = ParsedDiff(.with {
        $0.unifiedDiff = """
        diff --git a/x b/x
        --- a/x
        +++ b/x
        @@ -1,2 +1,2 @@
           context
        -old
        \\ No newline at end of file
        +\tnew
        @@ -8 +8,2 @@
         plain
        +++ NEW new
        """
    })
    #expect(patch.hunks.count == 2)
    #expect(patch.hunks[0].lines.map(\.kind) == [.context, .del, .add])
    #expect(patch.hunks[0].lines.map(\.text) == ["  context", "old", "\tnew"])
    #expect(patch.additions == 2 && patch.deletions == 1)
    #expect(!patch.isBinary && !patch.isTruncated && !patch.isEmptyPatch)
    let hits = patch.findMatches(query: "new")
    #expect(hits.map(\.hunk) == [0, 1, 1])
    #expect(hits.map(\.line) == [2, 1, 1])
    #expect(hits.map(\.range.location) == [1, 3, 7])
    #expect(patch.findMatches(query: "").isEmpty)
    let binary = ParsedDiff(.with { $0.unifiedDiff = "Binary files a/x and b/x differ" })
    #expect(binary.isBinary && !binary.isEmptyPatch)
    let modeOnly = ParsedDiff(.with { $0.unifiedDiff = "diff --git a/x b/x\nnew file mode 100644\nindex 0000000..e69de29\n" })
    #expect(!modeOnly.isBinary && !modeOnly.isEmptyPatch && modeOnly.hunks.isEmpty && modeOnly.metadata.count == 3)
    let metadataHits = modeOnly.findMatches(query: "MODE")
    #expect(metadataHits.count == 1 && metadataHits.first?.hunk == nil)
    #expect(metadataHits.first?.line == 1 && metadataHits.first?.range == NSRange(location: 9, length: 4))
    #expect(ParsedDiff(.init()).isEmptyPatch)
    let partial = ParsedDiff(.with { $0.truncated = true; $0.unifiedDiff = "@@ -0,0 +1 @@\n+prefix" })
    #expect(partial.isTruncated && partial.additions == 1)
}

@Test func diffMarkersAndLinesAreBytes() throws {
    let patch = ParsedDiff(.with {
        $0.unifiedDiff = "@@ -1,2 +1,3 @@\r\n-old\u{2028}line\r\n\n+\u{301}accent\n+last\r\r\n"
    })
    let hunk = try #require(patch.hunks.first)
    #expect(hunk.header == "@@ -1,2 +1,3 @@")
    #expect(hunk.lines.map(\.kind) == [.del, .context, .add, .add])
    #expect(hunk.lines.map(\.text) == ["old\u{2028}line", "", "\u{301}accent", "last\r"])
    #expect(patch.additions == 2 && patch.deletions == 1)
}

private func session(_ id: String, _ phase: Skid_V1_SessionPhase, parent: String = "", attention: Int64 = 0, ack: Int64 = 0,
                     asks: Bool = false, title: String = "", created: Int64 = 0, updated: Int64 = 0, launchKey: String = "") -> Skid_V1_Session {
    .with {
        $0.sessionID = id; $0.phase = phase; $0.parentID = parent; $0.attentionSeq = attention; $0.ackSeq = ack
        $0.title = title; $0.createdAtUnixMs = created; $0.updatedAtUnixMs = updated; $0.clientLaunchKey = launchKey
        if asks { $0.pendingInteractions = [.with { $0.isBlocking = (phase == .awaitingInteraction) }] }
    }
}

private func liveSet(_ list: SessionListProjection) -> Set<String> {
    Set(list.rollups.compactMap { $0.value.membership == .live ? $0.key : nil })
}

@Test func pinBeforeClosure() {
    let orphan = ["child": session("child", .ended, parent: "gone", attention: 5)]
    #expect(buildSessionList(sessions: orphan, selectedSessionID: "gone", pinnedInLiveList: true).rows == [.blankDraft])
    for phase in [Skid_V1_SessionPhase.failed, .working] {
        var sessions = [
            "a": session("a", phase, attention: 5), "b": session("b", .ended, parent: "a", attention: 5),
            "c": session("c", .ended, parent: "b", attention: 5), "d": session("d", .ended, parent: "c", attention: 5),
            "e": session("e", .ended),
        ]
        let base = liveSet(buildSessionList(sessions: sessions))
        #expect(base == ["a", "b", "c", "d"])
        for id in sessions.keys {
            #expect(liveSet(buildSessionList(sessions: sessions, selectedSessionID: id)) == base)
        }
        let pinned = base.contains("a")
        sessions["a"]?.ackSeq = 5
        if phase == .working { sessions["a"]?.phase = .ended }
        let visit = buildSessionList(sessions: sessions, selectedSessionID: "a", pinnedInLiveList: pinned)
        #expect(liveSet(visit) == base)
        #expect(visit.rows.contains(.session(id: "d", depth: 3, matches: [])))
        // Pin preserves selected root even when descendants are settled too.
        for id in ["b", "c", "d"] { sessions[id]?.ackSeq = 5 }
        let pinnedAlone = buildSessionList(sessions: sessions, selectedSessionID: "a", pinnedInLiveList: true)
        #expect(liveSet(pinnedAlone) == ["a"])
        #expect(liveSet(buildSessionList(sessions: sessions, selectedSessionID: "e")).isEmpty)
    }
}

@Test func humanPendingInputKeepsGrandchildAndAncestorsReachable() {
    var child = session("leaf", .ended, parent: "middle")
    child.pendingInputs = [.with { $0.inputID = "lost"; $0.state = .withdrawn }]
    var sessions = ["root": session("root", .ended), "middle": session("middle", .failed, parent: "root"), "leaf": child]
    let list = buildSessionList(sessions: sessions)
    #expect(list.rollups["root"]?.membership == .stub && list.rollups["root"]?.liveManaged == 0)
    #expect(list.rollups["middle"]?.membership == .stub && list.rollups["leaf"]?.membership == .live)
    #expect(list.rows.contains(.session(id: "leaf", depth: 2, matches: [])))
    sessions["leaf"]?.clientLaunchKey = "managed"
    #expect(buildSessionList(sessions: sessions).rollups["root"]?.membership == .settled)
    for phase in [Skid_V1_SessionPhase.starting, .closing, .failed, .ended, .idle] {
        var s = session("s", phase)
        #expect(!s.canCompose)
        s.nativeID = "resume"
        #expect(s.canCompose == (phase != .closing))
    }
}

@Test func treeFoldsFilteringAndWaiting() {
    let sessions = [
        "a": session("a", .awaitingInteraction, asks: true, created: 2),
        "b": session("b", .idle, created: 1),
        "c": session("c", .working, parent: "b", asks: true, title: "𝄞Re re"), // non-blocking ask: not waiting
        "d": session("d", .closing, parent: "b", asks: true),
        "e": session("e", .ended, parent: "b", title: "ready"),
        "f": session("f", .ended, updated: 3),
        "g": session("g", .ended, updated: 5),
        "h": session("h", .ended, title: "return", updated: 5),
        "i": session("i", .awaitingInteraction, parent: "g", asks: true, created: 2),
    ]
    let view = buildSessionList(sessions: sessions)
    #expect(view.rollups["g"]?.membership == .stub)
    #expect(view.rollups["i"]?.membership == .live)
    #expect(view.rollups["f"]?.membership == .settled)
    #expect(view.rows == [
        .session(id: "g", depth: 0, matches: []),
        .session(id: "i", depth: 1, matches: []),
        .session(id: "b", depth: 0, matches: []), .session(id: "c", depth: 1, matches: []),
        .finishedToggle(parentID: "b", depth: 1, count: 2, expanded: false),
        .session(id: "a", depth: 0, matches: []), .blankDraft, .settledToggle(count: 2, expanded: false),
    ])
    // Only phase == .awaitingInteraction enters waitingSessionOrder (I2); non-blocking ask on c stays answerable in dock.
    #expect(view.waitingSessionOrder == ["i", "a"])
    #expect(sessions["c"]?.isWaiting == false && sessions["c"]?.answerableCard != nil)
    #expect(sessions["d"]?.isWaiting == false && sessions["d"]?.answerableCard == nil)
    // Jarvis-owned non-blocking or blocking interaction is never waiting or answerable by macOS.
    let jarvis = session("j", .awaitingInteraction, asks: true, launchKey: "jarvis-1")
    #expect(jarvis.isHumanOwned == false && jarvis.isWaiting == false && jarvis.answerableCard == nil)
    let expanded = buildSessionList(sessions: sessions, expandedFinishedParents: ["b"], showSettled: true)
    #expect(expanded.rows[5] == .session(id: "d", depth: 1, matches: []))
    #expect(expanded.rows[6] == .session(id: "e", depth: 1, matches: []))
    #expect(Array(expanded.rows.suffix(2)) == ["h", "f"].map { .session(id: $0, depth: 0, matches: []) })
    for (id, depth) in [("e", 1), ("f", 0)] {
        #expect(buildSessionList(sessions: sessions, selectedSessionID: id).rows.contains(.session(id: id, depth: depth, matches: [])))
    }
    let filtered = buildSessionList(sessions: sessions, filterQuery: " RE ")
    #expect(filtered.waitingSessionOrder == view.waitingSessionOrder)
    #expect(filtered.rows == [
        .session(id: "c", depth: 1, matches: [NSRange(location: 2, length: 2), NSRange(location: 5, length: 2)]),
        .session(id: "e", depth: 1, matches: [NSRange(location: 0, length: 2)]),
        .session(id: "h", depth: 0, matches: [NSRange(location: 0, length: 2)]),
    ])
    #expect(buildSessionList(sessions: sessions, filterQuery: "no match").rows.isEmpty)
}

@Test func stubKeepsWaitingGrandchildWithoutBecomingLive() throws {
    var sessions = [
        "a": session("a", .working),
        "b": session("b", .ended, parent: "a"),
        "c": session("c", .awaitingInteraction, parent: "b", asks: true),
        "d": session("d", .failed, parent: "c", attention: 5),
        "e": session("e", .ended, parent: "b"),
    ]
    sessions["a"]?.activeScopes = [.with { $0.scopeID = "a1" }]
    sessions["c"]?.activeScopes = [.with { $0.scopeID = "c1" }, .with { $0.scopeID = "c2" }]
    let list = buildSessionList(sessions: sessions, selectedSessionID: "b", pinnedInLiveList: false)
    #expect(list.rows == [
        .session(id: "a", depth: 0, matches: []),
        .scope(parentID: "a", scopeID: RawUTF8("a1"), title: "a1", depth: 1),
        .session(id: "b", depth: 1, matches: []),
        .session(id: "c", depth: 2, matches: []),
        .scope(parentID: "c", scopeID: RawUTF8("c1"), title: "c1", depth: 3),
        .scope(parentID: "c", scopeID: RawUTF8("c2"), title: "c2", depth: 3),
        .session(id: "d", depth: 3, matches: []),
        .finishedToggle(parentID: "b", depth: 2, count: 1, expanded: false), .blankDraft,
    ])
    #expect(liveSet(list) == ["a", "c", "d"])
    #expect(list.rollups["b"]?.membership == .stub)
    let total = try #require(list.rollups["a"])
    #expect(total.liveManaged == 1 && total.liveNative == 3 && total.waiting == 1 && total.failed == 1)
    #expect(list.waitingSessionOrder == ["c"])
    #expect(buildSessionList(sessions: sessions, filterQuery: "absent").waitingSessionOrder == ["c"])
    sessions["c"]?.phase = .ended
    sessions["d"]?.ackSeq = 5
    #expect(liveSet(buildSessionList(sessions: sessions, selectedSessionID: "b", pinnedInLiveList: list.rollups["b"]?.membership == .live)) == ["a"])
}

@Test func nativeScopesFollowTheirSessionInWireOrder() throws {
    var parent = session("p", .working)
    parent.activeScopes = [
        .with { $0.scopeID = nfc; $0.label = "read\nfiles"; $0.model = "small" },
        .with { $0.scopeID = nfd; $0.label = "check" },
    ]
    var child = session("c", .awaitingInteraction, parent: "p")
    child.activeScopes = [.with { $0.scopeID = "leaf"; $0.label = "p" }]
    let sessions = ["p": parent, "c": child, "d": session("d", .ended, parent: "p")]
    let list = buildSessionList(sessions: sessions, filterQuery: " \n")
    #expect(list.rows == [
        .session(id: "p", depth: 0, matches: []),
        .scope(parentID: "p", scopeID: RawUTF8(nfc), title: "read files · small", depth: 1),
        .scope(parentID: "p", scopeID: RawUTF8(nfd), title: "check", depth: 1),
        .session(id: "c", depth: 1, matches: []),
        .scope(parentID: "c", scopeID: RawUTF8("leaf"), title: "p", depth: 2),
        .finishedToggle(parentID: "p", depth: 1, count: 1, expanded: false), .blankDraft,
    ])
    let filtered = buildSessionList(sessions: sessions, filterQuery: " p ")
    #expect(filtered.rows == [.session(id: "p", depth: 0, matches: [NSRange(location: 0, length: 1)])])
    for view in [list, filtered] {
        let total = try #require(view.rollups["p"])
        #expect(total.liveManaged == 1 && total.liveNative == 3 && total.waiting == 1 && total.failed == 0)
        #expect(view.waitingSessionOrder == ["c"])
    }
}

@Test func deepUnackedChainAndSettledFamily() {
    var sessions = ["0": session("0", .working)]
    for i in 1...8 { sessions[String(i)] = session(String(i), .ended, parent: String(i - 1), attention: 5) }
    let nested = (0...8).map { SessionListRow.session(id: String($0), depth: $0, matches: []) }
    let live = buildSessionList(sessions: sessions)
    #expect(live.rows == nested + [.blankDraft] && liveSet(live) == Set(sessions.keys))
    sessions["0"]?.phase = .ended
    for i in 1...8 { sessions[String(i)]?.ackSeq = 5 }
    #expect(buildSessionList(sessions: sessions).rows == [.blankDraft, .settledToggle(count: 1, expanded: false)])
    #expect(buildSessionList(sessions: sessions, showSettled: true).rows == [.blankDraft, .settledToggle(count: 1, expanded: true)] + nested)
    #expect(buildSessionList(sessions: sessions, selectedSessionID: "8").rows == [.blankDraft, .settledToggle(count: 1, expanded: false)] + nested)
    #expect(buildSessionList(sessions: sessions, filterQuery: "8").rows == [
        .session(id: "8", depth: 8, matches: [NSRange(location: 0, length: 1)]),
    ])
}

@Test func candidacyAndManifest() {
    let host = RawUTF8(nfc)
    var s = Skid_V1_Session.with { $0.hostID = nfc; $0.profileKey = "p"; $0.provider = .codex; $0.phase = .ended }
    var draft = DraftManifest()
    #expect(draft.blockers(in: [:]) == [.missingHost, .missingProfile, .emptyCwd])
    draft.hostID = nfc
    draft.profileKey = "p"
    draft.cwd = "relative"
    var info = Skid_V1_HostInfo()
    #expect(draft.blockers(in: [host: info]) == [.offlineHost, .missingProfile, .invalidCwd])
    s.nativeID = "thread"
    #expect(!isWakeCandidate(s, hosts: [:]))
    info.profiles = [.with { $0.key = "p"; $0.provider = .codex; $0.unavailableReason = "signed out" }]
    info.online = true
    draft.cwd = "~"
    #expect(draft.blockers(in: [host: info]) == [.unavailableProfile])
    #expect(!isWakeCandidate(s, hosts: [host: info]))
    info.profiles[0].unavailableReason = ""
    #expect(isWakeCandidate(s, hosts: [host: info]))
    #expect(!isWakeCandidate(s, hosts: [RawUTF8(nfd): info]))
    for dir in ["~", "~/work", "/", "/repo"] {
        draft.cwd = dir
        #expect(draft.blockers(in: [host: info]).isEmpty)
    }
    for dir in ["~user", " ./repo", "/a\0b"] {
        draft.cwd = dir
        #expect(draft.blockers(in: [host: info]) == [.invalidCwd])
    }
    info.online = false
    #expect(!isWakeCandidate(s, hosts: [host: info]))
    info.online = true
    s.provider = .claude
    #expect(!isWakeCandidate(s, hosts: [host: info]))
    s.provider = .codex
    s.profileKey = "absent"
    #expect(!isWakeCandidate(s, hosts: [host: info]))
    s.profileKey = "p"
    s.nativeID = ""
    #expect(!isWakeCandidate(s, hosts: [host: info]))
}

@Test func draftAndWaitingReturn() throws {
    let a = enterBlankDraft(selectedSessionID: "a", returnOrigin: .session("old"))
    #expect(a == .session("a"))
    #expect(enterBlankDraft(selectedSessionID: nil, returnOrigin: a) == a)
    #expect(jumpToWaiting(selectedSessionID: nil, nextID: "a", returnOrigin: nil) == .draft(originID: nil))
    for target in ["a", "b"] {
        let draft = jumpToWaiting(selectedSessionID: nil, nextID: target, returnOrigin: a)
        #expect(draft == .draft(originID: "a"))
        #expect(jumpToWaiting(selectedSessionID: target, nextID: "c", returnOrigin: draft) == draft)
        let back = try #require(escapeReturn(selectedSessionID: target, returnOrigin: draft, draftIsEmpty: false))
        #expect(back.selectedSessionID == nil && back.returnOrigin == a)
        #expect(escapeReturn(selectedSessionID: nil, returnOrigin: a, draftIsEmpty: false) == nil)
        let last = try #require(escapeReturn(selectedSessionID: nil, returnOrigin: back.returnOrigin, draftIsEmpty: true))
        #expect(last.selectedSessionID == "a" && last.returnOrigin == nil)
    }
    #expect(jumpToWaiting(selectedSessionID: "a", nextID: "b", returnOrigin: nil) == a)
    #expect(jumpToWaiting(selectedSessionID: "b", nextID: "b", returnOrigin: a) == a)
    #expect(jumpToWaiting(selectedSessionID: "b", nextID: "c", returnOrigin: a) == a)
    #expect(jumpToWaiting(selectedSessionID: "c", nextID: "a", returnOrigin: a) == nil)
    #expect(escapeReturn(selectedSessionID: "b", returnOrigin: a, draftIsEmpty: false)?.selectedSessionID == "a")
    #expect(escapeReturn(selectedSessionID: nil, returnOrigin: nil, draftIsEmpty: true) == nil)
    let sessions = ["a": session("a", .idle)]
    #expect(reconcileReturnOrigin(a, selectedSessionID: nil, sessions: sessions) == a)
    #expect(reconcileReturnOrigin(a, selectedSessionID: "b", sessions: [:]) == nil)
    #expect(reconcileReturnOrigin(.draft(originID: "b"), selectedSessionID: "a", sessions: sessions) == .draft(originID: nil))
    #expect(reconcileReturnOrigin(.draft(originID: "a"), selectedSessionID: nil, sessions: sessions) == nil)
    #expect(reconcileReturnOrigin(.draft(originID: "a"), selectedSessionID: "b", sessions: sessions) == .draft(originID: "a"))
}

@Test func preDispatchProofOnly() {
    let common: Set<Skid_V1_RefusalCode> = [.invalidArgument, .notFound, .permissionDenied, .unauthenticated,
                                            .limitExceeded, .sessionClosing, .sessionEnded]
    let uncertain = "no receipt from h. the ask still stands."
    for code in Skid_V1_RefusalCode.allCases + [.UNRECOGNIZED(101)] {
        let error = SkidError.refusal(code, "reason")
        let answer = common.contains(code) || code == .interactionNotPending ? "reason" : uncertain
        #expect(classifyAnswerError(error, hostID: "h") == answer)
    }
    let failures: [Error] = [SkidError.rpc(code: "invalid_argument", message: "bad"),
                              SkidError.rpc(code: "500", message: ""), SkidError.rpc(code: "503", message: ""),
                              SkidError.http(status: 403, message: ""), SkidError.protocolError("eof"), URLError(.timedOut)]
    for error in failures {
        #expect(classifyAnswerError(error, hostID: "h") == uncertain)
    }
}

@Test func stagingPreservesExplicitOverridesAndUsesRawModelBytes() {
    let profile = Skid_V1_ProfileInfo.with { $0.models = [.with { $0.id = "m"; $0.isDefault = true }] }
    let cases: [(String, String, String?, String)] = [
        ("old", "", nil, "high"), ("old", "", "high", "high"), ("old", "old", nil, "high"),
        ("old", "new", nil, ""), ("old", "new", "retired", "retired"), ("old", "", "", ""),
        ("", "m", nil, ""), ("", "", nil, "high"), (nfd, nfc, nil, ""), (nfc, nfc, nil, "high"),
        (nfc, nfd, nfd, nfd),
    ]
    for (current, model, effort, expected) in cases {
        let result = resolveStagedOverride(in: profile, currentModel: current, currentEffort: "high",
                                           stagedModel: model, stagedEffort: effort)
        #expect(RawUTF8(result.effort) == RawUTF8(expected))
        #expect(RawUTF8(result.overrides.model) == RawUTF8(model))
        #expect(result.overrides.effort.map(RawUTF8.init) == effort.map(RawUTF8.init))
        #expect(result.hasModelChange == !model.isEmpty && result.hasEffortChange == (effort != nil))
    }
    let model = Skid_V1_ModelInfo.with { $0.efforts = ["low", nfc]; $0.defaultEffort = nfd }
    #expect(profile.model("m") != nil && !model.supportsEffort(nfd))
    #expect(model.preferredEffort(keeping: nfd) == "low")
    #expect(RawUTF8(model.preferredEffort(keeping: nfc)) == RawUTF8(nfc))
}

@Test func draftParentMustBeOpen() {
    var draft = DraftManifest()
    draft.hostID = "h"; draft.profileKey = "p"; draft.cwd = "/tmp"; draft.parentID = "closed"
    let hosts: [RawUTF8: Skid_V1_HostInfo] = [RawUTF8("h"): .with { $0.hostID = "h"; $0.online = true; $0.profiles = [.with { $0.key = "p" }] }]
    let openSessions: [String: Skid_V1_Session] = ["open": session("open", .idle), "closed": session("closed", .ended)]
    #expect(draft.blockers(in: hosts, sessions: openSessions) == [.closedParent])
    draft.parentID = "open"
    #expect(draft.blockers(in: hosts, sessions: openSessions).isEmpty)
}

@Test func rejectedReadPreservesOtherChipIdentities() {
    var buffer = ComposerBuffer()
    let a = UUID(), b = UUID(), c = UUID()
    for id in [a, b, c] { _ = buffer.enqueueAttachment(id: id, named: "file") }
    let clicked = buffer.attachments[1].id
    _ = buffer.finishAttachment(id: a, upload: nil)
    _ = buffer.finishAttachment(id: b, upload: .init())
    buffer.removeAttachment(id: clicked)
    buffer.removeAttachment(id: clicked)
    #expect(buffer.attachments == [.reading(id: c, filename: "file")])
}

@Test func attachmentFIFOAndReadiness() {
    var buffer = ComposerBuffer()
    #expect(!buffer.isReady)
    buffer.edit(text: "go")
    #expect(buffer.isReady)
    buffer.edit(text: nfc)
    buffer.edit(text: nfd)
    #expect(RawUTF8(buffer.text) == RawUTF8(nfd))
    buffer.edit(text: " ")
    #expect(!buffer.isReady)
    let ids = (0..<9).map { _ in UUID() }
    let admitted = ids.map { buffer.enqueueAttachment(id: $0, named: "file") }
    #expect(admitted == Array(repeating: true, count: 8) + [false])
    let first = Skid_V1_AttachmentUpload.with { $0.filename = "file"; $0.data = Data(count: 12 << 20) }
    buffer.removeAttachment(id: ids[0])
    let stale = buffer.finishAttachment(id: ids[0], upload: first)
    let early = buffer.finishAttachment(id: ids[2], upload: first)
    #expect(!stale && !early)
    let fits = buffer.finishAttachment(id: ids[1], upload: first)
    #expect(fits)
    #expect(!buffer.isReady && AttachmentLimits.remainingBytes(in: buffer.attachments) == 0)
    let overflow = buffer.finishAttachment(id: ids[2], upload: .with { $0.data = Data([1]) })
    #expect(!overflow)
    #expect(buffer.attachments[1] == .reading(id: ids[3], filename: "file"))
    let failed = buffer.finishAttachment(id: ids[3], upload: nil)
    #expect(!failed)
    for id in ids[4...] { buffer.removeAttachment(id: id) }
    #expect(buffer.attachments == [.ready(id: ids[1], upload: first)] && buffer.isReady)
    buffer.removeAttachment(id: ids[1])
    #expect(!buffer.isReady)
}

@Test func recallWalk() throws {
    let prompts: [(seq: Int64, text: String)] = [(3, "first"), (9, "last")]
    #expect(RecallCursor.move(.older, prompts: prompts, text: "draft", cursor: nil) == nil)
    #expect(RecallCursor.move(.newer, prompts: prompts, text: "", cursor: nil) == nil)
    #expect(RecallCursor.move(.older, prompts: [], text: "", cursor: nil) == nil)
    let last = try #require(RecallCursor.move(.older, prompts: prompts, text: "", cursor: nil))
    #expect(last.text == "last")
    let appended = prompts + [(12, "remote")]
    let first = try #require(RecallCursor.move(.older, prompts: appended, text: last.text, cursor: last.cursor))
    #expect(first.text == "first")
    #expect(RecallCursor.move(.newer, prompts: appended, text: last.text, cursor: last.cursor)?.text == "remote")
    #expect(RecallCursor.move(.older, prompts: prompts, text: first.text, cursor: first.cursor) == nil)
    #expect(RecallCursor.move(.newer, prompts: prompts, text: first.text, cursor: first.cursor)?.text == "last")
    let blank = try #require(RecallCursor.move(.newer, prompts: prompts, text: last.text, cursor: last.cursor))
    #expect(blank.text.isEmpty && blank.cursor == nil)
}

@Test func interactionWireIdentity() {
    let a = Skid_V1_Interaction.with { $0.sessionID = "a"; $0.providerRequestID = "req-1"; $0.question = .init() }
    #expect(interactionKey(a) == "interaction:a:req-1")
    var b = a
    b.sessionID = "b"
    #expect(interactionKey(b) == "interaction:b:req-1")
    b = a
    b.providerRequestID = "req-2"
    #expect(interactionKey(a) != interactionKey(b))
    b = a
    b.createdAtUnixMs = 7
    b.question.message = "different payload"
    #expect(interactionKey(a) == interactionKey(b))
}

@Test @MainActor func questionAssemblyAndOpeningIsolation() throws {
    var card = Skid_V1_Interaction()
    card.question.items = [
        .with { $0.id = "single"; $0.allowOther = true; $0.options = [nfc, nfd].map { v in .with { $0.value = v } } },
        .with { $0.id = "multi"; $0.multiSelect = true; $0.allowOther = true
            $0.options = ["a", "b"].map { v in .with { $0.value = v } } },
        .with { $0.id = "secret"; $0.secret = true },
    ]
    let draft = InteractionDraft(interaction: card)
    #expect(draft.questionAnswers == nil && !hasCollidingItemIDs(card.question))
    draft.answers["single"] = .init(selected: [.option(1)], otherText: "stale")
    draft.answers["multi"] = .init(selected: [.option(1), .option(0), .other], otherText: "c")
    draft.answers["secret"] = .init(otherText: " ")
    #expect(draft.questionAnswers == nil)
    draft.answers["secret"] = .init(otherText: " private ")
    let answers = try #require(draft.questionAnswers?.answers)
    #expect(answers["secret"]?.values == [" private "])
    #expect(answers["multi"]?.values == ["a", "b", "c"])
    #expect(answers["single"]?.values.map(RawUTF8.init) == [RawUTF8(nfd)])
    draft.answers["single"] = .init(selected: [.other])
    #expect(draft.questionAnswers == nil)
    draft.answers["single"]?.otherText = "other"
    #expect(draft.questionAnswers?.answers["single"]?.values == ["other"])
    card.question.items = [.with { $0.id = nfc }, .with { $0.id = nfd; $0.secret = true }]
    let collision = InteractionDraft(interaction: card)
    collision.answers[nfc] = .init(otherText: "private")
    #expect(hasCollidingItemIDs(card.question) && collision.questionAnswers == nil)
    card.question.items = []
    #expect(InteractionDraft(interaction: card).questionAnswers?.answers.isEmpty == true)
    card.permission.options = [nfc, nfd].map { id in .with { $0.optionID = id } }
    let opened = InteractionDraft(interaction: card), replacement = InteractionDraft(interaction: card)
    #expect(opened !== replacement && opened.questionAnswers == nil)
    opened.delivery = .sending(optionIndex: 1)
    #expect(opened.delivery.isSending && opened.delivery != .sending(optionIndex: 0))
    #expect(AnswerDelivery.sending(optionIndex: nil).isSending)
    opened.delivery = .failed(classifyAnswerError(SkidError.refusal(.interactionNotPending, "in progress"), hostID: "h"))
    #expect(!opened.delivery.isSending && opened.delivery == .failed("in progress") && replacement.delivery == .idle)
}


private let usageNow: Int64 = 1797496200000 // thu 2026-12-17 08:30 utc
private let usageCalendar: Calendar = {
    var calendar = Calendar(identifier: .gregorian)
    calendar.timeZone = TimeZone(secondsFromGMT: 0)!
    return calendar
}()

@Test func usageFooterFixtures() {
    // Times are minute offsets from usageNow. e15 has no auth state, e21 arrives
    // normalized by codex, and e25 retains the independent five-hour window.
    func check(_ name: String, _ provider: Skid_V1_Provider, _ label: String, _ read: Int64?,
               _ week: Int32?, _ weekReset: Int64?, _ fable: Int32?, _ five: Int32?, _ fiveReset: Int64?,
               _ bar: UsageBarArea, _ mark: UsageFiveMark, _ ledger: String, stale: Bool = false,
               sourceLocation: SourceLocation = #_sourceLocation) {
        func instant(_ minutes: Int64?) -> Int64 { minutes.map { usageNow + $0 * 60_000 } ?? 0 }
        let account = Skid_V1_UsageAccount.with {
            $0.provider = provider
            $0.label = label
            if let read { $0.reading.readAtUnixMs = instant(read) }
            if let week { $0.reading.week = .with { $0.usedMilliPercent = week; $0.resetsAtUnixMs = instant(weekReset) } }
            if let fable { $0.reading.fable.usedMilliPercent = fable }
            if let five { $0.reading.fiveHour = .with { $0.usedMilliPercent = five; $0.resetsAtUnixMs = instant(fiveReset) } }
        }
        let row = UsageFooterRow(account, nowUnixMs: usageNow, calendar: usageCalendar)
        #expect(row.label == label && row.id.provider == provider, "\(name)", sourceLocation: sourceLocation)
        #expect(row.ledger.cells.map(\.text).joined(separator: "|") == ledger, "\(name)", sourceLocation: sourceLocation)
        #expect(row.isStale == stale && row.ledger.readAge.bold == stale, "\(name)", sourceLocation: sourceLocation)
        func rounded(_ v: Double) -> Double { (100 * v).rounded() / 100 }
        let actual: UsageBarArea
        if case .weekly(let solid, let marker, let line) = row.barArea {
            let f: UsageFableLine = if case .ink(let px) = line { .ink(rounded(px)) } else { line }
            actual = .weekly(solidPx: rounded(solid), markerPx: marker.map(rounded), fable: f)
        } else { actual = row.barArea }
        #expect(actual == bar, "\(name)", sourceLocation: sourceLocation)
        let fiveMark: UsageFiveMark = if case .fill(let px) = row.fiveMark { .fill(rounded(px)) } else { row.fiveMark }
        #expect(fiveMark == mark, "\(name)", sourceLocation: sourceLocation)
    }
    check("f1", .claude, "work", -1, 27000, 5790, 31000, nil, nil,
          .weekly(solidPx: 122.64, markerPx: 96.5, fable: .none), .none, "73%|spare 1d 2h|mon 09:00|69%|—||1m")
    check("f2", .claude, "work 2", -1, 64000, 3930, 100000, 38000, 110,
          .weekly(solidPx: 60.48, markerPx: 65.5, fable: .spent), .fill(7.44), "36%|short 5h|sun 02:00|out|62%|10:20|1m")
    check("f3", .codex, "personal", -3, 87000, 2167, nil, nil, nil,
          .weekly(solidPx: 21.84, markerPx: 36.12, fable: .none), .none, "13%|short 14h|fri 20:37|—|—||3m")
    check("f4", .codex, "work", -3, 9000, 6171, nil, nil, nil,
          .weekly(solidPx: 152.88, markerPx: 102.85, fable: .none), .none, "91%|spare 2d 2h|mon 15:21|—|—||3m")
    check("f5", .codex, "work 2", -3, 17000, 6211, nil, nil, nil,
          .weekly(solidPx: 139.44, markerPx: 103.52, fable: .none), .none, "83%|spare 1d 12h|mon 16:01|—|—||3m")
    check("f6", .agy, "agy", -4, 45000, 1688, nil, 12000, 190,
          .weekly(solidPx: 92.4, markerPx: 28.13, fable: .none), .fill(10.56), "55%|spare 2d 16h|fri 12:38|—|88%|11:40|4m")
    check("e01", .codex, "work", -1, 0, 10080, nil, nil, nil,
          .weekly(solidPx: 168, markerPx: 168, fable: .none), .none, "100%|on pace|thu 08:30|—|—||1m")
    check("e02", .codex, "work", -1, 40000, 6048, nil, nil, nil,
          .weekly(solidPx: 100.8, markerPx: 100.8, fable: .none), .none, "60%|on pace|mon 13:18|—|—||1m")
    check("e03", .agy, "agy", -1, 20000, 3600, nil, 10000, 210,
          .weekly(solidPx: 134.4, markerPx: 60, fable: .none), .fill(10.8), "80%|spare 3d 2h|sat 20:30|—|90%|12:00|1m")
    check("e04", .codex, "personal", -1, 78000, 5760, nil, nil, nil,
          .weekly(solidPx: 36.96, markerPx: 96, fable: .none), .none, "22%|short 2d 11h|mon 08:30|—|—||1m")
    check("e05", .codex, "work", -1, 99600, 3000, nil, nil, nil,
          .weekly(solidPx: 2, markerPx: 50, fable: .none), .none, "<1%|short 2d 1h|sat 10:30|—|—||1m")
    check("e06", .codex, "work 2", -1, 100000, 3600, nil, nil, nil,
          .blocked(word: "back sat 20:30"), .none, "0%|out|sat 20:30|—|—||1m")
    check("e07", .codex, "work 2", -1, 100000, 7200, nil, nil, nil,
          .blocked(word: "back tue 08:30"), .none, "0%|out|tue 08:30|—|—||1m")
    check("e08", .claude, "work 2", -1, 55000, 3600, 20000, 100000, 40,
          .blocked(word: "5h back 09:10"), .spent, "45%|spare 16h|sat 20:30|80%|out|09:10|1m")
    check("e09", .claude, "work 2", -1, 100000, 3600, 40000, 100000, 40,
          .blocked(word: "back sat 20:30"), .spent, "0%|out|sat 20:30|60%|out|09:10|1m")
    check("e10", .claude, "work 2", -1, 100000, 60, 40000, 100000, 190,
          .blocked(word: "5h back 11:40"), .spent, "0%|out|thu 09:30|60%|out|11:40|1m")
    check("e11", .claude, "work", -1, 30000, 5760, 72000, nil, nil,
          .weekly(solidPx: 117.6, markerPx: 96, fable: .ink(47.04)), .none, "70%|spare 22h|mon 08:30|28%|—||1m")
    check("e12", .claude, "work", -1, 30000, 5760, 20000, nil, nil,
          .weekly(solidPx: 117.6, markerPx: 96, fable: .none), .none, "70%|spare 22h|mon 08:30|80%|—||1m")
    check("e13", .claude, "work 2", -1, 30000, 5760, 100000, nil, nil,
          .weekly(solidPx: 117.6, markerPx: 96, fable: .spent), .none, "70%|spare 22h|mon 08:30|out|—||1m")
    check("e14", .claude, "work 2", -1, 100000, 3600, 100000, nil, nil,
          .blocked(word: "back sat 20:30"), .none, "0%|out|sat 20:30|out|—||1m")
    check("e15", .agy, "agy", nil, nil, nil, nil, nil, nil,
          .empty, .none, "—|—|—|—|—||—")
    check("e16", .codex, "work", nil, nil, nil, nil, nil, nil,
          .empty, .none, "—|—|—|—|—||—")
    check("e17", .codex, "work", -40, 35000, -30, nil, nil, nil,
          .empty, .none, "—|—|—|—|—||—")
    check("e18", .codex, "work", -40, 35000, 5400, nil, nil, nil,
          .weekly(solidPx: 109.2, markerPx: 90, fable: .none), .none, "65%|spare 19h|mon 02:30|—|—||40m", stale: true)
    check("e19", .codex, "work", -1, 60000, 30, nil, nil, nil,
          .weekly(solidPx: 67.2, markerPx: 0.5, fable: .none), .none, "40%|spare 2d 19h|thu 09:00|—|—||1m")
    check("e20", .agy, "agy", -25, 45000, 1688, nil, 80000, -20,
          .weekly(solidPx: 92.4, markerPx: 28.13, fable: .none), .none, "55%|spare 2d 16h|fri 12:38|—|—||25m", stale: true)
    check("e21", .codex, "personal", -1, 40000, 6048, nil, nil, nil,
          .weekly(solidPx: 100.8, markerPx: 100.8, fable: .none), .none, "60%|on pace|mon 13:18|—|—||1m")
    check("e22", .claude, "work", -1, 27000, 5790, 31000, 0, nil,
          .weekly(solidPx: 122.64, markerPx: 96.5, fable: .none), .fill(12), "73%|spare 1d 2h|mon 09:00|69%|100%||1m")
    check("e23", .codex, "work", -1, 35000, nil, nil, nil, nil,
          .weekly(solidPx: 109.2, markerPx: nil, fable: .none), .none, "65%|—|—|—|—||1m")
    check("e24", .claude, "work 2", -1, 100000, 3600, 40000, 100000, nil,
          .blocked(word: "out"), .spent, "0%|out|sat 20:30|60%|out||1m")
    check("e25", .claude, "work", -1, nil, nil, nil, 30000, 110,
          .empty, .fill(8.4), "—|—|—|—|70%|10:20|1m")
    check("e26", .claude, "work", -1, 30000, 5760, 99500, nil, nil,
          .weekly(solidPx: 117.6, markerPx: 96, fable: .ink(2)), .none, "70%|spare 22h|mon 08:30|1%|—||1m")
    check("e27", .codex, "work 2", -1, 100000, nil, nil, nil, nil,
          .blocked(word: "out"), .none, "0%|out|—|—|—||1m")
}

@Test func usageClockBoundaries() {
    let now = usageNow
    var a = Skid_V1_UsageAccount()
    func row(_ at: Int64 = usageNow) -> UsageFooterRow { UsageFooterRow(a, nowUnixMs: at, calendar: usageCalendar) }
    func tick() -> Int64 { nextUsageTickMs(accounts: [a], nowUnixMs: now) - now }
    a.reading.week.usedMilliPercent = 2_500
    a.reading.week.resetsAtUnixMs = now + 163 * 3_600_000 + 18 * 60_000
    #expect(row().ledger.pace.text == "spare 1h")
    a.reading.week.resetsAtUnixMs += 1
    #expect(row().ledger.pace.text == "on pace")
    a.reading.week.resetsAtUnixMs = now + 604_800_001
    #expect(row().ledger.pace.text == "—")
    #expect(row().barArea == .weekly(solidPx: 163.8, markerPx: 168, fable: .none))
    a.reading.week.usedMilliPercent = 50_000
    a.reading.week.resetsAtUnixMs = now + 108 * 3_600_000
    #expect(row().ledger.pace.text == "short 1d" && row().ledger.pace.bold)
    a.reading.fable.usedMilliPercent = 50_000
    a.reading.fable.resetsAtUnixMs = now + 84 * 3_600_000
    #expect(row().barArea == .weekly(solidPx: 84, markerPx: 108, fable: .none))
    a.reading.fable.resetsAtUnixMs += 1
    #expect(row().barArea == .weekly(solidPx: 84, markerPx: 108, fable: .ink(84)))
    a.reading.fable.resetsAtUnixMs = now + 12
    #expect(tick() == 12)
    #expect(row(now + 12).ledger.fableLeft.text == "—")
    a.reading.week.usedMilliPercent = 100_000
    a.reading.week.resetsAtUnixMs = now + 40 * 60_000 + 1_000
    a.reading.fiveHour = a.reading.week
    #expect(row().barArea == .blocked(word: "back thu 09:11"))
    a.reading.fiveHour.resetsAtUnixMs = now + 190 * 60_000
    a.reading.week.resetsAtUnixMs = now + 60 * 60_000
    let later = row(now + 3_601_000)
    #expect(later.ledger.weekLeft.text == "—" && later.barArea == .blocked(word: "5h back 11:40"))
    a.reading.week.resetsAtUnixMs = 0
    #expect(row().barArea == .blocked(word: "out"))
    a.reading.clearWeek()
    a.reading.clearFable()
    a.reading.fiveHour.resetsAtUnixMs = 0
    #expect(row().barArea == .blocked(word: "5h out"))
    #expect(row().ledger.readAge.text == "—")
    a.reading.fiveHour.usedMilliPercent = 99_999
    #expect(row().fiveMark == .fill(1) && row().ledger.fiveLeft.text == "<1%")
    for age: Int64 in [-1, 0, 59_999] {
        a.reading.readAtUnixMs = now - age
        #expect(row().ledger.readAge.text == "now" && !row().isStale)
    }
    a.reading.readAtUnixMs = now - 899_999
    #expect(tick() == 1 && !row().isStale)
    a.reading.readAtUnixMs -= 1
    #expect(tick() == 60_000 && row().isStale && row().ledger.readAge.tone == .ink)
    #expect(row(now + 86_400_000).ledger.readAge.text == "1d")
    a.reading.fiveHour.resetsAtUnixMs = now + 42
    #expect(tick() == 42 && row(now + 42).ledger.readAge.text == "—")
    a.reading.fiveHour.resetsAtUnixMs = now
    a.reading.readAtUnixMs = now - 899_999
    #expect(tick() == 60_000 && row().ledger.spokenSummary.isEmpty)
}

@Test func usageIdentityAndLayout() {
    func account(_ provider: Skid_V1_Provider, _ key: String, _ label: String) -> Skid_V1_UsageAccount {
        .with { $0.provider = provider; $0.profileKey = key; $0.label = label }
    }
    let accounts = [account(.agy, "a", "a"), account(.codex, nfc, "Work 2"), account(.codex, "b", "work 11"),
                    account(.claude, nfd, "z"), account(.codex, nfd, "work 2")]
    let rows = UsageFooterSnapshot(accounts: accounts, notices: [], nowUnixMs: usageNow).rows
    #expect(rows.map(\.id) == [UsageAccountID(.claude, nfd), .init(.codex, nfd), .init(.codex, nfc), .init(.codex, "b"), .init(.agy, "a")])
    #expect(Set(rows.map(\.id)).count == 5)
    #expect(canonicalLabel(for: nfd, provider: .codex, accounts: accounts, fallback: "other") == "work 2")
    #expect(canonicalLabel(for: nfc, provider: .claude, accounts: accounts, fallback: "other") == "other")
    #expect(usageFooterMetrics(noticeCount: 0, accountCount: 0).totalHeight == 0)
    #expect(usageFooterMetrics(noticeCount: 1, accountCount: 0).totalHeight == 38)
    #expect(usageFooterMetrics(noticeCount: 0, accountCount: 6).totalHeight == 114)
    let seven = usageFooterMetrics(noticeCount: 1, accountCount: 7)
    #expect(seven.viewportHeight == 102 && seven.documentHeight == 119 && seven.regionHeight == 114 && seven.totalHeight == 142)
    #expect(resolveUsageLedger(rowCount: 0, hoveredRow: nil, optionHeld: true) == .none)
    #expect(resolveUsageLedger(rowCount: 2, hoveredRow: nil, optionHeld: true) == .all(hovered: nil))
    #expect(snapLeftEdge(1.25, scale: 2) == 1.5 && snapLeftEdge(1.25, scale: 1) == 1)
    #expect(markerWidth(scale: 1) == 2 && markerWidth(scale: 2) == 1.5)
    #expect(ThemeTokens(.light).tintSolid == SRGBColor(0xeaeaea) && ThemeTokens(.dark).tintSolid == SRGBColor(0x171717))
    #expect(ThemeTokens(.light).tint2Solid == SRGBColor(0xd9d9d9) && ThemeTokens(.dark).tint2Solid == SRGBColor(0x2a2a2a))
}

@Test func hostFooter() {
    let hosts: [RawUTF8: Skid_V1_HostInfo] = [
        RawUTF8(nfc): .with { $0.hostID = nfc }, RawUTF8(nfd): .with { $0.hostID = nfd },
        RawUTF8("a"): .with { $0.hostID = "a"; $0.online = true },
    ]
    #expect(offlineHostIDs(hosts).map(RawUTF8.init) == [RawUTF8(nfd), RawUTF8(nfc)])
}

@Test func scopeTitleUsesNonemptyParts() {
    #expect(scopeTitle("", "", fallback: "s") == "s")
    #expect(scopeTitle("", "small", fallback: "s") == "s · small")
    #expect(scopeTitle("reader", "small", fallback: "s") == "reader · small")
    #expect(scopeTitle("", "small") == "small")
    #expect(scopeTitle("first\nsecond", "") == "first second")
    #expect(scopeTitle("first\r\nsecond", "") == "first second")
    #expect(scopeTitle("a\u{2028}b", "") == "a b")
    #expect(scopeTitle("", "c\r\nd", fallback: "a\n\nb") == "a b · c d")
}

@Test func titleAndPathFormatting() {
    #expect(shouldCommitRename(text: "", original: "  "))
    #expect(shouldCommitRename(text: "", original: "title"))
    #expect(!shouldCommitRename(text: "", original: ""))
    #expect(!shouldCommitRename(text: "same", original: "  same  "))
    #expect(!shouldCommitRename(text: "same\u{202e}", original: "same"))
    #expect(shouldCommitRename(text: "new", original: "old"))
    let path = splitDiffPath(RawUTF8("a/b/c"))
    #expect(path.directory == "a/b/" && path.filename == "c")
    #expect(splitDiffPath(RawUTF8("a")).directory.isEmpty)
    #expect(splitDiffPath(RawUTF8("internal/newdir/")) == ("internal/", "newdir/"))
    #expect(splitDiffPath(RawUTF8("u/")) == ("", "u/"))
    #expect(splitDiffPath(RawUTF8("dir/\u{301}x")) == ("dir/", "\u{301}x"))
}

@Test func connectSplitAndCoalescedFrames() throws {
    let body = Data([0, 0, 0, 0, 0, 0, 0, 0, 0, 3, 1, 2, 3, 2, 0, 0, 0, 2, 123, 125])
    let expected: [ConnectEnvelope] = [.message(Data()), .message(Data([1, 2, 3])), .endStream(Data("{}".utf8))]
    func check(_ chunks: [Data]) throws {
        var framer = ConnectEnvelopeFramer()
        var frames: [ConnectEnvelope] = []
        for chunk in chunks {
            framer.append(chunk)
            while let frame = try framer.nextEnvelope() { frames.append(frame) }
        }
        #expect(frames == expected)
    }
    for split in 0...body.count {
        try check([body[..<split], body[split...]])
    }
    try check(body.map { Data([$0]) })
}

@Test func malformedSuffixNeverSuppressesValidPrefix() throws {
    let cases: [(Data, ConnectEnvelope, String)] = [
        (Data([0, 0, 0, 0, 1, 42, 3]), .message(Data([42])), "unsupported envelope flags 3"),
        (Data([2, 0, 0, 0, 2, 123, 125, 0]), .endStream(Data("{}".utf8)), "trailing bytes after EndStream"),
    ]
    for (body, expected, error) in cases {
        for split in 0...body.count {
            var framer = ConnectEnvelopeFramer()
            framer.append(body[..<split])
            let first = try framer.nextEnvelope()
            framer.append(body[split...])
            let frame = try first ?? framer.nextEnvelope()
            #expect(frame == expected)
            #expect(throws: SkidError.protocolError(error)) { try framer.nextEnvelope() }
        }
    }
}

@Test func connectBoundsAndEndErrors() throws {
    var framer = ConnectEnvelopeFramer()
    framer.append(Data([0, 1, 0, 0, 0]))
    #expect(try framer.nextEnvelope() == nil)
    let limit = Data(count: 16 << 20)
    framer.append(limit)
    #expect(try framer.nextEnvelope() == .message(limit))
    framer.append(Data([0, 1, 0, 0, 1]))
    #expect(throws: SkidError.protocolError("envelope exceeds 16 MiB")) { try framer.nextEnvelope() }
    for flag: UInt8 in [1, 3, 4, 255] {
        var bad = ConnectEnvelopeFramer()
        bad.append(Data([flag, 0, 0, 0, 0]))
        #expect(throws: SkidError.protocolError("unsupported envelope flags \(flag)")) {
            try bad.nextEnvelope()
        }
    }
    try checkEndStream(Data("{}".utf8))
    try checkEndStream(Data(#"{"error":null}"#.utf8))
    #expect(throws: SkidError.protocolError("invalid EndStream JSON")) { try checkEndStream(Data()) }
    #expect(throws: SkidError.protocolError("invalid EndStream error")) { try checkEndStream(Data(#"{"error":{}}"#.utf8)) }
    #expect(throws: SkidError.rpc(code: "aborted", message: "stop")) {
        try checkEndStream(Data(#"{"error":{"code":"aborted","message":"stop"}}"#.utf8))
    }
    let detail = try Skid_V1_RefusalDetail.with { $0.code = .notFound; $0.message = "gone" }.serializedData().base64EncodedString()
    let json = #"{"error":{"code":"not_found","details":[{"type":"skid.v1.RefusalDetail","value":"\#(detail)"}]}}"#
    #expect(throws: SkidError.refusal(.notFound, "gone")) { try checkEndStream(Data(json.utf8)) }
}

private func project(_ feed: TurnFeed, partials: [Skid_V1_MessageRole: String] = [:], pending: Set<RawUTF8> = [],
                     open: Set<Seq> = [], closed: Bool = false, now: Int64 = 7000,
                     wakeable: Bool = false) -> [ProjectedFragment] {
    projectTranscript(feed: feed, partials: partials, pendingIDs: pending, openLedgers: open,
                      includeClosedLedgers: closed, nowMs: now, blockWidth: 324,
                      isWakeable: wakeable)
}

private func r(_ location: Int, _ length: Int = 0) -> NSRange { NSRange(location: location, length: length) }

private func clipboard(_ projected: [ProjectedFragment], _ ranges: [NSRange]? = nil) -> String {
    let text = projected.map(\.text).joined() as NSString
    return serializeClipboard(storageText: text, ranges: ranges ?? [r(0, text.length)], fragments: emittedFragments(projected))
}

@Test func transcriptInlineOffsetsAndListContinuations() throws {
    let md = "one **two**\n\n- **𝄞hi\n  there** and [two](https://hidden)\nnext"
    let feed = fold(events: [start(), say(2, .assistant, md)])
    let fragments = project(feed, partials: [.assistant: "two"])
    #expect(fragments.map(\.text) == ["one two\n", "– 𝄞hi\nthere and two\n", "next\n", "two\n"])
    let list = try #require(fragments.first { $0.id == .text(2, 1) })
    #expect(list.runs.first?.intent == .stronglyEmphasized && list.runs.first?.range == r(2, 10))
    #expect(list.runs.last?.link?.host == "hidden" && list.runs.last?.range == r(17, 3))
    #expect(list.margin == .list(depth: 0, marker: "–"))
    let hits = findTranscriptMatches(in: fragments, query: "TWO")
    #expect(hits.matches.map(\.fragment) == [.text(2, 0), .text(2, 1)])
    #expect(hits.matches.map(\.range) == [r(4, 3), r(17, 3)])
    #expect(findTranscriptMatches(in: fragments, query: "hidden").matches.isEmpty)
    #expect(findTranscriptMatches(in: fragments, query: "").matches.isEmpty)
}

@Test func transcriptNestedInlineIntents() {
    let md = "**bold *both* `code` [link](https://test)**"
    let doc = project(fold(events: [start(), say(2, .assistant, md)]))
    #expect(doc[0].text == "bold both code link\n")
    #expect(doc[0].runs == [
        InlineRun(range: r(0, 5), intent: .stronglyEmphasized, link: nil),
        InlineRun(range: r(5, 4), intent: [.stronglyEmphasized, .emphasized], link: nil),
        InlineRun(range: r(9, 1), intent: .stronglyEmphasized, link: nil),
        InlineRun(range: r(10, 4), intent: [.stronglyEmphasized, .code], link: nil),
        InlineRun(range: r(14, 1), intent: .stronglyEmphasized, link: nil),
        InlineRun(range: r(15, 4), intent: .stronglyEmphasized, link: URL(string: "https://test")),
    ])
}

@Test func transcriptSparseCellProvenance() {
    let md = "**𝄞** | b | c\n--- | ---: | :---:\na&#10;b | *z*\n|\nlast"
    let doc = project(fold(events: [start(), say(2, .assistant, md)]))
    let cells = doc[0].tableCells
    #expect(cells.map(\.row) == [0, 0, 0, 1, 1, 2, 3])
    #expect(cells.map(\.col) == [0, 1, 2, 0, 1, 0, 0])
    #expect(cells.map(\.colSpan) == [1, 1, 1, 1, 1, 3, 1])
    #expect(cells.map(\.alignment) == [.left, .right, .center, .left, .right, .left, .left])
    #expect(cells.map(\.range) == [r(0, 3), r(3, 2), r(5, 2), r(7, 4), r(11, 2), r(13, 1), r(14, 5)])
    #expect(doc[0].runs.map(\.range) == [r(0, 2), r(11, 1)])
    #expect(clipboard(doc) == "𝄞\tb\tc\na\nb\tz\n\nlast")
    #expect(clipboard(doc, [r(7, 6)]) == "a\nb\tz\n")
    #expect(clipboard(doc, [r(9, 3)]) == "b\tz")
}

@Test func transcriptTailOrderingAndCopy() {
    let events = [start(), say(2, .assistant, "A"), say(3, .thought, "T"), say(4, .assistant, "B\n\nb"), say(5, .assistant, "C")]
    let live = fold(events: events)
    let streaming = project(live, partials: [.assistant: "D", .thought: "t"])
    #expect(streaming.map(\.id) == [.text(2, 0), .text(3, 0), .partial(.thought), .text(4, 0), .text(4, 1),
                                   .text(5, 0), .partial(.assistant)])
    #expect(streaming.map(\.isWorking) == [true, true, true, false, false, false, false])
    #expect(streaming.filter(\.isThought).map(\.text) == ["T\n", "t\n"])
    #expect(streaming.allSatisfy { $0.turnID == 1 && $0.text.hasSuffix("\n") })
    let detached = project(fold(events: [say(1, .user, "legacy")]))
    #expect(detached.count == 1 && detached.first?.box == .user && detached.first?.turnID == nil)
    let failed = project(fold(events: events + [end(6, failed: true)]))
    #expect(failed.last?.band == .footer(label: "failed", elapsed: "0:05", hasAnswer: false))
    let settled = project(fold(events: events + [end(6)]))
    #expect(settled.last?.id == .band(.footer, 6))
    #expect(settled.last?.band == .footer(label: "", elapsed: "0:05", hasAnswer: true))
    #expect(clipboard(project(live)) == "A\nT\nB\nb\nC")
    #expect(clipboard(project(live)) == clipboard(settled))
    let stopped = project(fold(events: events + [end(6, stopped: true)]))
    #expect(stopped.last?.band == .footer(label: "stopped", elapsed: "0:05", hasAnswer: false))
    #expect(stopped.dropLast().allSatisfy { $0.isWorking })
    #expect(project(fold(events: [start()])).first?.band == .liveAnchor)
    #expect(project(fold(events: []), partials: [.assistant: "a", .thought: "t"]).map(\.id) == [.partial(.thought), .partial(.assistant)])
}

@Test func transcriptClipboardBandsCodeAndQuote() {
    let events = [start(), say(2, .assistant, "~~~go\n  x\u{FFFC}\n\n~~~"), end(3), event(4, .sessionExited(.init()))]
    let doc = project(fold(events: events), wakeable: true)
    #expect(doc.map(\.id) == [.text(2, 0), .band(.footer, 3), .band(.exit, 4)])
    #expect(doc[0].isCode && doc[0].box == .code(language: "go"))
    #expect(doc.map(\.text) == ["  x\u{FFFC}\n\n", "\u{FFFC}\n", "\u{FFFC}\n"])
    #expect(clipboard(doc) == "  x\u{FFFC}\n")
    #expect(clipboard(doc, [r(6, 2), r(8, 2)]) == "")
    #expect(clipboard(doc, [r(2, 1), r(3, 1), r(5, 1), r(6, 2), r(8, 2)]) == "x\n\u{FFFC}")
    #expect(findTranscriptMatches(in: doc, query: "\u{FFFC}").matches.map(\.range) == [r(3, 1)])
    guard case .exit(let stamp, true) = doc.last?.band else { Issue.record(); return }
    #expect(stamp.hasPrefix("failed "))
    let woke = project(fold(events: events + [start(5, "new"), event(6, .sessionExited(.with { $0.ok = true }))]))
    guard case .exit(let old, false) = woke[2].band, case .exit(let last, false) = woke.last?.band else { Issue.record(); return }
    #expect(old.hasPrefix("failed ") && last.hasPrefix("ended "))
    #expect(formatQuoteInReply("x\n\ny\n", existingDraft: "") == "> x\n> \n> y\n> \n\n")
    #expect(formatQuoteInReply("x", existingDraft: "draft") == "\n> x\n\n")
    #expect(formatQuoteInReply("x", existingDraft: "draft\n") == "> x\n\n")
}

@Test func transcriptAttachmentChipBoundaries() {
    func files(_ names: [String]) -> ProjectedFragment {
        var prompt = say(2, .user, "")
        prompt.message.attachments = names.map { name in .with { $0.filename = name } }
        return project(fold(events: [start(), prompt]))[0]
    }
    let one = files(["a  b"]), two = files(["a", "b"])
    #expect(one.id == .text(2, 1) && one.text == two.text && one != two)
    #expect(one.runs == [InlineRun(range: r(0, 4), intent: [], link: nil)])
    #expect(two.runs.map(\.range) == [r(0, 1), r(3, 1)])
    #expect(files(["𝄞", "b"]).runs.map(\.range) == [r(0, 2), r(4, 1)])
}

@Test func transcriptPromptPlanScopeAndExit() {
    var prompt = say(2, .user, "> old\n\nbody")
    prompt.message.attachments = [.with { $0.filename = "notes" }]
    let plan = event(3, .interactionOpened(.with { $0.providerRequestID = "p"; $0.planExit.planMarkdown = "# title\n- go" }))
    let scope = event(4, .scopeLifecycle(.with { $0.status = .running; $0.label = "worker"; $0.model = "small" }), scope: "s")
    let events = [start(), prompt, plan, scope, event(5, .error(.with { $0.message = "oops" }))]
    let live = fold(events: events)
    let doc = project(live, pending: [RawUTF8("p")])
    #expect(doc.map(\.id) == [.text(2, -1), .text(2, 0), .text(2, 1), .text(3, -1), .text(3, 0), .text(3, 1),
                             .band(.scope, 4), .text(5, 0)])
    #expect(doc.prefix(3).allSatisfy { $0.box == .user })
    #expect(doc.dropFirst(3).allSatisfy { $0.isWorking })
    #expect(doc.prefix(4).map(\.topGap) == [0, 4, 6, 30])
    #expect(doc[3...5].map(\.style) == [.meta, .heading, .body])
    #expect(doc[6].band == .scope(id: "s", title: "worker · small", status: .running))
    #expect(doc[7].margin == .error)
    #expect(clipboard(doc) == "old\nbody\nnotes\nplan\ntitle\n– go\noops")
    let failed = project(fold(events: events + [event(6, .sessionExited(.with { $0.reason = "closed" }))]),
                         wakeable: true)
    #expect(failed[6].band != doc[6].band && failed.last?.text == "closed\n")
    guard case .exit(let stamp, true) = failed.last?.margin else { Issue.record(); return }
    #expect(stamp.hasPrefix("failed "))
    #expect(tailStatus(feed: live, partials: [:], pendingIDs: [RawUTF8("p")], nowMs: 7000) == "plan")
}

@Test func transcriptStylesAndBoxGaps() {
    let md = "# heading\n### lead\nbody\n> quoted\n~~~go\ncode\n~~~\nend"
    let doc = project(fold(events: [start(), say(2, .thought, md)]))
    #expect(doc.map(\.style) == [.heading, .leadIn, .body, .body, .body, .body])
    #expect(doc.allSatisfy { $0.isThought })
    #expect(doc.map(\.topGap) == [0, 8, 0, 22, 46, 22])
}

@Test func transcriptBandEqualityUsesExactBytes() {
    func scope(_ title: String) -> ProjectedFragment {
        let life = event(1, .scopeLifecycle(.with { $0.label = title; $0.status = .running }), scope: "s")
        return project(fold(events: [life]))[0]
    }
    #expect(scope(nfc).band != scope(nfd).band)
    #expect(scope("") == scope("s"))
    #expect(StripReadout.waiting(nfc, "allow?") != .waiting(nfd, "allow?"))
    #expect(StripReadout.running(nfc, "5s") != .running(nfd, "5s"))
    #expect(StripReadout.failed(nfc) != .failed(nfd))
    #expect(StripReadout.summary(count: "1", exceptions: [nfc]) != .summary(count: "1", exceptions: [nfd]))
}

@Test func transcriptLedgerTickAndFind() throws {
    var tool = call(2, "c")
    tool.toolCall.summary = "src/file"
    tool.toolCall.intent = "why"
    let events = [start(), tool, say(3, .thought, "next")]
    let feed = fold(events: events)
    #expect(project(feed).map(\.id) == [.band(.marks, 2), .text(3, 0)])
    let running = project(feed, closed: true), later = project(feed, closed: true, now: 12000)
    let row = try #require(running.first { $0.id == .ledgerRow(2) })
    #expect(row.text == "read\nsrc/file why\n5s\n\n" && row.tempLedgerID == 2)
    #expect(row.excludedSearchRange == row.tableCells[2].range)
    var unicode = tool
    unicode.toolCall.summary = "𝄞/𝄞"
    let unicodeRow = project(fold(events: [start(), unicode]), open: [2])[1]
    guard case .ledger(_, false, 3, 2) = unicodeRow.margin else { Issue.record(); return }
    #expect(row.margin != later[1].margin && running[0].band != later[0].band)
    #expect(clipboard(running) == "read\tsrc/file why\t5s\t\nnext")
    #expect(findTranscriptMatches(in: running, query: "5s").matches.isEmpty)
    let done = fold(events: events + [call(7, "c", .completed)])
    let closed = project(done, closed: true)
    #expect(closed[1].text == "read\nsrc/file why\n5s\n0:06\n" && closed[1].excludedSearchRange == nil)
    let hits = findTranscriptMatches(in: closed, query: "5s")
    #expect(hits.matches == [.init(fragment: .ledgerRow(2), range: r(18, 2), tempLedgerID: 2)])
    #expect(hits.ledgerHits == [2: 1])
    let manual = project(done, open: [2])
    let opened = findTranscriptMatches(in: manual, query: "5s")
    #expect(opened.matches.count == 1 && opened.matches[0].tempLedgerID == nil && opened.ledgerHits.isEmpty)
    let failed = project(fold(events: events + [call(7, "c", .failed)]), open: [2])
    guard case .ledger(let mark, true, 4, 4) = failed[1].margin else { Issue.record(); return }
    #expect(mark.tone == .bad && failed[1].text.contains("failed 5s"))
}

@Test func transcriptDisclosureSurvivesBackfillAndSeparatesOnAcceptance() {
    let history = [start(), call(2, "c"), call(3, "c")]
    for events in [[start(), call(3, "c")], history, history + [ask(4)]] {
        let doc = project(fold(events: events), open: [3])
        guard case .marks(_, _, 0, true, true, let ids) = doc.first?.band else { Issue.record(); return }
        #expect(ids.contains(3) && doc[1].tempLedgerID == nil)
        #expect(doc[1].id == .ledgerRow(events.last!.seq == 4 ? 4 : events[1].seq))
    }
    let prepended = project(fold(events: [start(), ask(2), call(3, "c")]), open: [3])
    #expect(prepended.map(\.id) == [.band(.marks, 2), .ledgerRow(2)])
    #expect(prepended[1].tempLedgerID == nil)
    let separate = fold(events: history + [ask(4), say(5), end(6), resolve(7)])
    let doc = project(separate, open: [3], closed: true)
    guard case .marks(_, _, 0, false, false, let askIDs) = doc[0].band,
          case .marks(_, _, 0, true, true, let toolIDs) = doc[2].band else { Issue.record(); return }
    #expect(askIDs == [4] && toolIDs == [2, 3])
    #expect(doc[1].tempLedgerID == 4 && doc[3].tempLedgerID == nil)
    #expect(project(separate, open: [4]).filter { !$0.tableCells.isEmpty }.map(\.id) == [.ledgerRow(4)])
}

@Test func transcriptFindOpensOnlyTheActiveLedger() {
    let feed = fold(events: [start(), call(2), call(3), say(4), call(5), say(6), call(7)])
    let all = project(feed, open: [7], closed: true)
    let hits = findTranscriptMatches(in: all, query: "read")
    #expect(hits.ledgerHits == [2: 2, 5: 1])
    #expect(hits.matches.map(\.tempLedgerID) == [2, 2, 5, nil])
    let shown = hits.displayed(in: all, activeTempLedger: 5)
    #expect(shown.filter { !$0.tableCells.isEmpty }.map(\.id) == [.ledgerRow(5), .ledgerRow(7)])
    guard case .marks(_, _, 2, false, false, _) = shown.first?.band,
          case .marks(_, _, 0, false, true, _) = shown[2].band,
          case .marks(_, _, 0, true, true, _) = shown[5].band else { Issue.record(); return }
    #expect(hits.displayed(in: all, activeTempLedger: nil).filter { !$0.tableCells.isEmpty }.map(\.id) == [.ledgerRow(7)])
    #expect(all.first?.band != shown.first?.band)
    #expect(shown[2].id == .band(.marks, 5) && shown[2].id == all[4].id)
    #expect(shown[2].band != all[4].band)
    #expect(shown[5].band == all[7].band)
}

@Test func transcriptEmptyPartialsAndEarlyGap() {
    let empty: [Skid_V1_MessageRole: String] = [.thought: "", .assistant: ""]
    let events = [start(), end(2)]
    let done = fold(events: events)
    let live = fold(events: events + [start(3, "next")])
    #expect(project(done, partials: empty) == project(done))
    #expect(project(live, partials: empty).last?.band == .liveAnchor)
    #expect(tailStatus(feed: done, partials: empty, pendingIDs: [], nowMs: 7000) == nil)
    let early: [Skid_V1_MessageRole: String] = [.thought: "", .assistant: "hi"]
    #expect(project(done, partials: early).map(\.topGap) == [0, 28])
    #expect(project(live, partials: early).map(\.topGap) == [0, 28])
    let beat = fold(events: [start(), call(2, "c"), call(3, "c", .completed)])
    guard case .marks(let strip, _, _, _, _, _) = project(beat, partials: empty).first?.band else { Issue.record(); return }
    #expect(strip.penOrigin != nil)
    #expect(project(beat, partials: empty) == project(beat))
}

@Test func transcriptPlanPillPrecedesPendingSnapshot() {
    for id in ["p", ""] {
        let plan = event(2, .interactionOpened(.with { $0.providerRequestID = id; $0.planExit.planMarkdown = "draft" }))
        let feed = fold(events: [start(), plan])
        #expect(tailStatus(feed: feed, partials: [:], pendingIDs: [], nowMs: 7000) == "plan")
        #expect(project(feed).last?.band == .liveAnchor)
        #expect((project(feed, pending: [RawUTF8(id)]).last?.band == .liveAnchor) == id.isEmpty)
    }
}

@Test func transcriptPillSkipsBlankNarration() {
    func pill(_ texts: [String]) -> String? {
        let events = texts.enumerated().map { i, text in say(Seq(i + 2), .assistant, text) }
        return tailStatus(feed: fold(events: [start()] + events), partials: [:], pendingIDs: [], nowMs: 7000)
    }
    #expect(pill(["\n"]) == "working")
    #expect(pill(["first", "\n\t \n"]) == "first")
    #expect(pill(["first", "   \n  actual \t\nlast"]) == "actual")
}

@Test func transcriptPillPriority() {
    var tool = call(3, "c")
    let unnamed = fold(events: [start(), tool])
    #expect(tailStatus(feed: unnamed, partials: [:], pendingIDs: [], nowMs: 6000) == "read · 3s")
    tool.toolCall.summary = "file"
    let events = [start(), say(2, .assistant, "first\nsecond"), tool]
    let feed = fold(events: events)
    #expect(tailStatus(feed: feed, partials: [:], pendingIDs: [], nowMs: 5999) == "first")
    #expect(tailStatus(feed: feed, partials: [:], pendingIDs: [], nowMs: 6000) == "file · 3s")
    let pending = fold(events: events + [ask(4, "another")])
    #expect(tailStatus(feed: pending, partials: [:], pendingIDs: [RawUTF8("q")], nowMs: 7000) == "allow?")
    let done = fold(events: events + [end(7)])
    #expect(tailStatus(feed: done, partials: [.assistant: "a"], pendingIDs: [], nowMs: 7000) == "working")
    #expect(tailStatus(feed: done, partials: [:], pendingIDs: [], nowMs: 7000) == nil)
}

@Test func transcriptSearchLatency() {
    let text = String(repeating: "Hit ", count: 65_536)
    let doc = project(fold(events: [start(), say(2, .assistant, "~~~\n\(text)\n~~~")]))
    let began = ContinuousClock.now
    let result = findTranscriptMatches(in: doc, query: "hit")
    #expect(began.duration(to: .now) < .milliseconds(400))
    #expect(result.matches.count == 65_536 && result.matches.last?.range == r(262_140, 3))
}

@Test func transcriptDisjointDiff() {
    let a = FragmentID.text(1, 0), b = FragmentID.text(2, 0), z = FragmentID.text(3, 0)
    let h = diffFragmentHunks(old: [a], new: [z, a, b])
    #expect(h == [.init(oldIndices: 0..<0, newIndices: 0..<1), .init(oldIndices: 1..<1, newIndices: 2..<3)])
    #expect(diffFragmentHunks(old: [z, a, b], new: [a]) == [
        .init(oldIndices: 0..<1, newIndices: 0..<0), .init(oldIndices: 2..<3, newIndices: 1..<1)])
    #expect(diffFragmentHunks(old: [a, b], new: [z, b]) == [.init(oldIndices: 0..<1, newIndices: 0..<1)])
    #expect(diffFragmentHunks(old: [a], new: [a]).isEmpty)
    #expect(diffFragmentHunks(old: [a, b, a, z], new: [a, b, z]) == [.init(oldIndices: 2..<3, newIndices: 2..<2)])
    #expect(diffFragmentHunks(old: [], new: []).isEmpty)
    #expect(diffFragmentHunks(old: [], new: [a, b]) == [.init(oldIndices: 0..<0, newIndices: 0..<2)])
    #expect(diffFragmentHunks(old: [a, b], new: []) == [.init(oldIndices: 0..<2, newIndices: 0..<0)])
    #expect(diffFragmentHunks(old: [z, a, b], new: [a, b, z]) == [
        .init(oldIndices: 0..<1, newIndices: 0..<0), .init(oldIndices: 3..<3, newIndices: 2..<3)])
    let x = FragmentID.ledgerRow(4), y = FragmentID.ledgerRow(5)
    #expect(diffFragmentHunks(old: [a, x, b, y], new: [z, a, b, .text(6, 0)]) == [
        .init(oldIndices: 0..<0, newIndices: 0..<1), .init(oldIndices: 1..<2, newIndices: 2..<2),
        .init(oldIndices: 3..<4, newIndices: 3..<4)])
}

private func remap(_ selection: NSRange, from old: [ProjectedFragment], to new: [ProjectedFragment]) -> [NSRange] {
    let before = emittedFragments(old), after = emittedFragments(new)
    let edits = transcriptEdits(old: before, new: after)
    return remapSelection(oldRanges: [selection], oldFragments: before.map { ($0.fragment.id, $0.range) },
                          newFragments: after.map { ($0.fragment.id, $0.range) }, hunks: edits.hunks,
                          newLength: NSMaxRange(after.last!.range))
}

@Test func transcriptMovedPromptSelection() {
    let events = [say(2, .user, "> Q\n\nR"), say(3, .assistant, "A\n\nB\n\nC")]
    let new = project(fold(events: [start()] + events)).filter { $0.band != .liveAnchor }
    let old = [new[2], new[3], new[4], new[0], new[1]]
    #expect(old.map(\.text).joined() == "A\nB\nC\nQ\nR\n")
    #expect(new.map(\.text).joined() == "Q\nR\nA\nB\nC\n")
    #expect(remap(r(6, 3), from: old, to: new) == [r(0, 3)])
    let all = remap(r(0, 10), from: old, to: new)
    #expect(all == [r(0, 10)])
    #expect(clipboard(new, all) == "Q\nR\nA\nB\nC")
}

@Test func transcriptUnselectedAnswerMovesBetweenPrompts() {
    let events = [say(2, .user, "> Q\n\nR"), say(3, .assistant, "A"), say(5, .user, "S")]
    let new = project(fold(events: [start()] + events)).filter { $0.band != .liveAnchor }
    let old = [new[2], new[0], new[1], new[3]]
    #expect(old.map(\.text) == ["A\n", "Q\n", "R\n", "S\n"])
    #expect(new.map(\.text) == ["Q\n", "R\n", "A\n", "S\n"])
    let selection = remap(r(2, 5), from: old, to: new)
    #expect(selection == [r(0, 4), r(6, 1)])
    #expect(clipboard(new, selection) == "Q\nR\nS")
}

@Test func transcriptDeletedStartAndMovedEndInSameHunk() {
    let old: [EmittedRange] = [(.text(1, 0), r(0, 2)), (.text(2, 0), r(2, 2)), (.text(3, 0), r(4, 2))]
    let new: [EmittedRange] = [(.text(4, 0), r(0, 6)), (.text(3, 0), r(6, 2)), (.text(2, 0), r(8, 2))]
    let edits = [ReplacedHunk(oldStart: 0, oldText: "x\nM\n", newStart: 0, newText: "foo\nM\n"),
                 ReplacedHunk(oldStart: 6, oldText: "", newStart: 8, newText: "M\n")]
    #expect(remapSelection(oldRanges: [r(1, 2)], oldFragments: old, newFragments: new,
                           hunks: edits, newLength: 10) == [r(8, 1)])
}

@Test func transcriptMovedPromptOverlapsLedgerClock() {
    var read = call(716, "c")
    read.toolCall.summary = "foo"
    let feed = fold(events: [start(), read, call(721, "c", .completed), say(722, .assistant, "A\n\nB")])
    let old = project(feed, open: [716]) + project(fold(events: [say(723, .user, "12:00")]))
    #expect(old.map(\.text) == ["\u{FFFC}\n", "read\nfoo\n5s\n12:00\n", "A\n", "B\n", "12:00\n"])
    let new = [old[0], old[4], old[2], old[3]]
    #expect(remap(r(14, 15), from: old, to: new) == [r(2, 10)])
}

@Test func transcriptSwappedMovesInSameHunk() {
    let old = project(fold(events: [start(), say(2, .assistant, "A\n\nB\n\nQ\n\nR")]))
    let new = [old[3], old[2], old[0], old[1]]
    let swapped = remap(r(4, 4), from: old, to: new)
    #expect(swapped == [r(0, 4)])
    #expect(clipboard(new, swapped) == "R\nQ")
}

@Test func transcriptSelectAllAcrossBandsAndMovedPrompt() {
    let scope = event(4, .scopeLifecycle(.with { $0.status = .running }), scope: "s")
    let events = [say(2, .user, "Q"), call(3), scope]
    let new = project(fold(events: [start()] + events)).filter { $0.band != .liveAnchor }
    let old = [new[1], new[2], new[0]]
    #expect(old.map(\.id) == [.band(.marks, 3), .band(.scope, 4), .text(2, 0)])
    #expect(new.map(\.id) == [.text(2, 0), .band(.marks, 3), .band(.scope, 4)])
    #expect(clipboard(old, [r(0, 6)]) == "Q")
    let all = remap(r(0, 6), from: old, to: new)
    #expect(all == [r(0, 6)])
    #expect(clipboard(new, all) == "Q")
}

@Test(arguments: [true, false]) func transcriptMovedPromptToSurvivingPrompt(bands: Bool) {
    let scope = event(4, .scopeLifecycle(.with { $0.status = .running }), scope: "s")
    let middle = bands ? [call(3), scope] : [say(3, .assistant, "A\n\nB")]
    let events = [say(2, .user, "Q")] + middle + [say(5, .user, "S")]
    let new = project(fold(events: [start()] + events)).filter { $0.band != .liveAnchor }
    let ids: [FragmentID] = bands ? [.band(.marks, 3), .band(.scope, 4)] : [.text(3, 0), .text(3, 1)]
    let old = [new[1], new[2], new[0], new[3]]
    #expect(old.map(\.id) == ids + [.text(2, 0), .text(5, 0)])
    #expect(new.map(\.id) == [.text(2, 0)] + ids + [.text(5, 0)])
    let selection = remap(r(4, 3), from: old, to: new)
    #expect(selection == [r(0, 2), r(6, 1)])
    #expect(clipboard(new, selection) == "Q\nS")
}

@Test(arguments: ["T", "T𝄞T"]) func transcriptMovedThoughtSelection(_ thought: String) {
    let events = [start(), say(2, .assistant, "A"), say(3, .assistant, "B")]
    let old = project(fold(events: events), partials: [.thought: "T"])
    let new = project(fold(events: events + [call(4)]), partials: [.thought: thought])
    #expect(old.map(\.id) == [.partial(.thought), .text(2, 0), .text(3, 0)])
    #expect(new.map(\.id) == [.text(2, 0), .text(3, 0), .band(.marks, 4), .partial(.thought)])
    #expect(remap(r(0, 1), from: old, to: new) == [r(6, 1)])
    #expect(remap(r(1, 1), from: old, to: new) == [r(6 + thought.utf16.count, 1)])
    #expect(remap(r(1), from: old, to: new) == [r(6 + thought.utf16.count)])
    let inverted = remap(r(0, 3), from: old, to: new)
    #expect(inverted == [r(0, 1), r(6, thought.utf16.count + 1)])
    #expect(clipboard(new, inverted) == "A\n\(thought)")
}

@Test func transcriptLedgerTickToMovedThought() {
    let events = [start(), call(2), say(3, .assistant, "A"), say(4, .assistant, "B")]
    let old = project(fold(events: events), partials: [.thought: "T"], open: [2], now: 7499)
    let new = project(fold(events: events + [call(5)]), partials: [.thought: "T"], open: [2], now: 7500)
    let marks = "\u{FFFC}\n"
    #expect(old.map(\.text) == [marks, "read\n\n5s\n\n", "T\n", "A\n", "B\n"])
    #expect(new.map(\.text) == [marks, "read\n\n6s\n\n", "A\n", "B\n", marks, "T\n"])
    let selection = remap(r(8, 5), from: old, to: new)
    #expect(selection == [r(9, 3), r(18, 1)])
    #expect(clipboard(new, selection) == "s\t\nT")

    let before = project(fold(events: events), partials: [.thought: "xyz"], open: [2], now: 7499)
    let after = project(fold(events: events + [call(5)]), partials: [.thought: "a𝄞xb"], open: [2], now: 7500)
    #expect(remap(r(8, 5), from: before, to: after) == [r(9, 3)])
    let a = before[3], b = before[4]
    #expect(remap(r(0, 5), from: [a, b, before[2]], to: [after[5], a, b]) == [r(6, 4)])
}

@Test func transcriptMovedEditedThoughtEndpoints() {
    let events = [start(), say(2, .assistant, "A"), say(3, .assistant, "B")]
    let old = project(fold(events: events), partials: [.thought: "Txyz"])
    let new = project(fold(events: events + [call(4)]), partials: [.thought: "Ta𝄞yb"])
    #expect(remap(r(4), from: old, to: new) == [r(12)])
    #expect(remap(r(2, 1), from: old, to: new) == [r(10, 1)])
    #expect(remap(r(0, 2), from: old, to: new) == [r(6, 1)])
    #expect(remap(r(2, 3), from: old, to: new) == [r(12, 1)])
}

@Test func transcriptScalarSafeTrim() {
    let high = trimUTF16Diff(old: "a\u{1D400}z", new: "a\u{1D401}z")
    #expect(high.old == r(1, 2) && high.new == r(1, 2))
    let low = trimUTF16Diff(old: "a\u{1D400}z", new: "a\u{1D800}z")
    #expect(low.old == r(1, 2) && low.new == r(1, 2))
    let accent = trimUTF16Diff(old: "e\u{301}\n", new: "é\n")
    #expect(accent.old == r(0, 2) && accent.new == r(0, 1))
    let grew = trimUTF16Diff(old: "hi\n", new: "hi𝄞\n")
    #expect(grew.old == r(2) && grew.new == r(2, 2))
    #expect(trimUTF16Diff(old: "", new: "x").new == r(0, 1))
    #expect(trimUTF16Diff(old: "a", new: "a").old == r(1))
}

@Test func transcriptSelectionLiteralUniqueness() {
    func replace(_ before: String, _ after: String, _ selection: NSRange) -> [NSRange] {
        remapSelection(oldRanges: [selection], oldFragments: [(.partial(.assistant), r(0, before.utf16.count))],
                       newFragments: [(.text(1, 0), r(0, after.utf16.count))],
                       hunks: [.init(oldStart: 0, oldText: before, newStart: 0, newText: after)], newLength: after.utf16.count)
    }
    #expect(replace("aa", "aaa", r(0, 2)) == [r(0)])
    #expect(replace("aaaa", "aaa", r(2, 2)) == [r(3)])
    #expect(replace("a𝄞b", "𝄞!", r(1, 2)) == [r(0, 2)])
    #expect(replace("one", "someone", r(0, 3)) == [r(4, 3)])
    #expect(replace("e\u{301}", "é", r(0, 2)) == [r(0)])
    #expect(replace("abc", "xyz", r(2)) == [r(3)])
    #expect(replace("abc", "xyz", r(3)) == [r(3)])
}

@Test func transcriptSelectionCrossing() {
    let left = FragmentID.partial(.thought), middle = FragmentID.text(2, 0), right = FragmentID.partial(.assistant)
    func crossing(_ head: String, _ tail: String, _ selected: NSRange) -> [NSRange] {
        let old: [EmittedRange] = [(left, r(0, 3)), (middle, r(3, 2)), (right, r(5, 3))]
        let new: [EmittedRange] = [(.text(1, 0), r(0, head.utf16.count)), (middle, r(head.utf16.count, 2)),
                                   (.text(3, 0), r(head.utf16.count + 2, tail.utf16.count))]
        let edits = [ReplacedHunk(oldStart: 0, oldText: "xe\u{301}", newStart: 0, newText: head),
                     ReplacedHunk(oldStart: 5, oldText: "e\u{301}x", newStart: head.utf16.count + 2, newText: tail)]
        return remapSelection(oldRanges: [selected], oldFragments: old, newFragments: new, hunks: edits,
                              newLength: head.utf16.count + 2 + tail.utf16.count)
    }
    #expect(crossing("YYe\u{301}", "e\u{301}Z", r(1, 6)) == [r(2, 6)])
    #expect(crossing("Xé", "éX", r(1, 6)) == [r(2, 2)])
    #expect(crossing("Xé", "éX", r(3, 4)) == [r(2, 2)])
    #expect(crossing("XXe\u{301}", "éX", r(1, 4)) == [r(2, 4)])
    #expect(crossing("Xé", "e\u{301}", r(1, 6)) == [r(2, 4)])
}

@Test func transcriptSelectionBoundariesAndSurvivingSuffix() {
    let a = FragmentID.text(1, 0), b = FragmentID.partial(.assistant)
    let old: [EmittedRange] = [(a, r(0, 3)), (b, r(3, 5))]
    let new: [EmittedRange] = [(.text(0, 0), r(0, 2)), (a, r(2, 3)), (.ledgerRow(7), r(5, 3)), (b, r(8, 7))]
    let hunks = [ReplacedHunk(oldStart: 0, oldText: "", newStart: 0, newText: "z\n"),
                 ReplacedHunk(oldStart: 3, oldText: "", newStart: 5, newText: "YY\n"),
                 ReplacedHunk(oldStart: 5, oldText: "x", newStart: 10, newText: "abc")]
    func mapped(_ range: NSRange) -> [NSRange] {
        remapSelection(oldRanges: [range], oldFragments: old, newFragments: new, hunks: hunks, newLength: 15)
    }
    #expect(mapped(r(0, 3)) == [r(2, 3)]) // End belongs to A, even though B starts at 3.
    #expect(mapped(r(3, 2)) == [r(8, 2)])
    #expect(mapped(r(6, 2)) == [r(13, 2)])
    #expect(mapped(r(8)) == [r(15)])
    #expect(mapped(r(1, 6)) == [r(3, 11)])
    let closed = remapSelection(oldRanges: [r(5, 3)], oldFragments: new,
                                newFragments: [new[0], new[1], (b, r(5, 7))],
                                hunks: [.init(oldStart: 5, oldText: "YY\n", newStart: 5, newText: "")], newLength: 12)
    #expect(closed == [r(5)])
}

@Test func transcriptSelectionNormalization() {
    let doc: [EmittedRange] = [(.text(1, 0), r(0, 12))]
    func normalize(_ ranges: [NSRange]) -> [NSRange] {
        remapSelection(oldRanges: ranges, oldFragments: doc, newFragments: doc, hunks: [], newLength: 12)
    }
    #expect(remapSelection(oldRanges: [], oldFragments: [], newFragments: doc, hunks: [], newLength: 12) == [r(0)])
    #expect(remapSelection(oldRanges: [r(2, 3)], oldFragments: doc, newFragments: [], hunks: [], newLength: 0) == [r(0)])
    #expect(normalize([]) == [r(0)])
    #expect(normalize([r(8), r(1)]) == [r(1)])
    #expect(normalize([r(9, 2), r(0), r(3, 3), r(2, 2), r(1, 1), r(12)]) == [r(1, 5), r(9, 2)])
    #expect(normalize([r(12)]) == [r(12)])
}

@Test func fragmentDurableSeqAndResolveFragmentIndex() throws {
    #expect(FragmentID.text(5, 0).durableSeq == 5)
    #expect(FragmentID.ledgerRow(6).durableSeq == 6)
    #expect(FragmentID.band(.footer, 7).durableSeq == 7)
    #expect(FragmentID.band(.exit, 8).durableSeq == 8)
    #expect(FragmentID.band(.scope, 9).durableSeq == 9)
    #expect(FragmentID.band(.marks, 10).durableSeq == 10)
    #expect(FragmentID.band(.liveAnchor, 11).durableSeq == nil)
    #expect(FragmentID.partial(.assistant).durableSeq == nil)

    // .done turn: preferAttention lands on first answer; preferAttention=false lands on footer.
    let doneEvents = [start(1), say(2, .thought, "work"), call(3, "c"), call(4, "c", .completed),
                      say(5, .assistant, "first answer\n\nsecond para"), end(6)]
    let doneFeed = fold(events: doneEvents)
    let doneFrags = emittedFragments(project(doneFeed))
    let attIdx = try #require(resolveFragmentIndex(forEventSeq: 6, preferAttention: true, feed: doneFeed, fragments: doneFrags))
    #expect(doneFrags[attIdx].fragment.id == .text(5, 0))
    let footerIdx = try #require(resolveFragmentIndex(forEventSeq: 6, preferAttention: false, feed: doneFeed, fragments: doneFrags))
    #expect(doneFrags[footerIdx].fragment.id == .band(.footer, 6))
    // Marks disclosure lookup resolves tool completion seq 4 to .band(.marks, 3).
    let marksIdx = try #require(resolveFragmentIndex(forEventSeq: 4, preferAttention: false, feed: doneFeed, fragments: doneFrags))
    #expect(doneFrags[marksIdx].fragment.id == .band(.marks, 3))

    // Stopped / unanswered turn falls through to footer; .cut(prevSeq) never steals error at prevSeq.
    let stoppedFeed = fold(events: [start(1), say(2, .assistant, "wip"), end(3, stopped: true)])
    let stoppedFrags = emittedFragments(project(stoppedFeed))
    let stopIdx = try #require(resolveFragmentIndex(forEventSeq: 3, preferAttention: true, feed: stoppedFeed, fragments: stoppedFrags))
    #expect(stoppedFrags[stopIdx].fragment.id == .band(.footer, 3))

    let cutFeed = fold(events: [start(1), event(2, .error(.with { $0.message = "boom" })), event(3, .sessionExited(.init()))])
    let cutFrags = emittedFragments(project(cutFeed))
    let errIdx = try #require(resolveFragmentIndex(forEventSeq: 2, preferAttention: true, feed: cutFeed, fragments: cutFrags))
    #expect(cutFrags[errIdx].fragment.id == .text(2, 0)) // Non-footer error beats .cut(2) footer!
    let exitIdx = try #require(resolveFragmentIndex(forEventSeq: 3, preferAttention: true, feed: cutFeed, fragments: cutFrags))
    #expect(cutFrags[exitIdx].fragment.id == .band(.exit, 3))
    // Fallback: seq between durable fragments picks next durable >= seq, past end picks last durable.
    let fbNext = try #require(resolveFragmentIndex(forEventSeq: 1, preferAttention: false, feed: cutFeed, fragments: cutFrags))
    #expect(cutFrags[fbNext].fragment.id == .text(2, 0))
    let fbLast = try #require(resolveFragmentIndex(forEventSeq: 99, preferAttention: false, feed: cutFeed, fragments: cutFrags))
    #expect(cutFrags[fbLast].fragment.id == .band(.exit, 3))
}

@Test func resolveTailFragmentMarkdownMappingAndOutcomes() throws {
    // Surviving partial keeps exact offset; cleared skips fresh partial and lands on next durable > after.
    let partialOnly = fold(events: [start(1)])
    let partialFrags = emittedFragments(project(partialOnly, partials: [.assistant: "hello world"]))
    let surv = try #require(resolveTailFragment(role: .assistant, charOffset: 6, displayedPartialRaw: "hello world",
                                                afterEventSeq: 1, outcome: .surviving, feed: partialOnly, fragments: partialFrags))
    #expect(partialFrags[surv.index].fragment.id == .partial(.assistant) && surv.charOffset == 6)

    let clearedFeed = fold(events: [start(1), end(2), start(3, "t2")])
    let clearedFrags = emittedFragments(project(clearedFeed, partials: [.assistant: "fresh turn 2"]))
    let clearedNext = try #require(resolveTailFragment(role: .assistant, charOffset: 4, displayedPartialRaw: "old",
                                                       afterEventSeq: 1, outcome: .cleared, feed: clearedFeed, fragments: clearedFrags))
    #expect(clearedFrags[clearedNext.index].fragment.id == .band(.footer, 2) && clearedNext.charOffset == 0)
    #expect(resolveTailFragment(role: .assistant, charOffset: 4, displayedPartialRaw: "old",
                                afterEventSeq: 3, outcome: .cleared, feed: clearedFeed, fragments: clearedFrags) == nil)

    // Replaced: heading with trailing hashes + paragraph with long link URL + code + ragged sparse table.
    let md = """
    # title ##### target

    before [docs](https://example.com/very/long/url/that/should/not/shift/offsets) anchor

    ```swift
      let x = 1
      let y = 2
    ```

    | a | b | c |
    | --- | --- | --- |
    | r1c0 | r1c1 |
    | |
    | last |
    """
    let feed = fold(events: [start(1), say(2, .assistant, md), end(3)])
    let frags = emittedFragments(project(feed))

    // Heading trailing hashes: target word is preserved without prefix-parse shift.
    let targetRaw = (md as NSString).range(of: "target").location
    let hRes = try #require(resolveTailFragment(role: .assistant, charOffset: targetRaw, displayedPartialRaw: md,
                                                afterEventSeq: 1, outcome: .replaced(2), feed: feed, fragments: frags))
    #expect(frags[hRes.index].fragment.id == .text(2, 0))
    #expect((frags[hRes.index].fragment.text as NSString).substring(from: hRes.charOffset).hasPrefix("target"))

    // Word-anchored CollectionDifference: "anchor" after long link maps bit-for-bit identically.
    let anchorRaw = (md as NSString).range(of: "anchor").location
    let pRes = try #require(resolveTailFragment(role: .assistant, charOffset: anchorRaw, displayedPartialRaw: md,
                                                afterEventSeq: 1, outcome: .replaced(2), feed: feed, fragments: frags))
    #expect(frags[pRes.index].fragment.id == .text(2, 1))
    #expect((frags[pRes.index].fragment.text as NSString).substring(from: pRes.charOffset).hasPrefix("anchor"))

    // Code block exact offset on line 2.
    let codeRaw = (md as NSString).range(of: "let y").location
    let cRes = try #require(resolveTailFragment(role: .assistant, charOffset: codeRaw, displayedPartialRaw: md,
                                                afterEventSeq: 1, outcome: .replaced(2), feed: feed, fragments: frags))
    #expect(frags[cRes.index].fragment.id == .text(2, 2))
    #expect((frags[cRes.index].fragment.text as NSString).substring(from: cRes.charOffset).hasPrefix("let y"))

    // Ragged table sparse cell lookup ("r1c1" and "last").
    let cellRaw = (md as NSString).range(of: "r1c1").location
    let tRes = try #require(resolveTailFragment(role: .assistant, charOffset: cellRaw, displayedPartialRaw: md,
                                                afterEventSeq: 1, outcome: .replaced(2), feed: feed, fragments: frags))
    #expect(frags[tRes.index].fragment.id == .text(2, 3))
    #expect((frags[tRes.index].fragment.text as NSString).substring(from: tRes.charOffset).hasPrefix("r1c1"))

    let lastRaw = (md as NSString).range(of: "last").location
    let tLast = try #require(resolveTailFragment(role: .assistant, charOffset: lastRaw, displayedPartialRaw: md,
                                                 afterEventSeq: 1, outcome: .replaced(2), feed: feed, fragments: frags))
    #expect(frags[tLast.index].fragment.id == .text(2, 3))
    #expect((frags[tLast.index].fragment.text as NSString).substring(from: tLast.charOffset).hasPrefix("last"))
}

@Test func partialProvenanceInTranscriptEditsAndSelectionRemap() {
    // 1. Replaced partial with identical fresh turn-2 partial maps selection onto durable text, not turn-2 partial.
    let oldFeed = fold(events: [start(1)])
    let oldDoc = emittedFragments(project(oldFeed, partials: [.assistant: "same words"]))
    let newFeed = fold(events: [start(1), say(2, .assistant, "same words"), end(3), start(4, "t2")])
    let newDoc = emittedFragments(project(newFeed, partials: [.assistant: "same words"]))
    let replacedOutcomes: [Skid_V1_MessageRole: PartialOutcome] = [.assistant: .replaced(2)]
    let (pairs, hunks) = transcriptEdits(old: oldDoc, new: newDoc, partialOutcomes: replacedOutcomes)
    #expect(pairs[newDoc.count - 1] == nil) // Old partial MUST NOT pair with fresh turn-2 partial!
    let oldSel = NSRange(location: 5, length: 5) // "words"
    let remapped = remapSelection(oldRanges: [oldSel],
                                  oldFragments: oldDoc.map { ($0.fragment.id, $0.range) },
                                  newFragments: newDoc.map { ($0.fragment.id, $0.range) },
                                  hunks: hunks, newLength: newDoc.last.map { NSMaxRange($0.range) } ?? 0,
                                  partialOutcomes: replacedOutcomes)
    let durableSpan = newDoc.first { $0.fragment.id == .text(2, 0) }!.range
    #expect(remapped == [NSRange(location: durableSpan.location + 5, length: 5)])

    // 2. Cleared partial MUST NOT be hijacked by identical text in turn-2 fresh partial (intra-partial & cross-fragment).
    let oldClearFeed = fold(events: [start(1), say(2, .assistant, "keep")])
    let oldClearDoc = emittedFragments(project(oldClearFeed, partials: [.assistant: "foo"]))
    let newClearFeed = fold(events: [start(1), say(2, .assistant, "keep"), end(3), start(4, "t2")])
    let newClearDoc = emittedFragments(project(newClearFeed, partials: [.assistant: "foo"]))
    let clearedOutcomes: [Skid_V1_MessageRole: PartialOutcome] = [.assistant: .cleared]
    let (_, clearHunks) = transcriptEdits(old: oldClearDoc, new: newClearDoc, partialOutcomes: clearedOutcomes)
    let newLen = newClearDoc.last.map { NSMaxRange($0.range) } ?? 0
    // Intra-partial selection on "foo" collapses to length-0 caret (never hijacked by turn-2 "foo").
    let partialRange = oldClearDoc.first { $0.fragment.id == .partial(.assistant) }!.range
    let intra = remapSelection(oldRanges: [NSRange(location: partialRange.location, length: 3)],
                               oldFragments: oldClearDoc.map { ($0.fragment.id, $0.range) },
                               newFragments: newClearDoc.map { ($0.fragment.id, $0.range) },
                               hunks: clearHunks, newLength: newLen, partialOutcomes: clearedOutcomes)
    #expect(intra.count == 1 && intra[0].length == 0)
    // Cross-fragment selection starting in durable "keep" and ending inside cleared "foo" clamps to end of "keep".
    let cross = remapSelection(oldRanges: [NSRange(location: 0, length: partialRange.location + 2)],
                               oldFragments: oldClearDoc.map { ($0.fragment.id, $0.range) },
                               newFragments: newClearDoc.map { ($0.fragment.id, $0.range) },
                               hunks: clearHunks, newLength: newLen, partialOutcomes: clearedOutcomes)
    let keepRange = newClearDoc.first { $0.fragment.id == .text(2, 0) }!.range
    #expect(cross == [keepRange])

    // 3. Replaced partial with shared prefix ("the answer" -> "the preface\nthe answer") remaps strictly to "the answer".
    let prefOldFeed = fold(events: [start(1)])
    let prefOldDoc = emittedFragments(project(prefOldFeed, partials: [.assistant: "the answer"]))
    let prefNewFeed = fold(events: [start(1), say(2, .assistant, "the preface\nthe answer")])
    let prefNewDoc = emittedFragments(project(prefNewFeed))
    let prefOutcomes: [Skid_V1_MessageRole: PartialOutcome] = [.assistant: .replaced(2)]
    let (_, prefHunks) = transcriptEdits(old: prefOldDoc, new: prefNewDoc, partialOutcomes: prefOutcomes)
    let prefSel = NSRange(location: 0, length: 10) // "the answer"
    let prefRemapped = remapSelection(oldRanges: [prefSel],
                                      oldFragments: prefOldDoc.map { ($0.fragment.id, $0.range) },
                                      newFragments: prefNewDoc.map { ($0.fragment.id, $0.range) },
                                      hunks: prefHunks, newLength: prefNewDoc.last.map { NSMaxRange($0.range) } ?? 0,
                                      partialOutcomes: prefOutcomes)
    let prefNewText = prefNewDoc.map(\.fragment.text).joined() as NSString
    #expect(prefRemapped.count == 1)
    #expect(prefNewText.substring(with: prefRemapped[0]) == "the answer")

    // 4. Cross-fragment selection across durable "keep\n" + partial "foo\n" replaced by "pre foo\n" copies ONLY "keep\nfoo".
    let crossOldFeed = fold(events: [start(1), say(2, .assistant, "keep")])
    let crossOldDoc = emittedFragments(project(crossOldFeed, partials: [.assistant: "foo"]))
    let crossNewFeed = fold(events: [start(1), say(2, .assistant, "keep"), say(3, .assistant, "pre foo")])
    let crossNewDoc = emittedFragments(project(crossNewFeed))
    let crossOutcomes: [Skid_V1_MessageRole: PartialOutcome] = [.assistant: .replaced(3)]
    let (_, crossHunks) = transcriptEdits(old: crossOldDoc, new: crossNewDoc, partialOutcomes: crossOutcomes)
    let crossRemapped = remapSelection(oldRanges: [NSRange(location: 0, length: 8)], // "keep\nfoo"
                                       oldFragments: crossOldDoc.map { ($0.fragment.id, $0.range) },
                                       newFragments: crossNewDoc.map { ($0.fragment.id, $0.range) },
                                       hunks: crossHunks, newLength: crossNewDoc.last.map { NSMaxRange($0.range) } ?? 0,
                                       partialOutcomes: crossOutcomes)
    let crossCopied = serializeClipboard(storageText: crossNewDoc.map(\.fragment.text).joined() as NSString,
                                         ranges: crossRemapped, fragments: crossNewDoc)
    #expect(crossCopied == "keep\nfoo")

    // 5. Replaced partial where markdown collapses blank lines ("the answer\n\nmore" -> "the preface\n\nthe answer\n\nmore"):
    // uniquely surviving selection "the answer" maps to durable "the answer" (not "the ").
    let paraOldFeed = fold(events: [start(1)])
    let paraOldDoc = emittedFragments(project(paraOldFeed, partials: [.assistant: "the answer\n\nmore"]))
    let paraNewFeed = fold(events: [start(1), say(2, .assistant, "the preface\n\nthe answer\n\nmore")])
    let paraNewDoc = emittedFragments(project(paraNewFeed))
    let paraOutcomes: [Skid_V1_MessageRole: PartialOutcome] = [.assistant: .replaced(2)]
    let (_, paraHunks) = transcriptEdits(old: paraOldDoc, new: paraNewDoc, partialOutcomes: paraOutcomes)
    let paraRemapped = remapSelection(oldRanges: [NSRange(location: 0, length: 10)], // "the answer"
                                      oldFragments: paraOldDoc.map { ($0.fragment.id, $0.range) },
                                      newFragments: paraNewDoc.map { ($0.fragment.id, $0.range) },
                                      hunks: paraHunks, newLength: paraNewDoc.last.map { NSMaxRange($0.range) } ?? 0,
                                      partialOutcomes: paraOutcomes)
    let paraNewText = paraNewDoc.map(\.fragment.text).joined() as NSString
    #expect(paraRemapped.count == 1 && paraNewText.substring(with: paraRemapped[0]) == "the answer")

    // 6. Cross-fragment selection across synthetic terminator of reshaped partial thought + provisional assistant:
    // partial thought "pre\n\nfoo" + assistant "A" -> durable thought "pre\n\nfoo more" retains both "foo" and "A".
    let synthOldFeed = fold(events: [start(1), say(2, .assistant, "A")])
    let synthOldDoc = emittedFragments(project(synthOldFeed, partials: [.thought: "pre\n\nfoo"]))
    let synthNewFeed = fold(events: [start(1), say(2, .assistant, "A"), say(3, .thought, "pre\n\nfoo more")])
    let synthNewDoc = emittedFragments(project(synthNewFeed))
    let synthOutcomes: [Skid_V1_MessageRole: PartialOutcome] = [.thought: .replaced(3)]
    let (_, synthHunks) = transcriptEdits(old: synthOldDoc, new: synthNewDoc, partialOutcomes: synthOutcomes)
    let synthOldText = synthOldDoc.map(\.fragment.text).joined() as NSString
    let fooStart = synthOldText.range(of: "foo").location
    let aRange = synthOldText.range(of: "A")
    let synthSel = NSRange(location: fooStart, length: NSMaxRange(aRange) - fooStart)
    let synthRemapped = remapSelection(oldRanges: [synthSel],
                                       oldFragments: synthOldDoc.map { ($0.fragment.id, $0.range) },
                                       newFragments: synthNewDoc.map { ($0.fragment.id, $0.range) },
                                       hunks: synthHunks, newLength: synthNewDoc.last.map { NSMaxRange($0.range) } ?? 0,
                                       partialOutcomes: synthOutcomes)
    let synthCopied = serializeClipboard(storageText: synthNewDoc.map(\.fragment.text).joined() as NSString,
                                         ranges: synthRemapped, fragments: synthNewDoc)
    #expect(synthCopied == "foo\nA" || synthCopied == "A\nfoo")
}

@Test func resolverBoundaryEdgeCasesAndPrevFeedSeqStability() throws {
    // 1. Half-open word token boundary: "a,needle" -> "a,\n\nneedle" at offset 2 lands on "needle", not ",".
    let needleFeed = fold(events: [start(1), say(2, .assistant, "a,\n\nneedle")])
    let needleFrags = emittedFragments(project(needleFeed))
    let needleRes = try #require(resolveTailFragment(role: .assistant, charOffset: 2, displayedPartialRaw: "a,needle",
                                                     afterEventSeq: 1, outcome: .replaced(2), feed: needleFeed,
                                                     fragments: needleFrags))
    #expect(needleFrags[needleRes.index].fragment.id == .text(2, 1))
    #expect((needleFrags[needleRes.index].fragment.text as NSString).substring(from: needleRes.charOffset).hasPrefix("needle"))

    // 2. Header-only table delimiter lands on last cell (0, 1); empty final table cell stays inside that cell.
    let hdrOnly = "a | b\n--- | ---"
    let hdrFeed = fold(events: [start(1), say(2, .assistant, hdrOnly)])
    let hdrFrags = emittedFragments(project(hdrFeed))
    let hdrEmitted = hdrFrags.enumerated().compactMap { i, item -> (Int, ProjectedFragment)? in
        if case .text(2, _) = item.fragment.id { (i, item.fragment) } else { nil }
    }
    let delimOffset = (hdrOnly as NSString).range(of: "---").location
    let hdrRes = try #require(mapMarkdownSourceOffset(delimOffset, in: hdrOnly, emittedBlocks: hdrEmitted))
    let hdrCells = hdrFrags[hdrRes.index].fragment.tableCells
    #expect(hdrRes.charOffset == hdrCells.last?.range.location)

    let emptyFinal = "| a | b |\n| --- | --- |\n| c | |"
    let emptyFeed = fold(events: [start(1), say(2, .assistant, emptyFinal)])
    let emptyFrags = emittedFragments(project(emptyFeed))
    let emptyEmitted = emptyFrags.enumerated().compactMap { i, item -> (Int, ProjectedFragment)? in
        if case .text(2, _) = item.fragment.id { (i, item.fragment) } else { nil }
    }
    let emptyRes = try #require(mapMarkdownSourceOffset(emptyFinal.utf16.count - 1, in: emptyFinal, emittedBlocks: emptyEmitted))
    let emptyCells = emptyFrags[emptyRes.index].fragment.tableCells
    #expect(emptyRes.charOffset == emptyCells.last?.range.location)

    // 2b. Canonical equivalence with unequal UTF-16 lengths: "e\u{301}e\u{301}e\u{301}x" -> "éééx\n\nnext" at offset 6 lands on "x" (offset 3), not "next".
    let canonFeed = fold(events: [start(1), say(2, .assistant, "éééx\n\nnext")])
    let canonFrags = emittedFragments(project(canonFeed))
    let canonRes = try #require(resolveTailFragment(role: .assistant, charOffset: 6,
                                                    displayedPartialRaw: "e\u{301}e\u{301}e\u{301}x",
                                                    afterEventSeq: 1, outcome: .replaced(2),
                                                    feed: canonFeed, fragments: canonFrags))
    #expect(canonFrags[canonRes.index].fragment.id == .text(2, 0))
    #expect(canonRes.charOffset == 3)
    #expect((canonFrags[canonRes.index].fragment.text as NSString).substring(from: canonRes.charOffset).hasPrefix("x"))

    // 2c. Fenced code ending with an empty line "~~~\na\n\n~~~" preserves offset 2 on the empty final line.
    let codeEmpty = "~~~\na\n\n~~~"
    let codeEmptyFeed = fold(events: [start(1), say(2, .assistant, codeEmpty)])
    let codeEmptyFrags = emittedFragments(project(codeEmptyFeed))
    let codeEmptyEmitted = codeEmptyFrags.enumerated().compactMap { i, item -> (Int, ProjectedFragment)? in
        if case .text(2, _) = item.fragment.id { (i, item.fragment) } else { nil }
    }
    let emptyLineOffset = ("~~~\na\n" as NSString).length // start of empty final code line
    let codeEmptyRes = try #require(mapMarkdownSourceOffset(emptyLineOffset, in: codeEmpty, emittedBlocks: codeEmptyEmitted))
    #expect(codeEmptyRes.charOffset == 2)

    // 3. prevFeedSeq stability: non-feed event (usageUpdated) after implicit speech must never shift .cut footer seq.
    var usage = Skid_V1_SessionEvent()
    usage.seq = 11
    usage.incarnation = 1
    usage.payload = .usageUpdated(.init())
    var speech = say(10, .assistant, "implicit")
    speech.incarnation = 1
    var older = say(5, .user, "older")
    older.incarnation = 1
    let beforePrepend = fold(events: [speech, usage])
    let afterPrepend = fold(events: [older, speech, usage])
    let footerBefore = project(beforePrepend).last { $0.id == .band(.footer, 10) }
    let footerAfter = project(afterPrepend).last { $0.id == .band(.footer, 10) }
    #expect(footerBefore != nil && footerAfter != nil)
    #expect(beforePrepend.lastEventSeq == 11 && afterPrepend.lastEventSeq == 11)
}
