import AppKit
import SkidCore
import UserNotifications

@MainActor final class NotificationController: NSObject, UNUserNotificationCenterDelegate {
    private let center: UNUserNotificationCenter? = Bundle.main.bundleURL.pathExtension == "app" ? .current() : nil
    private weak var model: AppModel?
    private var pendingIDs: Set<String>?
    var openMainWindow: (() -> Void)?
    private var mainWindow: NSWindow? { NSApp.windows.first { $0.identifier?.rawValue == "main" } }

    func start(model: AppModel) {
        self.model = model
        center?.delegate = self
        center?.requestAuthorization(options: [.alert, .sound, .badge]) { @Sendable _, _ in }
    }

    private func setBadge(_ next: String?) {
        if let dock = NSApp?.dockTile, dock.badgeLabel != next { dock.badgeLabel = next }
    }

    func syncSessions(_ sessions: [String: Skid_V1_Session]) {
        let count = sessions.values.count { $0.phase == .awaitingInteraction }
        setBadge(count > 0 ? String(count) : nil)
        guard let center else { return }
        let pending = Set(sessions.values.flatMap { session in
            session.pendingInteractions.map { "interaction:\(session.sessionID):\($0.providerRequestID)" }
        })
        guard pending != pendingIDs else { return }
        let previous = pendingIDs
        pendingIDs = pending
        if let previous {
            removeResolved(Array(previous))
        } else {
            Task {
                let delivered = await center.deliveredNotifications()
                removeResolved(delivered.map(\.request.identifier))
            }
        }
    }

    private func removeResolved(_ ids: [String]) {
        guard let pendingIDs, let center else { return }
        let stale = ids.filter { $0.hasPrefix("interaction:") && !pendingIDs.contains($0) }
        guard !stale.isEmpty else { return }
        center.removePendingNotificationRequests(withIdentifiers: stale)
        center.removeDeliveredNotifications(withIdentifiers: stale)
    }

    func clear() {
        pendingIDs = nil
        setBadge(nil)
    }

    private func isViewingSession(_ id: String) -> Bool {
        model?.store?.selectedSessionID == id && NSApp.isActive && mainWindow?.isKeyWindow == true
    }

    func post(notice: SkidNotice, store: SkidStore) {
        let id = notice.sessionID
        guard let center, !isViewingSession(id) else { return }
        let content = UNMutableNotificationContent()
        content.title = notice.sessionTitle
        content.userInfo = ["sessionID": id]
        let identifier: String
        switch notice.kind {
        case .interactionOpened(let prompt):
            identifier = "interaction:\(id):\(prompt.providerRequestID)"
            // The open event can arrive before the corresponding session upsert.
            pendingIDs?.insert(identifier)
            let question = prompt.question
            let message = question.message.isEmpty ? question.items.first?.prompt ?? "" : question.message
            content.body = [waitingWord(for: prompt), prompt.permission.toolName, prompt.permission.summary, message]
                .filter { !$0.isEmpty }.joined(separator: " · ")
            content.sound = .default
        case .turnCompleted:
            identifier = "turn:\(id):\(notice.seq)"
            content.body = "finished turn"
        case .error(let message):
            identifier = "error:\(id):\(notice.seq)"
            content.body = message
            content.sound = .default
        case .sessionExited(let ok, let reason):
            if ok, let session = store.sessions[id], !session.parentID.isEmpty { return }
            identifier = "exit:\(id):\(notice.seq)"
            if ok {
                content.body = "session ended"
            } else {
                content.body = reason.isEmpty ? "session failed" : "failed · \(reason)"
                content.sound = .default
            }
        }
        let request = UNNotificationRequest(identifier: identifier, content: content, trigger: nil)
        Task {
            guard model?.store === store, shouldPresent(identifier, sessionID: id) else { return }
            try? await center.add(request)
            removeResolved([identifier])
        }
    }

    nonisolated func userNotificationCenter(_ center: UNUserNotificationCenter, didReceive response: UNNotificationResponse) async {
        guard let id = response.notification.request.content.userInfo["sessionID"] as? String else { return }
        await showSession(id)
    }

    private func showSession(_ id: String) {
        if let window = mainWindow, window.isMiniaturized { window.deminiaturize(nil) }
        else { openMainWindow?() }
        NSApp.activate()
        mainWindow?.makeKeyAndOrderFront(nil)
        model?.isQuickSearchPresented = false
        model?.store?.selectSession(id)
    }

    nonisolated func userNotificationCenter(_ center: UNUserNotificationCenter, willPresent notification: UNNotification) async -> UNNotificationPresentationOptions {
        let request = notification.request
        guard let id = request.content.userInfo["sessionID"] as? String,
              await shouldPresent(request.identifier, sessionID: id) else { return [] }
        return request.content.sound == nil ? [.banner] : [.banner, .sound]
    }

    private func shouldPresent(_ identifier: String, sessionID: String) -> Bool {
        !isViewingSession(sessionID) && (!identifier.hasPrefix("interaction:") || pendingIDs?.contains(identifier) == true)
    }
}
