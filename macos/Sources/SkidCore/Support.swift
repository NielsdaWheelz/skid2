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
        guard let percent else { return "usage unavailable" }
        let format = FloatingPointFormatStyle<Double>.number.locale(Locale(identifier: "en_US_POSIX"))
            .precision(.fractionLength(0...1)).rounded(rule: .toNearestOrAwayFromZero)
        return isEmpty ? "0%" : percent.formatted(format) + "%"
    }
    public var isLow: Bool { (percent ?? .infinity) <= 25 }
    public var isEmpty: Bool { (percent ?? .infinity) < 0.05 }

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

public func providerName(_ provider: Skid_V1_Provider) -> String {
    switch provider {
    case .codex: "codex"
    case .claude: "claude"
    case .agy: "agy"
    default: "unknown"
    }
}

public func shortPath(_ path: String) -> String {
    for prefix in ["/Users/", "/home/"] where path.hasPrefix(prefix) {
        let rest = path.dropFirst(prefix.count)
        return "~" + rest.drop(while: { $0 != "/" })
    }
    return path
}

public func waitingWord(for interaction: Skid_V1_Interaction?) -> String {
    switch interaction?.kind {
    case .question: "question"
    case .planExit: "plan"
    default: "allow?"
    }
}

public func formatElapsed(seconds: Int) -> String {
    let seconds = max(0, seconds)
    return String(format: "%d:%02d", seconds / 60, seconds % 60)
}

public extension Skid_V1_ProfileInfo {
    var displayLabel: String { label.isEmpty ? key : label }
    var defaultModel: Skid_V1_ModelInfo? { models.first(where: \.isDefault) ?? models.first }
    func model(_ id: String) -> Skid_V1_ModelInfo? { models.first { $0.id.utf8.elementsEqual(id.utf8) } }
}

public extension Skid_V1_ModelInfo {
    func supportsEffort(_ effort: String) -> Bool { efforts.contains { $0.utf8.elementsEqual(effort.utf8) } }

    func preferredEffort(keeping effort: String = "") -> String {
        if supportsEffort(effort) { return effort }
        let defaults = defaultEffort.isEmpty ? ["high", "medium"] : [defaultEffort]
        return defaults.first(where: supportsEffort) ?? efforts.first ?? ""
    }
}

public func sanitizeTitleInput(_ input: String) -> String {
    let scalars = input.unicodeScalars.filter {
        $0.properties.generalCategory != .control && !$0.properties.isBidiControl && $0 != "\u{2028}" && $0 != "\u{2029}"
    }
    let trimmed = String(scalars).trimmingCharacters(in: .whitespacesAndNewlines)
    var title = trimmed.unicodeScalars.prefix(120)
    while title.last == "\u{200d}" { title.removeLast() }
    return String(title)
}

public func httpURL(_ raw: String) -> URL? {
    guard let url = URL(string: raw.trimmingCharacters(in: .whitespacesAndNewlines), encodingInvalidCharacters: false),
          ["http", "https"].contains(url.scheme?.lowercased()), let host = url.host, !host.isEmpty else { return nil }
    return url
}

public extension Skid_V1_QuotaMeter {
    var percent: Double? {
        if hasUsablePercent { return Double(usablePercent) }
        guard case .sharePercent(let share) = balance.kind, share.isFinite else { return nil }
        return share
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

public func isLocalHost(_ hostID: String, hosts: [RawUTF8: Skid_V1_HostInfo], localMachineID: String, localHostName: String) -> Bool {
    if let host = hosts[RawUTF8(hostID)], !host.machineID.isEmpty {
        return host.machineID == localMachineID
    }
    guard !hostID.isEmpty else { return false }
    func name(_ host: String) -> String { host.lowercased().replacing(/\.local\.?$|\.$/, with: "") }
    return name(hostID) == name(localHostName)
}

public func shellQuote(_ value: String) -> String {
    "'" + value.replacingOccurrences(of: "'", with: "'\\''", options: .literal) + "'"
}

private let invalidSSHCharacters = CharacterSet(charactersIn: "\0\r\n")

public func validSSHHost(_ host: String) -> Bool {
    !host.isEmpty && host == host.trimmingCharacters(in: .whitespacesAndNewlines) && host.rangeOfCharacter(from: invalidSSHCharacters) == nil
}

private func validRemoteDirectory(_ dir: String) -> Bool {
    dir.hasPrefix("/") && dir.rangeOfCharacter(from: invalidSSHCharacters) == nil
}

public func remoteSSHDirectory(dir: String) -> String {
    guard validRemoteDirectory(dir) else { return "" }
    let b64 = Data(dir.utf8).base64EncodedString()
    return #"sh -c 'd=$(printf %s "$1" | base64 -d) && cd -- "$d"; exec "${SHELL:-sh}" -l' _ \#(b64)"#
}

public func remoteJetBrainsProject(host: String, projectDir: String, productCode: String?) -> URL? {
    guard validSSHHost(host), validRemoteDirectory(projectDir) else { return nil }
    var components = URLComponents()
    components.scheme = "jetbrains"
    components.host = "gateway"
    components.path = "/ssh/environment"
    var items = [URLQueryItem(name: "h", value: host), URLQueryItem(name: "launchIde", value: "true")]
    if let productCode, !productCode.isEmpty, !["IC", "PC", "AI"].contains(productCode) {
        items.append(URLQueryItem(name: "ideHint", value: productCode))
    }
    items.append(URLQueryItem(name: "projectHint", value: projectDir))
    components.queryItems = items
    components.percentEncodedQuery = components.percentEncodedQuery?.replacingOccurrences(of: "+", with: "%2B")
    return components.url
}
