package bridge

import (
	"encoding/json"
	"maps"
	"os"
	"path/filepath"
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
			if p.NativePermissions.WebAccess != allow || p.NativePermissions.AllowSubagents || p.Automatic || p.NativePermissions.ShellFolder != "" || p.NativePermissions.ShellNetwork {
				t.Fatal("the saved access differs from the owner's decision")
			}
		})
	}
}

func TestSubagentPermissionDefaultsAndRevocation(t *testing.T) {
	f, origin, pair, lease := groupedNativeFixture(t)
	f.a.native = append(f.a.native, NativeStatus{ID: "opencode", Execution: true, Sessions: true})
	openCode, _ := f.a.program("opencode")
	grantProgram(t, f, pair, openCode)
	patch := "/api/pairings/" + pair
	object(t, f.req("PATCH", patch, f.origin, "", "", map[string]any{"nativePermissions": map[string]bool{"webAccess": true}}, true), 200)
	if p := f.a.state.Pairings[pair]; !p.Files || !p.NativePermissions.WebAccess || p.NativePermissions.AllowSubagents {
		t.Fatal("omitted subagent setting changed file or web access")
	}
	rejected := object(t, f.req("PATCH", patch, f.origin, "", "", map[string]any{"nativePermissions": map[string]bool{"allowSubagents": true}}, true), 400)
	if rejected["error"].(map[string]any)["code"] != "subagents_unavailable" {
		t.Fatal(rejected)
	}
	var old Pairing
	if err := json.Unmarshal([]byte(`{"files":true,"nativePermissions":{"webAccess":true}}`), &old); err != nil ||
		old.NativePermissions.AllowSubagents || !old.NativePermissions.WebAccess || !old.Files {
		t.Fatal("older connection did not load with subagents off", err)
	}
	// A stored grant from a newer release must fail closed here and be revocable.
	f.a.mu.Lock()
	err := f.a.update(func(s *State) error {
		s.Pairings[pair].NativePermissions.AllowSubagents = true
		return nil
	})
	f.a.mu.Unlock()
	if err != nil {
		t.Fatal(err)
	}
	jobs := map[string]string{}
	for _, provider := range []string{"codex", "claude", "opencode"} {
		session := object(t, f.req("POST", "/v2/conversations", origin, pair, lease,
			map[string]string{"provider": provider, "mode": "restricted"}, false), 201)["id"].(string)
		job := object(t, f.req("POST", "/v2/conversations/"+session+"/turns", origin, pair, lease,
			map[string]string{"prompt": "hello", "idempotencyKey": "subagent-revoke-" + provider}, false), 202)["id"].(string)
		if !f.a.state.Conversations[session].Plan.NativePermissions.AllowSubagents {
			t.Fatalf("%s plan omitted the connection policy", provider)
		}
		jobs[session] = job
	}
	object(t, f.req("PATCH", patch, f.origin, "", "", map[string]any{"nativePermissions": map[string]bool{"webAccess": true, "allowSubagents": false}}, true), 200)
	for session, job := range jobs {
		if got := findJob(&f.a.state, job); got.Status != "cancelled" || got.Code != "native_permissions_changed" ||
			f.a.state.Conversations[session].Status != "closed" {
			t.Fatal("subagent revocation left an active job or conversation")
		}
	}
	if p := f.a.state.Pairings[pair]; !p.Files || !p.NativePermissions.WebAccess || p.NativePermissions.AllowSubagents {
		t.Fatal("subagent revocation changed file or web access")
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
		Permissions struct {
			Deny []string `json:"deny"`
		} `json:"permissions"`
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
		switch arg {
		case "--settings":
			if err := json.Unmarshal([]byte(args[i+1]), &settings); err != nil {
				t.Fatal(err)
			}
		case "--tools", "--allowedTools":
			if strings.Contains(args[i+1], "Agent") || !strings.Contains(args[i+1], "WebSearch") || !strings.Contains(args[i+1], "WebFetch") {
				t.Fatalf("unexpected Claude web allowlist: %s", args[i+1])
			}
		case "--disallowedTools":
			if !strings.Contains(args[i+1], "Agent") {
				t.Fatalf("Claude did not explicitly exclude Agent: %s", args[i+1])
			}
		}
	}
	if len(settings.Permissions.Deny) != 1 || settings.Permissions.Deny[0] != "Agent" {
		t.Fatalf("Claude did not deny Agent: %+v", settings.Permissions)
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
				"activePermissionProfile": map[string]any{"id": "wdc"}, "thread": map[string]any{"id": "wdc-thread", "ephemeral": true}}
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

func TestBothFolderAPIsRevokeNativeShellAndProjectIntegrations(t *testing.T) {
	for _, method := range []string{"PATCH", "PUT"} {
		t.Run(method, func(t *testing.T) {
			f, origin, pair, lease := groupedNativeFixture(t)
			path := "/api/pairings/" + pair
			folder := t.TempDir()
			object(t, f.req("PATCH", path, f.origin, "", "", map[string]any{"folders": []FolderGrant{{Path: folder, Write: true}}}, true), 200)
			folderID := f.a.state.Pairings[pair].Folders[0].ID
			globallyApproved := IntegrationGrant{ID: "mcp:global", Hash: secret()}
			policy := NativePermissions{
				WebAccess: true, ShellFolder: folderID, ShellNetwork: true,
				Integrations: map[string][]IntegrationGrant{"claude": {
					globallyApproved, {ID: "mcp:project", Hash: secret(), ProjectFolder: folderID},
				}},
			}
			object(t, f.req("PATCH", path, f.origin, "", "", map[string]any{"nativePermissions": policy}, true), 200)
			start := func(mode string) string {
				return object(t, f.req("POST", "/v2/conversations", origin, pair, lease, map[string]string{"group": "ai.chat", "mode": mode}, false), 201)["id"].(string)
			}
			session, restricted := start("app-tools"), start("restricted")
			job := object(t, f.req("POST", "/v2/conversations/"+session+"/turns", origin, pair, lease,
				map[string]string{"prompt": "Continue", "idempotencyKey": "folder-revocation-turn"}, false), 202)["id"].(string)
			if method == "PUT" {
				path += "/permissions"
			}
			// Reusing the ID for a different folder cannot carry the shell grant over.
			replacement := FolderGrant{ID: folderID, Path: t.TempDir(), Write: true}
			object(t, f.req(method, path, f.origin, "", "", map[string]any{"folders": []FolderGrant{replacement}}, true), 200)
			want := NativePermissions{WebAccess: true, Integrations: map[string][]IntegrationGrant{"claude": {globallyApproved}}}
			if !f.a.state.Pairings[pair].NativePermissions.equal(want) {
				t.Fatal("replacing the folder left native grants on the old project")
			}
			if f.a.state.Conversations[session].Status != "closed" || f.a.state.Conversations[restricted].Status != "open" {
				t.Fatal("folder revocation closed the wrong sessions")
			}
			if findJob(&f.a.state, job).Status != "cancelled" {
				t.Fatal("folder revocation left native work active")
			}
		})
	}
}

func TestCombinedPermissionSaveRejectsRevokedNativeFolders(t *testing.T) {
	for _, change := range []string{"downgrade", "replacement"} {
		t.Run(change, func(t *testing.T) {
			f, _, pair, _ := groupedNativeFixture(t)
			path := "/api/pairings/" + pair
			object(t, f.req("PATCH", path, f.origin, "", "", map[string]any{"folders": []FolderGrant{{Path: t.TempDir(), Write: true}}}, true), 200)
			original := f.a.state.Pairings[pair].Folders[0]
			policy := NativePermissions{WebAccess: true, Integrations: map[string][]IntegrationGrant{"claude": {{ID: "mcp:project", Hash: secret(), ProjectFolder: original.ID}}}}
			updated := original
			if change == "downgrade" {
				updated.Write = false
			} else {
				updated.Path = t.TempDir()
				policy.ShellFolder = original.ID
				policy.ShellNetwork = true
			}
			object(t, f.req("PATCH", path, f.origin, "", "", map[string]any{"nativePermissions": policy}, true), 200)
			body := map[string]any{"folders": []FolderGrant{updated}, "nativePermissions": policy}
			failure := object(t, f.req("PATCH", path, f.origin, "", "", body, true), 409)
			if current := f.a.state.Pairings[pair]; failure["error"].(map[string]any)["code"] != "folder_changed" || current.Folders[0] != original || !current.NativePermissions.equal(policy) {
				t.Fatal("the rejected save changed folder access or native permissions")
			}
			want := NativePermissions{WebAccess: true}
			body["nativePermissions"] = want
			object(t, f.req("PATCH", path, f.origin, "", "", body, true), 200)
			if current := f.a.state.Pairings[pair]; current.Folders[0].Write != updated.Write || !current.NativePermissions.equal(want) {
				t.Fatal("the corrected save did not commit both changes")
			}
		})
	}
}

func TestClaudeRemoteHeaderHelperRequiresLocalConsent(t *testing.T) {
	f, _, pair, _ := groupedNativeFixture(t)
	path := "/api/pairings/" + pair
	settings := map[string]any{"type": "http", "url": "https://example.com/mcp", "headersHelper": "/fixture/helper"}
	entry := makeNativeIntegration(defaultPrograms()["claude"], "owner", "mcp", "remote", "Remote", settings)
	if !entry.entry.Local {
		t.Fatal("header helpers run a local program")
	}
	previous := entry.entry.IntegrationGrant
	previous.Local = false
	if _, err := selectedIntegrations([]IntegrationGrant{previous}, []nativeIntegrationConfig{entry}); err == nil {
		t.Fatal("an older grant bypassed the execution confirmation")
	}
	policy := NativePermissions{Integrations: map[string][]IntegrationGrant{"claude": {entry.entry.IntegrationGrant}}}
	body := map[string]any{"nativePermissions": policy}
	denied := object(t, f.req("PATCH", path, f.origin, "", "", body, true), 400)
	if denied["error"].(map[string]any)["code"] != "native_local_consent_required" {
		t.Fatal("an unconfirmed header helper was accepted", denied)
	}
	body["nativeLocalProgramsAccepted"] = true
	object(t, f.req("PATCH", path, f.origin, "", "", body, true), 200)
}

func TestCodexShellEnvironmentVerifiesMergedPolicy(t *testing.T) {
	t.Setenv("PATH", "/wdc/fixture/path")
	t.Setenv("WDC_TEST_TOKEN", "outside the allowlist")
	t.Setenv("CODEX_HOME", "/wdc/fixture/profile")
	config := map[string]any{}
	configureCodexShellEnvironment(config)
	expected := config["shell_environment_policy"].(map[string]any)
	if expected["set"].(map[string]any)["WDC_TEST_TOKEN"] != nil ||
		expected["set"].(map[string]any)["CODEX_HOME"] != nil {
		t.Fatal("the subprocess policy included private environment variables")
	}
	for _, test := range []struct {
		name   string
		change func(map[string]any, map[string]any)
		allow  bool
	}{
		{"inherited token stays filtered", func(policy, _ map[string]any) { policy["set"].(map[string]any)["WDC_TEST_TOKEN"] = "profile fixture" }, true},
		{"inherited include can expose a token", func(policy, _ map[string]any) { policy["filters"].(map[string]any)["wdc_*"] = "include" }, false},
		{"profile overrides an allowed value", func(policy, _ map[string]any) { policy["set"].(map[string]any)["PATH"] = "profile fixture" }, false},
		{"legacy filter enables extra values", func(policy, _ map[string]any) { policy["include_only"] = []string{"*"} }, false},
		{"login shell can load a user profile", func(_, effective map[string]any) { effective["allow_login_shell"] = true }, false},
	} {
		t.Run(test.name, func(t *testing.T) {
			policy := maps.Clone(expected)
			policy["filters"] = maps.Clone(expected["filters"].(map[string]any))
			policy["set"] = maps.Clone(expected["set"].(map[string]any))
			effective := map[string]any{"shell_environment_policy": policy, "allow_login_shell": false}
			test.change(policy, effective)
			raw, _ := json.Marshal(effective)
			var read map[string]json.RawMessage
			if err := json.Unmarshal(raw, &read); err != nil {
				t.Fatal(err)
			}
			if err := verifyCodexShellEnvironment(read, expected); (err == nil) != test.allow {
				t.Fatalf("unexpected policy validation: %v", err)
			}
		})
	}
}

func TestClaudeMCPDiscoveryPreservesProjectScopeAndPrecedence(t *testing.T) {
	f := setup(t)
	program := defaultPrograms()["claude"]
	program.ProfileDir = t.TempDir()
	folders, err := f.a.prepareFolderGrants([]FolderGrant{{Path: t.TempDir(), Write: true}, {Path: t.TempDir(), Write: true}})
	if err != nil {
		t.Fatal(err)
	}
	a, b := folders[0], folders[1]
	server := func(source string) map[string]any {
		return map[string]any{"type": "http", "url": "https://example.test/" + source}
	}
	writeConfig := func(path string, config any) {
		t.Helper()
		raw, _ := json.Marshal(config)
		if err := os.WriteFile(path, raw, 0600); err != nil {
			t.Fatal(err)
		}
	}
	writeConfig(filepath.Join(program.ProfileDir, ".claude.json"), map[string]any{
		"mcpServers": map[string]any{
			"shared": server("user"), "global": server("global"),
			"account-local":  map[string]any{"command": "fixture-program"},
			"account-helper": map[string]any{"type": "http", "url": "https://example.test/helper", "headersHelper": "fixture-helper"},
		},
		"projects": map[string]any{
			a.Path: map[string]any{"mcpServers": map[string]any{"shared": server("local"), "local-only": server("local-only")}},
			b.Path: map[string]any{"mcpServers": map[string]any{"shared": server("local")}},
		},
	})
	writeConfig(filepath.Join(a.Path, ".mcp.json"), map[string]any{"mcpServers": map[string]any{"shared": server("project"), "project-only": server("project-only")}})
	auth := claudeAuth{Email: "fixture@example.test", OrgID: "fixture", ConfigDirectory: program.ProfileDir}
	discover := func(project FolderGrant) map[string]nativeIntegrationConfig {
		t.Helper()
		entries, err := f.a.claudeIntegrations(t.Context(), program, auth, "", "", project, false)
		if err != nil {
			t.Fatal(err)
		}
		result := map[string]nativeIntegrationConfig{}
		for _, entry := range entries {
			result[entry.entry.ID] = entry
		}
		return result
	}
	withA := discover(a)
	if len(withA) != 6 || withA["mcp:shared"].entry.Scope != "local" ||
		withA["mcp:shared"].config["url"] != server("local")["url"] ||
		withA["mcp:project-only"].entry.ProjectFolder != a.ID ||
		withA["mcp:local-only"].entry.ProjectFolder != a.ID ||
		withA["mcp:global"].entry.ProjectFolder != "" {
		t.Fatal("the selected project did not produce the expected scoped inventory")
	}
	for _, project := range []FolderGrant{b, {}} {
		entries := discover(project)
		if entries["mcp:shared"].entry.Hash == withA["mcp:shared"].entry.Hash || entries["mcp:project-only"].entry.ID != "" {
			t.Fatal("a project grant followed a different coding folder")
		}
	}
	private, withB := discover(FolderGrant{}), discover(b)
	for _, id := range []string{"mcp:account-local", "mcp:account-helper"} {
		before, inA, inB := private[id], withA[id], withB[id]
		if before.entry.ProjectLaunchHash != "" || inA.entry.ProjectLaunchHash == "" || inA.entry.ProjectLaunchHash == inB.entry.ProjectLaunchHash {
			t.Fatalf("%s launch approvals are missing or shared across folders", id)
		}
		accountGrant := before.entry.IntegrationGrant
		if _, err := selectedIntegrations([]IntegrationGrant{accountGrant}, []nativeIntegrationConfig{before}); err != nil {
			t.Fatalf("%s private approval was rejected: %v", id, err)
		}
		if _, err := selectedIntegrations([]IntegrationGrant{accountGrant}, []nativeIntegrationConfig{inA}); err == nil {
			t.Fatalf("%s private approval also authorized a project launch", id)
		}
		projectGrant := accountGrant
		projectGrant.Hash = inA.entry.ProjectLaunchHash
		if _, err := selectedIntegrations([]IntegrationGrant{projectGrant}, []nativeIntegrationConfig{inA}); err != nil {
			t.Fatalf("%s project-specific approval was rejected: %v", id, err)
		}
		for _, other := range []nativeIntegrationConfig{before, inB} {
			if _, err := selectedIntegrations([]IntegrationGrant{projectGrant}, []nativeIntegrationConfig{other}); err == nil {
				t.Fatalf("%s project approval carried over to another launch context", id)
			}
		}
	}
}
