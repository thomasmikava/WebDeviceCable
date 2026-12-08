package bridge

import (
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"
)

func openCodeFixtureMain() {
	profile := os.Getenv("OPENCODE_CONFIG_DIR")
	if len(os.Args) == 2 && os.Args[1] == "--version" {
		fmt.Println("opencode v2.4.3")
		return
	}
	args := os.Args[1:]
	if profile == "" || os.Getenv("OPENAI_API_KEY") != "" {
		os.Exit(1)
	}
	cwd, _ := os.Getwd()
	marker := filepath.Join(cwd, "test-session")
	if slices.Equal(args, []string{"serve", "--hostname", "127.0.0.1", "--port", "0", "--stdio"}) {
		listener, err := net.Listen("tcp4", "127.0.0.1:0")
		if err != nil {
			os.Exit(2)
		}
		fmt.Printf("{\"url\":\"http://%s\"}\n", listener.Addr())
		_ = http.Serve(listener, openCodeTestServer(2, cwd, marker, os.Getenv("OPENCODE_PASSWORD"), false, false))
		return
	}
	if len(args) != 7 || !slices.Equal(args[:4], []string{"run", "--format", "json", "--server"}) || args[5] != "--session" ||
		!strings.HasPrefix(args[4], "http://127.0.0.1:") || os.Getenv("OPENCODE_PASSWORD") == "" {
		os.Exit(1)
	}
	prompt, _ := io.ReadAll(os.Stdin)
	session := args[6]
	if saved, err := os.ReadFile(marker); err != nil || string(saved) != session {
		os.Exit(3)
	}
	emit := func(event map[string]any) {
		event["sessionID"] = session
		_ = json.NewEncoder(os.Stdout).Encode(event)
	}
	fmt.Println("permission requested notice")
	emit(map[string]any{"type": "tool_use", "part": map[string]any{"text": "hidden tool output"}})
	if string(prompt) == "FAIL" {
		emit(map[string]any{"type": "error", "error": map[string]string{"message": "private diagnostic"}})
		return
	}
	if string(prompt) == "JSON after tool" {
		emit(map[string]any{"type": "step_start", "part": map[string]string{"type": "step-start", "messageID": "msg_draft"}})
		emit(map[string]any{"type": "text", "part": map[string]string{"type": "text", "id": "prt_draft", "messageID": "msg_draft", "text": nativeDraftJSON}})
		emit(map[string]any{"type": "step_finish", "part": map[string]string{"type": "step-finish", "messageID": "msg_draft", "reason": "tool-calls"}})
		emit(map[string]any{"type": "step_start", "part": map[string]string{"type": "step-start", "messageID": "msg_final"}})
		emit(map[string]any{"type": "text", "part": map[string]string{"type": "text", "id": "prt_final", "messageID": "msg_final", "text": nativeFinalJSON}})
		// v2 may emit additional parts for earlier messages while reconciling at EOF.
		emit(map[string]any{"type": "text", "part": map[string]string{"type": "text", "id": "prt_late", "messageID": "msg_draft", "text": "late progress"}})
		return
	}
	part := map[string]string{"type": "text", "id": "prt_1", "text": "OpenCode ", "sessionID": session}
	emit(map[string]any{"type": "text", "part": part})
	if string(prompt) == "HANG" {
		time.Sleep(time.Minute)
	}
	part["text"] = string(prompt)
	emit(map[string]any{"type": "text", "part": part})
	emit(map[string]any{"type": "step_finish"})
}

func openCodeTestServer(major int, dir, marker, password string, override, subagents bool) http.HandlerFunc {
	const id = "ses_test"
	route := "/session"
	if major == 2 {
		route = "/api/session"
	}
	rule := "deny"
	if override && !subagents {
		rule = "allow"
	}
	return func(w http.ResponseWriter, r *http.Request) {
		user, pass, _ := r.BasicAuth()
		if user != "opencode" || pass != password || password == "" {
			w.WriteHeader(401)
			return
		}
		switch {
		case r.URL.Path == route && r.Method == http.MethodPost:
			var data map[string]any
			if json.NewDecoder(r.Body).Decode(&data) != nil {
				w.WriteHeader(400)
				return
			}
			body, _ := json.Marshal(data)
			want := `"action":"deny","pattern":"*","permission":"task"`
			if major == 2 {
				want = `"action":"subagent","effect":"deny","resource":"*"`
			}
			if strings.Contains(string(body), want) == subagents || os.WriteFile(marker, []byte(id), 0600) != nil {
				w.WriteHeader(400)
				return
			}
			if major == 1 {
				writeJSON(w, 200, map[string]string{"id": id})
			} else {
				writeJSON(w, 200, map[string]any{"data": map[string]string{"id": id}})
			}
		case r.URL.Path == route+"/"+id && r.Method == http.MethodPatch && major == 2:
			var body map[string]bool
			if json.NewDecoder(r.Body).Decode(&body) != nil || !body["archived"] {
				w.WriteHeader(400)
				return
			}
			w.WriteHeader(204)
		case r.URL.Path == route+"/"+id && r.Method == http.MethodGet:
			if major == 1 {
				rules := []openCodeRuleV1{{"question", "*", "deny"}, {"plan_enter", "*", "deny"}, {"plan_exit", "*", "deny"}}
				if !subagents || override {
					rules = append(rules, openCodeRuleV1{"task", "*", rule})
				}
				writeJSON(w, 200, map[string]any{"id": id, "directory": dir, "permission": rules})
				return
			}
			if stored, _ := os.ReadFile(marker); string(stored) != id {
				w.WriteHeader(404)
				return
			}
			rules := []openCodeRuleV2{}
			if !subagents || override {
				rules = append(rules, openCodeRuleV2{"subagent", "*", rule})
			}
			writeJSON(w, 200, map[string]any{"data": map[string]any{
				"id": id, "location": map[string]string{"directory": dir}, "time": map[string]int{"archived": 1},
				"permissions": rules,
			}})
		default:
			w.WriteHeader(404)
		}
	}
}

