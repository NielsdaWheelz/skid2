import Foundation

public struct UsageAccountID: Hashable, Sendable {
    public let provider: Skid_V1_Provider
    public let key: RawUTF8

    public init(_ provider: Skid_V1_Provider, _ key: String) {
        self.provider = provider
        self.key = RawUTF8(key)
    }
}

private func providerRank(_ provider: Skid_V1_Provider) -> Int {
    switch provider {
    case .claude: 0
    case .codex: 1
    case .agy: 2
    default: 3
    }
}

public func compareUsageAccount(_ providerA: Skid_V1_Provider, _ labelA: String, _ keyA: RawUTF8,
                                _ providerB: Skid_V1_Provider, _ labelB: String, _ keyB: RawUTF8) -> Bool {
    let a = providerRank(providerA), b = providerRank(providerB)
    if a != b { return a < b }
    let order = labelA.compare(labelB, options: [.caseInsensitive, .numeric], locale: Locale(identifier: "en_US_POSIX"))
    return order == .orderedSame ? keyA.raw.utf8.lexicographicallyPrecedes(keyB.raw.utf8) : order == .orderedAscending
}

public func canonicalLabel(for key: String, provider: Skid_V1_Provider, accounts: [Skid_V1_UsageAccount], fallback: String) -> String {
    let id = UsageAccountID(provider, key)
    return accounts.first { UsageAccountID($0.provider, $0.profileKey) == id }?.label ?? fallback
}

private let weekMs: Int64 = 604_800_000, hourMs: Int64 = 3_600_000, halfHourMs: Int64 = 1_800_000, staleMs: Int64 = 900_000

private extension Skid_V1_QuotaWindow {
    func active(_ now: Int64) -> Self? { resetsAtUnixMs == 0 || now < resetsAtUnixMs ? self : nil }
    var leftMilli: Int64 { 100_000 - Int64(usedMilliPercent) }
    var leftMs: Int64 { leftMilli * 6_048 }
    var length: Double { max(2, Double(leftMilli) * 0.00168) }
    var percent: String { leftMilli == 0 ? "0%" : leftMilli < 500 ? "<1%" : "\((leftMilli + 500) / 1000)%" }
}

private extension Skid_V1_UsageReading {
    func activeWindows(_ now: Int64) -> (Skid_V1_QuotaWindow?, Skid_V1_QuotaWindow?, Skid_V1_QuotaWindow?) {
        (hasWeek ? week.active(now) : nil, hasFiveHour ? fiveHour.active(now) : nil, hasFable ? fable.active(now) : nil)
    }
}

public enum UsageFiveMark: Equatable, Sendable { case none, spent, fill(Double) }
public enum UsageFableLine: Equatable, Sendable { case none, spent, ink(Double) }
public enum UsageBarArea: Equatable, Sendable {
    case empty
    case blocked(word: String)
    case weekly(solidPx: Double, markerPx: Double?, fable: UsageFableLine)
}

public struct UsageLedgerCell: Equatable, Sendable {
    public enum Tone: Sendable { case ink, mid, bad }
    public let text: String
    public let tone: Tone
    public let bold: Bool

    fileprivate init(_ text: String, _ tone: Tone = .ink, bold: Bool = false) {
        self.text = text
        self.tone = tone
        self.bold = bold
    }
    fileprivate static let missing = Self("—", .mid)
    fileprivate static let out = Self("out", .bad, bold: true)
}

public struct UsageLedgerRow: Equatable, Sendable {
    public let weekLeft, pace, weekResets, fableLeft, fiveLeft, fiveResets, readAge: UsageLedgerCell
    public var cells: [UsageLedgerCell] { [weekLeft, pace, weekResets, fableLeft, fiveLeft, fiveResets, readAge] }
    public static let headings = ["week left", "pace", "resets", "fable left", "5h left", "resets", "read"]
    public var spokenSummary: String {
        zip(Self.headings, cells).compactMap { title, cell in
            cell.text.isEmpty || cell.text == "—" ? nil : "\(title) \(cell.text)"
        }.joined(separator: ", ")
    }
}

private func pace(_ week: Skid_V1_QuotaWindow?, _ now: Int64) -> UsageLedgerCell {
    guard let w = week else { return .missing }
    if w.leftMilli == 0 { return .out }
    let remaining = w.resetsAtUnixMs - now
    guard w.resetsAtUnixMs > 0, remaining <= weekMs else { return .missing }
    let diff = w.leftMs - remaining
    let hours = (abs(diff) + halfHourMs) / hourMs
    if hours == 0 { return .init("on pace") }
    let duration = hours < 24 ? "\(hours)h" : hours % 24 == 0 ? "\(hours / 24)d" : "\(hours / 24)d \(hours % 24)h"
    return .init((diff > 0 ? "spare " : "short ") + duration, bold: diff < 0)
}

private func limitLeft(_ window: Skid_V1_QuotaWindow?) -> UsageLedgerCell {
    guard let window else { return .missing }
    return window.leftMilli == 0 ? .out : .init(window.percent)
}

private func resetText(_ window: Skid_V1_QuotaWindow?, calendar: Calendar, weekday: Bool) -> String? {
    guard let ms = window?.resetsAtUnixMs, ms > 0 else { return nil }
    let date = Date(timeIntervalSince1970: Double(((ms + 59_999) / 60_000) * 60))
    let time = String(format: "%02d:%02d", calendar.component(.hour, from: date), calendar.component(.minute, from: date))
    if !weekday { return time }
    let days = ["sun", "mon", "tue", "wed", "thu", "fri", "sat"]
    return days[calendar.component(.weekday, from: date) - 1] + " " + time
}

