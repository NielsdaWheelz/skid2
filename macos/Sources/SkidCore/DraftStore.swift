import CryptoKit
import Foundation

// Only completed reads have bytes in custody. The UUID survives transfers and relaunch.
extension ComposerBuffer: Codable {
    private struct Blob: Codable {
        let id: UUID
        let filename, mimeType: String
    }
    private enum CodingKeys: CodingKey { case text, attachments }
    static let blobDirectory = CodingUserInfoKey(rawValue: "blobDirectory")!

    public func encode(to encoder: Encoder) throws {
        var values = encoder.container(keyedBy: CodingKeys.self)
        try values.encode(text, forKey: .text)
        let files = attachments.compactMap { entry -> Blob? in
            guard case .ready(let id, let upload) = entry else { return nil }
            return Blob(id: id, filename: upload.filename, mimeType: upload.mimeType)
        }
        try values.encode(files, forKey: .attachments)
    }

    public init(from decoder: Decoder) throws {
        let values = try decoder.container(keyedBy: CodingKeys.self)
        self.init(text: try values.decode(String.self, forKey: .text))
        for blob in try values.decode([Blob].self, forKey: .attachments) {
            guard let directory = decoder.userInfo[Self.blobDirectory] as? URL else { throw CocoaError(.fileNoSuchFile) }
            let bytes = try Data(contentsOf: directory.appending(path: blob.id.uuidString), options: .mappedIfSafe)
            attachments.append(.ready(id: blob.id, upload: .with {
                $0.filename = blob.filename; $0.mimeType = blob.mimeType; $0.data = bytes
            }))
        }
    }

    public var uploads: [Skid_V1_AttachmentUpload] {
        attachments.compactMap { if case .ready(_, let file) = $0 { file } else { nil } }
    }

    public var preview: String {
        let words = text.drop(while: \.isWhitespace).prefix(80).split(whereSeparator: \.isWhitespace)
        return words.isEmpty ? "[attachment]" : words.joined(separator: " ")
    }

    public var startingPromptText: String? {
        if !text.trimmingCharacters(in: .whitespacesAndNewlines).isEmpty { return text }
        return attachments.isEmpty ? nil : preview
    }
}

public struct NewSessionComposer: Codable, Sendable {
    public var buffer = ComposerBuffer(), manifest = DraftManifest()
    public init() {}
    public var isEmpty: Bool { buffer.text.isEmpty && buffer.attachments.isEmpty && manifest == DraftManifest() }
}

public struct SessionComposer: Codable, Sendable {
    public var buffer: ComposerBuffer
    public var stagedModel: String
    public var stagedEffort: String?
    public var recallCursor: RecallCursor?
    private enum CodingKeys: CodingKey { case buffer, stagedModel, stagedEffort }

    public init(buffer: ComposerBuffer = .init(), stagedModel: String = "", stagedEffort: String? = nil) {
        self.buffer = buffer
        self.stagedModel = stagedModel
        self.stagedEffort = stagedEffort
    }

    public var isEmpty: Bool {
        buffer.text.isEmpty && buffer.attachments.isEmpty && stagedModel.isEmpty && stagedEffort == nil
    }
}

public enum SubmittedDraft: Codable, Sendable {
    case start(NewSessionComposer)
    case message(String, SessionComposer)

    public var sessionID: String? {
        if case .message(let id, _) = self { id } else { nil }
    }
    public var buffer: ComposerBuffer {
        switch self { case .start(let draft): draft.buffer; case .message(_, let draft): draft.buffer }
    }
}

public struct OutboxEntry: Codable, Sendable {
    public let draft: SubmittedDraft
    public fileprivate(set) var startedSessionID: String?
    public fileprivate(set) var localError: String?
    // Navigation belongs to this connection. A relaunched app has a different visit zero.
    public fileprivate(set) var visit: Int?
    private enum CodingKeys: CodingKey { case draft, startedSessionID, localError }
}

// Commit new bytes, then replace the single ownership record, then release dead bytes.
// Transfers wait for commit. Editor changes stay in memory even when persistence fails.
@MainActor public final class DraftStore {
    private struct State: Codable {
        var newDraft = NewSessionComposer()
        var sessionDrafts: [String: SessionComposer] = [:]
        var outbox: [String: OutboxEntry] = [:]

        var blobs: [UUID: Data] {
            var files: [UUID: Data] = [:]
            for buffer in [newDraft.buffer] + sessionDrafts.values.map(\.buffer) + outbox.values.map(\.draft.buffer) {
                for case .ready(let id, let upload) in buffer.attachments { files[id] = upload.data }
            }
            return files
        }
    }

    private let directory: URL
    private var file: URL?
    private var state = State()
    private var writtenBlobIDs: Set<UUID> = []

