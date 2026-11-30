package bridge

import (
	"encoding/json"
	"fmt"
	"io"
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
	if len(args) != 5 && len(args) != 7 || profile == "" || os.Getenv("OPENAI_API_KEY") != "" || args[0] != "run" ||
		!slices.Contains(args, "--standalone") || !slices.Contains(args, "--archived") ||
		slices.Contains(args, "--auto") {
		os.Exit(1)
	}
	prompt, _ := io.ReadAll(os.Stdin)
	session := "ses_" + secret()[:16]
	cwd, _ := os.Getwd()
	marker := filepath.Join(cwd, "test-session")
	if i := slices.Index(args, "--session"); i >= 0 {
		session = args[i+1]
		if saved, err := os.ReadFile(marker); err != nil || string(saved) != session {
			os.Exit(2)
		}
	} else if err := os.WriteFile(marker, []byte(session), 0600); err != nil {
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
	part := map[string]string{"type": "text", "id": "prt_1", "text": "OpenCode ", "sessionID": session}
	emit(map[string]any{"type": "text", "part": part})
	if string(prompt) == "HANG" {
		time.Sleep(time.Minute)
	}
	part["text"] = string(prompt)
	emit(map[string]any{"type": "text", "part": part})
	emit(map[string]any{"type": "step_finish"})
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
		{"no-response", `{"type":"tool_use","sessionID":"ses_a","part":{"text":"private"}}`},
	} {
		t.Run(test.name, func(t *testing.T) {
			run := &commandRun{}
			if _, err := readOpenCodeEvents(strings.NewReader(test.events), "ses_a", run); err == nil || len(run.output) > 0 {
				t.Fatalf("unexpected success or output: %q, %v", run.output, err)
			}
		})
	}
}
