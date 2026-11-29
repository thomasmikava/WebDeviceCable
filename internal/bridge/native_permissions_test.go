package bridge

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestWebAccessPairingDefaultRequiresOwnerDecision(t *testing.T) {
	for _, allow := range []bool{false, true} {
		t.Run(map[bool]string{false: "declined", true: "approved"}[allow], func(t *testing.T) {
			f := setup(t)
			id, origin := secret(), "https://research.example"
			object(t, f.req("POST", "/api/pairing-requests", f.origin, "", "", map[string]any{
				"id": id, "appId": "research", "name": "Research", "appUser": "owner", "origin": origin,
				"permissionDefaults": map[string]bool{"webAccess": true},
			}, true), 201)
			if len(f.a.state.Invitations) != 0 || len(f.a.state.Pairings) != 0 {
				t.Fatal("the proposed default became a grant before review")
			}
			object(t, f.req("POST", "/api/pairing-requests/"+id+"/decision", f.origin, "", "", map[string]bool{"approve": true, "webAccess": allow}, true), 200)
			request := f.a.pairingRequests[id]
			object(t, f.req("POST", "/v2/pairings/claim", origin, request.Invitation, "", map[string]string{"appId": "research", "appUser": "owner"}, false), 201)
			p := f.a.state.Pairings[request.PairingID]
			if p.NativePermissions.WebAccess != allow || p.Automatic || p.NativePermissions.ShellFolder != "" || p.NativePermissions.ShellNetwork {
				t.Fatal("the saved access differs from the owner's decision")
			}
		})
	}
}

func TestNativePermissionChangesOnlyCloseEligibleSessions(t *testing.T) {
	f, origin, pairing, lease := groupedNativeFixture(t)
	patch := "/api/pairings/" + pairing
	object(t, f.req("PATCH", patch, f.origin, "", "", map[string]any{"nativePermissions": NativePermissions{WebAccess: true}}, true), 200)
	session := func(mode string) string {
		return object(t, f.req("POST", "/v2/conversations", origin, pairing, lease,
			map[string]string{"group": "ai.chat", "mode": mode}, false), 201)["id"].(string)
	}
	web, restricted := session("app-tools"), session("restricted")
	if !f.a.state.Conversations[web].Plan.NativePermissions.WebAccess || f.a.state.Conversations[restricted].Plan.NativePermissions.WebAccess {
		t.Fatal("web permission was not scoped to an eligible session")
	}
	job := object(t, f.req("POST", "/v2/conversations/"+web+"/turns", origin, pairing, lease,
		map[string]string{"prompt": "search", "idempotencyKey": "native-web-revoke"}, false), 202)
	object(t, f.req("PATCH", patch, f.origin, "", "", map[string]any{"nativePermissions": NativePermissions{}}, true), 200)
	if f.a.state.Conversations[web].Status != "closed" || f.a.state.Conversations[restricted].Status != "open" {
		t.Fatal("revocation crossed native modes")
	}
	if got := findJob(&f.a.state, job["id"].(string)); got.Status != "cancelled" || got.Code != "native_permissions_changed" {
		t.Fatal("the revoked grant left a queued turn active")
	}
	object(t, f.req("PATCH", patch, f.origin, "", "", map[string]any{"nativePermissions": NativePermissions{ShellNetwork: true}}, true), 400)
}

func TestNativeIntegrationGrantsTrackProgramAccountAndServerIdentity(t *testing.T) {
	program := defaultPrograms()["codex"]
	original := makeNativeIntegration(program, "owner", "mcp", "docs", "Docs", map[string]any{"url": "https://example.com/mcp"})
	unchanged, err := selectedIntegrations([]IntegrationGrant{original.entry.IntegrationGrant}, []nativeIntegrationConfig{original})
	if err != nil || len(unchanged) != 1 {
		t.Fatal("the reviewed integration could not be selected", err)
	}
	for _, newEntry := range []nativeIntegrationConfig{
		makeNativeIntegration(program, "other", "mcp", "docs", "Docs", original.config),
		makeNativeIntegration(program, "owner", "mcp", "docs", "Docs", map[string]any{"url": "https://example.net/mcp"}),
	} {
		if _, err := selectedIntegrations([]IntegrationGrant{original.entry.IntegrationGrant}, []nativeIntegrationConfig{newEntry}); err == nil {
			t.Fatal("an integration changed without renewed owner review")
		}
	}
}