    public init(directory: URL) { self.directory = directory }
    public var newDraft: NewSessionComposer { state.newDraft }
    public var sessionDrafts: [String: SessionComposer] { state.sessionDrafts }
    public var outbox: [String: OutboxEntry] { state.outbox }
    public var referencedSessionIDs: Set<String> {
        Set(sessionDrafts.keys).union(outbox.values.compactMap { $0.draft.sessionID ?? $0.startedSessionID })
    }

    public func connect(_ hubURL: URL) throws {
        let hash = SHA256.hash(data: Data(hubURL.absoluteString.utf8)).map { String(format: "%02x", $0) }.joined()
        let folder = directory.appending(path: hash, directoryHint: .isDirectory)
        let blobs = folder.appending(path: "blobs", directoryHint: .isDirectory)
        let manager = FileManager.default
        for path in [directory, folder, blobs] {
            try manager.createDirectory(at: path, withIntermediateDirectories: true, attributes: [.posixPermissions: 0o700])
        }
        let metadata = folder.appending(path: "drafts.json")
        let decoder = JSONDecoder()
        decoder.userInfo[ComposerBuffer.blobDirectory] = blobs
        do { state = try decoder.decode(State.self, from: Data(contentsOf: metadata)) }
        catch CocoaError.fileReadNoSuchFile where !manager.fileExists(atPath: metadata.path) { state = State() }
        state.sessionDrafts = state.sessionDrafts.filter { !$0.value.isEmpty }
        writtenBlobIDs = Set(state.blobs.keys)
        file = metadata
    }

    public func disconnect() {
        if file != nil { try? commit(state) }
        state = State()
        writtenBlobIDs.removeAll()
        file = nil
    }

    private func commit(_ next: State) throws {
        guard let file else { throw CocoaError(.fileNoSuchFile) }
        let directory = file.deletingLastPathComponent().appending(path: "blobs", directoryHint: .isDirectory)
        let new = next.blobs
        for (id, data) in new where !writtenBlobIDs.contains(id) {
            try data.write(to: directory.appending(path: id.uuidString), options: .atomic)
            writtenBlobIDs.insert(id)
        }
        try JSONEncoder().encode(next).write(to: file, options: .atomic)
        state = next
        for id in writtenBlobIDs where new[id] == nil {
            try? FileManager.default.removeItem(at: directory.appending(path: id.uuidString))
            writtenBlobIDs.remove(id)
        }
    }

    public func save(_ draft: NewSessionComposer) throws {
        state.newDraft = draft
        try commit(state)
    }

    public func save(_ drafts: [String: SessionComposer]) throws {
        state.sessionDrafts = drafts.filter { !$0.value.isEmpty }
        try commit(state)
    }

    public func composerEmpty(_ id: String?) -> Bool {
        guard let id else { return newDraft.isEmpty }
        return sessionDrafts[id]?.isEmpty != false
    }

    public func submit(sessionID: String?, visit: Int) throws -> String {
        var next = state
        let draft: SubmittedDraft
        if let sessionID {
            guard let value = next.sessionDrafts.removeValue(forKey: sessionID) else { throw CocoaError(.fileNoSuchFile) }
            draft = .message(sessionID, value)
        } else {
            draft = .start(next.newDraft)
            next.newDraft = .init()
        }
        let id = UUID().uuidString.lowercased()
        next.outbox[id] = OutboxEntry(draft: draft, visit: visit)
        try commit(next)
        return id
    }

    // An absent row can still be in flight. Only an exact positive receipt transfers custody.
    public func lookup(_ inputID: String, using client: SkidClient) async -> String? {
        guard let entry = outbox[inputID], entry.localError == nil, entry.startedSessionID == nil,
              let hit = try? await client.getInput(.with {
                  $0.sessionID = entry.draft.sessionID ?? ""; $0.inputID = inputID
              }), hit.inputID == inputID, !hit.sessionID.isEmpty else { return nil }
        return hit.sessionID
    }

    public func deferStart(_ inputID: String, sessionID: String) throws {
        guard let entry = outbox[inputID], case .start = entry.draft, entry.startedSessionID != sessionID else { return }
        var next = state
        next.outbox[inputID]?.startedSessionID = sessionID
        try commit(next)
    }

    public func remove(_ inputID: String) throws {
        guard outbox[inputID] != nil else { return }
        var next = state
        next.outbox[inputID] = nil
        try commit(next)
    }

    public func returnToComposer(_ inputID: String, refusal: String? = nil) throws {
        guard let entry = outbox[inputID] else { return }
        var next = state
        if composerEmpty(entry.draft.sessionID) {
            switch entry.draft {
            case .start(let draft): next.newDraft = draft
            case .message(let id, let draft): next.sessionDrafts[id] = draft
            }
            next.outbox[inputID] = nil
        } else if let refusal {
            next.outbox[inputID]?.localError = refusal
        } else {
            throw SkidError.protocolError("clear composer to restore")
        }
        try commit(next)
    }
}
