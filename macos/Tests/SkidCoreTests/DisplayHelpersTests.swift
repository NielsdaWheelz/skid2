import Foundation
@testable import SkidCore
import Testing

struct DisplayHelpersTests {
    @Test func blockBoundariesAndLiteralLines() {
        for level in 1...6 {
            #expect(parseMarkdownBlocks(String(repeating: "#", count: level) + " title") == [.init(kind: .heading(level), text: "title")])
        }
        let markdown = """
        ####### seven
        #log
          log 1
          log 2

        - dash
        * star
        + plus
        3. three
        11. eleven
        > first
        > second
        """
        #expect(parseMarkdownBlocks(markdown) == [
            .init(kind: .paragraph, text: "####### seven\n#log\n  log 1\n  log 2"),
            .init(kind: .listItem("•"), text: "dash"), .init(kind: .listItem("•"), text: "star"),
            .init(kind: .listItem("•"), text: "plus"), .init(kind: .listItem("3."), text: "three"),
            .init(kind: .listItem("11."), text: "eleven"), .init(kind: .quote, text: "first\nsecond"),
        ])
        #expect(parseMarkdownBlocks("  \n \t\n").isEmpty)
    }

    @Test func fencesAndTables() {
        let table = "| x | y |\n| :--- | ---: |\n| **raw** | v |"
        let markdown = "before\n" + table + "\n````swift\n  x\n```\n\n~~~~\n````\nafter\n~~~\n# unclosed"
        #expect(parseMarkdownBlocks(markdown) == [
            .init(kind: .paragraph, text: "before"), .init(kind: .code, text: table), .init(kind: .code, text: "  x\n```\n\n~~~~"),
            .init(kind: .paragraph, text: "after"), .init(kind: .code, text: "# unclosed"),
        ])
        #expect(parseMarkdownBlocks("~~~go\nx\n~~~~\nend") == [.init(kind: .code, text: "x"), .init(kind: .paragraph, text: "end")])
        #expect(parseMarkdownBlocks("```\r\nlog 1\r\n log 2\r\n```") == [.init(kind: .code, text: "log 1\r\n log 2")])
        let inlineFence = "```foo``` is wrong\nkeep this line"
        #expect(parseMarkdownBlocks(inlineFence) == [.init(kind: .paragraph, text: inlineFence)])
        let pipes = "ordinary\n| row |\n| -no |\nend"
        #expect(parseMarkdownBlocks(pipes) == [.init(kind: .paragraph, text: pipes)])
    }

    @Test func inlineRenderingPreservesLogSpacingAndLinkLabels() {
        let rendered = MarkdownBlock(kind: .paragraph, text: "**bold**  [label](https://example.org)\n  `code`").rendered
        #expect(String(rendered.characters) == "bold  label\n  code")
        #expect(rendered.runs.contains { $0.inlinePresentationIntent?.contains(.stronglyEmphasized) == true })
        #expect(rendered.runs.contains { $0.link?.absoluteString == "https://example.org" })
    }

    @Test func caseInsensitiveSearchCountsNonoverlappingUnicodeMatches() async {
        for (text, query, count) in [("🍎 Café CAFe\u{301} café", "É", 3), ("straße STRASSE", "ss", 2), ("aaaaa", "aa", 2), ("abc", "", 0)] {
            let event = Skid_V1_SessionEvent.with { $0.seq = 1; $0.message.text = text; $0.message.role = .user }
            let hits = await findMatches(in: buildFeedItems(events: [event]), query: query)
            #expect(hits.map(\.occurrence) == Array(0..<count))
        }
    }

    @Test func everyRenderedOccurrenceHasADisclosureAndSegmentAddress() async {
        func event(_ id: Int64, _ payload: Skid_V1_SessionEvent.OneOf_Payload, item: String = "") -> Skid_V1_SessionEvent {
            .with { $0.seq = id; $0.payload = payload; $0.itemID = item }
        }
        func message(_ role: Skid_V1_MessageRole, _ text: String, filename: String = "") -> Skid_V1_SessionEvent.OneOf_Payload {
            .message(.with {
                $0.role = role
                $0.text = text
                if !filename.isEmpty { $0.attachments = [.with { $0.filename = filename }] }
            })
        }
        let items = buildFeedItems(events: [
            event(1, message(.user, "HIT hit", filename: "hit.log")),
            event(2, message(.assistant, "# **hit** [hit](https://hidden)\n- silent\n- hi**t**\n2. HIT\n~~~\nhit\n~~~", filename: "hit.md")),
            event(3, .toolCall(.with { $0.status = .pending; $0.toolName = "hit"; $0.detailJson = #"{"text":"hit hit"}"# }), item: "step"),
            event(4, message(.thought, "hit twice hit")),
            event(5, .toolCall(.with { $0.status = .failed; $0.detailJson = #"{"error":"hit"}"# }), item: "step"),
            event(6, message(.system, "hit")), event(7, message(.childReport, "session child (hit) failed")),
            event(8, .interactionOpened(.with { $0.permission.summary = "hit" })),
            event(9, .error(.with { $0.message = "hit" })), event(10, .sessionExited(.with { $0.reason = "hit" })),
        ])
        func hit(_ id: Int64, _ key: String, _ occurrence: Int = 0, step: Int64? = nil) -> SearchMatch {
            .init(itemID: id, stepID: step, segmentKey: key, occurrence: occurrence)
        }
        #expect(hit(1, "body").workRowID == nil)
        #expect(hit(3, "t0").workRowID == "t3.0")
        #expect(hit(3, "s3.in", step: 3).workRowID == "s3")
        #expect(await findMatches(in: items, query: "hit") == [
            hit(1, "body"), hit(1, "body", 1), hit(1, "att"),
            hit(2, "b0"), hit(2, "b0", 1), hit(2, "b2"), hit(2, "b3"), hit(2, "b4"), hit(2, "att"),
            hit(3, "t0"), hit(3, "t0", 1), hit(3, "s3.label", step: 3), hit(3, "s3.in", step: 3),
            hit(3, "s3.in", 1, step: 3), hit(3, "s3.out", step: 3),
            hit(6, "body"), hit(7, "body"), hit(8, "body"), hit(9, "body"), hit(10, "body"),
        ])
        #expect(await findMatches(in: items, query: "hidden").isEmpty)
        #expect(await findMatches(in: items, query: "").isEmpty)
    }
}

extension DisplayHelpersTests {
    private func quotaMeter(_ id: String, _ balance: Skid_V1_MeterBalance.OneOf_Kind? = nil,
                            usable: UInt32? = nil, refill: Skid_V1_MeterRefill.OneOf_Kind? = nil) -> Skid_V1_QuotaMeter {
        .with {
            $0.id = id
            if let balance { $0.balance.kind = balance }
            if let usable { $0.usablePercent = usable }
            if let refill { $0.refill.kind = refill }
        }
    }

    private func quota(_ meters: [Skid_V1_QuotaMeter], tightest: String = "",
                       state: Skid_V1_QuotaState = .ready, label: String = "") -> Skid_V1_ProfileQuota {
        .with {
            $0.state = state
            $0.profileKey = "profile"
            $0.label = label
            $0.meters = meters
            $0.tightestID = tightest
        }
    }

    @Test func quotaBalanceAndTone() {
        for (share, tone): (Double, QuotaTone) in [(26, .neutral), (25, .low), (0.5, .low), (0, .empty)] {
            let display = quota([quotaMeter("5h", .sharePercent(share))])
            #expect(display.tightest?.percent == share)
            #expect(display.tightest?.tone == tone)
        }
        let capped = quota([quotaMeter("fable:7d", .sharePercent(67), usable: 0)])
        #expect(capped.tightest?.value == "0%")
        #expect(capped.tightest?.tone == .empty)
        #expect(capped.tightest?.hasUsablePercent == true)
        #expect(quota([quotaMeter("fable:7d", .unread(true), usable: 12)]).tightest?.value == "12%")
        for (balance, value): (Skid_V1_MeterBalance.OneOf_Kind?, String) in [(.disabled(true), "off"), (.unread(true), "—"), (nil, "—")] {
            let display = quota([quotaMeter("7d", balance, refill: .atUnixMs(2_700_000))])
            #expect(display.tightest?.value == value)
            #expect(display.tightest?.tone == .neutral)
            #expect(display.tightest?.percent == nil)
            #expect(display.tightest?.refill.atUnixMs == 2_700_000)
        }
    }

    @Test func percentUsesDecimalPointAndZeroToneAgreesWithRounding() {
        for (share, value, tone): (Double, String, QuotaTone) in [(0.5, "0.5%", .low), (0.05, "0.1%", .low), (0.049, "0%", .empty)] {
            let display = quota([quotaMeter("5h", .sharePercent(share))])
            #expect(display.tightest?.value == value)
            #expect(display.tightest?.tone == tone)
        }
    }

    @Test func httpURLsRequireASchemeAndHost() {
        #expect(httpURL("  HTTPS://example.org/manage?q=1\n")?.host == "example.org")
        #expect(httpURL("http://127.0.0.1:7341")?.port == 7341)
        for invalid in ["", "example.org", "/relative", "https:///path", "https://bad host", "file:///tmp", "mailto:a@example.org"] {
            #expect(httpURL(invalid) == nil)
        }
    }

    @Test func quotaSelectionAndAvailability() {
        let meters = [quotaMeter("off", .disabled(true)), quotaMeter("7d", .sharePercent(5)),
                      quotaMeter("5h", .sharePercent(40), usable: 4), quotaMeter("unread")]
        #expect(quota(meters, tightest: "7d").tightest?.id == "7d")
        #expect(quota(meters, tightest: "off").tightest?.value == "off")
        #expect(quota(meters, tightest: "missing").tightest?.id == "5h")
        #expect(quota(meters).tightest?.id == "5h")
        #expect(quota([meters[3], meters[0]]).tightest?.id == "unread")
        #expect(quota(meters).displayLabel == "profile")
        #expect(quota(meters, label: "work").displayLabel == "work")
        #expect(quota(meters, state: .unspecified).tightest?.id == "5h")
        let empty = quota([])
        #expect(empty.meters.isEmpty)
        for display in [empty, quota(meters, state: .unavailable)] {
            #expect(display.tightest == nil)
        }
        #expect(quota(meters, state: .unavailable).meters.map(\.id) == meters.map(\.id))
    }

    @Test func quotaTitlesAndRefills() throws {
        #expect(meterTitle(quotaMeter("5h")) == "5 hours")
        #expect(meterTitle(quotaMeter("7d")) == "week")
        var pool = quotaMeter("fable:7d")
        pool.poolTag = "fable"
        pool.durationMinutes = 10_080
        #expect(meterTitle(pool) == "week · fable")
        #expect(meterTitle(quotaMeter("codex:primary")) == "codex · primary")
        #expect(formatRefill(unixMs: 0, nowMs: 0).isEmpty)
        #expect(formatRefill(unixMs: 1, nowMs: 0) == "in 1m")
        #expect(formatRefill(unixMs: 7_800_000, nowMs: 0) == "in 2h 10m")
        var calendar = Calendar(identifier: .gregorian)
        calendar.timeZone = .current
        let thursday = try #require(calendar.date(from: DateComponents(year: 2026, month: 12, day: 17, hour: 9)))
        let stamp = Int64(thursday.timeIntervalSince1970 * 1_000)
        #expect(formatRefill(unixMs: stamp, nowMs: stamp - 86_400_000) == "thu 09:00")
    }
}
