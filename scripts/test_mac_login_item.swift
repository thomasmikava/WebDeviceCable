import Foundation

@main
struct TestMacLoginItem {
    static func main() throws {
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

    static func withPreferences(_ test: (UserDefaults) throws -> Void) rethrows {
        let suite = "org.webdevicecable.login-test.\(UUID().uuidString)"
        let defaults = UserDefaults(suiteName: suite)!
        defer { defaults.removePersistentDomain(forName: suite) }
        try test(defaults)
    }
}
