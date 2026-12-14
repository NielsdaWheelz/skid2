import Foundation
import UniformTypeIdentifiers

public enum ActionKind: Sendable { case start, send, answer, rename, cancel, close }

public struct ActionFailure: LocalizedError, Equatable, Sendable {
    public let message: String
    public let conflictingSessionID: String?
    public var errorDescription: String? { message }

    public init(message: String, conflictingSessionID: String? = nil) {
        self.message = message
        self.conflictingSessionID = conflictingSessionID
    }
}

public func describeError(_ error: Error, action: ActionKind, hostID: String, provider: Skid_V1_Provider,
                          profileKey: String, nativeID: String, sessions: [String: Skid_V1_Session]) -> ActionFailure {
    let host = hostID.isEmpty ? "host" : hostID
    let deadline: Bool
    switch error {
    case SkidError.refusal(.writerInUse, _):
        let owner = sessions.values.first {
            !nativeID.isEmpty && !$0.isTerminal && $0.hostID == hostID && $0.provider == provider
                && $0.profileKey == profileKey && $0.nativeID == nativeID
        }
        return .init(message: "conversation is already open in another session.", conflictingSessionID: owner?.sessionID)
    case SkidError.refusal(let code, let raw):
        let suffix = raw.firstRange(of: /(?i)(?:(?:unique|check|not null|foreign key) )?constraint failed/)
        let detail = suffix.map { raw[..<$0.lowerBound].trimmingCharacters(in: CharacterSet(charactersIn: ": \t\n")) }
            ?? raw.trimmingCharacters(in: .whitespacesAndNewlines)
        func detailOr(_ fallback: String) -> String { detail.isEmpty ? fallback : detail }
        let messages: [Skid_V1_RefusalCode: String] = [
            .hostOffline: "\(host) is offline. nothing was sent.",
            .sessionClosing: "this session is closing. nothing was sent.", .sessionEnded: "this session has ended.",
            .interactionNotPending: "this request was already settled.", .hasChildren: "this session has live child sessions.",
            .permissionDenied: "permission denied by hub.", .notFound: "the hub no longer has this session.",
            .limitExceeded: action == .start ? "tree limit reached (4 levels or 16 live sessions)." : detailOr("session command queue is full."),
            .unauthenticated: detailOr("not authenticated with hub."), .invalidArgument: detailOr("invalid request."),
            .providerError: detailOr("provider error."), .spawnFailed: detailOr("session failed to start."),
        ]
        return .init(message: messages[code] ?? detailOr("hub request failed."))
    case SkidError.rpc(code: "deadline_exceeded", message: _): deadline = true
    case let urlError as URLError where [.timedOut, .networkConnectionLost, .notConnectedToInternet,
                                        .cannotFindHost, .cannotConnectToHost, .dnsLookupFailed].contains(urlError.code): deadline = false
    default: return .init(message: error.localizedDescription)
    }
    let message = switch action {
    case .start: deadline ? "start timed out on \(host); session failed." : "start unconfirmed; check the session list before trying again."
    case .send, .answer: "delivery unconfirmed\(deadline ? " from " + host : ""); sending again may duplicate it."
    default: deadline ? "request timed out." : error.localizedDescription
    }
    return .init(message: message)
}

public func permissionOptionLabel(_ option: Skid_V1_PermissionOption) -> String {
    let label = option.label.trimmingCharacters(in: .whitespacesAndNewlines)
    if !label.isEmpty && !label.hasPrefix("{") && !label.hasPrefix("[") {
        return ["accept": "allow", "acceptForSession": "allow for session", "decline": "deny"][label] ?? label
    }
    let object = (try? JSONSerialization.jsonObject(with: Data(label.utf8))) as? [String: Any]
    func amendment(_ key: String) -> [String: Any]? { object?[key] as? [String: Any] }
    if let args = amendment("acceptWithExecpolicyAmendment")?["execpolicy_amendment"] as? [String], !args.isEmpty {
        return "always allow " + args.joined(separator: " ")
    }
    if let rule = amendment("applyNetworkPolicyAmendment")?["network_policy_amendment"] as? [String: Any],
       let action = rule["action"] as? String, ["allow", "deny"].contains(action),
       let host = rule["host"] as? String, !host.isEmpty {
        return "always \(action) \(host)"
    }
    let byKind: [Skid_V1_PermissionOptionKind: String] = [
        .allowOnce: "allow once", .allowAlways: "always allow", .rejectOnce: "deny once", .rejectAlways: "always deny",
    ]
    return byKind[option.optionKind] ?? "choose"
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

public let maxAttachmentCount = 8
public let maxAttachmentBytes = 12 << 20

public struct AttachmentDraft: Identifiable, Equatable, Sendable {
    public let id = UUID()
    public let filename: String
    public let mimeType: String
    public let data: Data
    public var sizeBytes: Int { data.count }
}

private let sizeFailure = ActionFailure(message: "attachments exceed 12 mib total.")

private func checkedAttachment(_ currentCount: Int, _ currentBytes: Int, load: (Int) throws -> AttachmentDraft)
    -> Result<AttachmentDraft, ActionFailure> {
    guard currentCount < maxAttachmentCount else { return .failure(.init(message: "at most 8 attachments per message.")) }
    guard (0...maxAttachmentBytes).contains(currentBytes) else { return .failure(sizeFailure) }
    let remaining = maxAttachmentBytes - currentBytes
    do {
        let draft = try load(remaining)
        return draft.sizeBytes <= remaining ? .success(draft) : .failure(sizeFailure)
    } catch { return .failure(.init(message: error.localizedDescription)) }
}

public func loadAttachment(from url: URL, currentCount: Int, currentBytes: Int) -> Result<AttachmentDraft, ActionFailure> {
    checkedAttachment(currentCount, currentBytes) { remaining in
        let target = url.resolvingSymlinksInPath()
        let info = try target.resourceValues(forKeys: [.isRegularFileKey, .fileSizeKey])
        guard info.isRegularFile == true else { throw ActionFailure(message: "choose a regular file.") }
        guard let size = info.fileSize else { throw ActionFailure(message: "could not determine file size.") }
        guard size <= remaining else { throw sizeFailure }
        let type = (try? target.resourceValues(forKeys: [.contentTypeKey]).contentType) ?? UTType(filenameExtension: target.pathExtension)
        let file = try FileHandle(forReadingFrom: target)
        defer { try? file.close() }
        let data = try file.read(upToCount: remaining + 1) ?? Data()
        guard data.count >= size else { throw ActionFailure(message: "could not read the complete file.") }
        return .init(filename: url.lastPathComponent, mimeType: type?.preferredMIMEType ?? "application/octet-stream", data: data)
    }
}

public func makeImageAttachment(pngData: Data, filename: String = "image.png", currentCount: Int,
                                currentBytes: Int) -> Result<AttachmentDraft, ActionFailure> {
    checkedAttachment(currentCount, currentBytes) { _ in
        .init(filename: filename, mimeType: "image/png", data: pngData)
    }
}

public func liveDescendantCount(of sessionID: String, in sessions: [String: Skid_V1_Session]) -> Int {
    let children = Dictionary(grouping: sessions.values, by: \.parentID)
    func count(_ id: String) -> Int {
        (children[id] ?? []).reduce(0) { $0 + ($1.isTerminal ? 0 : 1) + count($1.sessionID) }
    }
    return count(sessionID)
}
