import Foundation
import SwiftProtobuf
import Synchronization

public enum SkidError: LocalizedError, Sendable, Equatable {
    case refusal(Skid_V1_RefusalCode, String)
    case rpc(code: String, message: String)
    case http(status: Int, message: String)
    case protocolError(String)

    public var errorDescription: String? {
        switch self {
        case .refusal(_, let msg), .rpc(_, let msg), .protocolError(let msg): msg
        case .http(let status, let msg): msg.isEmpty ? "HTTP \(status)" : "HTTP \(status): \(msg)"
        }
    }
}

private final class NoRedirectDelegate: NSObject, URLSessionTaskDelegate, Sendable {
    func urlSession(_ session: URLSession, task: URLSessionTask, willPerformHTTPRedirection response: HTTPURLResponse,
                    newRequest request: URLRequest, completionHandler: @escaping @Sendable (URLRequest?) -> Void) {
        completionHandler(nil)
    }
}

public final class SkidClient: Sendable {
    private static let streamTimeout: TimeInterval = 86_400 * 365
    private let serviceURL: URL
    private let unarySession: URLSession
    private let openingTimeout: Duration

    public convenience init(baseURL: URL) {
        self.init(baseURL: baseURL, configuration: .ephemeral, openingTimeout: .seconds(15))
    }

    init(baseURL: URL, configuration: URLSessionConfiguration, openingTimeout: Duration) {
        serviceURL = baseURL.appending(path: "skid.v1.SkidService", directoryHint: .isDirectory)
        self.openingTimeout = openingTimeout
        configuration.timeoutIntervalForRequest = 35
        configuration.timeoutIntervalForResource = 35
        unarySession = URLSession(configuration: configuration, delegate: NoRedirectDelegate(), delegateQueue: nil)
    }

    deinit { unarySession.invalidateAndCancel() }

    public func resetConnections() async { await unarySession.flush() }

    private func request(_ method: String, contentType: String, timeout: TimeInterval) -> URLRequest {
        var request = URLRequest(url: serviceURL.appending(path: method), timeoutInterval: timeout)
        request.httpMethod = "POST"
        request.setValue(contentType, forHTTPHeaderField: "Content-Type")
        request.setValue("1", forHTTPHeaderField: "Connect-Protocol-Version")
        request.setValue("identity", forHTTPHeaderField: "Accept-Encoding")
        return request
    }

    private func unary<Req: Message, Res: Message>(_ method: String, _ req: Req) async throws -> Res {
        var request = request(method, contentType: "application/proto", timeout: 35)
        request.httpBody = try req.serializedData()
        let (data, response) = try await unarySession.data(for: request)
        if let status = try errorStatus(response, expecting: "application/proto") {
            throw httpError(status, data)
        }
        return try Res(serializedBytes: data)
    }

    public func getSnapshot(_ req: Skid_V1_GetSnapshotRequest) async throws -> Skid_V1_GetSnapshotResponse { try await unary("GetSnapshot", req) }
    public func startSession(_ req: Skid_V1_StartSessionRequest) async throws -> Skid_V1_StartSessionResponse { try await unary("StartSession", req) }
    public func sendMessage(_ req: Skid_V1_SendMessageRequest) async throws -> Skid_V1_SendMessageResponse { try await unary("SendMessage", req) }
    public func getInput(_ req: Skid_V1_GetInputRequest) async throws -> Skid_V1_GetInputResponse { try await unary("GetInput", req) }
    public func dismissInput(_ req: Skid_V1_DismissInputRequest) async throws -> Skid_V1_DismissInputResponse { try await unary("DismissInput", req) }
    public func withdrawInput(_ req: Skid_V1_WithdrawInputRequest) async throws -> Skid_V1_WithdrawInputResponse { try await unary("WithdrawInput", req) }
    public func drainQueue(_ req: Skid_V1_DrainQueueRequest) async throws -> Skid_V1_DrainQueueResponse { try await unary("DrainQueue", req) }
    public func answerInteraction(_ req: Skid_V1_AnswerInteractionRequest) async throws -> Skid_V1_AnswerInteractionResponse { try await unary("AnswerInteraction", req) }
    public func renameSession(_ req: Skid_V1_RenameSessionRequest) async throws -> Skid_V1_RenameSessionResponse { try await unary("RenameSession", req) }
    public func cancelTurn(_ req: Skid_V1_CancelTurnRequest) async throws -> Skid_V1_CancelTurnResponse { try await unary("CancelTurn", req) }
    public func closeSession(_ req: Skid_V1_CloseSessionRequest) async throws -> Skid_V1_CloseSessionResponse { try await unary("CloseSession", req) }
    public func getEvents(_ req: Skid_V1_GetEventsRequest) async throws -> Skid_V1_GetEventsResponse { try await unary("GetEvents", req) }
    public func getDiff(_ req: Skid_V1_GetDiffRequest) async throws -> Skid_V1_GetDiffResponse { try await unary("GetDiff", req) }

