import Foundation
import Observation
import SwiftProtobuf

public enum DeliveryState: Equatable, Sendable {
    case idle, sending, refused(String), uncertain(hostID: String)

    public var isUncertain: Bool { if case .uncertain = self { true } else { false } }
}

public enum AttachmentEntry: Identifiable, Equatable, Sendable {
    case reading(id: UUID, filename: String)
    case ready(id: UUID, upload: Skid_V1_AttachmentUpload)

    public var id: UUID {
        switch self { case .reading(let id, _), .ready(let id, _): id }
    }

    public var isReading: Bool { if case .reading = self { true } else { false } }
}

public enum AttachmentLimits {
    public static let files = 8
    public static let bytes = 12 << 20

    public static func remainingBytes(in entries: [AttachmentEntry]) -> Int {
        entries.reduce(bytes) { remaining, entry in
            if case .ready(_, let upload) = entry { remaining - upload.data.count } else { remaining }
        }
    }
}

public struct ComposerBuffer: Sendable {
    public private(set) var text = ""
    public private(set) var attachments: [AttachmentEntry] = []
    public var delivery: DeliveryState = .idle

    public init() {}

    public var isReady: Bool {
        delivery != .sending && !delivery.isUncertain &&
        (!text.trimmingCharacters(in: .whitespacesAndNewlines).isEmpty || !attachments.isEmpty) &&
        !attachments.contains(where: \.isReading)
    }

    public mutating func edit(text: String) {
        guard delivery != .sending, !text.utf8.elementsEqual(self.text.utf8) else { return }
        self.text = text
        delivery = .idle
    }

    public mutating func enqueueAttachment(id: UUID, named filename: String) -> Bool {
        guard delivery != .sending, attachments.count < AttachmentLimits.files else { return false }
        attachments.append(.reading(id: id, filename: filename))
        return true
    }

    // Deleting a reading chip must not let its completion replace the next one, even with the same name.
    public mutating func finishAttachment(id: UUID, upload: Skid_V1_AttachmentUpload?) -> Bool {
        guard let index = attachments.firstIndex(where: \.isReading),
              case .reading(id, _) = attachments[index] else { return false }
        guard let upload, upload.data.count <= AttachmentLimits.remainingBytes(in: attachments) else {
            attachments.remove(at: index)
            return false
        }
        attachments[index] = .ready(id: id, upload: upload)
        delivery = .idle
        return true
    }

    public mutating func removeAttachment(id: UUID) {
        guard delivery != .sending, let index = attachments.firstIndex(where: { $0.id == id }) else { return }
        if case .ready = attachments.remove(at: index) { delivery = .idle }
    }
}

public func classifySendError(_ error: Error, hostID: String) -> DeliveryState {
    guard case let SkidError.refusal(code, detail) = error else { return .uncertain(hostID: hostID) }
    switch code {
    case .invalidArgument, .notFound, .permissionDenied, .unauthenticated, .limitExceeded,
         .sessionClosing, .sessionEnded, .spawnFailed: return .refused(detail)
    default: return .uncertain(hostID: hostID)
    }
}

public func classifyAnswerError(_ error: Error, hostID: String) -> String {
    if case let SkidError.refusal(code, detail) = error {
        switch code {
        case .interactionNotPending, .invalidArgument, .notFound, .permissionDenied, .unauthenticated,
             .limitExceeded, .sessionClosing, .sessionEnded: return detail
        default: break
        }
    }
    return "no receipt from \(hostID). the ask still stands."
}

public enum AnswerDelivery: Equatable, Sendable {
    case idle, sending(optionIndex: Int?), cancelling, failed(String)
    public var isSending: Bool {
        switch self {
        case .sending, .cancelling: true
        case .idle, .failed: false
        }
    }
}

public struct DraftManifest: Sendable {
    public var hostID = "", profileKey = "", cwd = ""
    public var createWorktree = false
    public var model = "", effort = "", parentID = ""

    public init() {}

    public func blockers(in hosts: [RawUTF8: Skid_V1_HostInfo], sessions: [String: Skid_V1_Session] = [:]) -> Set<DraftValidation> {
        let host = hosts[RawUTF8(hostID)]
        var issues: Set<DraftValidation> = []
        if host == nil { issues.insert(.missingHost) }
        else if host?.online == false { issues.insert(.offlineHost) }
        if let profile = host?.profiles.first(where: { $0.key.utf8.elementsEqual(profileKey.utf8) }) {
            if !profile.unavailableReason.isEmpty { issues.insert(.unavailableProfile) }
        } else { issues.insert(.missingProfile) }
        if cwd.isEmpty { issues.insert(.emptyCwd) }
        else if !(cwd.hasPrefix("/") || cwd == "~" || cwd.hasPrefix("~/")) || cwd.contains("\0") {
            issues.insert(.invalidCwd)
        }
        if !parentID.isEmpty, sessions[parentID]?.isOpen != true { issues.insert(.closedParent) }
        return issues
    }
}