func TestOpenCodeVerifiesLaunchedSessionPolicy(t *testing.T) {
	for _, major := range []int{1, 2} {
		for _, subagents := range []bool{false, true} {
			for _, override := range []bool{false, true} {
				t.Run(fmt.Sprintf("v%d/on=%t/override=%t", major, subagents, override), func(t *testing.T) {
					dir := t.TempDir()
					server := httptest.NewServer(openCodeTestServer(major, dir, filepath.Join(dir, "test-session"), "password", override, subagents))
					defer server.Close()
					id, err := verifyOpenCodeSession(t.Context(), server.Client(), server.URL, "password", dir, "", major, subagents)
					if override && err == nil || !override && (err != nil || id != "ses_test") {
						t.Fatalf("unexpected verification result: %q, %v", id, err)
					}
				})
			}
		}
	}
}

func TestOpenCodeEnabledDelegationKeepsRootOutputScoped(t *testing.T) {
	tool := `{"type":"tool_use","sessionID":"ses_a","part":{"tool":"subagent"}}` + "\n"
	for _, id := range []string{"ses_a", "ses_other"} {
		run := &commandRun{}
		text := fmt.Sprintf(`{"type":"text","sessionID":%q,"part":{"type":"text","id":"prt_1","text":"scoped answer"}}`, id)
		err := readOpenCodeEvents(strings.NewReader(tool+text), "ses_a", run, true)
		if id == "ses_a" && (err != nil || string(run.output) != "scoped answer") ||
			id != "ses_a" && (err == nil || len(run.output) != 0) {
			t.Fatalf("unexpected stream result for %q: %v, %q", id, err, run.output)
		}
	}
}

