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
        .heading("first"), .heading("second"), .leadIn("third"), .leadIn("sixth"),
        .paragraph("####### text\ncontinued"),
        .listItem(depth: 0, marker: "–", text: "one"), .listItem(depth: 1, marker: "3.", text: "two"),
        .listItem(depth: 2, marker: "–", text: "three"), .listItem(depth: 1, marker: "–", text: "four"),
        .listItem(depth: 0, marker: "5.", text: "five"), .quote("quote\nnext"),
    ])
    #expect(parsePageBlocks("- parent\n  continued\n  - child") == [
        .listItem(depth: 0, marker: "–", text: "parent\ncontinued"),
        .listItem(depth: 1, marker: "–", text: "child"),
    ])
    #expect(parsePageBlocks("  - nested\n    ```go\n    x()\n    ```") == [
        .listItem(depth: 0, marker: "–", text: "nested"),
        .code(language: "go", text: "x()", lineCount: 1),
    ])
    #expect(parsePageBlocks("  ~~~swift\n    a\n b\nc\n  ~~~") == [.code(language: "swift", text: "  a\nb\nc", lineCount: 3)])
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
    #expect(table.columns.map(\.header) == ["name", "count", "note", "delta"])
    #expect(table.columns.map(\.alignment) == [.left, .right, .center, .right])
    #expect(table.rows == [["a|b", "2", "ok", "−2.5%"], ["c", "3", "ok", "1,200"], ["d", "4"]])
    #expect(table[2, 1] == "4" && table[2, 3] == "")
    #expect(blocks[1] == .heading("next"))
    let bareHash = parsePageBlocks("a | b\n--- | ---\n1 | 2\n#\nafter")
    try #require(bareHash.count == 3)
    guard case .table(let t2) = bareHash[0] else { Issue.record("missing bare-hash table"); return }
    #expect(t2.rows == [["1", "2"]])
    #expect(bareHash[1] == .heading("") && bareHash[2] == .paragraph("after"))
    for bad in ["a | b\n--- | --- | ---", "| a | b |\n| --- | x |", "pipe | prose\njust | words", "a \\| b\n------"] {
        #expect(parsePageBlocks(bad) == [.paragraph(bad)])
    }
}

@Test func raggedTableScalesWithSuppliedCells() {
    let size = 16_384
    let text = String(repeating: "h|", count: size) + "\n" + String(repeating: "---|", count: size)
        + String(repeating: "\n1", count: size)
    let start = ContinuousClock.now
    guard case .table(let table) = parsePageBlocks(text).first else { Issue.record("missing table"); return }
    let elapsed = start.duration(to: .now)
    #expect(elapsed < .milliseconds(400))
    #expect(table.columns.count == size && table.rows.count == size)
    #expect(table.rows.allSatisfy { $0.count == 1 })
    #expect(table.columns.first?.alignment == .right && table.columns.last?.alignment == .left)
    #expect(table[size - 1, size - 1] == "")
}

@Test func codeLanguageAndClamp() throws {
    let code = (1...17).map(String.init).joined(separator: "\n")
    let block = try #require(parsePageBlocks("~~~~swift extra\n\(code)\n~~~~~").first)
    #expect(block == .code(language: "swift", text: code, lineCount: 17))
    #expect(block.hiddenLineCount == 1)
    let open = "````"
    let short = "```"
    #expect(parsePageBlocks("\(open)\n\(short)\n\n# code\n\(open)") == [
        .code(language: "", text: "\(short)\n\n# code", lineCount: 3),
    ])
    #expect(parsePageBlocks("~~~go\nx\n") == [.code(language: "go", text: "x", lineCount: 1)])
    #expect(parsePageBlocks("~~~\n~~~") == [.code(language: "", text: "", lineCount: 0)])
    #expect(parsePageBlocks("~~~\n\(String(repeating: "x\n", count: 16))~~~").first?.hiddenLineCount == 0)
}

