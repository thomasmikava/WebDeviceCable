import Foundation
import ServiceManagement

struct MacLoginStatus: Encodable {
    var supported = true
    var enabled = false
    var approvalRequired = false
    var reason: String?
}

enum MacLoginItem {
    static let helperName = "WebDeviceCableLogin.app"
    static let startArgument = "--started-at-login"
    private static let defaultHandled = "WDCStartAtLoginDefaultHandled"
    private static let defaultFailed = "WDCStartAtLoginDefaultFailed"

    private static var installedHelper: String? {
        let bundle = Bundle.main
        let directory = bundle.bundleURL.resolvingSymlinksInPath().deletingLastPathComponent()
        let userApplications = FileManager.default.homeDirectoryForCurrentUser
            .appendingPathComponent("Applications", isDirectory: true).resolvingSymlinksInPath()
        guard ["/Applications", userApplications.path].contains(directory.path),
              let identifier = bundle.bundleIdentifier,
              identifier == "org.webdevicecable.local",
              let helper = Bundle(url: bundle.bundleURL.appendingPathComponent("Contents/Library/LoginItems/\(helperName)")),
              helper.bundleIdentifier == identifier + ".login",
              let executable = helper.executableURL,
              FileManager.default.isExecutableFile(atPath: executable.path) else { return nil }
        return identifier + ".login"
    }

    private static func status(_ identifier: String) throws -> MacLoginStatus {
        if #available(macOS 13, *) {
            return statusForVerifiedHelper(SMAppService.loginItem(identifier: identifier).status)
        }
        return try legacyStatus(identifier)
    }

    @available(macOS 13, *)
    static func statusForVerifiedHelper(_ status: SMAppService.Status) -> MacLoginStatus {
        switch status {
        case .enabled: return MacLoginStatus(enabled: true)
        // macOS can report .notFound when it has no registration record for
        // an existing helper. The caller has already checked the helper bundle.
        case .notRegistered, .notFound: return MacLoginStatus()
        case .requiresApproval:
            return MacLoginStatus(approvalRequired: true,
                reason: "Allow WebDeviceCable in macOS System Settings → General → Login Items & Extensions.")
        @unknown default:
            return MacLoginStatus(supported: false, reason: "macOS returned an unknown login item status.")
        }
    }

    @available(macOS, introduced: 12, deprecated: 13, message: "Monterey support")
    private static func legacyStatus(_ identifier: String) throws -> MacLoginStatus {
        // Service Management documents this read for SMLoginItemSetEnabled state.
        guard let jobs = SMCopyAllJobDictionaries(kSMDomainUserLaunchd)?.takeRetainedValue() as? [[String: Any]] else {
            throw LoginError(message: "macOS could not read login items.")
        }
        return MacLoginStatus(enabled: jobs.contains { $0["Label"] as? String == identifier })
    }

    private static func set(_ enabled: Bool, identifier: String) throws {
        if #available(macOS 13, *) {
            let service = SMAppService.loginItem(identifier: identifier)
            try updateModern(enabled, status: { service.status }, register: { try service.register() },
                             unregister: { try service.unregister() })
        } else {
            try setLegacy(enabled, identifier: identifier)
        }
    }

    @available(macOS 13, *)
    static func updateModern(_ enabled: Bool, status: () -> SMAppService.Status,
                             register: () throws -> Void, unregister: () throws -> Void) throws {
        switch (enabled, status()) {
        case (true, .notRegistered), (true, .notFound):
            do {
                try register()
            } catch {
                let current = status()
                if current != .enabled && current != .requiresApproval { throw error }
            }
        case (false, .enabled), (false, .requiresApproval):
            try unregister()
        case (true, .enabled), (true, .requiresApproval), (false, .notRegistered), (false, .notFound):
            return
        default:
            throw LoginError(message: "macOS returned an unknown login item status.")
        }
    }

    @available(macOS, introduced: 12, deprecated: 13, message: "Monterey support")
    private static func setLegacy(_ enabled: Bool, identifier: String) throws {
        if !SMLoginItemSetEnabled(identifier as CFString, enabled) {
            throw LoginError(message: "macOS could not change the WebDeviceCable login item.")
        }
    }

    static func applyDefault() {
        guard let identifier = installedHelper else { return }
        applyDefault(defaults: .standard, status: { try status(identifier) }, register: { try set(true, identifier: identifier) })
    }

    static func applyDefault(defaults: UserDefaults, status: () throws -> MacLoginStatus, register: () throws -> Void) {
        guard !defaults.bool(forKey: defaultHandled), let current = try? status(), current.supported else { return }
        // Only the first installed launch enrolls automatically. Later WDC
        // and System Settings choices belong to the user.
        defaults.set(true, forKey: defaultHandled)
        if !current.enabled && !current.approvalRequired {
            do {
                try register()
            } catch {
                defaults.set(true, forKey: defaultFailed)
            }
        }
    }

    static func recordChoice(defaults: UserDefaults, change: () throws -> Void) throws {
        defaults.set(true, forKey: defaultHandled)
        try change()
        defaults.removeObject(forKey: defaultFailed)
    }

    static func runCommand(_ arguments: [String]) -> Bool {
        guard arguments.first == "--wdc-login-item" else { return false }
        do {
            guard arguments.count == 2, ["status", "enable", "disable"].contains(arguments[1]) else {
                throw LoginError(message: "Unknown login item operation.")
            }
            let operation = arguments[1]
            guard let identifier = installedHelper else {
                let reason = "Install WebDeviceCable in Applications to enable Start at login."
                if operation != "status" { throw LoginError(message: reason) }
                try printStatus(MacLoginStatus(supported: false, reason: reason))
                return true
            }
            if operation != "status" {
                try recordChoice(defaults: .standard) { try set(operation == "enable", identifier: identifier) }
            }
            var result = try status(identifier)
            if result.supported && !result.enabled && !result.approvalRequired && UserDefaults.standard.bool(forKey: defaultFailed) {
                result.reason = "macOS could not enable Start at login automatically. Use the switch to try again."
            }
            try printStatus(result)
        } catch {
            FileHandle.standardError.write(Data((error.localizedDescription + "\n").utf8))
            exit(1)
        }
        return true
    }

    private static func printStatus(_ status: MacLoginStatus) throws {
        print(String(decoding: try JSONEncoder().encode(status), as: UTF8.self))
    }

    private struct LoginError: LocalizedError {
        let message: String
        var errorDescription: String? { message }
    }
}