func TestOpenCodeExecutionAndGrant(t *testing.T) {
	f := setup(t)
	t.Setenv("OPENAI_API_KEY", "do-not-inherit")
	name := "opencode"
	if runtime.GOOS == "windows" {
		name += ".exe"
	}
	path := filepath.Join(t.TempDir(), name)
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Link(exe, path); err != nil {
		binary, err := os.ReadFile(exe)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, binary, 0700); err != nil {
			t.Fatal(err)
		}
	}
	program := defaultPrograms()["opencode"]
	program.Executable = path
	program.ProfileDir = t.TempDir()
	if err := f.a.editProgram(program); err != nil {
		t.Fatal(err)
	}
	status := checkProgram(f.a.dir, program)
	if !status.Execution || status.Authentication != "managed_by_program" || status.Version != "2.4.3" {
		t.Fatalf("unexpected OpenCode status: %+v", status)
	}
	f.a.native = append(f.a.native, status)
	origin := "https://opencode.example"
	pair, token := f.pair(t, "OpenCode fixture", origin, "owner", true)
	lease := f.lease(t, origin, token)
	request := JobRequest{Kind: "text", Provider: program.ID, Prompt: "Test", IdempotencyKey: "opencode-admission"}
	admit := func(features ...string) AdmissionStatus {
		t.Helper()
		result, err := f.a.preflight(f.a.state.Pairings[pair], AdmissionRequest{Request: request, Features: features})
		if err != nil {
			t.Fatal(err)
		}
		return result
	}
	if status := admit("sessions"); status.Available || status.Code != "program_not_granted" {
		t.Fatalf("ungranted OpenCode admission: %+v", status)
	}
	object(t, f.req("POST", "/v2/conversations", origin, token, lease, map[string]string{"provider": program.ID}, false), 403)
	object(t, f.req("PUT", "/api/pairings/"+pair+"/program-grants", f.origin, "", "", map[string]any{"programs": map[string]string{program.ID: program.hash()}}, true), 400)
	grantProgram(t, f, pair, program)
	object(t, f.req("PATCH", "/api/pairings/"+pair, f.origin, "", "", map[string]any{"files": true}, true), 200)
	if status := admit("sessions", "streaming", "documentInput"); !status.Available {
		t.Fatalf("granted OpenCode admission: %+v", status)
	}
	for _, feature := range []string{"appTools", "imageInput", "json", "imageGeneration"} {
		if status := admit(feature); status.Available || status.Code != "unsupported_feature" {
			t.Fatalf("unexpected %s support: %+v", feature, status)
		}
	}
	request.Mode = "workspace"
	if status := admit(); status.Available || status.Code != "unsupported_feature" {
		t.Fatalf("unexpected workspace support: %+v", status)
	}
	object(t, f.req("POST", "/v2/conversations", origin, token, lease, map[string]string{"provider": program.ID, "mode": "app-tools"}, false), 400)
	object(t, f.req("GET", "/api/pairings/"+pair+"/native-integrations?program=opencode", f.origin, "", "", nil, true), 400)

	c := createConversation(t, f, origin, token, lease, map[string]any{"provider": program.ID})
	for i, prompt := range []string{"--literal prompt", "Follow-up"} {
		id := conversationTurnJob(t, f, origin, token, lease, c, fmt.Sprintf("opencode-turn-%d", i), prompt)
		job := waitClaudeJob(t, f, id, func(j *Job) bool { return terminal(j.Status) })
		if job.Status != "completed" || job.Output != "OpenCode "+prompt ||
			job.Execution == nil || job.Execution.Integration != "opencode" || job.ActualProvider != "opencode" ||
			job.Billing != "program_defined" || job.Turn != i+1 {
			t.Fatalf("OpenCode turn %d: %+v", i, job)
		}
	}
	jsonJobID := f.job(t, origin, token, lease, "opencode-final-answer", map[string]any{"kind": "text", "provider": program.ID, "prompt": "JSON after tool"})
	jsonJob := waitClaudeJob(t, f, jsonJobID, func(j *Job) bool { return terminal(j.Status) })
	if jsonJob.Status != "completed" || jsonJob.Output != nativeFinalJSON {
		t.Fatalf("expected exactly one final JSON object, got %+v", jsonJob)
	}
	errorJobID := f.job(t, origin, token, lease, "opencode-error-case", map[string]any{"kind": "text", "provider": program.ID, "prompt": "FAIL"})
	errorJob := waitClaudeJob(t, f, errorJobID, func(j *Job) bool { return terminal(j.Status) })
	if errorJob.Code != "native_execution_failed" || strings.Contains(errorJob.Output+errorJob.Detail, "private diagnostic") {
		t.Fatalf("OpenCode error leaked or succeeded: %+v", errorJob)
	}

	id := conversationTurnJob(t, f, origin, token, lease, c, "opencode-revoke-running", "HANG")
	waitClaudeJob(t, f, id, func(j *Job) bool { return strings.Contains(j.Output, "OpenCode") })
	f.a.mu.Lock()
	runtime := f.a.conversations[c]
	f.a.mu.Unlock()
	grantProgram(t, f, pair)
	job := waitClaudeJob(t, f, id, func(j *Job) bool { return terminal(j.Status) })
	if job.Code != "program_access_changed" || f.a.state.Conversations[c].Status != "closed" {
		t.Fatalf("revocation did not cancel OpenCode: %+v", job)
	}
	select {
	case <-runtime.stopped:
	case <-time.After(3 * time.Second):
		t.Fatal("OpenCode process did not stop after revocation")
	}
}

func TestOpenCodeRejectsCrossSessionAndSilentCLI(t *testing.T) {
	for _, test := range []struct{ name, events string }{
		{"cross-session", `{"type":"text","sessionID":"ses_b","part":{"type":"text","text":"private"}}`},
		{"cross-part", `{"type":"text","sessionID":"ses_a","part":{"type":"text","sessionID":"ses_b","text":"private"}}`},
		{"missing-envelope-session", `{"type":"tool_use","part":{"sessionID":"ses_b","text":"private"}}`},
		{"task", `{"type":"tool_use","sessionID":"ses_a","part":{"tool":"task"}}`},
		{"subagent", `{"type":"tool_use","sessionID":"ses_a","part":{"tool":"subagent"}}`},
		{"no-response", `{"type":"tool_use","sessionID":"ses_a","part":{"text":"private"}}`},
	} {
		t.Run(test.name, func(t *testing.T) {
			run := &commandRun{}
			if err := readOpenCodeEvents(strings.NewReader(test.events), "ses_a", run, false); err == nil || len(run.output) > 0 {
				t.Fatalf("unexpected success or output: %q, %v", run.output, err)
			}
		})
	}
}