@Test func searchInReadingOrder() {
    let inputs: [PageSearchInput] = [
        .prose("𝄞Hit"), .prose("hit", clampID: "user"), .work("hit hit", runID: 2),
        .work("hit", runID: 3), .work("HIT", runID: 3), .work("miss", runID: 4),
        .prose("hit", clampID: "code"), .prose("miss", clampID: "skip"),
    ]
    let result = findPageMatches(in: inputs, query: "hit")
    #expect(result.matches.map(\.inputIndex) == [0, 1, 2, 2, 3, 4, 6])
    #expect(result.matches.map(\.range) == [2, 0, 0, 4, 0, 0, 0].map { NSRange(location: $0, length: 3) })
    #expect(result.matchedRunIDs == [2, 3])
    #expect(result.matchedClampIDs == ["user", "code"])
    #expect(findPageMatches(in: inputs, query: "").matches.isEmpty)
}

@Test func pageSearchLatency() {
    let inputs = [PageSearchInput.prose(String(repeating: "Hit ", count: 65_536), clampID: "code")]
    let start = ContinuousClock.now
    let result = findPageMatches(in: inputs, query: "hit")
    let elapsed = start.duration(to: .now)
    #expect(elapsed < .milliseconds(400))
    #expect(result.matches.count == 65_536)
    #expect(result.matches.last?.range == NSRange(location: 262_140, length: 3))
    #expect(result.matchedClampIDs == ["code"])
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

private func session(_ id: String, _ phase: Skid_V1_SessionPhase, parent: String = "", unread: Bool = false,
                     asks: Bool = false, title: String = "", created: Int64 = 0, updated: Int64 = 0) -> Skid_V1_Session {
    .with {
        $0.sessionID = id; $0.phase = phase; $0.parentID = parent; $0.unread = unread
        $0.title = title; $0.createdAtUnixMs = created; $0.updatedAtUnixMs = updated
        if asks { $0.pendingInteractions = [.init()] }
    }
}

@Test func pinBeforeClosure() {
    let orphan = ["child": session("child", .ended, parent: "gone", unread: true)]
    #expect(buildSessionList(sessions: orphan, selectedSessionID: "gone", pinnedInLiveList: true).liveIDs.isEmpty)
    for phase in [Skid_V1_SessionPhase.failed, .working] {
        var sessions = [
            "a": session("a", phase, unread: true), "b": session("b", .ended, parent: "a", unread: true),
            "c": session("c", .ended, parent: "b", unread: true), "d": session("d", .ended, parent: "c", unread: true),
            "e": session("e", .ended),
        ]
        let base = buildSessionList(sessions: sessions).liveIDs
        #expect(base == ["a", "b", "c", "d"])
        for id in sessions.keys {
            #expect(buildSessionList(sessions: sessions, selectedSessionID: id).liveIDs == base)
        }
        let pinned = base.contains("a")
        sessions["a"]?.unread = false
        if phase == .working { sessions["a"]?.phase = .ended }
        let visit = buildSessionList(sessions: sessions, selectedSessionID: "a", pinnedInLiveList: pinned)
        #expect(visit.liveIDs == base)
        #expect(visit.rows.contains(.session(id: "d", depth: 3, matches: [])))
        #expect(buildSessionList(sessions: sessions, selectedSessionID: "e").liveIDs.isEmpty)
    }
}

@Test func treeFoldsFilteringAndWaiting() {
    let sessions = [
        "a": session("a", .working, asks: true, created: 2),
        "b": session("b", .idle, created: 1),
        "c": session("c", .working, parent: "b", asks: true, title: "𝄞Re re"),
        "d": session("d", .closing, parent: "b", asks: true),
        "e": session("e", .ended, parent: "b", title: "ready"),
        "f": session("f", .ended, updated: 3),
        "g": session("g", .ended, updated: 5),
        "h": session("h", .ended, title: "return", updated: 5),
        "i": session("i", .awaitingInteraction, parent: "g", asks: true, created: 2),
    ]
    let view = buildSessionList(sessions: sessions)
    #expect(view.rows == [
        .session(id: "g", depth: 0, matches: [], isAncestorStub: true),
        .session(id: "i", depth: 1, matches: []),
        .session(id: "b", depth: 0, matches: []), .session(id: "c", depth: 1, matches: []),
        .session(id: "d", depth: 1, matches: []), .finishedToggle(parentID: "b", depth: 1, count: 1, expanded: false),
        .session(id: "a", depth: 0, matches: []), .blankDraft, .settledToggle(count: 2, expanded: false),
    ])
    #expect(view.waitingSessionOrder == ["i", "c", "a"])
    let expanded = buildSessionList(sessions: sessions, expandedFinishedParents: ["b"], showSettled: true)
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
        "d": session("d", .failed, parent: "c", unread: true),
        "e": session("e", .ended, parent: "b", unread: true),
    ]
    sessions["a"]?.activeScopes = [.init()]
    sessions["c"]?.activeScopes = [.init(), .init()]
    let list = buildSessionList(sessions: sessions, selectedSessionID: "b", pinnedInLiveList: true)
    #expect(list.rows == [
        .session(id: "a", depth: 0, matches: []),
        .session(id: "b", depth: 1, matches: [], isAncestorStub: true),
        .session(id: "c", depth: 2, matches: []),
        .session(id: "d", depth: 3, matches: []),
        .finishedToggle(parentID: "b", depth: 2, count: 1, expanded: false), .blankDraft,
    ])
    #expect(list.liveIDs == ["a", "c", "d"])
    #expect(list.rollups["b"]?.hasLiveSubtree == true)
    let total = try #require(list.rollups["a"])
    #expect(total.liveManaged == 1 && total.liveNative == 3 && total.waiting == 1 && total.failed == 1)
    #expect(list.waitingSessionOrder == ["c"])
    #expect(buildSessionList(sessions: sessions, filterQuery: "absent").waitingSessionOrder == ["c"])
    sessions["c"]?.phase = .ended
    sessions["d"]?.unread = false
    #expect(buildSessionList(sessions: sessions, selectedSessionID: "b", pinnedInLiveList: list.liveIDs.contains("b")).liveIDs == ["a"])
}

