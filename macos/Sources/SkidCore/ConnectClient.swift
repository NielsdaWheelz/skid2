import Foundation
import SwiftProtobuf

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
    private let session: URLSession
    private let noRedirect = NoRedirectDelegate()

    public init(baseURL: URL) {
        serviceURL = baseURL.appending(path: "skid.v1.SkidService", directoryHint: .isDirectory)
        let config = URLSessionConfiguration.ephemeral
        config.timeoutIntervalForResource = Self.streamTimeout
        session = URLSession(configuration: config)
    }

    deinit { session.invalidateAndCancel() }

    public func resetConnections() async { await session.flush() }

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
        let (data, response) = try await session.data(for: request, delegate: noRedirect)
        if let status = try errorStatus(response, expecting: "application/proto") {
            throw httpError(status, data)
        }
        return try Res(serializedBytes: data)
    }

    public func getSnapshot(_ req: Skid_V1_GetSnapshotRequest) async throws -> Skid_V1_GetSnapshotResponse { try await unary("GetSnapshot", req) }
    public func startSession(_ req: Skid_V1_StartSessionRequest) async throws -> Skid_V1_StartSessionResponse { try await unary("StartSession", req) }
    public func sendMessage(_ req: Skid_V1_SendMessageRequest) async throws -> Skid_V1_SendMessageResponse { try await unary("SendMessage", req) }
    public func answerInteraction(_ req: Skid_V1_AnswerInteractionRequest) async throws -> Skid_V1_AnswerInteractionResponse { try await unary("AnswerInteraction", req) }
    public func renameSession(_ req: Skid_V1_RenameSessionRequest) async throws -> Skid_V1_RenameSessionResponse { try await unary("RenameSession", req) }
    public func cancelTurn(_ req: Skid_V1_CancelTurnRequest) async throws -> Skid_V1_CancelTurnResponse { try await unary("CancelTurn", req) }
    public func closeSession(_ req: Skid_V1_CloseSessionRequest) async throws -> Skid_V1_CloseSessionResponse { try await unary("CloseSession", req) }
    public func getEvents(_ req: Skid_V1_GetEventsRequest) async throws -> Skid_V1_GetEventsResponse { try await unary("GetEvents", req) }
    public func getDiff(_ req: Skid_V1_GetDiffRequest) async throws -> Skid_V1_GetDiffResponse { try await unary("GetDiff", req) }
    public func markRead(_ req: Skid_V1_MarkReadRequest) async throws -> Skid_V1_MarkReadResponse { try await unary("MarkRead", req) }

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
                    case .opening(let subscription): reader = try await Reader(subscription)
                    case .reading(let current): reader = current
                    case .finished: return nil
                    }
                    let event = try await withTaskCancellationHandler {
                        try Task.checkCancellation()
                        return try await readEvent(&reader.bytes)
                    } onCancel: { [task = reader.task] in task.cancel() }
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
            let client: SkidClient
            let task: URLSessionDataTask
            var bytes: URLSession.AsyncBytes.Iterator

            init(_ subscription: Subscription) async throws {
                let client = subscription.client
                self.client = client
                let request = try client.subscriptionRequest(subscription.request)
                let (stream, response): (URLSession.AsyncBytes, URLResponse)
                if subscription.request.hasSnapshot {
                    (stream, response) = try await withThrowingTaskGroup(of: (URLSession.AsyncBytes, URLResponse).self) { group in
                        group.addTask { try await client.session.bytes(for: request, delegate: client.noRedirect) }
                        group.addTask {
                            try await Task.sleep(for: .seconds(15))
                            throw URLError(.timedOut)
                        }
                        do {
                            let result = try await group.next()!
                            group.cancelAll()
                            return result
                        } catch {
                            group.cancelAll()
                            if let result = try? await group.next() { result.0.task.cancel() }
                            throw error
                        }
                    }
                } else {
                    (stream, response) = try await client.session.bytes(for: request, delegate: client.noRedirect)
                }
                task = stream.task
                bytes = stream.makeAsyncIterator()
                if let status = try errorStatus(response, expecting: "application/connect+proto") {
                    let body = try await withTaskCancellationHandler {
                        var data = Data()
                        for try await byte in stream.prefix(1 << 20) { data.append(byte) }
                        return data
                    } onCancel: { [task] in task.cancel() }
                    throw httpError(status, body)
                }
            }

            deinit { task.cancel() }
        }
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

private func nextByte(_ iterator: inout URLSession.AsyncBytes.Iterator) async throws -> UInt8 {
    guard let byte = try await iterator.next() else { throw SkidError.protocolError("unexpected end of stream") }
    return byte
}

private func readEvent(_ iterator: inout URLSession.AsyncBytes.Iterator) async throws -> Skid_V1_SubscribeEventsResponse? {
    let flags = try await nextByte(&iterator)
    guard flags == 0 || flags == 2 else { throw SkidError.protocolError("unsupported envelope flags \(flags)") }
    var length: UInt32 = 0
    for _ in 0..<4 {
        length = (length << 8) | UInt32(try await nextByte(&iterator))
    }
    guard length <= 16 << 20 else { throw SkidError.protocolError("envelope exceeds 16 MiB") }
    var payload = Data()
    payload.reserveCapacity(Int(length))
    for _ in 0..<length {
        payload.append(try await nextByte(&iterator))
    }
    if flags == 0 { return try Skid_V1_SubscribeEventsResponse(serializedBytes: payload) }
    guard try await iterator.next() == nil else { throw SkidError.protocolError("trailing bytes after EndStream") }
    guard let end = (try? JSONSerialization.jsonObject(with: payload)) as? [String: Any] else {
        throw SkidError.protocolError("invalid EndStream JSON")
    }
    if let value = end["error"], !(value is NSNull) {
        guard let error = rpcError(value) else { throw SkidError.protocolError("invalid EndStream error") }
        throw error
    }
    return nil
}
