#if DEBUG
import SwiftUI
@testable import SkidCore

private let root = "7c2f4b1e-46b9-7000-a234-70a95c989b42"
private let review = "019b2c4e-0db9-7000-a234-70a95c987a10"
private let prompt = "the quota probe double-fires when a worker reconnects mid-probe. find the race, fix it at the owner, and add one regression test. don't touch the hub scheduler."
private let push = "git push origin skid/hub-fencing"
private let cwd = "~/Documents/code/skid2"
private let quotaFile = "internal/worker/quota.go"
private let testFile = "internal/worker/quota_test.go"

private func fail(_ message: String) -> Never {
    FileHandle.standardError.write(Data("fixture: \(message)\n".utf8))
    exit(1)
}

private final class SnapshotWindow: NSWindow {
    override var backingScaleFactor: CGFloat { 2 }
}

@main struct DebugFixtures: Sendable {
    static let current = DebugFixtures()
    let name: String
    let palette: ThemePalette
    let size: CGSize
    let snapshot: String?
    private let now: Int64

    private init?() {
        func option(_ flag: String) -> String? {
            guard let i = CommandLine.arguments.firstIndex(of: flag) else { return nil }
            guard let value = CommandLine.arguments.dropFirst(i + 1).first, !value.isEmpty, !value.hasPrefix("--")
            else { fail("missing value for \(flag)") }
            return value
        }
        snapshot = option("--snapshot")
        guard let name = option("--fixture") else {
            if snapshot != nil { fail("--snapshot requires --fixture") }
            return nil
        }
        self.name = name
        // The clocks tick on whole seconds. Capture during the visible half of that tick.
        let time = Date().timeIntervalSince1970
        now = Int64((snapshot == nil ? time : ceil(time + 0.35)) * 1000)
        switch name {
        case "session", "diff", "needs-you", "folded", "narrow", "draft", "draft-typed", "started", "no-hub": palette = .light
        case "session-dark", "diff-dark", "draft-dark": palette = .dark
        case "session-phosphor", "diff-phosphor": palette = .phosphor
        case "session-neon", "diff-neon": palette = .neon
        default: fail("unknown window \(name)")
        }
        let parts = (option("--size") ?? (name == "narrow" ? "820x640" : "1240x780")).lowercased()
            .split(separator: "x", omittingEmptySubsequences: false)
        guard parts.count == 2, let w = Int(parts[0]), let h = Int(parts[1]), w >= 640, h >= 480
        else { fail("expected --size WxH, minimum 640x480") }
        size = CGSize(width: w, height: h)
    }

    @MainActor static func main() {
        guard let fixture = current, let path = fixture.snapshot else { return SkidApp.main() }
        _ = NSApplication.shared
        let window = SnapshotWindow(contentRect: NSRect(origin: .zero, size: fixture.size),
                                    styleMask: [.titled, .fullSizeContentView], backing: .buffered, defer: true)
        window.identifier = NSUserInterfaceItemIdentifier("main")
        let model = AppModel()
        model.loadFixture(fixture)
        let content = NSHostingView(rootView: WindowShell().environment(model).environment(\.displayScale, 2))
        content.sizingOptions = [] // WindowShell owns the minimum, including the title bar.
        window.contentView = content
        fixture.configure(window)
        window.makeKeyAndOrderFront(nil)
        let tick = Date(timeIntervalSince1970: Double(fixture.now) / 1000)
        RunLoop.main.run(until: max(tick, Date()).addingTimeInterval(0.2))
        fixture.capture(window, to: path)
    }

    @MainActor func configure(_ window: NSWindow) {
        window.appearance = NSAppearance(named: palette == .light ? .aqua : .darkAqua)
        window.setContentSize(size)
    }

    @MainActor func populate(_ model: AppModel) -> ActiveDiffState {
        model.leftWanted = name != "folded"
        model.rightWanted = name != "folded"
        if name.hasPrefix("draft") {
            model.newDraft.manifest.hostID = "macbook"
            model.newDraft.manifest.profileKey = "claude-work"
            model.newDraft.manifest.cwd = cwd
            if name != "draft" {
                let id = UUID()
                model.newDraft.buffer.edit(text: prompt)
                _ = model.newDraft.buffer.enqueueAttachment(id: id, named: "worker.log")
                _ = model.newDraft.buffer.finishAttachment(id: id, upload: .with {
                    $0.filename = "worker.log"; $0.data = Data(count: 48_000)
                })
            }
            model.focusComposer()
            return ActiveDiffState()
        }
        guard let store = model.store else { return ActiveDiffState() }
        let id = name == "needs-you" ? review : root
        model.selectSession(id, origin: id == review ? .session(root) : nil)
        store.mergeSelectedEvents(events(id))
        if id == root && name != "started" {
            store.receive(.event(.with {
                $0.sessionID = root
                $0.message.role = .assistant
                $0.message.partial = true
                $0.message.text = "passes 20/20. running the full worker suite"
            }))
        }
        let payload = diff(id, path: name.hasPrefix("diff") ? quotaFile : "")
        var state = ActiveDiffState(listing: .loaded(DiffListingMetadata(payload)))
        if name.hasPrefix("diff") { state.openFile = (RawUTF8(quotaFile), .loaded(ParsedDiff(payload))) }
        return state
    }

