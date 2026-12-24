import Foundation
@testable import SkidCore
import Testing

@MainActor struct DraftStoreTests {
    let directory = URL.temporaryDirectory.appending(path: UUID().uuidString, directoryHint: .isDirectory)
    let hub = URL(string: "https://one.test")!

    private func load() throws -> DraftStore {
        let store = DraftStore(directory: directory)
        try store.connect(hub)
        return store
    }

    @Test func atomicTransferPersistsOverridesAndIsolatesHubs() throws {
        defer { try? FileManager.default.removeItem(at: directory) }
        let store = try load()
        var draft = NewSessionComposer()
        draft.manifest.hostID = "host"; draft.manifest.cwd = "/tmp"; draft.manifest.profileKey = "p"
        draft.manifest.model = "retired"; draft.manifest.effort = "deep"; draft.manifest.parentID = "parent"
        draft.manifest.createWorktree = true
        draft.buffer.edit(text: "run")
        try store.save(draft)
        try store.save(["s": SessionComposer(buffer: ComposerBuffer(text: "next"), stagedModel: "v1", stagedEffort: "")])
        let id = try store.submit(sessionID: nil, visit: 7)
        #expect(store.newDraft.isEmpty && store.outbox[id]?.visit == 7)
        store.disconnect()
        try store.connect(URL(string: "https://two.test")!)
        #expect(store.outbox.isEmpty && store.sessionDrafts.isEmpty && store.newDraft.isEmpty)
        try store.connect(hub)
        #expect(store.newDraft.isEmpty && store.outbox[id]?.visit == nil)
        try store.returnToComposer(id)
        let reloaded = try load()
        #expect(reloaded.outbox.isEmpty && reloaded.newDraft.manifest == draft.manifest)
        #expect(reloaded.newDraft.buffer.text == "run" && reloaded.sessionDrafts["s"]?.stagedEffort == "")
        let second = try reloaded.submit(sessionID: "s", visit: 1)
        try reloaded.save(["s": SessionComposer(stagedEffort: "new")])
        try reloaded.returnToComposer(second, refusal: "refused")
        #expect(try load().outbox[second]?.localError == "refused")
        #expect(reloaded.sessionDrafts["s"]?.stagedEffort == "new")
        try reloaded.save([:])
        try reloaded.returnToComposer(second)
        let final = try load()
        #expect(final.outbox.isEmpty && final.sessionDrafts["s"]?.buffer.text == "next")
        #expect(final.sessionDrafts["s"]?.stagedModel == "v1" && final.sessionDrafts["s"]?.stagedEffort == "")
    }

    @Test func bytesWrittenOnceAndUnlinkedOnlyOnFinalDereference() throws {
        let fm = FileManager.default
        defer { try? fm.removeItem(at: directory) }
        let store = try load()
        let permissions = try fm.attributesOfItem(atPath: directory.path)[.posixPermissions] as? NSNumber
        #expect(permissions?.intValue == 0o700)
        let id = UUID()
        let file = Skid_V1_AttachmentUpload.with {
            $0.filename = "a"; $0.mimeType = "application/octet-stream"
            $0.data = Data(repeating: 77, count: AttachmentLimits.bytes)
        }
        var draft = NewSessionComposer()
        let queued = draft.buffer.enqueueAttachment(id: id, named: "a")
        try #require(queued)
        try store.save(draft)
        #expect(try load().newDraft.buffer.attachments.isEmpty)
        let ready = draft.buffer.finishAttachment(id: id, upload: file)
        try #require(ready)
        try store.save(draft)
        let folder = try #require(try fm.contentsOfDirectory(at: directory, includingPropertiesForKeys: nil).first)
        let blob = folder.appending(path: "blobs").appending(path: id.uuidString)
        let original = try fm.attributesOfItem(atPath: blob.path)[.systemFileNumber] as? NSNumber
        #expect(try Data(contentsOf: blob) == file.data)
        let duration = try ContinuousClock().measure {
            draft.buffer.edit(text: "type")
            try store.save(draft)
        }
        #expect(duration < .milliseconds(400))
        #expect(try Data(contentsOf: folder.appending(path: "drafts.json")).count < 2048)
        let input = try store.submit(sessionID: nil, visit: 5)
        let fresh = try load()
        #expect(fresh.outbox[input]?.draft.buffer.uploads == [file])
        try fresh.returnToComposer(input)
        try fresh.save(["s": SessionComposer(buffer: fresh.newDraft.buffer)])
        let message = try fresh.submit(sessionID: "s", visit: 6)
        try fresh.save(NewSessionComposer())
        try fresh.returnToComposer(message)
        let current = try fm.attributesOfItem(atPath: blob.path)[.systemFileNumber] as? NSNumber
        #expect(original != nil && original == current && fm.fileExists(atPath: blob.path))
        #expect(try load().sessionDrafts["s"]?.buffer.uploads == [file])
        try fresh.save([:])
        #expect(!fm.fileExists(atPath: blob.path))
    }

