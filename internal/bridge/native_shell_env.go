package bridge

import (
	"encoding/json"
	"errors"
	"strings"
)

// Codex applies profile-defined set values after its secret exclusions. Pin
// both the admitted names and their values to WDC's filtered process inputs.
func configureCodexShellEnvironment(config map[string]any) {
	filters := map[string]any{}
	values := map[string]any{}
	for _, entry := range clientEnv() {
		key, value, _ := strings.Cut(entry, "=")
		switch strings.ToLower(key) {
		case "codex_home", "claude_config_dir":
			continue
		}
		filters[strings.ToLower(key)] = "include"
		values[key] = value
	}
	config["allow_login_shell"] = false
	config["shell_environment_policy"] = map[string]any{
		"inherit": "none", "ignore_default_excludes": false,
		"experimental_use_profile": false, "filters": filters, "set": values,
	}
}

func verifyCodexShellEnvironment(config map[string]json.RawMessage, expected map[string]any) error {
	unverified := errors.New("native shell environment could not be restricted to WDC's allowlist")
	var loginShell *bool
	var policy struct {
		Inherit               string            `json:"inherit"`
		IgnoreDefaultExcludes *bool             `json:"ignore_default_excludes"`
		UseProfile            *bool             `json:"experimental_use_profile"`
		Filters               map[string]string `json:"filters"`
		IncludeOnly           []string          `json:"include_only"`
		Set                   map[string]string `json:"set"`
	}
	if json.Unmarshal(config["allow_login_shell"], &loginShell) != nil || loginShell == nil || *loginShell ||
		json.Unmarshal(config["shell_environment_policy"], &policy) != nil ||
		policy.Inherit != "none" || policy.IgnoreDefaultExcludes == nil || *policy.IgnoreDefaultExcludes ||
		policy.UseProfile == nil || *policy.UseProfile || len(policy.IncludeOnly) != 0 {
		return unverified
	}
	filters := expected["filters"].(map[string]any)
	includes := map[string]bool{}
	for pattern, filter := range policy.Filters {
		if filter == "exclude" {
			continue
		}
		key := strings.ToLower(pattern)
		if filter != "include" || filters[key] != "include" {
			return unverified
		}
		includes[key] = true
	}
	// A filter policy with no include entries has no allowlist.
	if len(includes) == 0 || len(includes) != len(filters) {
		return unverified
	}
	values := expected["set"].(map[string]any)
	for key, value := range policy.Set {
		if includes[strings.ToLower(key)] && values[key] != value {
			return unverified
		}
	}
	for key, value := range values {
		if policy.Set[key] != value {
			return unverified
		}
	}
	return nil
}