    @MainActor private func capture(_ window: NSWindow, to path: String) -> Never {
        window.displayIfNeeded()
        guard let content = window.contentView, content.bounds.size == size, let frame = content.superview,
              let bitmap = NSBitmapImageRep(bitmapDataPlanes: nil, pixelsWide: Int(size.width) * 2,
                                            pixelsHigh: Int(size.height) * 2, bitsPerSample: 8, samplesPerPixel: 4,
                                            hasAlpha: true, isPlanar: false, colorSpaceName: .deviceRGB,
                                            bytesPerRow: 0, bitsPerPixel: 0)
        else { fail("expected \(size), got \(window.contentView?.bounds.size ?? .zero)") }
        bitmap.size = size
        frame.layoutSubtreeIfNeeded()
        frame.cacheDisplay(in: content.convert(content.bounds, to: frame), to: bitmap)
        guard let png = bitmap.representation(using: .png, properties: [:]) else { fail("PNG encoding failed") }
        do { try png.write(to: URL(fileURLWithPath: path), options: .atomic) }
        catch { fail(error.localizedDescription) }
        exit(0)
    }

    @MainActor func makeStore(_ machine: String) -> (SkidStore?, [String: InteractionDraft]) {
        guard name != "no-hub" else { return (nil, [:]) }
        let config = URLSessionConfiguration.ephemeral
        config.protocolClasses = [FixtureProtocol.self]
        let client = SkidClient(baseURL: URL(string: "https://fixture.invalid")!, configuration: config, openingTimeout: .seconds(1))
        let store = SkidStore(client: client) { _ in }
        let profiles = [profile(.claude, "claude-work", "fable-5.2"), profile(.codex, "codex-work", "gpt-5.5")]
        let sessions = sessions()
        store.receive(.snapshot(.with { snap in
            snap.latestSeq = 100
            snap.sessions = sessions
            snap.hosts = ["macbook", "dev-server", "desktop", "huawei"].map { host in
                .with {
                    $0.hostID = host
                    $0.machineID = host == "macbook" ? machine : host
                    $0.online = host != "huawei"
                    $0.profiles = profiles
                }
            }
            snap.quotas = [
                .with {
                    $0.profileKey = "claude-work"; $0.provider = .claude; $0.state = .ready
                    $0.meters = [.with { $0.usablePercent = 62 }]
                },
                .with {
                    $0.profileKey = "codex-work"; $0.provider = .codex; $0.state = .ready
                    $0.meters = [.with { $0.usablePercent = 18; $0.refill.atUnixMs = now / 60_000 * 60_000 + 41 * 60_000 }]
                },
                .with { $0.profileKey = "google"; $0.label = "agy"; $0.provider = .agy; $0.state = .unavailable }
            ]
        }))
        let cards = sessions.flatMap(\.pendingInteractions)
        return (store, Dictionary(uniqueKeysWithValues: cards.map { (interactionKey($0), InteractionDraft(interaction: $0)) }))
    }

    private func profile(_ provider: Skid_V1_Provider, _ key: String, _ model: String) -> Skid_V1_ProfileInfo {
        .with {
            $0.provider = provider
            $0.key = key
            $0.models = [.with {
                $0.id = model
                $0.efforts = provider == .codex ? ["low", "medium", "high", "xhigh"] : ["low", "medium", "high", "xhigh", "max"]
            }]
        }
    }