    @Test func failedMetadataCommitPreservesComposerAndBytes() throws {
        let fm = FileManager.default
        defer { try? fm.removeItem(at: directory) }
        let store = try load()
        var draft = NewSessionComposer()
        draft.buffer = ComposerBuffer(text: "unsent", attachments: [.with { $0.filename = "note"; $0.data = Data([42]) }])
        try store.save(draft)
        try store.save(["s": SessionComposer(buffer: ComposerBuffer(text: "submitted"))])
        let input = try store.submit(sessionID: "s", visit: 1)
        let folder = try #require(try fm.contentsOfDirectory(at: directory, includingPropertiesForKeys: nil).first)
        let metadata = folder.appending(path: "drafts.json")
        let original = folder.appending(path: "held")
        try fm.moveItem(at: metadata, to: original)
        // Make the metadata destination unwritable, including under a privileged test runner.
        try fm.createDirectory(at: metadata, withIntermediateDirectories: false)
        try Data([1]).write(to: metadata.appending(path: "block"))
        #expect(throws: (any Error).self) { try store.submit(sessionID: nil, visit: 1) }
        #expect(store.newDraft.buffer.text == "unsent" && store.outbox.count == 1)
        #expect(store.newDraft.buffer.uploads.first?.data == Data([42]))
        #expect(throws: (any Error).self) { try store.returnToComposer(input) }
        #expect(store.sessionDrafts.isEmpty && store.outbox[input]?.draft.buffer.text == "submitted")

        draft.buffer = ComposerBuffer(text: "new typing")
        #expect(throws: (any Error).self) { try store.save(draft) }
        #expect(throws: (any Error).self) { try store.save(["s": SessionComposer(buffer: ComposerBuffer(text: "next"))]) }
        #expect(store.newDraft.buffer.text == "new typing" && store.newDraft.buffer.attachments.isEmpty)
        #expect(store.sessionDrafts["s"]?.buffer.text == "next")
        try fm.removeItem(at: metadata)
        try fm.moveItem(at: original, to: metadata)
        let persisted = try load()
        #expect(persisted.newDraft.buffer.text == "unsent" && persisted.newDraft.buffer.uploads.first?.data == Data([42]))
        #expect(persisted.sessionDrafts.isEmpty && persisted.outbox[input]?.draft.buffer.text == "submitted")

        try store.save(store.newDraft)
        let updated = try load()
        #expect(updated.newDraft.buffer.text == "new typing" && updated.sessionDrafts["s"]?.buffer.text == "next")
        let blobs = try fm.contentsOfDirectory(atPath: folder.appending(path: "blobs").path)
        #expect(blobs.isEmpty)
    }

