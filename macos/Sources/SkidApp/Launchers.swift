import IOKit
import SkidCore
import AppKit

func platformUUID() -> String {
    let service = IOServiceGetMatchingService(kIOMainPortDefault, IOServiceMatching("IOPlatformExpertDevice"))
    guard service != 0 else { return "" }
    defer { IOObjectRelease(service) }
    return IORegistryEntryCreateCFProperty(service, "IOPlatformUUID" as CFString, nil, 0)?.takeRetainedValue() as? String ?? ""
}

func terminalURL() -> URL {
    let configured = UserDefaults.standard.string(forKey: "terminalAppPath") ?? ""
    let path = [configured, "/Applications/Ghostty.app"].first(where: isDirectory)
    return URL(fileURLWithPath: path ?? "/System/Applications/Utilities/Terminal.app")
}

struct EditorApp {
    let bundleID, name, productCode: String
    let appURL: URL

    static func discover() -> [EditorApp] {
        let fm = FileManager.default
        let user = fm.homeDirectoryForCurrentUser.appending(path: "Applications")
        let system = URL(filePath: "/Applications", directoryHint: .isDirectory)
        var found: [String: (app: EditorApp, version: String)] = [:]
        for folder in [system, user, user.appending(path: "JetBrains Toolbox")] {
            let entries = (try? fm.contentsOfDirectory(at: folder, includingPropertiesForKeys: nil)) ?? []
            for url in entries where url.pathExtension == "app" {
                guard let info = Bundle(url: url)?.infoDictionary,
                      let id = info["CFBundleIdentifier"] as? String, id.hasPrefix("com.jetbrains."),
                      !["com.jetbrains.toolbox", "com.jetbrains.gateway", "com.jetbrains.jbr"].contains(id),
                      let build = info["CFBundleVersion"] as? String, !build.hasPrefix("JBC-"),
                      let match = build.prefixMatch(of: /([A-Z]{2,3})-/) else { continue }
                let version = info["CFBundleShortVersionString"] as? String ?? ""
                if let old = found[id] {
                    if folder != system && old.app.appURL.deletingLastPathComponent() == system { continue }
                    if version.compare(old.version, options: .numeric) != .orderedDescending { continue }
                }
                let rawName = info["CFBundleName"] as? String
                let name = rawName.flatMap { $0.isEmpty ? nil : $0 } ?? url.deletingPathExtension().lastPathComponent
                found[id] = (EditorApp(bundleID: id, name: name, productCode: String(match.1), appURL: url), version)
            }
        }
        return found.values.map(\.app).sorted { ($0.name, $0.bundleID) < ($1.name, $1.bundleID) }
    }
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

extension AppController {
    var defaultEditorBundleID: String? {
        get { UserDefaults.standard.string(forKey: "defaultEditorBundleID") }
        set { UserDefaults.standard.set(newValue, forKey: "defaultEditorBundleID") }
    }

    func isLocal(_ hostID: String) -> Bool {
        isLocalHost(hostID, hosts: store?.hosts ?? [:], localMachineID: localMachineID, localHostName: ProcessInfo.processInfo.hostName)
    }

    private func open(_ target: URL, in app: URL, removeOnFailure: Bool = false) {
        Task {
            do {
                _ = try await NSWorkspace.shared.open([target], withApplicationAt: app, configuration: .init())
            } catch {
                if removeOnFailure { try? FileManager.default.removeItem(at: target) }
                statusNotice = .error(error.localizedDescription)
            }
        }
    }

    private func openDirectory(_ dir: String, in app: URL) {
        guard isDirectory(dir) else {
            statusNotice = .error("expected an existing absolute directory at \(dir).")
            return
        }
        open(URL(fileURLWithPath: dir), in: app)
    }

    func openTerminal(_ session: Skid_V1_Session) {
        let app = terminalAppURL
        guard app.pathExtension == "app", isDirectory(app.path), let bundle = Bundle(url: app) else {
            statusNotice = .error("no terminal app at \(app.path).")
            return
        }
        if isLocal(session.hostID) { return openDirectory(session.effectiveDir, in: app) }
        let host = session.hostID, command = remoteSSHDirectory(dir: session.effectiveDir)
        guard validSSHHost(host), !command.isEmpty else {
            statusNotice = .error("invalid ssh host or remote directory.")
            return
        }
        if bundle.bundleIdentifier == "com.mitchellh.ghostty" {
            Task {
                do {
                    try await openGhostty(app, host: host, command: command)
                } catch { statusNotice = .error(error.localizedDescription) }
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
            statusNotice = .error("could not create \(script.path).")
            return
        }
        open(script, in: app, removeOnFailure: true)
    }

    func openEditor(_ session: Skid_V1_Session, change: (root: String, file: GroupedDiffFile)? = nil) {
        let editor = editors.first { $0.bundleID == defaultEditorBundleID } ?? editors.first
        if isLocal(session.hostID) {
            guard let editor else {
                statusNotice = .error("install a JetBrains IDE to open local projects.")
                return
            }
            guard let (root, file) = change else { return openDirectory(session.effectiveDir, in: editor.appURL) }
            let target = URL(fileURLWithPath: root + "/" + file.path.raw)
            guard file.canOpenInEditor, root.hasPrefix("/"),
                  (try? target.resourceValues(forKeys: [.isRegularFileKey]).isRegularFile) == true else {
                statusNotice = .error("no regular file at \(target.path).")
                return
            }
            return open(target, in: editor.appURL)
        }
        let project = change.flatMap { $0.root.isEmpty ? nil : $0.root } ?? session.effectiveDir
        guard let url = remoteJetBrainsProject(host: session.hostID, projectDir: project, productCode: editor?.productCode) else {
            statusNotice = .error("invalid ssh host or project directory.")
            return
        }
        guard NSWorkspace.shared.urlForApplication(toOpen: url) != nil else {
            statusNotice = .error("install JetBrains Toolbox to open remote Linux projects in JetBrains.")
            return
        }
        if !NSWorkspace.shared.open(url) { statusNotice = .error("could not open \(project) in JetBrains.") }
    }

    func editorMenu(at view: NSView) {
        guard let session = selectedSession else { return }
        let menu = NSMenu()
        let chosen = editors.first { $0.bundleID == defaultEditorBundleID } ?? editors.first
        for editor in editors {
            menu.addItem(MenuItem(editor.name, checked: editor.bundleID == chosen?.bundleID) {
                self.defaultEditorBundleID = editor.bundleID
                self.openEditor(session)
            })
        }
        if editors.isEmpty { openEditor(session) }
        else { menu.popUp(positioning: nil, at: NSPoint(x: 0, y: view.isFlipped ? view.bounds.height : 0), in: view) }
    }
}