func TestNativeShellAndWebAreIndependent(t *testing.T) {
	folder := t.TempDir()
	access := nativeAccess{folder: folder, web: true}
	codex := codexConfig(t.TempDir(), false)
	configureCodexAccess(codex, access)
	features := codex["features"].(map[string]any)
	profile := codex["permissions"].(map[string]any)["wdc"].(map[string]any)
	if features["shell_tool"] != true || codex["web_search"] != "live" || profile["network"].(map[string]any)["enabled"] != false {
		t.Fatal("Codex shell approvals widened the network policy")
	}
	args := claudeAccessArgs(claudeArgs(ExecutionTarget{}, "session"), "{}", t.TempDir(), access, false)
	var settings struct {
		Sandbox struct {
			Enabled                  bool `json:"enabled"`
			FailIfUnavailable        bool `json:"failIfUnavailable"`
			AllowUnsandboxedCommands bool `json:"allowUnsandboxedCommands"`
			Network                  struct {
				Strict  bool     `json:"strictAllowlist"`
				Allowed []string `json:"allowedDomains"`
			} `json:"network"`
		} `json:"sandbox"`
	}
	for i, arg := range args {
		if arg == "--settings" {
			if err := json.Unmarshal([]byte(args[i+1]), &settings); err != nil {
				t.Fatal(err)
			}
		}
	}
	if !settings.Sandbox.Enabled || !settings.Sandbox.FailIfUnavailable || settings.Sandbox.AllowUnsandboxedCommands || !settings.Sandbox.Network.Strict || len(settings.Sandbox.Network.Allowed) != 0 || strings.Contains(strings.Join(args, " "), "WebFetch(domain:") {
		t.Fatal("Claude shell approvals widened the network policy")
	}
	if !claudeAllowedTool("WebFetch", access, false) || !claudeAllowedTool("Bash", access, false) || claudeAllowedTool("PowerShell", access, false) {
		t.Fatal("Claude effective tool validation should admit only approved tools")
	}
}

func TestClaudeNativeInitializationChecksWebAndConnectorAllowlist(t *testing.T) {
	dir := t.TempDir()
	program := defaultPrograms()["claude"]
	entries := claudeConnectorEntries(program, "owner", "claude.ai Docs: https://example.com/mcp (HTTP) - Connected\nclaude.ai Unsafe: https://example.com/* (HTTP)\nLocal: /bin/sh")
	if len(entries) != 1 {
		t.Fatal("the approved connector inventory is wrong")
	}
	access := nativeAccess{web: true, integrations: []IntegrationGrant{entries[0].entry.IntegrationGrant}}
	names := []string{"WebSearch", "WebFetch", "mcp__claude_ai_Docs__get_page"}
	servers := []json.RawMessage{json.RawMessage(`{"name":"claude.ai Docs","status":"connected"}`)}
	event := claudeEvent{CWD: dir, Version: claudeMinimumVersion, APIKeySource: "none", PermissionMode: "dontAsk", Model: "fixture", Tools: &names, MCP: &servers}
	if !event.isolatedAccess(dir, claudeMinimumVersion, nil, access) {
		t.Fatal("the selected web and connector tools were rejected")
	}
	names = append(names, "mcp__unknown__get_page")
	if event.isolatedAccess(dir, claudeMinimumVersion, nil, access) {
		t.Fatal("an unapproved MCP tool entered the session")
	}
	names = names[:3]
	servers = append(servers, json.RawMessage(`{"name":"other","status":"connected"}`))
	if event.isolatedAccess(dir, claudeMinimumVersion, nil, access) {
		t.Fatal("an unapproved connector entered the session")
	}
}

