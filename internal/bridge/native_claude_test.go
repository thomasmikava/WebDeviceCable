package bridge

import (
	"bufio"
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

// Re-executed test binary stands in for the installed CLI. These tests never
// contact a provider and exercise the real process/permission/session path.
func TestMain(m *testing.M) {
	if len(os.Args) == 2 && os.Args[1] == "internal-document" {
		if RunDocumentHelper() != nil {
			os.Exit(1)
		}
		os.Exit(0)
	}
	switch strings.TrimSuffix(filepath.Base(os.Args[0]), ".exe") {
	case "codex":
		if codexFixtureMain() != nil {
			os.Exit(1)
		}
		os.Exit(0)
	case "claude":
		claudeFixtureMain()
		os.Exit(0)
	case "opencode":
		openCodeFixtureMain()
		os.Exit(0)
	}
	os.Exit(m.Run())
}

func claudeFixtureMain() {
	root := filepath.Dir(os.Args[0])
	config := filepath.Join(root, "config")
	if configured := os.Getenv("CLAUDE_CONFIG_DIR"); configured != "" {
		config = configured
	}
	emit := func(value any) { _ = json.NewEncoder(os.Stdout).Encode(value) }
	value := func(flag string) string {
		for i, arg := range os.Args {
			if arg == flag && i+1 < len(os.Args) {
				return os.Args[i+1]
			}
		}
		return ""
	}
	if len(os.Args) > 1 && os.Args[1] == "--version" {
		fmt.Println(claudeMinimumVersion)
		return
	}
	if len(os.Args) > 1 && os.Args[1] == "--help" {
		fmt.Println("--effort (low, medium, high)")
		return
	}
	isAuth := false
	for i, arg := range os.Args {
		if arg == "auth" && i+1 < len(os.Args) && os.Args[i+1] == "status" {
			isAuth = true
		}
	}
	if isAuth {
		identity, _ := os.ReadFile(filepath.Join(config, "account"))
		if len(identity) == 0 {
			identity, _ = os.ReadFile(filepath.Join(root, "identity"))
		}
		if len(identity) == 0 {
			identity = []byte("fixture-owner")
		}
		emit(map[string]any{"loggedIn": true, "authMethod": "claude.ai", "email": "fixture@example.test", "orgId": string(identity), "subscriptionType": "max", "configDirectory": config})
		return
	}
	for _, key := range []string{"ANTHROPIC_API_KEY", "ANTHROPIC_AUTH_TOKEN", "ANTHROPIC_BASE_URL", "NODE_OPTIONS"} {
		if os.Getenv(key) != "" {
			os.Exit(93)
		}
	}
	id, mode := value("--session-id"), value("--model")
	if fixtureMode, err := os.ReadFile(filepath.Join(root, "stream-mode")); err == nil {
		mode = string(fixtureMode)
	}
	projectMCP := mode == "project-mcp" || mode == "project-mcp-only"
	var wdc struct {
		Endpoint string `json:"WDC_HELPER_ENDPOINT"`
		Token    string `json:"WDC_HELPER_TOKEN"`
	}
	if strings.HasPrefix(mode, "delegate-") {
		if raw, err := os.ReadFile(value("--mcp-config")); err == nil {
			var config struct {
				Servers map[string]struct {
					Env json.RawMessage `json:"env"`
				} `json:"mcpServers"`
			}
			if json.Unmarshal(raw, &config) != nil || json.Unmarshal(config.Servers["wdc"].Env, &wdc) != nil {
				os.Exit(95)
			}
		}
	}
	delegating := wdc.Endpoint != ""
	flags := []string{"--restricted", "--no-session-persistence", "--disable-slash-commands", "--strict-mcp-config", "--no-chrome"}
	if !projectMCP && !delegating {
		flags = append(flags, "--safe-mode")
	}
	for _, flag := range flags {
		found := false
		for _, arg := range os.Args {
			found = found || arg == flag
		}
		if !found {
			os.Exit(94)
		}
	}
	if value("--permission-mode") != "dontAsk" || value("--permission-prompts") != "none" || value("--setting-sources") != "" {
		os.Exit(95)
	}
	if projectMCP {
		raw, err := os.ReadFile(value("--mcp-config"))
		var granted claudeMCPConfig
		wantTools := ""
		if mode == "project-mcp" {
			wantTools = "Bash"
		}
		if value("--tools") != wantTools || err != nil || json.Unmarshal(raw, &granted) != nil ||
			len(granted.Servers) != 1 || granted.Servers["reviewed"]["url"] != "https://example.test/reviewed" {
			os.Exit(95)
		}
	} else if value("--tools") != "" || !strings.Contains(value("--disallowedTools"), "Agent") ||
		!delegating && value("--disallowedTools") != "Agent,mcp__*" {
		os.Exit(95)
	}
	dir, _ := os.Getwd()
	prompts := []string{}
	scanner := bufio.NewScanner(os.Stdin)
	scanner.Buffer(make([]byte, 4096), 2<<20)
	for scanner.Scan() {
		var message struct {
			Type      string `json:"type"`
			Session   string `json:"session_id"`
			RequestID string `json:"request_id"`
			Request   struct {
				Subtype string `json:"subtype"`
			} `json:"request"`
			Message struct {
				Role    string        `json:"role"`
				Content []claudeBlock `json:"content"`
			} `json:"message"`
		}
		if json.Unmarshal(scanner.Bytes(), &message) != nil {
			os.Exit(96)
		}
		if message.Type == "control_request" && message.Request.Subtype == "get_settings" {
			var settings map[string]any
			if json.Unmarshal([]byte(value("--settings")), &settings) != nil {
				os.Exit(96)
			}
			if mode == "managed-agent" {
				settings["permissions"] = map[string]any{"allow": []string{"Agent"}}
			}
			emit(map[string]any{"type": "control_response", "response": map[string]any{
				"subtype": "success", "request_id": message.RequestID, "response": map[string]any{"effective": settings},
			}})
			continue
		}
		if message.Session != id || message.Type != "user" || message.Message.Role != "user" || len(message.Message.Content) == 0 {
			os.Exit(96)
		}
		if mode == "managed-agent" {
			_ = os.WriteFile(filepath.Join(root, "agent-policy-prompt-received"), nil, 0600)
		}
		prompt := message.Message.Content[0].Text
		prompts = append(prompts, prompt)
		if strings.HasPrefix(mode, "delegate-") && !delegating {
			_ = os.WriteFile(filepath.Join(root, "delegated-child"), []byte(dir), 0600)
		}
		if prompt == "HANG" {
			for {
				time.Sleep(time.Second)
			}
		}
		if mode == "malformed" {
			fmt.Println("not json")
			continue
		}
		tools := []string{}
		mcp := []any{}
		if delegating {
			tools = []string{"mcp__wdc__" + subagentTool}
			mcp = []any{map[string]string{"name": "wdc", "status": "connected"}}
		}
		if projectMCP {
			tools = []string{"mcp__reviewed__fixture"}
			if mode == "project-mcp" {
				tools = append(tools, "Bash")
			}
			mcp = []any{map[string]string{"name": "reviewed", "status": "connected"}}
		}
		if mode == "badtools" {
			tools = []string{"Bash"}
		}
		if mode == "badmcp" {
			mcp = []any{map[string]string{"name": "unrelated"}}
		}
		emit(map[string]any{"type": "system", "subtype": "ui_invalidate", "message": "Sign-in state refreshed", "session_id": id})
		emit(map[string]any{"type": "system", "subtype": "init", "session_id": id, "cwd": dir, "claude_code_version": claudeMinimumVersion, "model": "fixture-native-model", "permissionMode": "dontAsk", "apiKeySource": "none", "tools": tools, "mcp_servers": mcp, "skills": []string{}})
		if delegating {
			task := "Only the child receives this task."
			if mode == "delegate-hang" {
				task = "HANG"
			}
			payload, _ := json.Marshal(map[string]any{
				"id": "delegate-1", "method": "tools/call",
				"params": map[string]any{"name": subagentTool, "arguments": map[string]string{"task": task}},
			})
			request, err := http.NewRequest(http.MethodPost, wdc.Endpoint, bytes.NewReader(payload))
			if err != nil {
				os.Exit(96)
			}
			request.Header.Set("Authorization", "Bearer "+wdc.Token)
			request.Header.Set("Content-Type", "application/json")
			response, err := (&http.Client{Timeout: 10 * time.Second}).Do(request)
			if err != nil {
				os.Exit(96)
			}
			reply, err := io.ReadAll(response.Body)
			response.Body.Close()
			if err != nil || response.StatusCode != 200 || !bytes.Contains(reply, []byte(task)) {
				fmt.Fprintf(os.Stderr, "delegation fixture got %d: %s\n", response.StatusCode, reply)
				os.Exit(96)
			}
			emit(map[string]any{"type": "result", "subtype": "success", "session_id": id, "result": string(reply)})
			continue
		}
		if mode == "progress" || mode == "progress-cross" || mode == "progress-missing" {
			progressSession := id
			if mode == "progress-cross" {
				progressSession = "foreign-session-private"
			} else if mode == "progress-missing" {
				progressSession = ""
			}
			// Captured shape of a foreground MCP tool heartbeat in Claude 2.1.308.
			// Content-shaped extras must never become assistant output.
			emit(map[string]any{"type": "tool_progress", "session_id": progressSession, "parent_tool_use_id": "parent-tool-private", "tool_use_id": "parent-tool-private-heartbeat-0", "tool_name": "mcp__wdc__fixture", "heartbeat": true, "elapsed_time_seconds": 30, "message": "progress-is-not-assistant-output", "event": map[string]any{"type": "content_block_delta", "delta": map[string]string{"type": "text_delta", "text": "progress-is-not-assistant-output"}}})
		}
		if strings.HasPrefix(mode, "parent-") {
			event := map[string]any{"type": strings.TrimPrefix(mode, "parent-"), "session_id": id, "parent_tool_use_id": "parent-tool-private"}
			if mode == "parent-system" {
				event["subtype"] = "init"
			}
			emit(event)
			continue
		}
		if mode == "cross" {
			id = "another-session"
		}
		if mode == "hook" {
			emit(map[string]any{"type": "system", "subtype": "hook_started", "session_id": id})
			continue
		}
		if mode == "tooluse" {
			emit(map[string]any{"type": "stream_event", "session_id": id, "event": map[string]any{"type": "content_block_start", "content_block": map[string]string{"type": "tool_use"}}})
			continue
		}
		if mode == "limit" {
			emit(map[string]any{"type": "result", "subtype": "error_during_execution", "is_error": true, "result": "Rate limit reached", "api_error_status": 429, "session_id": id})
			continue
		}
		if mode == "terminal-result" || mode == "empty-result" {
			emit(map[string]any{"type": "stream_event", "session_id": id, "event": map[string]any{"type": "content_block_delta", "delta": map[string]string{"type": "text_delta", "text": nativeDraftJSON}}})
			result := ""
			if mode == "terminal-result" {
				result = nativeFinalJSON
			}
			emit(map[string]any{"type": "result", "subtype": "success", "session_id": id, "result": result})
			continue
		}
		data, _ := json.Marshal(map[string]any{"prompts": prompts, "pid": os.Getpid(), "cwd": dir, "profile": config})
		if mode == "oversized" {
			data = []byte(strings.Repeat("x", 18000))
		}
		emit(map[string]any{"type": "stream_event", "session_id": id, "event": map[string]any{"type": "content_block_delta", "delta": map[string]string{"type": "text_delta", "text": string(data[:len(data)/2])}}})
		time.Sleep(120 * time.Millisecond)
		emit(map[string]any{"type": "stream_event", "session_id": id, "event": map[string]any{"type": "content_block_delta", "delta": map[string]string{"type": "text_delta", "text": string(data[len(data)/2:])}}})
		emit(map[string]any{"type": "assistant", "session_id": id, "parent_tool_use_id": nil, "message": map[string]any{"model": "fixture-native-model", "content": []any{map[string]string{"type": "text", "text": string(data)}}}})
		emit(map[string]any{"type": "result", "subtype": "success", "session_id": id, "is_error": false, "result": string(data), "usage": map[string]int{"input_tokens": 4, "cache_read_input_tokens": 3, "output_tokens": 7}})
	}
}

func claudeFixture(t *testing.T) (*fixture, string) {
	t.Helper()
	root := t.TempDir()
	name := "claude"
	if runtime.GOOS == "windows" {
		name += ".exe"
	}
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	dest := filepath.Join(root, name)
	if err = os.Link(exe, dest); err != nil {
		src, e := os.Open(exe)
		if e != nil {
			t.Fatal(e)
		}
		defer src.Close()
		out, e := os.OpenFile(dest, os.O_CREATE|os.O_WRONLY, 0700)
		if e != nil {
			t.Fatal(e)
		}
		_, e = io.Copy(out, src)
		out.Close()
		if e != nil {
			t.Fatal(e)
		}
	}
	if err = os.Mkdir(filepath.Join(root, "config"), 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("CLAUDE_CONFIG_DIR", filepath.Join(root, "config"))
	t.Setenv("PATH", root+string(os.PathListSeparator)+os.Getenv("PATH"))
	f := setup(t)
	f.a.native = []NativeStatus{{ID: "claude", Execution: true, Installed: true, Authentication: "native_subscription", Version: claudeMinimumVersion}}
	return f, root
}

func waitClaudeJob(t *testing.T, f *fixture, id string, condition func(*Job) bool) *Job {
	t.Helper()
	deadline := time.Now().Add(8 * time.Second)
	for time.Now().Before(deadline) {
		f.tick(t)
		f.a.mu.Lock()
		data, err := json.Marshal(findJob(&f.a.state, id))
		f.a.mu.Unlock()
		if err != nil {
			t.Fatal(err)
		}
		var snapshot Job
		if err = json.Unmarshal(data, &snapshot); err != nil {
			t.Fatal(err)
		}
		if condition(&snapshot) {
			return &snapshot
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("Claude fixture did not reach the expected state")
	return nil
}

func TestClaudeDelegatesToAnOwnedChildAndRevocationStopsIt(t *testing.T) {
	for _, mode := range []string{"delegate-result", "delegate-hang"} {
		t.Run(mode, func(t *testing.T) {
			f, root := claudeFixture(t)
			if err := os.WriteFile(filepath.Join(root, "stream-mode"), []byte(mode), 0600); err != nil {
				t.Fatal(err)
			}
			origin := "https://chat.example"
			token, pair := f.pair(t, "chat", origin, "owner", false)
			lease := f.lease(t, origin, token)
			patch := "/api/pairings/" + pair
			object(t, f.req("PATCH", patch, f.origin, "", "", map[string]any{
				"nativePermissions": NativePermissions{AllowSubagents: true},
			}, true), 200)
			conv := createConversation(t, f, origin, token, lease, map[string]any{"provider": "claude"})
			job := conversationTurnJob(t, f, origin, token, lease, conv, "delegate", "Parent request.")
			object(t, f.req("POST", "/api/jobs/"+job+"/decision", f.origin, "", "", map[string]bool{"approve": true}, true), 200)
			if mode == "delegate-result" {
				result := waitClaudeJob(t, f, job, func(j *Job) bool { return terminal(j.Status) })
				if result.Status != "completed" || !strings.Contains(result.Output, "Only the child receives this task.") ||
					!strings.Contains(result.Output, "agentId") || strings.Contains(result.Output, "Parent request.") {
					t.Fatalf("delegation did not return just the child's result: %+v", result)
				}
				return
			}

			var childDir []byte
			waitClaudeJob(t, f, job, func(j *Job) bool {
				childDir, _ = os.ReadFile(filepath.Join(root, "delegated-child"))
				return len(childDir) > 0 || terminal(j.Status)
			})
			if len(childDir) == 0 {
				t.Fatal("the child process never started")
			}
			f.a.mu.Lock()
			run := f.a.commands[job]
			f.a.mu.Unlock()
			if run == nil {
				t.Fatal("parent request ended before revocation")
			}
			object(t, f.req("PATCH", patch, f.origin, "", "", map[string]any{
				"nativePermissions": NativePermissions{},
			}, true), 200)
			select {
			case <-run.stopped:
				if _, err := os.Stat(string(childDir)); !os.IsNotExist(err) {
					t.Fatalf("parent stopped before the child cleaned up: %v", err)
				}
			case <-time.After(4 * time.Second):
				t.Fatal("revocation left a delegated request running")
			}
		})
	}
}

func TestClaudeOwnedSessionStreamsContinuesAndCancels(t *testing.T) {
	f, _ := claudeFixture(t)
	t.Setenv("ANTHROPIC_API_KEY", "fixture-secret-must-not-reach-cli")
	t.Setenv("ANTHROPIC_BASE_URL", "https://untrusted.invalid")
	origin := "https://chat.example"
	token, pair := f.pair(t, "chat", origin, "alice", false)
	lease := f.lease(t, origin, token)
	c := createConversation(t, f, origin, token, lease, map[string]any{"provider": "claude"})
	first := conversationTurnJob(t, f, origin, token, lease, c, "claude-turn-one", "Hello")
	f.tick(t)
	if len(f.a.commands) != 0 {
		t.Fatal("Claude started without owner consent")
	}
	object(t, f.req("POST", "/api/jobs/"+first+"/decision", f.origin, "", "", map[string]bool{"approve": true}, true), 200)
	partial := waitClaudeJob(t, f, first, func(j *Job) bool { return j.Status == "running" && j.Output != "" })
	if partial.Output == "" {
		t.Fatal("no incremental output")
	}
	job := waitClaudeJob(t, f, first, func(j *Job) bool { return terminal(j.Status) })
	if job.Status != "completed" || job.Execution == nil || job.Execution.Model != "fixture-native-model" || job.Billing != "native_subscription" || job.Usage.Total != 14 {
		t.Fatalf("invalid native result: %+v", job)
	}
	var one, two struct {
		Prompts []string `json:"prompts"`
		PID     int      `json:"pid"`
		CWD     string   `json:"cwd"`
	}
	if err := json.Unmarshal([]byte(job.Output), &one); err != nil {
		t.Fatal(err)
	}
	second := conversationTurnJob(t, f, origin, token, lease, c, "claude-turn-two", "Again")
	object(t, f.req("POST", "/api/jobs/"+second+"/decision", f.origin, "", "", map[string]bool{"approve": true}, true), 200)
	job = waitClaudeJob(t, f, second, func(j *Job) bool { return terminal(j.Status) })
	if job.Status != "completed" {
		t.Fatalf("continuation failed: %+v", job)
	}
	if err := json.Unmarshal([]byte(job.Output), &two); err != nil {
		t.Fatal(err)
	}
	if one.PID != two.PID || one.CWD != two.CWD || len(two.Prompts) != 2 {
		t.Fatal("continuation lost its owned process/context")
	}
	if f.a.state.Pairings[pair].NativeAccounts["claude"] == "" {
		t.Fatal("Claude account was not pinned")
	}
	f.a.state.Sharing = &Sharing{}
	remote := f.a.remoteJob(job)
	if remote.Execution != nil || remote.ActualProvider != "" || remote.ActualModel != "" {
		t.Fatal("execution metadata was not hidden")
	}
	hang := conversationTurnJob(t, f, origin, token, lease, c, "claude-turn-hang", "HANG")
	object(t, f.req("POST", "/api/jobs/"+hang+"/decision", f.origin, "", "", map[string]bool{"approve": true}, true), 200)
	waitClaudeJob(t, f, hang, func(j *Job) bool { return j.Status == "running" })
	runtime := f.a.conversations[c]
	object(t, f.req("POST", "/v2/jobs/"+hang+"/cancel", origin, token, lease, nil, false), 200)
	select {
	case <-runtime.stopped:
	case <-time.After(3 * time.Second):
		t.Fatal("cancelled native process survived")
	}
	if _, err := os.Stat(one.CWD); !os.IsNotExist(err) {
		t.Fatal("private working directory survived cancellation")
	}
}

func TestClaudeCompletedJobUsesTerminalResult(t *testing.T) {
	f, root := claudeFixture(t)
	origin := "https://chat.example"
	token, _ := f.pair(t, "chat", origin, "owner", true)
	lease := f.lease(t, origin, token)
	for _, mode := range []string{"terminal-result", "empty-result", "empty-with-schema"} {
		t.Run(mode, func(t *testing.T) {
			streamMode := mode
			if mode == "empty-with-schema" {
				streamMode = "empty-result"
			}
			if err := os.WriteFile(filepath.Join(root, "stream-mode"), []byte(streamMode), 0600); err != nil {
				t.Fatal(err)
			}
			request := map[string]any{"kind": "text", "provider": "claude", "prompt": "Return JSON"}
			if mode != "empty-result" {
				request["outputSchema"] = json.RawMessage(nativeFinalSchema)
			}
			id := f.job(t, origin, token, lease, "claude-output-"+mode, request)
			job := waitClaudeJob(t, f, id, func(j *Job) bool { return terminal(j.Status) })
			switch mode {
			case "terminal-result":
				if job.Status != "completed" || job.Output != nativeFinalJSON || string(job.JSON) != nativeFinalJSON {
					t.Fatalf("expected the validated terminal result, got %+v", job)
				}
			case "empty-result":
				if job.Status != "completed" || job.Output != "" {
					t.Fatalf("expected an empty terminal result, got %+v", job)
				}
			case "empty-with-schema":
				if job.Status != "failed" || job.Code != "invalid_model_output" || job.Output != "" || len(job.JSON) != 0 {
					t.Fatalf("expected schema validation to reject an empty result, got %+v", job)
				}
			}
		})
	}
}

func TestClaudeProtocolAndIsolationFailures(t *testing.T) {
	for _, tc := range []struct{ mode, code string }{
		{"badtools", "native_isolation_unavailable"},
		{"badmcp", "native_isolation_unavailable"},
		{"managed-agent", "subagent_policy_unavailable"},
		{"cross", "native_protocol_error"},
		{"progress-cross", "native_protocol_error"},
		{"progress-missing", "native_protocol_error"},
		{"parent-assistant", "native_protocol_error"},
		{"parent-stream_event", "native_protocol_error"},
		{"parent-result", "native_protocol_error"},
		{"parent-system", "native_protocol_error"},
		{"parent-unknown", "native_protocol_error"},
		{"tooluse", "permission_denied"},
		{"hook", "permission_denied"},
		{"malformed", "native_protocol_error"},
		{"limit", "rate_limited"},
		{"oversized", "invalid_model_output"},
	} {
		t.Run(tc.mode, func(t *testing.T) {
			f, root := claudeFixture(t)
			origin := "https://chat.example"
			token, pair := f.pair(t, "chat", origin, "alice", true)
			lease := f.lease(t, origin, token)
			routeApp(t, f, pair, Routing{Default: &ExecutionTarget{Provider: "claude", Model: tc.mode}})
			request := map[string]any{"kind": "action", "prompt": "Test"}
			if tc.mode == "oversized" {
				request["outputSchema"] = map[string]any{"type": "object", "properties": map[string]any{"word": map[string]any{"type": "string"}}, "required": []string{"word"}, "additionalProperties": false}
			}
			id := f.job(t, origin, token, lease, "claude-failure-"+tc.mode, request)
			job := waitClaudeJob(t, f, id, func(j *Job) bool { return terminal(j.Status) })
			if job.Status != "failed" || job.Code != tc.code {
				t.Fatalf("unsafe or incorrect completion: %+v", job)
			}
			if tc.mode == "managed-agent" {
				if _, err := os.Stat(filepath.Join(root, "agent-policy-prompt-received")); !os.IsNotExist(err) || job.Execution != nil {
					t.Fatal("unverified Agent deny reached inference")
				}
			}
			if strings.Contains(job.Diagnostic, "foreign-session-private") || strings.Contains(job.Diagnostic, "parent-tool-private") {
				t.Fatal("protocol diagnostic retained raw session or tool identity", job.Diagnostic)
			}
			if strings.HasPrefix(tc.mode, "progress-") && !strings.Contains(job.Diagnostic, `type="tool_progress" subtype="" session_matches=false`) {
				t.Fatal("missing safe event attribution for rejected progress", job.Diagnostic)
			}
		})
	}
}

func TestClaudeToolProgressPreservesOutputAndContinuingSession(t *testing.T) {
	f, root := claudeFixture(t)
	if err := os.WriteFile(filepath.Join(root, "stream-mode"), []byte("progress"), 0600); err != nil {
		t.Fatal(err)
	}
	origin := "https://chat.example"
	token, _ := f.pair(t, "chat", origin, "alice", true)
	lease := f.lease(t, origin, token)
	c := createConversation(t, f, origin, token, lease, map[string]any{"provider": "claude"})
	var previousPID int
	for i, prompt := range []string{"Remember saffron", "Recall the word"} {
		id := conversationTurnJob(t, f, origin, token, lease, c, fmt.Sprintf("claude-progress-%d", i), prompt)
		job := waitClaudeJob(t, f, id, func(j *Job) bool {
			if strings.Contains(j.Output, "progress-is-not-assistant-output") {
				t.Fatal("progress content reached the assistant stream", j.Output)
			}
			return terminal(j.Status)
		})
		if job.Status != "completed" {
			t.Fatalf("foreground tool heartbeat ended the session: %+v", job)
		}
		var output struct {
			Prompts []string `json:"prompts"`
			PID     int      `json:"pid"`
		}
		if err := json.Unmarshal([]byte(job.Output), &output); err != nil {
			t.Fatal("progress content polluted assistant output", err, job.Output)
		}
		if len(output.Prompts) != i+1 || output.Prompts[i] != prompt || i > 0 && output.PID != previousPID {
			t.Fatal("progress notification lost the native session context", output)
		}
		previousPID = output.PID
	}
}

func TestClaudeAccountSwitchAndPolicy(t *testing.T) {
	f, root := claudeFixture(t)
	origin := "https://chat.example"
	token, pair := f.pair(t, "chat", origin, "alice", true)
	lease := f.lease(t, origin, token)
	c := createConversation(t, f, origin, token, lease, map[string]any{"provider": "claude"})
	id := conversationTurnJob(t, f, origin, token, lease, c, "claude-account-first", "Hello")
	if job := waitClaudeJob(t, f, id, func(j *Job) bool { return terminal(j.Status) }); job.Status != "completed" {
		t.Fatalf("initial turn: %+v", job)
	}
	if err := os.WriteFile(filepath.Join(root, "identity"), []byte("different-account"), 0600); err != nil {
		t.Fatal(err)
	}
	id = conversationTurnJob(t, f, origin, token, lease, c, "claude-account-switched", "Again")
	job := waitClaudeJob(t, f, id, func(j *Job) bool { return terminal(j.Status) })
	if job.Code != "native_account_changed" || job.Billing != "none" {
		t.Fatalf("account switch not rejected before submission: %+v", job)
	}
	if publicPairing(f.a.state.Pairings[pair]).NativeAccounts != nil {
		t.Fatal("account pin leaked")
	}
	for _, contents := range []string{`{"hooks":{"SessionStart":[]}}`, `broken`, strings.Repeat("x", (1<<20)+1)} {
		dir := t.TempDir()
		if err := os.WriteFile(filepath.Join(dir, "managed-settings.json"), []byte(contents), 0600); err != nil {
			t.Fatal(err)
		}
		if claudePolicyDirectory(dir) == nil {
			t.Fatal("managed/invalid policy not rejected")
		}
	}
}

func TestClaudeLeaseLossStopsOnlyItsOwnedSession(t *testing.T) {
	f, _ := claudeFixture(t)
	origin := "https://chat.example"
	token, _ := f.pair(t, "chat", origin, "alice", true)
	lease := f.lease(t, origin, token)
	c := createConversation(t, f, origin, token, lease, map[string]any{"provider": "claude"})
	id := conversationTurnJob(t, f, origin, token, lease, c, "claude-tab-lease", "HANG")
	waitClaudeJob(t, f, id, func(j *Job) bool { return j.Status == "running" })
	f.a.mu.Lock()
	owned := f.a.conversations[c]
	f.a.mu.Unlock()
	f.advance(t, 13*time.Second)
	select {
	case <-owned.stopped:
	case <-time.After(3 * time.Second):
		t.Fatal("expired requesting tab left Claude alive")
	}
	f.a.mu.Lock()
	defer f.a.mu.Unlock()
	if job := findJob(&f.a.state, id); job.Status != "cancelled" {
		t.Fatalf("lease did not cancel its native job: %+v", job)
	}
}

func TestClaudeRunsOnlyReviewedMCPFromCodingProject(t *testing.T) {
	t.Run("only project MCP from a read-only folder", func(t *testing.T) { testClaudeProjectMCP(t, false) })
	t.Run("with shell access to the same editable folder", func(t *testing.T) { testClaudeProjectMCP(t, true) })
}

func testClaudeProjectMCP(t *testing.T, shell bool) {
	t.Helper()
	if shell && runtime.GOOS != "darwin" && runtime.GOOS != "linux" {
		t.Skip("Claude shell isolation is limited to macOS and Linux")
	}
	f, root := claudeFixture(t)
	mode := "project-mcp-only"
	if shell {
		mode = "project-mcp"
	}
	if err := os.WriteFile(filepath.Join(root, "stream-mode"), []byte(mode), 0600); err != nil {
		t.Fatal(err)
	}
	project := t.TempDir()
	config := `{"mcpServers":{"reviewed":{"type":"http","url":"https://example.test/reviewed"},"unreviewed":{"type":"http","url":"https://example.test/unreviewed"}}}`
	if err := os.WriteFile(filepath.Join(project, ".mcp.json"), []byte(config), 0600); err != nil {
		t.Fatal(err)
	}
	origin := "https://coding.example"
	token, pair := f.pair(t, "coding", origin, "owner", true)
	lease := f.lease(t, origin, token)
	path := "/api/pairings/" + pair
	other := t.TempDir()
	object(t, f.req("PATCH", path, f.origin, "", "", map[string]any{"folders": []FolderGrant{{Path: project, Write: shell}, {Path: other, Write: true}}}, true), 200)
	folder := f.a.state.Pairings[pair].Folders[0]
	inventory := object(t, f.req("GET", path+"/native-integrations?program=claude&folder="+folder.ID, f.origin, "", "", nil, true), 200)
	var grants []IntegrationGrant
	for _, raw := range inventory["integrations"].([]any) {
		entry := raw.(map[string]any)
		if entry["id"] == "mcp:reviewed" {
			grants = append(grants, IntegrationGrant{ID: "mcp:reviewed", Hash: entry["hash"].(string), ProjectFolder: entry["projectFolder"].(string), Label: "Reviewed fixture"})
		}
	}
	if len(grants) != 1 {
		t.Fatal("reviewed project entry is missing from the owner inventory")
	}
	policy := NativePermissions{ShellFolder: f.a.state.Pairings[pair].Folders[1].ID, Integrations: map[string][]IntegrationGrant{"claude": grants}}
	object(t, f.req("PATCH", path, f.origin, "", "", map[string]any{"nativePermissions": policy}, true), 400)
	policy.ShellFolder = ""
	if shell {
		policy.ShellFolder = folder.ID
	}
	object(t, f.req("PATCH", path, f.origin, "", "", map[string]any{"nativePermissions": policy}, true), 200)
	session := createConversation(t, f, origin, token, lease, map[string]any{"provider": "claude", "mode": "app-tools"})
	id := conversationTurnJob(t, f, origin, token, lease, session, "native-project-mcp-turn", "Start in the coding folder")
	job := waitClaudeJob(t, f, id, func(job *Job) bool { return terminal(job.Status) })
	if job.Status != "completed" {
		t.Fatalf("reviewed project session did not complete: %+v", job)
	}
	var reply struct {
		CWD string `json:"cwd"`
	}
	if err := json.Unmarshal([]byte(job.Output), &reply); err != nil || reply.CWD != folder.Path {
		t.Fatal("reviewed project MCP was launched outside its coding folder", err, reply)
	}
	if !shell {
		folder.Write = true
		object(t, f.req("PATCH", path, f.origin, "", "", map[string]any{"folders": []FolderGrant{folder}}, true), 200)
		turn := conversationTurnJob(t, f, origin, token, lease, session, "mcp-project-folder-edit-upgrade", "Continue in the project")
		if job := waitClaudeJob(t, f, turn, func(job *Job) bool { return terminal(job.Status) }); job.Status != "completed" {
			t.Fatalf("an edit-access upgrade interrupted project MCP: %+v", job)
		}
	}
	object(t, f.req("PUT", path+"/permissions", f.origin, "", "", map[string]any{"folders": []FolderGrant{}}, true), 200)
	if p := f.a.state.Pairings[pair]; len(p.NativePermissions.Integrations) != 0 || p.NativePermissions.ShellFolder != "" || f.a.state.Conversations[session].Status != "closed" {
		t.Fatal("unsharing the project retained native access or an open session")
	}
}
