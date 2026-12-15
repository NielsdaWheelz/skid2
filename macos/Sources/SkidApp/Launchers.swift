import IOKit
import SkidCore
import SwiftUI

func platformUUID() -> String {
    let service = IOServiceGetMatchingService(kIOMainPortDefault, IOServiceMatching("IOPlatformExpertDevice"))
    guard service != 0 else { return "" }
    defer { IOObjectRelease(service) }
    return IORegistryEntryCreateCFProperty(service, "IOPlatformUUID" as CFString, nil, 0)?.takeRetainedValue() as? String ?? ""
}

@MainActor func appIcon(at url: URL?, fallback: String) -> Image {
    guard let url, FileManager.default.fileExists(atPath: url.path),
          let icon = NSWorkspace.shared.icon(forFile: url.path).copy() as? NSImage else { return Image(systemName: fallback) }
    icon.size = NSSize(width: 16, height: 16)
    return Image(nsImage: icon).renderingMode(.original)
}

private func isDirectory(_ path: String) -> Bool {
    var directory: ObjCBool = false
    return path.hasPrefix("/") && FileManager.default.fileExists(atPath: path, isDirectory: &directory) && directory.boolValue
}

private struct LaunchError: LocalizedError {
    let errorDescription: String?
}

@concurrent private func openGhostty(_ app: URL, host: String, command: String) async throws {
    let process = try Process.run(URL(fileURLWithPath: "/usr/bin/open"),
                                  arguments: ["-na", app.path, "--args", "-e", "/usr/bin/ssh", "-t", "--", host, command])
    process.waitUntilExit()
    guard process.terminationStatus == 0 else {
        throw LaunchError(errorDescription: "could not open Ghostty at \(app.path).")
    }
}

extension Skid_V1_DiffFile {
    func canOpenLocally(root: String, editor: EditorApp?) -> Bool {
        !isDeleted && !isDir && editor != nil && root.hasPrefix("/")
    }
}

extension AppModel {
    func isLocal(_ session: Skid_V1_Session) -> Bool {
        isLocalHost(session.hostID, hosts: store?.hosts ?? [:], localMachineID: localMachineID, localHostName: ProcessInfo.processInfo.hostName)
    }

    private func open(_ target: URL, in app: URL, removeOnFailure: Bool = false) {
        Task {
            do {
                _ = try await NSWorkspace.shared.open([target], withApplicationAt: app, configuration: .init())
            } catch {
                if removeOnFailure { try? FileManager.default.removeItem(at: target) }
                sessionAlert = .error(error.localizedDescription)
            }
        }
    }

    private func openDirectory(_ dir: String, in app: URL) {
        guard isDirectory(dir) else {
            sessionAlert = .error("expected an existing absolute directory at \(dir).")
            return
        }
        open(URL(fileURLWithPath: dir), in: app)
    }

    func openTerminal(_ session: Skid_V1_Session, app: URL) {
        guard app.pathExtension == "app", isDirectory(app.path), let bundle = Bundle(url: app) else {
            sessionAlert = .error("no terminal app at \(app.path). choose an application in settings.")
            return
        }
        if isLocal(session) { return openDirectory(session.effectiveDir, in: app) }
        let host = session.hostID, command = remoteSSHCommand(dir: session.effectiveDir)
        guard validSSHHost(host), !command.isEmpty else {
            sessionAlert = .error("invalid ssh host or remote directory.")
            return
        }
        if bundle.bundleIdentifier == "com.mitchellh.ghostty" {
            Task {
                do {
                    try await openGhostty(app, host: host, command: command)
                } catch { sessionAlert = .error(error.localizedDescription) }
            }
            return
        }
        let script = FileManager.default.temporaryDirectory.appending(path: "skid-ssh-\(UUID()).command")
        let body = """
            #!/bin/sh
            rm -f "$0"
            exec /usr/bin/ssh -t -- \(shellQuote(host)) \(shellQuote(command))

            """
        guard FileManager.default.createFile(atPath: script.path, contents: Data(body.utf8), attributes: [.posixPermissions: 0o700]) else {
            sessionAlert = .error("could not create \(script.path).")
            return
        }
        open(script, in: app, removeOnFailure: true)
    }

    func openEditor(_ session: Skid_V1_Session, editor: EditorApp?, change: (root: String, file: Skid_V1_DiffFile)? = nil) {
        if isLocal(session) {
            guard let editor else {
                sessionAlert = .error("install a JetBrains IDE to open local projects.")
                return
            }
            guard let (root, file) = change else { return openDirectory(session.effectiveDir, in: editor.appURL) }
            let target = URL(fileURLWithPath: root + "/" + file.path)
            guard file.canOpenLocally(root: root, editor: editor),
                  (try? target.resourceValues(forKeys: [.isRegularFileKey]).isRegularFile) == true else {
                sessionAlert = .error("no regular file at \(target.path).")
                return
            }
            return open(target, in: editor.appURL)
        }
        let project = change.flatMap { $0.root.isEmpty ? nil : $0.root } ?? session.effectiveDir
        guard let url = jetbrainsRemoteURL(host: session.hostID, projectDir: project, productCode: editor?.productCode) else {
            sessionAlert = .error("invalid ssh host or project directory.")
            return
        }
        guard NSWorkspace.shared.urlForApplication(toOpen: url) != nil else {
            sessionAlert = .error("install JetBrains Toolbox to open remote Linux projects in JetBrains.")
            return
        }
        if !NSWorkspace.shared.open(url) { sessionAlert = .error("could not open \(project) in JetBrains.") }
    }
}

struct LauncherButtons: View {
    let model: AppModel
    private var prefs = SkidPrefs()

    var body: some View {
        let session = model.selectedSession
        let editor = prefs.activeEditor(in: model.editors)
        let terminal = URL(fileURLWithPath: prefs.terminalAppPath.isEmpty ? "/System/Applications/Utilities/Terminal.app" : prefs.terminalAppPath)
        Group {
            Button {
                if let session { model.openTerminal(session, app: terminal) }
            } label: {
                appIcon(at: terminal, fallback: "terminal")
            }.help("open terminal")
            Menu {
                ForEach(model.editors, id: \.bundleID) { app in
                    Toggle(isOn: Binding(get: { app.bundleID == editor?.bundleID }, set: { _ in
                        prefs.defaultEditorBundleID = app.bundleID
                        if let session { model.openEditor(session, editor: app) }
                    })) {
                        Label { Text(app.name) } icon: { appIcon(at: app.appURL, fallback: "chevron.left.forwardslash.chevron.right") }
                    }
                }
            } label: {
                appIcon(at: editor?.appURL, fallback: "chevron.left.forwardslash.chevron.right")
            } primaryAction: {
                if let session { model.openEditor(session, editor: editor) }
            }.help("open in \(editor?.name ?? "JetBrains")")
        }.disabled(session?.effectiveDir.isEmpty != false)
    }
}
