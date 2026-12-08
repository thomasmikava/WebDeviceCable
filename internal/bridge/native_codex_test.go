package bridge

import (
	"bufio"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"time"
)

const (
	nativeDraftJSON   = `{"version":"draft","week":2}`
	nativeFinalJSON   = `{"version":"final","week":3}`
	nativeFinalSchema = `{"type":"object","properties":{"version":{"type":"string","enum":["final"]},"week":{"type":"integer"}},"required":["version","week"],"additionalProperties":false}`
)

// The app-server fixture sends phase on lifecycle items. Delta notifications
// carry only itemId and text, as in the installed app-server protocol.
func codexFixtureMain() error {
	var dir string
	for _, arg := range os.Args[1:] {
		if value, ok := strings.CutPrefix(arg, "model_instructions_file="); ok {
			path, err := strconv.Unquote(value)
			if err != nil {
				return err
			}
			dir = filepath.Dir(path)
		}
	}
	account := map[string]any{"account": map[string]string{"type": "chatgpt", "email": "fixture@example.test"}}
	thread := map[string]any{"id": "fixture-thread", "ephemeral": true}
	turn := map[string]string{"id": "fixture-turn", "status": "completed"}
	emit := func(v any) { _ = json.NewEncoder(os.Stdout).Encode(v) }
	notify := func(method string, params map[string]any) {
		params["threadId"] = thread["id"]
		params["turnId"] = turn["id"]
		emit(map[string]any{"method": method, "params": params})
	}
	message := func(itemID, startPhase, endPhase, streamed, completed string) {
		lifecycle := func(method, phase, text string) {
			item := map[string]string{"type": "agentMessage", "id": itemID, "text": text}
			if phase != "" {
				item["phase"] = phase
			}
			notify(method, map[string]any{"item": item})
		}
		lifecycle("item/started", startPhase, "")
		for _, chunk := range []string{streamed[:len(streamed)/2], streamed[len(streamed)/2:]} {
			notify("item/agentMessage/delta", map[string]any{"itemId": itemID, "delta": chunk})
		}
		lifecycle("item/completed", endPhase, completed)
	}
	for scan := bufio.NewScanner(os.Stdin); scan.Scan(); {
		var request struct {
			ID     json.RawMessage `json:"id"`
			Method string          `json:"method"`
			Params struct {
				Input []struct{ Text string } `json:"input"`
			} `json:"params"`
		}
		if err := json.Unmarshal(scan.Bytes(), &request); err != nil {
			return err
		}
		var result any
		switch request.Method {
		case "initialize":
			result = map[string]string{"userAgent": "codex/0.173.0-alpha.4.1"}
		case "initialized":
			continue
		case "account/read":
			result = account
		case "config/read":
			config := codexConfig(dir, false)
			config["skills"] = map[string]any{"config": []any{}}
			result = map[string]any{"config": config}
		case "skills/list":
			result = map[string]any{"data": []any{}}
		case "thread/start":
			result = map[string]any{"thread": thread, "model": "gpt-6.2-sol", "modelProvider": "openai", "cwd": dir, "approvalPolicy": "never", "activePermissionProfile": map[string]string{"id": "wdc"}}
		case "turn/start":
			emit(map[string]any{"id": request.ID, "result": map[string]any{"turn": map[string]string{"id": turn["id"], "status": "inProgress"}}})
			switch request.Params.Input[0].Text {
			case "commentary":
				message("draft", "commentary", "commentary", nativeDraftJSON, nativeDraftJSON)
				// Hold the final item until the test observes running progress.
				release := filepath.Join(filepath.Dir(os.Args[0]), "release-final")
				for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(10 * time.Millisecond) {
					if _, err := os.Stat(release); err == nil {
						break
					}
					if time.Now().After(deadline) {
						return fmt.Errorf("fixture timed out waiting to stream its final item")
					}
				}
				message("answer", "final_answer", "final_answer", nativeFinalJSON, nativeFinalJSON)
			case "single":
				message("answer", "final_answer", "final_answer", nativeFinalJSON, nativeFinalJSON)
			case "legacy":
				message("draft", "", "", nativeDraftJSON, nativeDraftJSON)
				message("answer", "", "", nativeFinalJSON, nativeFinalJSON)
			case "phase-on-start":
				message("answer", "final_answer", "", nativeDraftJSON, nativeFinalJSON)
				message("unphased", "", "", nativeDraftJSON, nativeDraftJSON)
			case "phase-on-completion":
				message("draft", "", "commentary", nativeDraftJSON, nativeDraftJSON)
				message("answer", "", "final_answer", nativeDraftJSON, nativeFinalJSON)
				message("partial", "partial_answer", "partial_answer", nativeDraftJSON, nativeDraftJSON)
			case "invalid-final":
				message("progress", "commentary", "commentary", nativeFinalJSON, nativeFinalJSON)
				message("answer", "final_answer", "final_answer", nativeFinalJSON, nativeDraftJSON)
			default:
				return fmt.Errorf("unexpected fixture prompt")
			}
			notify("turn/completed", map[string]any{"turn": turn})
			continue
		default:
			return fmt.Errorf("unexpected fixture request %q", request.Method)
		}
		emit(map[string]any{"id": request.ID, "result": result})
	}
	return nil
}