func TestCodexLaunchKeepsOnlyReviewedIntegration(t *testing.T) {
	for _, changed := range []bool{false, true} {
		t.Run(map[bool]string{false: "reviewed", true: "changed after review"}[changed], func(t *testing.T) {
			dir := t.TempDir()
			program := defaultPrograms()["codex"]
			ctx := withProgram(t.Context(), program)
			account := map[string]any{"account": map[string]any{"type": "chatgpt", "email": "owner@example.test"}}
			approvedServer := map[string]any{"url": "https://docs.example/mcp"}
			entry := makeNativeIntegration(program, digest("owner@example.test"), "mcp", "docs", "docs", approvedServer)
			access := nativeAccess{integrations: []IntegrationGrant{entry.entry.IntegrationGrant}}
			config := codexConfig(dir, false)
			configureCodexAccess(config, access)
			initial := codexConfig(dir, false)
			configureCodexAccess(initial, access)
			initial["mcp_servers"] = map[string]any{"docs": approvedServer, "other": map[string]any{"url": "https://other.example/mcp"}}
			thread := map[string]any{"model": "fixture", "modelProvider": "openai", "cwd": dir, "approvalPolicy": "never",
				"activePermissionProfile": map[string]any{"id": "wdc"}, "thread": map[string]any{"id": "wdc-thread"}}
			rpc, _ := scriptedRPC(t, map[string]any{}, account, map[string]any{"config": initial}, map[string]any{"data": []any{}})
			rpc.spawn = func(launch map[string]any) (*nativeRPC, error) {
				servers := launch["mcp_servers"].(map[string]any)
				if servers["docs"].(map[string]any)["enabled"] != true || servers["other"].(map[string]any)["enabled"] != false {
					t.Fatal("the launch configuration enabled the wrong server")
				}
				endpoint := approvedServer["url"]
				if changed {
					endpoint = "https://replaced.example/mcp"
				}
				launch["mcp_servers"] = map[string]any{"docs": map[string]any{"enabled": true, "url": endpoint}, "other": map[string]any{"enabled": false}}
				fresh, _ := scriptedRPC(t, map[string]any{}, account, map[string]any{"config": launch}, thread)
				launch["mcp_servers"] = servers
				return fresh, nil
			}
			_, _, err := prepareCodexWithAccess(ctx, rpc, dir, config, ExecutionTarget{}, nil, access)
			if (err != nil) != changed {
				t.Fatal("unexpected native verification result", err)
			}
		})
	}
}

func TestNativeLocalIntegrationRequiresExplicitOwnerConsent(t *testing.T) {
	f, _, pairing, _ := groupedNativeFixture(t)
	path := "/api/pairings/" + pairing
	entry := makeNativeIntegration(defaultPrograms()["codex"], "owner", "mcp", "fixture", "Fixture", map[string]any{"command": "/fixture/stdio"})
	policy := NativePermissions{Integrations: map[string][]IntegrationGrant{"codex": {entry.entry.IntegrationGrant}}}
	body := map[string]any{"nativePermissions": policy}
	denied := object(t, f.req("PATCH", path, f.origin, "", "", body, true), 400)
	if denied["error"].(map[string]any)["code"] != "native_local_consent_required" {
		t.Fatal("an unconfirmed local program was accepted", denied)
	}
	body["nativeLocalProgramsAccepted"] = true
	object(t, f.req("PATCH", path, f.origin, "", "", body, true), 200)
	if !f.a.state.Pairings[pairing].NativePermissions.equal(policy) {
		t.Fatal("the confirmed local integration was not saved")
	}
}
