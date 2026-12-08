import Foundation
import ServiceManagement

@main
struct TestMacLoginItem {
    static func main() throws {
        if #available(macOS 13, *) {
            try testUnregisteredHelper()
        }
        try withPreferences { defaults in
            var registrations = 0
            let register = { registrations += 1 }
            MacLoginItem.applyDefault(defaults: defaults, status: { MacLoginStatus() }, register: register)
            precondition(registrations == 1, "First launch enables login startup")
            try MacLoginItem.recordChoice(defaults: defaults) {}
            MacLoginItem.applyDefault(defaults: defaults, status: { MacLoginStatus() }, register: register)
            precondition(registrations == 1, "A later launch respects the user's opt-out")
        }
        try withPreferences { defaults in
            try MacLoginItem.recordChoice(defaults: defaults) {}
            MacLoginItem.applyDefault(defaults: defaults, status: { MacLoginStatus() }) {
                preconditionFailure("An explicit choice takes precedence over the default")
            }
        }
        for current in [MacLoginStatus(approvalRequired: true), MacLoginStatus(enabled: true)] {
            withPreferences { defaults in
                MacLoginItem.applyDefault(defaults: defaults, status: { current }) {
                    preconditionFailure("An existing login item must not be registered again")
                }
                MacLoginItem.applyDefault(defaults: defaults, status: { MacLoginStatus() }) {
                    preconditionFailure("A later system-level change must be respected")
                }
            }
        }
        withPreferences { defaults in
            MacLoginItem.applyDefault(defaults: defaults, status: { MacLoginStatus(supported: false) }) {
                preconditionFailure("Unavailable login items can't be registered")
            }
            var registered = false
            MacLoginItem.applyDefault(defaults: defaults, status: { MacLoginStatus() }) { registered = true }
            precondition(registered, "An unsupported launch does not consume the default")
        }
    }

    @available(macOS 13, *)
    static func testUnregisteredHelper() throws {
        for initial in [SMAppService.Status.notFound, .notRegistered] {
            try withPreferences { defaults in
                var status = initial
                var registrations = 0
                let visible = { MacLoginItem.statusForVerifiedHelper(status) }
                let update = { (enabled: Bool) in
                    try MacLoginItem.updateModern(enabled, status: { status }, register: {
                        registrations += 1
                        status = .enabled
                    }, unregister: { status = initial })
                }
                precondition(visible().supported && !visible().enabled, "A verified helper without a record is available")
                try update(false)
                precondition(registrations == 0 && status == initial, "Disabling an absent registration is safe")
                MacLoginItem.applyDefault(defaults: defaults, status: visible, register: { try update(true) })
                precondition(visible().enabled && registrations == 1, "First launch registers the verified helper")
                try MacLoginItem.recordChoice(defaults: defaults) { try update(false) }
                MacLoginItem.applyDefault(defaults: defaults, status: visible, register: { try update(true) })
                precondition(!visible().enabled && registrations == 1, "Turning the setting off survives relaunch")
            }
        }
    }

    static func withPreferences(_ test: (UserDefaults) throws -> Void) rethrows {
        let suite = "org.webdevicecable.login-test.\(UUID().uuidString)"
        let defaults = UserDefaults(suiteName: suite)!
        defer { defaults.removePersistentDomain(forName: suite) }
        try test(defaults)
    }
}
