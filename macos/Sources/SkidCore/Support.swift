import Foundation

public struct QuotaDisplayRow: Sendable {
    public let label: String
    private let meter: Skid_V1_QuotaMeter?

    public init(_ quota: Skid_V1_ProfileQuota) {
        label = quota.displayLabel
        meter = quota.tightest
    }

    public var percent: Double? { meter?.percent }
    public var value: String {
        if let meter, meter.percent != nil { meter.value } else { "usage unavailable" }
    }
    public var isLow: Bool { (percent ?? .infinity) <= 25 }
    public var isEmpty: Bool { meter?.tone == .empty }

    public func refillDuration(nowMs: Int64) -> String? {
        guard isLow, case .atUnixMs(let at) = meter?.refill.kind, at > nowMs else { return nil }
        let minutes = max(1, (at - nowMs) / 60_000)
        if minutes < 60 { return "\(minutes)m" }
        if minutes < 1440 { return "\(minutes / 60)h \(minutes % 60)m" }
        return "\(minutes / 1440)d \(minutes / 60 % 24)h"
    }
}

public func offlineHostIDs(_ hosts: [RawUTF8: Skid_V1_HostInfo]) -> [String] {
    hosts.values.filter { !$0.online }.map(\.hostID).sorted { $0.utf8.lexicographicallyPrecedes($1.utf8) }
}

public func shouldCommitRename(text: String, original: String) -> Bool {
    (text.isEmpty && !original.isEmpty) || sanitizeTitleInput(text) != sanitizeTitleInput(original)
}

public func splitDiffPath(_ path: RawUTF8) -> (directory: Substring, filename: Substring) {
    let raw = path.raw
    let utf8 = raw.utf8
    let search = utf8.last == 0x2F ? utf8.dropLast() : utf8[...]
    let start = search.lastIndex(of: 0x2F).map { utf8.index(after: $0) } ?? raw.startIndex
    return (raw[..<start], raw[start...])
}