    @Test func disconnectRetriesFailedSaveAfterWritabilityReturns() throws {
        let fm = FileManager.default
        defer { try? fm.removeItem(at: directory) }
        let store = try load()
        var draft = NewSessionComposer()
        draft.buffer.edit(text: "saved")
        try store.save(draft)
        let folder = try #require(try fm.contentsOfDirectory(at: directory, includingPropertiesForKeys: nil).first)
        let held = directory.appending(path: "held")
        try fm.moveItem(at: folder, to: held)
        draft.buffer.edit(text: "new typing")
        #expect(throws: (any Error).self) { try store.save(draft) }
        #expect(store.newDraft.buffer.text == "new typing")
        try fm.moveItem(at: held, to: folder)
        store.disconnect()
        try store.connect(hub)
        #expect(store.newDraft.buffer.text == "new typing")
    }

    @Test func failedBlobWriteRetriesOnNextEdit() throws {
        let fm = FileManager.default
        defer { try? fm.removeItem(at: directory) }
        let store = try load()
        let folder = try #require(try fm.contentsOfDirectory(at: directory, includingPropertiesForKeys: nil).first)
        let blobs = folder.appending(path: "blobs")
        try fm.removeItem(at: blobs)
        var draft = NewSessionComposer()
        let upload = Skid_V1_AttachmentUpload.with { $0.filename = "note"; $0.data = Data([42]) }
        draft.buffer = ComposerBuffer(text: "first", attachments: [upload])
        #expect(throws: (any Error).self) { try store.save(draft) }
        #expect(store.newDraft.buffer.uploads == [upload])
        try fm.createDirectory(at: blobs, withIntermediateDirectories: false)
        var edited = store.newDraft
        edited.buffer.edit(text: "second")
        try store.save(edited)
        let reloaded = try load()
        #expect(reloaded.newDraft.buffer.text == "second" && reloaded.newDraft.buffer.uploads == [upload])
    }

    @Test func deferredStartKeepsCorrelationAndAncestorsAcrossSnapshots() throws {
        defer { try? FileManager.default.removeItem(at: directory) }
        let drafts = try load()
        var draft = NewSessionComposer()
        draft.buffer.edit(text: "birth")
        try drafts.save(draft)
        let input = try drafts.submit(sessionID: nil, visit: 4)
        try drafts.deferStart(input, sessionID: "leaf")
        let loaded = try load()
        #expect(loaded.outbox[input]?.startedSessionID == "leaf" && loaded.referencedSessionIDs == ["leaf"])
        let store = SkidStore(client: SkidClient(baseURL: hub), drafts: loaded) { _ in }
        store.receive(.snapshot(.with {
            $0.sessions = [.with { $0.sessionID = "leaf"; $0.parentID = "parent" },
                           .with { $0.sessionID = "parent"; $0.parentID = "root" },
                           .with { $0.sessionID = "root" }, .with { $0.sessionID = "other" }]
        }))
        store.receive(.snapshot(.init()))
        #expect(Set(store.sessions.keys) == ["root", "parent", "leaf"])
        try loaded.remove(input)
        store.receive(.snapshot(.init()))
        #expect(store.sessions.isEmpty)
    }

    @Test(.enabled(if: factoryURL != nil)) func notFoundNeverSettlesAnOutboxEntry() async throws {
        defer { try? FileManager.default.removeItem(at: directory) }
        let stack = try await LiveStack.make()
        let client = SkidClient(baseURL: stack.hub_url)
        let store = DraftStore(directory: directory)
        try store.connect(stack.hub_url)
        try store.save([stack.session_id: SessionComposer(buffer: ComposerBuffer(text: "late"))])
        let id = try store.submit(sessionID: stack.session_id, visit: 2)
        do {
            _ = try await client.getInput(.with { $0.inputID = id })
            Issue.record("unexpected custody")
        } catch SkidError.refusal(.notFound, _) {}
        let hit = await store.lookup(id, using: client)
        #expect(hit == nil)
        try store.connect(stack.hub_url)
        #expect(store.outbox[id]?.draft.buffer.text == "late")
    }
}