    private func subscriptionRequest(_ req: Skid_V1_SubscribeEventsRequest) throws -> URLRequest {
        var request = request("SubscribeEvents", contentType: "application/connect+proto", timeout: Self.streamTimeout)
        request.setValue("identity", forHTTPHeaderField: "Connect-Accept-Encoding")
        let payload = try req.serializedData()
        var body = Data([0])
        withUnsafeBytes(of: UInt32(payload.count).bigEndian) { body.append(contentsOf: $0) }
        body.append(payload)
        request.httpBody = body
        return request
    }

    public func subscribeEvents(_ req: Skid_V1_SubscribeEventsRequest) -> some AsyncSequence<Skid_V1_SubscribeEventsResponse, Error> & Sendable {
        Subscription(client: self, request: req)
    }

    private struct Subscription: AsyncSequence, Sendable {
        let client: SkidClient
        let request: Skid_V1_SubscribeEventsRequest

        func makeAsyncIterator() -> Iterator { .opening(self) }

        // Each next() pulls one envelope. Releasing the iterator closes even a resync'd stream.
        enum Iterator: AsyncIteratorProtocol {
            case opening(Subscription), reading(Reader), finished

            mutating func next() async throws -> Skid_V1_SubscribeEventsResponse? {
                let reader: Reader
                do {
                    switch self {
                    case .opening(let subscription): reader = try Reader(subscription)
                    case .reading(let current): reader = current
                    case .finished: return nil
                    }
                    let event = try await withTaskCancellationHandler {
                        try Task.checkCancellation()
                        return try await reader.next()
                    } onCancel: { [task = reader.task, streamSession = reader.streamSession] in
                        task.cancel()
                        streamSession.invalidateAndCancel()
                    }
                    self = event == nil ? .finished : .reading(reader)
                    return event
                } catch {
                    self = .finished
                    if Task.isCancelled { return nil }
                    throw error
                }
            }
        }

        final class Reader {
            let streamSession: URLSession
            let task: URLSessionDataTask
            private let delegate: ChunkDelegate
            private var chunks: AsyncThrowingStream<Data, Error>.Iterator
            private var framer = ConnectEnvelopeFramer()

            init(_ subscription: Subscription) throws {
                let client = subscription.client
                let request = try client.subscriptionRequest(subscription.request)
                let cfg = subscription.client.unarySession.configuration
                cfg.timeoutIntervalForRequest = SkidClient.streamTimeout
                cfg.timeoutIntervalForResource = SkidClient.streamTimeout
                let (stream, output) = AsyncThrowingStream<Data, Error>.makeStream()
                chunks = stream.makeAsyncIterator()
                delegate = ChunkDelegate(output, duration: client.openingTimeout)
                streamSession = URLSession(configuration: cfg, delegate: delegate, delegateQueue: nil)
                task = streamSession.dataTask(with: request)
                if subscription.request.hasSnapshot { delegate.armTimeout() }
            }

            private func nextEnvelope() async throws -> ConnectEnvelope? {
                while true {
                    if let envelope = try framer.nextEnvelope() { return envelope }
                    task.resume()
                    guard let chunk = try await chunks.next() else { return nil }
                    framer.append(chunk)
                }
            }

            func next() async throws -> Skid_V1_SubscribeEventsResponse? {
                guard let envelope = try await nextEnvelope() else {
                    throw SkidError.protocolError("unexpected end of stream")
                }
                switch envelope {
                case .message(let data):
                    defer { delegate.cancelTimeout() }
                    return try Skid_V1_SubscribeEventsResponse(serializedBytes: data)
                case .endStream(let data):
                    delegate.armTimeout()
                    defer { delegate.cancelTimeout() }
                    _ = try await nextEnvelope() // Only EOF is legal after EndStream.
                    try checkEndStream(data)
                    return nil
                }
            }

            deinit {
                delegate.cancelTimeout()
                task.cancel()
                streamSession.invalidateAndCancel()
            }
        }
    }
}

// URLSession's serial delegate queue owns the non-200 body. The consumer owns framing.
private final class ChunkDelegate: NSObject, URLSessionDataDelegate, @unchecked Sendable {
    private let output: AsyncThrowingStream<Data, Error>.Continuation
    private let duration: Duration
    private let timeout = Mutex<Task<Void, Never>?>(nil)
    private var failure: (status: Int, body: Data)?

    init(_ output: AsyncThrowingStream<Data, Error>.Continuation, duration: Duration) {
        self.output = output
        self.duration = duration
    }

    func urlSession(_ session: URLSession, task: URLSessionTask, willPerformHTTPRedirection response: HTTPURLResponse,
                    newRequest request: URLRequest, completionHandler: @escaping @Sendable (URLRequest?) -> Void) {
        completionHandler(nil)
    }