    private func sessions() -> [Skid_V1_Session] {
        var rows: [Skid_V1_Session] = []
        func add(_ id: String, _ title: String, _ phase: Skid_V1_SessionPhase = .idle, host: String = "macbook",
                 parent: String = "", unread: Bool = false, worktree: String = "", asks: [Skid_V1_Interaction] = []) {
            let codex = host == "dev-server"
            rows.append(.with {
                $0.sessionID = id; $0.title = title; $0.phase = phase; $0.hostID = host
                $0.parentID = parent; $0.unread = unread; $0.pendingInteractions = asks
                $0.provider = codex ? .codex : .claude
                $0.profileKey = codex ? "codex-work" : "claude-work"
                $0.model = codex ? "gpt-5.5" : "fable-5.2"; $0.effort = "high"
                $0.cwd = cwd; $0.worktreePath = worktree
                $0.createdAtUnixMs = now - 600_000 + Int64(rows.count)
            })
        }
        if !["draft-typed", "draft-dark", "started"].contains(name) {
            add(root, "fix quota probe race", .working, worktree: cwd + "-quota-race")
            let permission = Skid_V1_Interaction.with {
                $0.sessionID = review; $0.providerRequestID = "push"; $0.createdAtUnixMs = now - 42_000
                $0.isBlocking = true
                $0.permission.toolName = "bash"; $0.permission.summary = push
                $0.permission.rawInputJson = #"{"command":"\#(push)"}"#
                $0.permission.options = [
                    .with { $0.optionID = "once"; $0.label = "allow once"; $0.optionKind = .allowOnce },
                    .with { $0.optionID = "session"; $0.label = "allow for session"; $0.optionKind = .allowAlways },
                    .with { $0.optionID = "no"; $0.label = "deny"; $0.optionKind = .rejectOnce }
                ]
            }
            var second = permission
            second.providerRequestID = "publish"
            second.permission.summary = "gh pr create --fill"
            second.permission.rawInputJson = #"{"command":"gh pr create --fill"}"#
            add(review, "review: hub fencing", .awaitingInteraction, host: "dev-server", parent: root,
                worktree: cwd + "-hub-fencing", asks: [permission, second])
            add("tla", "tla model check", .working, parent: root)
            for title in ["trace the probe", "audit reconnect", "review the test"] {
                add(title, title, .ended, parent: root)
            }
        }
        add("swift", "swift inspector polish", unread: true)
        add("nexus", "nexus migration 0042", .awaitingInteraction, asks: [.with {
            $0.sessionID = "nexus"; $0.providerRequestID = "migration"; $0.createdAtUnixMs = now - 24_000
            $0.isBlocking = true
            $0.question.items = [.with { $0.id = "db"; $0.prompt = "which database should i migrate?" }]
        }])
        add("android", "android release notes", host: "desktop")
        add("bisect", "bisect flaky ws test", .failed, unread: true)
        add("cad", "camera tray cad", host: "huawei")
        if name == "started" { add(root, prompt, .working) }
        for i in 1...14 { add("settled-\(i)", "worker suite run \(i)", .ended) }
        return rows
    }

    fileprivate func events(_ id: String) -> [Skid_V1_SessionEvent] {
        guard id == root || id == review else { return [] }
        var page: [Skid_V1_SessionEvent] = []
        var turn = "1"
        func emit(_ second: Int, _ payload: Skid_V1_SessionEvent.OneOf_Payload, item: String = "") {
            page.append(.with {
                $0.seq = Int64(page.count + 1); $0.sessionID = id; $0.turnID = turn; $0.itemID = item
                $0.tsUnixMs = now + Int64(second * 1000); $0.payload = payload
            })
        }
        func tool(_ name: String, _ summary: String, _ start: Int, _ end: Int? = nil) {
            let item = "tool-\(page.count)"
            emit(start, .toolCall(.with { $0.toolName = name; $0.summary = summary; $0.status = .inProgress }), item: item)
            if let end { emit(end, .toolCall(.with { $0.status = .completed }), item: item) }
        }
        let start = id == review ? -110 : name == "started" ? -1 : -199
        emit(start, .turnLifecycle(.with { $0.started = true }))
        emit(start, .message(.with {
            $0.role = .user
            if id == review { $0.text = "review the fencing change on this branch. push it if the tests pass." }
            else {
                $0.text = prompt
                $0.attachments = [.with { $0.filename = "worker.log"; $0.sizeBytes = 48_000 }]
            }
        }))
        if name == "started" { return page }
        let tools = id == review ? ["read", "grep", "bash"] : ["read", "grep", "bash", "edit"]
        let counts = id == review ? [5, 3, 1] : [6, 3, 4, 1]
        let duration = id == review ? 62 : 48
        let count = counts.reduce(0, +)
        let file = id == review ? "internal/hub/worker.go" : quotaFile
        var index = 0
        for (name, n) in zip(tools, counts) {
            let summary = switch name {
            case "grep": "rg \(id == review ? "fence" : "startProbe") internal"
            case "bash": "go test ./internal/..."
            default: file
            }
            for _ in 0..<n {
                tool(name, summary, start + duration * index / count, start + duration * (index + 1) / count)
                index += 1
            }
        }
        if id == review {
            emit(-46, .message(.with { $0.role = .assistant; $0.text = "the fence holds and the tests pass. pushing the branch." }))
            tool("bash", push, -42)
            emit(-42, .usageUpdated(.with { $0.contextUsed = 38_000; $0.contextSize = 400_000 }))
        } else {
            emit(-127, .message(.with {
                $0.role = .assistant
                $0.text = """
                found it. `probeLoop` and `onReconnect` both call `startProbe`, and neither checks the in-flight token.

                ### cause
                - `onReconnect` fires while the first probe is still awaiting the worker
                - the token is cleared in a `defer`, after the second call has already read it

                ```go
                func (w *Worker) startProbe(key string) {
                    if !w.inflight.CompareAndSwap(key, nil, newToken()) {
                        return // a probe is already running for this profile
                    }
                    go w.probe(key)
                }
                ```

                one owner, one gate. next: the regression test.
                """
            }))
            emit(-127, .turnLifecycle(.init()))
            turn = "2"
            emit(-127, .turnLifecycle(.with { $0.started = true }))
            emit(-124, .message(.with { $0.role = .thought; $0.text = "the test needs a fake clock or it will flake" }))
            tool("edit", quotaFile, -120, -116)
            tool("edit", testFile, -114, -105)
            tool("bash", "go test ./internal/worker -run TestProbeReconnect -count=20", -102)
            emit(-2, .usageUpdated(.with { $0.contextUsed = 142_000; $0.contextSize = 1_000_000 }))
        }
        return page
    }