@Test func deepUnreadChainAndSettledFamily() {
    var sessions = ["0": session("0", .working, parent: "missing")]
    for i in 1...8 { sessions[String(i)] = session(String(i), .ended, parent: String(i - 1), unread: true) }
    let nested = (0...8).map { SessionListRow.session(id: String($0), depth: $0, matches: []) }
    let live = buildSessionList(sessions: sessions)
    #expect(live.rows == nested + [.blankDraft] && live.liveIDs == Set(sessions.keys))
    sessions["0"]?.phase = .ended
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
        let send: DeliveryState = common.contains(code) || code == .spawnFailed ? .refused("reason") : .uncertain(hostID: "h")
        #expect(classifySendError(error, hostID: "h") == send)
        let answer = common.contains(code) || code == .interactionNotPending ? "reason" : uncertain
        #expect(classifyAnswerError(error, hostID: "h") == answer)
    }
    let failures: [Error] = [SkidError.rpc(code: "invalid_argument", message: "bad"),
                              SkidError.rpc(code: "500", message: ""), SkidError.rpc(code: "503", message: ""),
                              SkidError.http(status: 403, message: ""), SkidError.protocolError("eof"), URLError(.timedOut)]
    for error in failures {
        #expect(classifySendError(error, hostID: "h") == .uncertain(hostID: "h"))
        #expect(classifyAnswerError(error, hostID: "h") == uncertain)
    }
}