    func armTimeout() {
        timeout.withLock { current in
            guard current == nil else { return }
            current = Task { [duration, output] in
                do { try await Task.sleep(for: duration) } catch { return }
                output.finish(throwing: URLError(.timedOut))
            }
        }
    }

    func cancelTimeout() {
        timeout.withLock { current in
            current?.cancel()
            current = nil
        }
    }

    func urlSession(_ session: URLSession, dataTask: URLSessionDataTask, didReceive response: URLResponse,
                    completionHandler: @escaping @Sendable (URLSession.ResponseDisposition) -> Void) {
        do {
            if let status = try errorStatus(response, expecting: "application/connect+proto") {
                // A live-only subscription can wait indefinitely for an event, but not for an error body.
                armTimeout()
                failure = (status, Data())
            }
            completionHandler(.allow)
        } catch {
            output.finish(throwing: error)
            completionHandler(.cancel)
        }
    }

    func urlSession(_ session: URLSession, dataTask: URLSessionDataTask, didReceive data: Data) {
        if let count = failure?.body.count {
            failure?.body.append(data.prefix((1 << 20) - count))
            if let failure, failure.body.count == 1 << 20 {
                output.finish(throwing: httpError(failure.status, failure.body))
                dataTask.cancel()
            }
        } else {
            dataTask.suspend()
            output.yield(data)
        }
    }

    func urlSession(_ session: URLSession, task: URLSessionTask, didCompleteWithError error: Error?) {
        cancelTimeout()
        if let error { output.finish(throwing: error) }
        else if let failure { output.finish(throwing: httpError(failure.status, failure.body)) }
        else { output.finish() }
    }
}

// A non-200 response has its own error format, independent of the requested encoding.
private func errorStatus(_ response: URLResponse, expecting contentType: String) throws -> Int? {
    guard let http = response as? HTTPURLResponse else { throw SkidError.protocolError("expected HTTP response") }
    if http.statusCode != 200 { return http.statusCode }
    let header = http.value(forHTTPHeaderField: "Content-Type") ?? ""
    let base = header.prefix { $0 != ";" }.trimmingCharacters(in: .whitespaces).lowercased()
    guard base == contentType else {
        throw SkidError.protocolError("expected \(contentType), received \(header)")
    }
    return nil
}

private func httpError(_ status: Int, _ body: Data) -> SkidError {
    if let json = try? JSONSerialization.jsonObject(with: body), let error = rpcError(json) { return error }
    return .http(status: status, message: String(decoding: body, as: UTF8.self).trimmingCharacters(in: .whitespacesAndNewlines))
}

private func rpcError(_ json: Any) -> SkidError? {
    guard let error = json as? [String: Any], let code = error["code"] as? String else { return nil }
    for case let detail as [String: Any] in error["details"] as? [Any] ?? [] {
        guard detail["type"] as? String == "skid.v1.RefusalDetail", let value = detail["value"] as? String else { continue }
        let padded = value + String(repeating: "=", count: (4 - value.utf8.count % 4) % 4)
        if let data = Data(base64Encoded: padded), let refusal = try? Skid_V1_RefusalDetail(serializedBytes: data) {
            return .refusal(refusal.code, refusal.message)
        }
    }
    return .rpc(code: code, message: error["message"] as? String ?? "")
}

enum ConnectEnvelope: Equatable, Sendable {
    case message(Data), endStream(Data)
}

struct ConnectEnvelopeFramer {
    private var buffer = Data()
    private var ended = false

    mutating func append(_ chunk: Data) {
        // Compact only between chunks, never once per coalesced envelope.
        if buffer.startIndex > 0 { buffer = Data(buffer) }
        buffer.append(chunk)
    }

    mutating func nextEnvelope() throws -> ConnectEnvelope? {
        guard let flags = buffer.first else { return nil }
        guard !ended else { throw SkidError.protocolError("trailing bytes after EndStream") }
        guard flags == 0 || flags == 2 else { throw SkidError.protocolError("unsupported envelope flags \(flags)") }
        guard buffer.count >= 5 else { return nil }
        let length = buffer.dropFirst().prefix(4).reduce(0) { $0 << 8 | Int($1) }
        guard length <= 16 << 20 else { throw SkidError.protocolError("envelope exceeds 16 MiB") }
        let start = buffer.startIndex + 5
        let end = start + length
        guard buffer.endIndex >= end else { return nil }
        let payload = buffer[start..<end]
        buffer = end == buffer.endIndex ? Data() : buffer[end...]
        ended = flags == 2
        return ended ? .endStream(payload) : .message(payload)
    }
}

func checkEndStream(_ payload: Data) throws {
    guard let end = (try? JSONSerialization.jsonObject(with: payload)) as? [String: Any] else {
        throw SkidError.protocolError("invalid EndStream JSON")
    }
    if let value = end["error"], !(value is NSNull) {
        guard let error = rpcError(value) else { throw SkidError.protocolError("invalid EndStream error") }
        throw error
    }
}