    fileprivate func diff(_ id: String, path: String) -> Skid_V1_DiffPayload {
        .with {
            $0.isGitRepo = true
            $0.repoRoot = cwd
            $0.branch = id == review ? "skid/hub-fencing" : "main"
            guard id == root, name != "started" else { return }
            $0.branch = "skid/quota-race"
            $0.files = [
                .with { $0.path = quotaFile; $0.status = " M" },
                .with { $0.path = testFile; $0.status = " M" },
                .with { $0.path = "internal/hub/probe.go"; $0.status = "A " },
                .with { $0.path = "internal/hub/poll_legacy.go"; $0.status = " D"; $0.isDeleted = true }
            ]
            guard path == quotaFile else { return }
            $0.unifiedDiff = """
            @@ -41,9 +41,11 @@ func (w *Worker) startProbe(key string) {
                 if w.closed.Load() {
                     return
                 }
            -    w.inflight.Store(key, newToken())
            -    go w.probe(key)
            +    if !w.inflight.CompareAndSwap(key, nil, newToken()) {
            +        return // a probe is already running for this profile
            +    }
            +    go w.probe(key)
             }

             // probe asks the worker for one profile's quota and reports it.
             func (w *Worker) probe(key string) {
            @@ -73,6 +75,7 @@ func (w *Worker) onReconnect() {
                 w.log.Info("worker reconnected", "worker", w.id, "profiles", len(w.profiles()), "since", time.Since(w.lost))
                 for _, key := range w.profiles() {
                     w.conn.Resubscribe(key)
            +        // startProbe is the only gate; do not test inflight here
                     w.startProbe(key)
                 }
             }
            """
        }
    }
}

// Let selection complete the store's normal history merge and serve manifest refreshes locally.
private final class FixtureProtocol: URLProtocol, @unchecked Sendable {
    override class func canInit(with request: URLRequest) -> Bool { true }
    override class func canonicalRequest(for request: URLRequest) -> URLRequest { request }
    override func stopLoading() {}

    override func startLoading() {
        do {
            let fixture = DebugFixtures.current!
            let url = request.url!
            var body = request.httpBody ?? Data()
            if let stream = request.httpBodyStream {
                stream.open()
                defer { stream.close() }
                var bytes = [UInt8](repeating: 0, count: 1024)
                while case let n = stream.read(&bytes, maxLength: bytes.count), n > 0 { body.append(contentsOf: bytes.prefix(n)) }
            }
            let data: Data
            switch url.lastPathComponent {
            case "GetEvents":
                let q = try Skid_V1_GetEventsRequest(serializedBytes: body)
                data = try Skid_V1_GetEventsResponse.with { $0.events = fixture.events(q.sessionID) }.serializedData()
            case "GetDiff":
                let q = try Skid_V1_GetDiffRequest(serializedBytes: body)
                data = try Skid_V1_GetDiffResponse.with { $0.diff = fixture.diff(q.sessionID, path: q.path) }.serializedData()
            default: throw URLError(.notConnectedToInternet)
            }
            let response = HTTPURLResponse(url: url, statusCode: 200, httpVersion: nil, headerFields: ["Content-Type": "application/proto"])!
            client?.urlProtocol(self, didReceive: response, cacheStoragePolicy: .notAllowed)
            client?.urlProtocol(self, didLoad: data)
            client?.urlProtocolDidFinishLoading(self)
        } catch { client?.urlProtocol(self, didFailWithError: error) }
    }
}
#endif
