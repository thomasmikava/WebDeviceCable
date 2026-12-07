import AppKit

@main
struct LoginLauncher {
    static func main() {
        // <main>.app/Contents/Library/LoginItems/<helper>.app
        let app = Bundle.main.bundleURL
            .deletingLastPathComponent().deletingLastPathComponent()
            .deletingLastPathComponent().deletingLastPathComponent()
        guard let parent = Bundle(url: app), let id = parent.bundleIdentifier,
              Bundle.main.bundleIdentifier == id + ".login" else { return }

        if NSRunningApplication.runningApplications(withBundleIdentifier: id).isEmpty {
            let configuration = NSWorkspace.OpenConfiguration()
            configuration.arguments = [MacLoginItem.startArgument]
            configuration.activates = false
            configuration.addsToRecentItems = false
            NSWorkspace.shared.openApplication(at: app, configuration: configuration) { _, error in
                if let error { NSLog("WebDeviceCable login launch: %@", error.localizedDescription) }
                if #available(macOS 13, *) { exit(0) }
            }
        } else if #available(macOS 13, *) {
            return
        }
        // Monterey keeps SMLoginItemSetEnabled helpers running for the login session.
        dispatchMain()
    }
}