@Test func stagingNeverSubstitutesForAnUnchangedModel() {
    let profile = Skid_V1_ProfileInfo.with {
        $0.models = [.with { $0.id = "old"; $0.efforts = ["low", "high"] },
                     .with { $0.id = "new"; $0.efforts = ["low", "high"]; $0.defaultEffort = "low" },
                     .with { $0.id = "bare" }]
    }
    func resolve(_ model: String, _ effort: String, current: String = "high", unlocked: Bool = true) -> StagedOverride {
        resolveStagedOverride(in: profile, currentModel: "old", currentEffort: current,
                              stagedModel: model, stagedEffort: effort, canChangeSettings: unlocked)
    }
    for result in [resolve("", ""), resolve("old", ""), resolve("", "high"), resolve("", "retired"),
                   resolve("retired", "low"), resolve("new", "low", unlocked: false), resolve("", "low", unlocked: false)] {
        #expect(result.model == "old" && result.effort == "high" && !result.hasUserChanges)
        #expect(result.overrides.model == "" && result.overrides.effort == nil)
    }
    let retired = resolve("", "", current: "retired")
    #expect(retired.effort == "retired" && !retired.hasUserChanges)
    for (model, effort, expected) in [("new", "", "high"), ("new", "low", "low"), ("new", "gone", "low"), ("bare", "high", "")] {
        let changed = resolve(model, effort)
        #expect(changed.hasUserChanges && changed.model == model && changed.effort == expected)
        #expect(changed.overrides.model == model && changed.overrides.effort == expected)
    }
    for model in ["", "old"] {
        let effort = resolve(model, "low")
        #expect(effort.hasUserChanges && effort.model == "old" && effort.effort == "low")
        #expect(effort.overrides.model.isEmpty && effort.overrides.effort == "low")
    }
    let missing = resolveStagedOverride(in: nil, currentModel: "old", currentEffort: "retired",
                                        stagedModel: "new", stagedEffort: "low", canChangeSettings: true)
    #expect(!missing.hasUserChanges && missing.effort == "retired")
}

@Test func stagingUsesWireBytes() {
    let profile = Skid_V1_ProfileInfo.with {
        $0.models = [.with { $0.id = nfc; $0.efforts = ["low", nfc]; $0.defaultEffort = nfd }]
    }
    func stage(_ model: String, _ effort: String, current: String = nfc, level: String = "low") -> StagedOverride {
        resolveStagedOverride(in: profile, currentModel: current, currentEffort: level,
                              stagedModel: model, stagedEffort: effort, canChangeSettings: true)
    }
    #expect(!stage(nfd, "low", current: "other").hasUserChanges)
    #expect(!stage("", nfc, current: nfd).hasUserChanges)
    #expect(!stage("", nfd).hasUserChanges)
    #expect(stage("", nfc, level: nfd).overrides.effort.map(RawUTF8.init) == RawUTF8(nfc))
    let changed = stage(nfc, nfd, current: nfd)
    #expect(RawUTF8(changed.overrides.model) == RawUTF8(nfc))
    #expect(changed.overrides.effort == "low")
}