func TestCodexCompletedJobUsesFinalAssistantItem(t *testing.T) {
	root := t.TempDir()
	name := "codex"
	if runtime.GOOS == "windows" {
		name += ".exe"
	}
	path := filepath.Join(root, name)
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
	f := setup(t)
	program := defaultPrograms()["codex"]
	program.Executable = path
	if err := f.a.editProgram(program); err != nil {
		t.Fatal(err)
	}
	f.a.native = []NativeStatus{{ID: "codex", Execution: true}}
	origin := "https://chat.example"
	token, _ := f.pair(t, "chat", origin, "owner", true)
	lease := f.lease(t, origin, token)
	for _, name := range []string{"commentary", "single", "legacy", "phase-on-start", "phase-on-completion", "invalid-final"} {
		t.Run(name, func(t *testing.T) {
			request := map[string]any{"kind": "text", "provider": "codex", "prompt": name}
			if name != "commentary" && name != "single" {
				request["outputSchema"] = json.RawMessage(nativeFinalSchema)
			}
			id := f.job(t, origin, token, lease, "codex-output-"+name, request)
			if name == "commentary" {
				progress := waitClaudeJob(t, f, id, func(j *Job) bool { return terminal(j.Status) || j.Output == nativeDraftJSON })
				if progress.Status != "running" {
					t.Fatalf("expected the draft as running progress, got %+v", progress)
				}
				if err := os.WriteFile(filepath.Join(root, "release-final"), nil, 0600); err != nil {
					t.Fatal(err)
				}
			}
			waitClaudeJob(t, f, id, func(j *Job) bool { return terminal(j.Status) })
			job := object(t, f.req("GET", "/v2/jobs/"+id, origin, token, lease, nil, false), 200)
			if name == "invalid-final" {
				if job["status"] != "failed" || job["code"] != "invalid_model_output" || job["output"] != nativeDraftJSON || job["json"] != nil {
					t.Fatalf("expected the completed item to fail schema validation, got %+v", job)
				}
				return
			}
			if job["status"] != "completed" || job["output"] != nativeFinalJSON {
				t.Fatalf("expected exactly one final JSON object, got %+v", job)
			}
			if request["outputSchema"] != nil {
				want := map[string]any{"version": "final", "week": float64(3)}
				if got, ok := job["json"].(map[string]any); !ok || len(got) != len(want) || got["version"] != want["version"] || got["week"] != want["week"] {
					t.Fatalf("unexpected validated output %+v", job["json"])
				}
			}
		})
	}
}
