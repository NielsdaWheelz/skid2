import AppKit
import SkidCore
import UserNotifications

@MainActor final class NotificationController: NSObject, UNUserNotificationCenterDelegate {
    private let center: UNUserNotificationCenter? = Bundle.main.bundleURL.pathExtension == "app" ? .current() : nil
    private weak var model: AppModel?
    private var pendingIDs: Set<String>?
    var openMainWindow: (() -> Void)?

    func start(model: AppModel) {
        self.model = model
        center?.delegate = self
        center?.requestAuthorization(options: [.alert, .sound, .badge]) { @Sendable _, _ in }
    }

    func syncSessions(waiting: Int, pending: Set<String>?) {
        let next = waiting > 0 ? String(waiting) : nil
        if let dock = NSApp?.dockTile, dock.badgeLabel != next { dock.badgeLabel = next }
        guard let center, pending != pendingIDs else { return }
        let previous = pendingIDs
        pendingIDs = pending
        if let previous { return removeResolved(previous) }
        Task { removeResolved(await center.deliveredNotifications().map(\.request.identifier)) }
    }

    private func removeResolved(_ ids: some Sequence<String>) {
        guard let center else { return }
        let stale = ids.filter { $0.hasPrefix("interaction:") && pendingIDs?.contains($0) != true }
        guard !stale.isEmpty else { return }
        center.removePendingNotificationRequests(withIdentifiers: stale)
        center.removeDeliveredNotifications(withIdentifiers: stale)
    }

    private func isViewingSession(_ id: String) -> Bool {
        model?.isMainWindowKey == true && model?.store?.selectedSessionID == id
    }

    func post(_ notice: SkidNotice) {
        let id = notice.sessionID
        guard let center, let store = model?.store, !isViewingSession(id) else { return }
        let content = UNMutableNotificationContent()
        content.title = notice.sessionTitle
        content.userInfo = ["sessionID": id]
        let identifier: String
        switch notice.kind {
        case .interactionOpened(let prompt):
            guard store.sessions[id]?.isOpen == true else { return }
            identifier = interactionKey(prompt)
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
            if store.sessions[id]?.phase == .closing || (ok && store.sessions[id]?.parentID.isEmpty == false) { return }
            identifier = "exit:\(id):\(notice.seq)"
            content.body = ok ? "session ended" : (reason.isEmpty ? "session failed" : "failed · \(reason)")
            if !ok { content.sound = .default }
        }
        let request = UNNotificationRequest(identifier: identifier, content: content, trigger: nil)
        Task {
            guard model?.store === store, shouldPresent(identifier, sessionID: id) else { return }
            do { try await center.add(request) }
            catch { if model?.store === store { model?.statusNotice = error.localizedDescription } }
            removeResolved([identifier])
        }
    }

    nonisolated func userNotificationCenter(_ center: UNUserNotificationCenter, didReceive response: UNNotificationResponse) async {
        guard let id = response.notification.request.content.userInfo["sessionID"] as? String else { return }
        await showSession(id)
    }

    private func showSession(_ id: String) {
        guard let model, model.store?.sessions[id] != nil else { return }
        if let window = model.mainWindow, window.isMiniaturized { window.deminiaturize(nil) }
        else { openMainWindow?() }
        NSApp.activate()
        model.mainWindow?.makeKeyAndOrderFront(nil)
        model.selectSession(id)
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