@Test func uncertainUntilSendableContentChanges() {
    var buffer = ComposerBuffer()
    buffer.edit(text: "go")
    var draft = DraftManifest()
    draft.hostID = "h"
    buffer.delivery = classifySendError(URLError(.timedOut), hostID: draft.hostID)
    draft.hostID = "other"
    buffer.edit(text: "go")
    #expect(buffer.delivery == .uncertain(hostID: "h") && !buffer.isReady)
    let ids = [UUID(), UUID(), UUID()]
    for id in ids {
        let queued = buffer.enqueueAttachment(id: id, named: "file")
        #expect(queued && buffer.delivery == .uncertain(hostID: "h"))
    }
    buffer.removeAttachment(id: ids[0])
    #expect(buffer.delivery == .uncertain(hostID: "h"))
    let rejected = buffer.finishAttachment(id: ids[1], upload: .with { $0.data = Data(count: 13 << 20) })
    #expect(!rejected && buffer.delivery == .uncertain(hostID: "h"))
    let accepted = buffer.finishAttachment(id: ids[2], upload: .with { $0.data = Data([1]) })
    #expect(accepted && buffer.delivery == .idle && buffer.isReady)
    // Bytewise edit (NFC -> NFD) is a genuine edit and clears .uncertain.
    buffer.edit(text: nfc)
    buffer.delivery = .uncertain(hostID: "h")
    buffer.edit(text: nfd)
    #expect(buffer.delivery == .idle && RawUTF8(buffer.text) == RawUTF8(nfd))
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

@Test func attachmentFIFOAndDelivery() {
    var buffer = ComposerBuffer()
    #expect(!buffer.isReady)
    buffer.edit(text: "go")
    buffer.delivery = .sending
    buffer.edit(text: "changed")
    #expect(buffer.text == "go" && !buffer.isReady)
    let ids = (0..<9).map { _ in UUID() }
    let locked = buffer.enqueueAttachment(id: ids[0], named: "locked")
    #expect(!locked)
    buffer.delivery = .refused("reason")
    #expect(buffer.isReady)
    buffer.delivery = .uncertain(hostID: "h")
    #expect(!buffer.isReady)
    buffer.edit(text: " ")
    #expect(buffer.delivery == .idle && !buffer.isReady)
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
    buffer.delivery = .uncertain(hostID: "h")
    buffer.removeAttachment(id: ids[1])
    #expect(buffer.delivery == .idle && !buffer.isReady)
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

@Test func quotaAndHostFooter() {
    var quota = Skid_V1_ProfileQuota.with {
        $0.profileKey = "p"
        $0.remainingPercent = 0
    }
    let empty = QuotaDisplayRow(quota)
    #expect(empty.label == "p" && empty.isEmpty && empty.isLow && empty.value == "0%")
    #expect(empty.refillDuration(nowMs: 0) == nil)
    quota.remainingPercent = 80
    quota.refillAtUnixMs = 41 * 60_000
    let high = QuotaDisplayRow(quota)
    #expect(!high.isLow && !high.isEmpty && high.refillDuration(nowMs: 0) == nil)
    quota.remainingPercent = 25
    let low = QuotaDisplayRow(quota)
    #expect(low.percent == 25 && low.isLow && !low.isEmpty)
    #expect(low.refillDuration(nowMs: 0) == "41m")
    #expect(low.refillDuration(nowMs: 41 * 60_000) == nil)
    quota.refillAtUnixMs = 70 * 60_000
    #expect(QuotaDisplayRow(quota).refillDuration(nowMs: 0) == "1h 10m")
    quota.clearRemainingPercent()
    let unavailable = QuotaDisplayRow(quota)
    #expect(unavailable.percent == nil && !unavailable.isLow && !unavailable.isEmpty)
    #expect(unavailable.value == "usage unavailable")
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

private final class OpeningProtocol: URLProtocol, @unchecked Sendable {
    override class func canInit(with request: URLRequest) -> Bool { true }
    override class func canonicalRequest(for request: URLRequest) -> URLRequest { request }
    override func stopLoading() {
        if let url = request.url {
            NotificationCenter.default.post(name: Self.stopped(url), object: nil)
        }
    }

    static func stopped(_ url: URL) -> Notification.Name { Notification.Name(url.absoluteString) }
    static func sent(_ url: URL) -> Notification.Name { Notification.Name("sent:" + url.absoluteString) }

    override func startLoading() {
        let url = request.url!
        let mode = url.pathComponents[1]
        let response = HTTPURLResponse(url: url, statusCode: mode.hasSuffix("error") ? 503 : 200, httpVersion: nil,
                                       headerFields: ["Content-Type": "application/connect+proto"])!
        client?.urlProtocol(self, didReceive: response, cacheStoragePolicy: .notAllowed)
        if mode == "headers" { return }
        if mode == "end-stall" || mode == "live-end-stall" || mode == "snapshot-end-stall" || mode == "trailing" {
            var body = mode == "snapshot-end-stall" ? Data([0, 0, 0, 0, 2, 66, 0]) : Data()
            body.append(contentsOf: [2, 0, 0, 0, 2, 123, 125])
            if mode == "trailing" { body.append(0) }
            client?.urlProtocol(self, didLoad: body)
            NotificationCenter.default.post(name: Self.sent(url), object: nil)
            return
        }
        if mode == "opened" {
            client?.urlProtocol(self, didLoad: Data([0, 0, 0, 0, 0]))
            DispatchQueue.global().asyncAfter(deadline: .now() + 1) {
                self.client?.urlProtocol(self, didLoad: Data([2, 0, 0, 0, 2, 123, 125]))
                self.client?.urlProtocolDidFinishLoading(self)
            }
        } else {
            client?.urlProtocol(self, didLoad: Data([0, 0, 0, 0, 2, 1]))
        }
    }
}

@Test(.timeLimit(.minutes(1)), arguments: ["headers", "partial", "end-stall", "live-end-stall", "snapshot-end-stall", "error", "live-error", "opened"])
func openingWatchdog(_ mode: String) async throws {
    let config = URLSessionConfiguration.ephemeral
    config.protocolClasses = [OpeningProtocol.self]
    let client = SkidClient(baseURL: URL(string: "https://test.invalid/\(mode)")!,
                            configuration: config, openingTimeout: .milliseconds(500))
    var request = Skid_V1_SubscribeEventsRequest()
    if !mode.hasPrefix("live-") { request.snapshot = .init() }
    var iterator = client.subscribeEvents(request).makeAsyncIterator()
    if mode == "opened" {
        #expect(try await iterator.next() != nil)
        #expect(try await iterator.next() == nil)
    } else {
        if mode == "snapshot-end-stall" { #expect(try await iterator.next()?.update == .snapshot(.init())) }
        await #expect(throws: URLError(.timedOut)) { try await iterator.next() }
        #expect(try await iterator.next() == nil)
    }
}

@Test(.timeLimit(.minutes(1)), arguments: ["live-end-stall", "snapshot-end-stall", "trailing"])
func endStreamReleasesTransport(_ mode: String) async throws {
    let config = URLSessionConfiguration.ephemeral
    config.protocolClasses = [OpeningProtocol.self]
    let base = URL(string: "https://test.invalid/\(mode)/\(UUID())")!
    let url = base.appending(path: "skid.v1.SkidService/SubscribeEvents")
    let client = SkidClient(baseURL: base, configuration: config, openingTimeout: .seconds(15))
    let center = NotificationCenter.default
    let (sent, signalSent) = AsyncStream<Void>.makeStream()
    let (stopped, signalStopped) = AsyncStream<Void>.makeStream()
    let sentObserver = center.addObserver(forName: OpeningProtocol.sent(url), object: nil, queue: nil) { _ in
        signalSent.finish()
    }
    let stopObserver = center.addObserver(forName: OpeningProtocol.stopped(url), object: nil, queue: nil) { _ in
        signalStopped.finish()
    }
    defer {
        center.removeObserver(sentObserver)
        center.removeObserver(stopObserver)
    }

    let subscription = client.subscribeEvents(.with { if mode == "snapshot-end-stall" { $0.snapshot = .init() } })
    var frames = subscription.makeAsyncIterator()
    if mode == "snapshot-end-stall" { #expect(try await frames.next()?.update == .snapshot(.init())) }
    let consumer = Task { try await frames.next() }
    defer { consumer.cancel() }
    var sending = sent.makeAsyncIterator()
    _ = await sending.next()
    if mode == "trailing" {
        await #expect(throws: SkidError.protocolError("trailing bytes after EndStream")) { try await consumer.value }
    } else {
        consumer.cancel()
        #expect(try await consumer.value == nil)
    }
    var stopping = stopped.makeAsyncIterator()
    _ = await stopping.next()
    try Task.checkCancellation()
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