public enum DraftValidation: Hashable, Sendable {
    case missingHost, offlineHost, missingProfile, unavailableProfile, emptyCwd, invalidCwd, closedParent
}

public struct StagedOverride: Sendable {
    public let model, effort: String
    public let overrides: (model: String, effort: String?)
    public var hasModelChange: Bool { !overrides.model.isEmpty }
    public var hasEffortChange: Bool { overrides.effort?.isEmpty == false }
    public var hasUserChanges: Bool { hasModelChange || hasEffortChange }
}

public func resolveStagedOverride(in profile: Skid_V1_ProfileInfo?, currentModel: String, currentEffort: String,
                                  stagedModel: String, stagedEffort: String, canChangeSettings: Bool) -> StagedOverride {
    let currentModel = currentModel.isEmpty ? profile?.defaultModel?.id ?? "" : currentModel
    let unchanged = StagedOverride(model: currentModel, effort: currentEffort, overrides: ("", nil))
    guard canChangeSettings else { return unchanged }
    let changingModel = !stagedModel.isEmpty && !stagedModel.utf8.elementsEqual(currentModel.utf8)
    let model = changingModel ? stagedModel : currentModel
    guard let target = profile?.model(model) else { return unchanged }
    if target.efforts.isEmpty {
        return StagedOverride(model: model, effort: "", overrides: (changingModel ? model : "", currentEffort.isEmpty ? nil : ""))
    }
    if changingModel {
        let requested = stagedEffort.isEmpty ? currentEffort : stagedEffort
        let level = target.preferredEffort(keeping: requested)
        return StagedOverride(model: stagedModel, effort: level, overrides: (stagedModel, level))
    }
    if !stagedEffort.isEmpty && !stagedEffort.utf8.elementsEqual(currentEffort.utf8) && target.supportsEffort(stagedEffort) {
        return StagedOverride(model: currentModel, effort: stagedEffort, overrides: ("", stagedEffort))
    }
    return unchanged
}

public struct RecallCursor: Equatable, Sendable {
    public enum Direction: Sendable { case older, newer }
    private let seq: Int64

    public static func move(_ direction: Direction, prompts: [(seq: Int64, text: String)], text: String, cursor: Self?)
        -> (text: String, cursor: Self?)? {
        guard text.isEmpty || cursor != nil else { return nil }
        let prompt: (seq: Int64, text: String)?
        switch (direction, cursor?.seq) {
        case (.older, nil): prompt = prompts.last
        case (.older, let seq?): prompt = prompts.last { $0.seq < seq }
        case (.newer, nil): return nil
        case (.newer, let seq?):
            prompt = prompts.first { $0.seq > seq }
            if prompt == nil { return ("", nil) }
        }
        return prompt.map { ($0.text, Self(seq: $0.seq)) }
    }
}

public func interactionKey(_ card: Skid_V1_Interaction) -> String {
    "interaction:\(card.sessionID):\(card.providerRequestID)"
}

public struct QuestionItemSelection: Equatable, Sendable {
    public enum Choice: Hashable, Sendable { case option(Int), other }
    public var selected: Set<Choice>
    public var otherText: String

    public init(selected: Set<Choice> = [], otherText: String = "") {
        self.selected = selected
        self.otherText = otherText
    }
}

public func hasCollidingItemIDs(_ prompt: Skid_V1_QuestionPrompt) -> Bool {
    Set(prompt.items.map(\.id)).count != prompt.items.count
}

@MainActor @Observable public final class InteractionDraft {
    public let interaction: Skid_V1_Interaction
    public var answers: [String: QuestionItemSelection] = [:]
    public var delivery: AnswerDelivery = .idle

    public init(interaction: Skid_V1_Interaction) { self.interaction = interaction }

    public var questionAnswers: Skid_V1_QuestionAnswerMap? {
        guard case .question(let prompt) = interaction.kind, !hasCollidingItemIDs(prompt) else { return nil }
        var result = Skid_V1_QuestionAnswerMap()
        for item in prompt.items {
            guard let selection = answers[item.id] else { return nil }
            var values = item.options.indices.filter { selection.selected.contains(.option($0)) }.map { item.options[$0].value }
            if item.options.isEmpty || (item.allowOther && selection.selected.contains(.other)) {
                guard !selection.otherText.trimmingCharacters(in: .whitespacesAndNewlines).isEmpty else { return nil }
                values.append(selection.otherText)
            }
            guard !values.isEmpty, item.multiSelect || values.count == 1 else { return nil }
            result.answers[item.id] = .with { $0.values = values }
        }
        return result
    }
}