public struct UsageFooterRow: Equatable, Sendable {
    public let id: UsageAccountID
    public let label: String
    public let fiveMark: UsageFiveMark
    public let barArea: UsageBarArea
    public let isStale: Bool
    public let ledger: UsageLedgerRow

    public init(_ account: Skid_V1_UsageAccount, nowUnixMs now: Int64, calendar: Calendar = .autoupdatingCurrent) {
        id = UsageAccountID(account.provider, account.profileKey)
        label = account.label
        let r = account.reading
        let (week, five, fable) = r.activeWindows(now)
        let anyActive = week != nil || five != nil || fable != nil
        let age = anyActive && r.readAtUnixMs > 0 ? now - r.readAtUnixMs : nil
        isStale = (age ?? 0) >= staleMs
        let ageText = age.map { a in
            a < 60_000 ? "now" : a < hourMs ? "\(a / 60_000)m" : a < 86_400_000 ? "\(a / hourMs)h" : "\(a / 86_400_000)d"
        } ?? "—"
        let weekTime = resetText(week, calendar: calendar, weekday: true)
        let fiveTime = resetText(five, calendar: calendar, weekday: false)
        ledger = UsageLedgerRow(
            weekLeft: week.map { .init($0.percent) } ?? .missing, pace: pace(week, now),
            weekResets: weekTime.map { .init($0) } ?? .missing, fableLeft: limitLeft(fable), fiveLeft: limitLeft(five),
            fiveResets: .init(fiveTime ?? ""), readAge: .init(ageText, isStale ? .ink : .mid, bold: isStale))
        fiveMark = five.map { $0.leftMilli == 0 ? .spent : .fill(max(1, Double($0.leftMilli) * 0.00012)) } ?? .none

        switch (week?.leftMilli == 0 ? week : nil, five?.leftMilli == 0 ? five : nil) {
        case (let w?, let f?):
            if let weekTime, let fiveTime {
                barArea = .blocked(word: f.resetsAtUnixMs > w.resetsAtUnixMs ? "5h back \(fiveTime)" : "back \(weekTime)")
            } else { barArea = .blocked(word: "out") }
        case (_?, nil):
            barArea = .blocked(word: weekTime.map { "back " + $0 } ?? "out")
        case (nil, _?):
            barArea = .blocked(word: fiveTime.map { "5h back " + $0 } ?? "5h out")
        case (nil, nil):
            guard let week else { barArea = .empty; return }
            let marker = week.resetsAtUnixMs > 0 ? min(168, Double(week.resetsAtUnixMs - now) / Double(hourMs)) : nil
            let line = fable.map { f -> UsageFableLine in
                if f.leftMilli == 0 { return .spent }
                let remaining = (f.resetsAtUnixMs > 0 ? f.resetsAtUnixMs : week.resetsAtUnixMs) - now
                return remaining <= weekMs && f.leftMs < remaining ? .ink(f.length) : .none
            } ?? .none
            barArea = .weekly(solidPx: week.length, markerPx: marker, fable: line)
        }
    }
}

public struct UsageFooterSnapshot: Equatable, Sendable {
    public let rows: [UsageFooterRow]
    public let notices: [String]

    public init(accounts: [Skid_V1_UsageAccount], notices: [String], nowUnixMs: Int64, calendar: Calendar = .autoupdatingCurrent) {
        self.notices = notices
        rows = accounts.map { UsageFooterRow($0, nowUnixMs: nowUnixMs, calendar: calendar) }.sorted {
            compareUsageAccount($0.id.provider, $0.label, $0.id.key, $1.id.provider, $1.label, $1.id.key)
        }
    }
}

public struct UsageFooterMetrics: Equatable, Sendable {
    public let noticesBottom, viewportHeight, documentHeight, regionHeight, totalHeight: Int
}

public func usageFooterMetrics(noticeCount: Int, accountCount: Int) -> UsageFooterMetrics {
    if accountCount == 0 {
        return .init(noticesBottom: 0, viewportHeight: 0, documentHeight: 0, regionHeight: 0,
                     totalHeight: noticeCount == 0 ? 0 : 18 + 20 * noticeCount)
    }
    let notices = noticeCount == 0 ? 0 : 8 + 20 * noticeCount
    let document = 17 * accountCount, viewport = min(document, 102)
    return .init(noticesBottom: notices, viewportHeight: viewport, documentHeight: document,
                 regionHeight: 12 + viewport, totalHeight: notices + 12 + viewport)
}

public enum UsageLedgerMode: Equatable, Sendable {
    case none, single(Int), all(hovered: Int?)
}

public func resolveUsageLedger(rowCount: Int, hoveredRow: Int?, optionHeld: Bool) -> UsageLedgerMode {
    guard rowCount > 0 else { return .none }
    return optionHeld ? .all(hovered: hoveredRow) : hoveredRow.map(UsageLedgerMode.single) ?? .none
}

public func nextUsageTickMs(accounts: [Skid_V1_UsageAccount], nowUnixMs now: Int64) -> Int64 {
    var next = now + 60_000
    for account in accounts {
        let r = account.reading
        let (week, five, fable) = r.activeWindows(now)
        let active = [week, five, fable].compactMap { $0 }
        for w in active where w.resetsAtUnixMs > now { next = min(next, w.resetsAtUnixMs) }
        if !active.isEmpty && r.readAtUnixMs > 0 {
            let staleAt = r.readAtUnixMs + staleMs
            if staleAt > now { next = min(next, staleAt) }
        }
    }
    return next
}

public func snapLeftEdge(_ x: Double, scale: Double) -> Double { floor(x * scale + 0.5) / scale }
public func markerWidth(scale: Double) -> Double { scale < 1.5 ? 2 : 1.5 }
