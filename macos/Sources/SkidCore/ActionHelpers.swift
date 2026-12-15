import Foundation
import UniformTypeIdentifiers

public enum ActionKind: Sendable { case start, send, answer, control }

public extension Skid_V1_ProfileInfo {
    var displayLabel: String { label.isEmpty ? key : label }
    var defaultModel: Skid_V1_ModelInfo? { models.first(where: \.isDefault) ?? models.first }
    func model(_ id: String) -> Skid_V1_ModelInfo? { models.first { $0.id == id } }
}

public extension Skid_V1_ModelInfo {
    func preferredEffort(keeping effort: String = "") -> String {
        if efforts.contains(effort) { return effort }
        let defaults = defaultEffort.isEmpty ? ["high", "medium"] : [defaultEffort]
        return defaults.first(where: efforts.contains) ?? efforts.first ?? ""
    }
}

public func modelSelection(in profile: Skid_V1_ProfileInfo?, current: String, currentEffort: String = "",
                           model: String, effort: String) -> (model: String, effort: String, overrides: (model: String, effort: String)) {
    if let target = profile?.model(model) {
        let level = target.preferredEffort(keeping: effort)
        return (model, level, (model, level))
    }
    if let target = profile?.model(current) {
        if model.isEmpty && target.efforts.contains(effort) { return (current, effort, ("", effort)) }
        if !currentEffort.isEmpty && !target.efforts.contains(currentEffort) {
            let level = target.preferredEffort()
            return (current, level, ("", level))
        }
    }
    return (current, currentEffort, ("", ""))
}

public func describeError(_ error: Error, action: ActionKind, hostID: String) -> String {
    let host = hostID.isEmpty ? "host" : hostID
    let deadline: Bool
    switch error {
    case SkidError.refusal(let code, let raw):
        let detail = raw.trimmingCharacters(in: .whitespacesAndNewlines)
        func detailOr(_ fallback: String) -> String { detail.isEmpty ? fallback : detail }
        switch code {
        case .hostOffline:
            switch action {
            case .start: return "\(host) is offline. nothing was sent."
            case .send, .answer: return "\(host) went offline; delivery is uncertain — check the transcript before resending."
            case .control: return "\(host) is offline."
            }
        case .sessionClosing: return "this session is closing. nothing was sent."
        case .sessionEnded: return detailOr("this session has ended.")
        case .interactionNotPending: return "this request is already settled or being answered."
        case .hasChildren: return "this session has live child sessions."
        case .permissionDenied: return "permission denied by hub."
        case .notFound: return "the hub no longer has this session."
        case .limitExceeded: return action == .start ? "tree limit reached (4 levels or 16 live sessions)." : detailOr("session command queue is full.")
        case .unauthenticated: return detailOr("not authenticated with hub.")
        case .invalidArgument: return detailOr("invalid request.")
        case .providerError: return detailOr("provider error.")
        case .spawnFailed: return detailOr("session failed to start.")
        default: return detailOr("hub request failed.")
        }
    case SkidError.rpc(code: "deadline_exceeded", message: _): deadline = true
    case let urlError as URLError where [.timedOut, .networkConnectionLost, .notConnectedToInternet,
                                        .cannotFindHost, .cannotConnectToHost, .dnsLookupFailed].contains(urlError.code): deadline = false
    default: return error.localizedDescription
    }
    return switch action {
    case .start: deadline ? "start timed out on \(host); session failed." : "start unconfirmed; check the session list before trying again."
    case .send, .answer: "delivery unconfirmed\(deadline ? " from " + host : ""); sending again may duplicate it."
    case .control: deadline ? "request timed out." : error.localizedDescription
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

public struct AttachmentDraft: Identifiable, Sendable {
    public let id = UUID()
    public let upload: Skid_V1_AttachmentUpload
}

private struct AttachmentError: LocalizedError {
    let message: String
    var errorDescription: String? { message }
}

private let sizeFailure = AttachmentError(message: "attachments exceed 12 mib total.")

private func remainingBytes(_ count: Int, _ bytes: Int) throws -> Int {
    guard count < 8 else { throw AttachmentError(message: "at most 8 attachments per message.") }
    return (12 << 20) - bytes
}

public func loadAttachment(from url: URL, currentCount: Int, currentBytes: Int) throws -> AttachmentDraft {
    let remaining = try remainingBytes(currentCount, currentBytes)
    let target = url.resolvingSymlinksInPath()
    let info = try target.resourceValues(forKeys: [.isRegularFileKey, .fileSizeKey])
    guard info.isRegularFile == true else { throw AttachmentError(message: "choose a regular file.") }
    guard let size = info.fileSize else { throw AttachmentError(message: "could not determine file size.") }
    guard size <= remaining else { throw sizeFailure }
    let type = (try? target.resourceValues(forKeys: [.contentTypeKey]).contentType) ?? UTType(filenameExtension: target.pathExtension)
    let file = try FileHandle(forReadingFrom: target)
    defer { try? file.close() }
    let data = try file.read(upToCount: remaining + 1) ?? Data()
    guard data.count >= size else { throw AttachmentError(message: "could not read the complete file.") }
    guard data.count <= remaining else { throw sizeFailure }
    return AttachmentDraft(upload: .with {
        $0.filename = url.lastPathComponent
        $0.mimeType = type?.preferredMIMEType ?? "application/octet-stream"
        $0.data = data
    })
}

public func makeImageAttachment(pngData: Data, currentCount: Int, currentBytes: Int) throws -> AttachmentDraft {
    guard pngData.count <= (try remainingBytes(currentCount, currentBytes)) else { throw sizeFailure }
    return AttachmentDraft(upload: .with { $0.filename = "image.png"; $0.mimeType = "image/png"; $0.data = pngData })
}

public func hasLiveDescendants(of sessionID: String, in sessions: [String: Skid_V1_Session]) -> Bool {
    sessions.values.contains { child in
        child.parentID == sessionID && (!child.isTerminal || hasLiveDescendants(of: child.sessionID, in: sessions))
    }
}
