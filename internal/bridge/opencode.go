package bridge

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"os/exec"
	"regexp"
	"strconv"
	"strings"
	"time"
)

const openCodeVersionHelp = "Install OpenCode 1.19 or newer in the 1.x or 2.x series."

var openCodeSessionID = regexp.MustCompile(`^ses_[A-Za-z0-9_-]{1,128}$`)

func openCodeEnv(profile string) []string {
	env := clientEnv()
	for _, key := range []string{"XDG_CONFIG_HOME", "XDG_DATA_HOME", "XDG_STATE_HOME", "XDG_CACHE_HOME"} {
		if value := os.Getenv(key); value != "" {
			env = append(env, key+"="+value)
		}
	}
	if profile == "" {
		profile = os.Getenv("OPENCODE_CONFIG_DIR")
	}
	if profile != "" {
		env = append(env, "OPENCODE_CONFIG_DIR="+profile)
	}
	return append(env, "OPENCODE_DISABLE_AUTOUPDATE=1")
}

func openCodeVersion(output string) string {
	for _, line := range strings.Split(output, "\n") {
		value := strings.TrimPrefix(strings.TrimSpace(line), "opencode ")
		value = strings.TrimPrefix(value, "v")
		if version := nativeVersionPattern.FindString(value); version != "" && version == value {
			return version
		}
	}
	return ""
}

func openCodeSupportedMajor(version string) int {
	fields := strings.Split(version, ".")
	if len(fields) < 3 {
		return 0
	}
	major, _ := strconv.Atoi(fields[0])
	minor, _ := strconv.Atoi(fields[1])
	if major == 2 || major == 1 && minor >= 19 {
		return major
	}
	return 0
}

func checkOpenCode(status NativeStatus, versionErr error) NativeStatus {
	if versionErr != nil || openCodeSupportedMajor(status.Version) == 0 {
		status.Code = "opencode_client_unsupported"
		status.Detail = openCodeVersionHelp
		return status
	}
	status.Execution = true
	status.Sessions = true
	status.Files = true
	status.Authentication = "managed_by_program"
	status.Detail = "CLI detected. Configure a model and sign in through OpenCode. Provider, billing and tool settings come from OpenCode."
	return status
}

func checkOpenCodeRequest(plan *ExecutionPlan, request JobRequest) error {
	if plan.Kind != "text" || nativePermissionMode(request.Mode) || len(request.OutputSchema) > 0 {
		return fail(400, "unsupported_feature", "OpenCode accepts text requests and supplied documents. Choose Codex or Claude Code for WDC app tools, workspace mode or structured output.")
	}
	return nil
}

func (a *App) openCodeLoop(ctx context.Context, c *commandConversation, dir string, turn conversationTurn, continuing bool) {
	reason := "session_closed"
	defer func() {
		c.cancel()
		_ = os.RemoveAll(dir)
		c.mu.Lock()
		c.ended = true
		c.code = reason
		select {
		case pending := <-c.turns:
			pending.Run.complete(context.Canceled, failureFor(410, reason, "The OpenCode session has ended."))
			pending.Run.cancel()
			close(pending.Run.stopped)
		default:
		}
		c.mu.Unlock()
		close(c.stopped)
	}()

	session := ""
	for {
		err := a.openCodeTurn(ctx, dir, turn, &session)
		var failure *Failure
		if err != nil {
			reason = "native_execution_failed"
			detail := "OpenCode could not complete the request. Check the model, sign-in and tool settings in OpenCode."
			status := 0
			var api *apiError
			if errors.As(err, &api) {
				status, reason, detail = api.Status, api.Code, api.Message
			}
			failure = failureFor(status, reason, detail)
		}
		c.setActive(nil)
		turn.Run.complete(err, failure)
		turn.Run.cancel()
		close(turn.Run.stopped)
		if err != nil || !continuing {
			return
		}

		turn = conversationTurn{}
		select {
		case <-ctx.Done():
			return
		case turn = <-c.turns:
			c.setActive(turn.Run)
		}
	}
}

func (a *App) openCodeTurn(parent context.Context, dir string, turn conversationTurn, session *string) error {
	ctx, cancel := context.WithCancel(turn.Run.ctx)
	defer cancel()
	stop := context.AfterFunc(parent, cancel)
	defer stop()

	program, err := a.programForJob(turn.JobID)
	if err != nil {
		return err
	}
	path, err := program.path()
	if err != nil {
		return fail(503, "program_unavailable", "Install OpenCode or choose its executable in Settings.")
	}
	if err := os.MkdirAll(dir, 0700); err != nil {
		return err
	}
	raw, err := nativeOutputContext(withProgram(ctx, program), path, dir, "--version")
	version := openCodeVersion(raw)
	major := openCodeSupportedMajor(version)
	if err != nil || major == 0 {
		return fail(503, "opencode_client_unsupported", openCodeVersionHelp)
	}

	for _, input := range turn.Inputs {
		if strings.HasPrefix(input.MediaType, "image/") {
			return fail(400, "unsupported_input", "OpenCode accepts supplied documents as text. Choose Codex or Claude Code for image inputs.")
		}
	}
	inputs, err := prepareProviderInputs(ctx, turn.Inputs, "opencode")
	if err != nil {
		return err
	}
	var prompt strings.Builder
	prompt.WriteString(turn.Prompt)
	for _, input := range inputs {
		prompt.WriteString("\n\nSupplied document: ")
		prompt.WriteString(input.Name)
		prompt.WriteByte('\n')
		prompt.Write(input.Data)
	}

	args := []string{"run", "--format", "json"}
	if major == 2 {
		// OpenCode 2 otherwise talks to the desktop account's background service.
		args = append(args, "--standalone", "--archived")
	}
	if *session != "" {
		args = append(args, "--session", *session)
	}
	cmd := exec.CommandContext(ctx, path, args...)
	cmd.Dir = dir
	cmd.Env = programEnv(program)
	cmd.Stdin = strings.NewReader(prompt.String())
	cmd.Stderr = commandStderr{turn.Run}
	cmd.WaitDelay = time.Second

	reader, writer := io.Pipe()
	defer reader.Close()
	defer writer.Close()
	cmd.Stdout = writer
	cleanup, err := startOwnedCommand(cmd)
	if err != nil {
		return err
	}
	defer cleanup()
	turn.Run.mu.Lock()
	turn.Run.started = true
	turn.Run.execution = &ExecutionMetadata{Kind: "native", Name: program.Name, ProgramID: program.ID, Integration: program.Type, Provider: "opencode", Version: version, VersionSource: "native"}
	turn.Run.mu.Unlock()

	wait := make(chan error, 1)
	go func() {
		wait <- cmd.Wait()
		_ = writer.Close()
	}()
	stopRead := context.AfterFunc(ctx, func() { _ = reader.CloseWithError(ctx.Err()) })
	defer stopRead()
	next, readErr := readOpenCodeEvents(reader, *session, turn.Run)
	if readErr != nil {
		cancel()
		_ = reader.Close()
	}
	waitErr := <-wait
	if readErr != nil {
		return readErr
	}
	if waitErr != nil {
		return waitErr
	}
	*session = next
	return nil
}

func readOpenCodeEvents(r io.Reader, session string, run *commandRun) (string, error) {
	scan := bufio.NewScanner(r)
	scan.Buffer(make([]byte, 4096), 8<<20)
	lastPart := ""
	received := false
	for scan.Scan() {
		line := strings.TrimSpace(scan.Text())
		// OpenCode 1 writes permission notices alongside its JSON events.
		if !strings.HasPrefix(line, "{") {
			continue
		}
		var event struct {
			Type      string          `json:"type"`
			SessionID string          `json:"sessionID"`
			Error     json.RawMessage `json:"error"`
			Part      struct {
				Type      string `json:"type"`
				ID        string `json:"id"`
				SessionID string `json:"sessionID"`
				Text      string `json:"text"`
			} `json:"part"`
		}
		if err := json.Unmarshal([]byte(line), &event); err != nil {
			return "", errors.New("invalid OpenCode event")
		}
		if event.SessionID != "" {
			if !openCodeSessionID.MatchString(event.SessionID) || session != "" && session != event.SessionID || event.Part.SessionID != "" && event.Part.SessionID != event.SessionID {
				return "", errors.New("unexpected OpenCode session identifier")
			}
			session = event.SessionID
		}
		switch event.Type {
		case "error":
			run.writeDiagnostic(event.Error)
			return "", errors.New("OpenCode reported a request error")
		case "text", "step_finish":
			if event.SessionID == "" {
				return "", errors.New("missing OpenCode session identifier")
			}
			received = true
			if event.Type == "text" && event.Part.Type == "text" && event.Part.Text != "" {
				if lastPart != "" && event.Part.ID != lastPart {
					_, _ = run.Write([]byte("\n\n"))
				}
				_, _ = run.Write([]byte(event.Part.Text))
				lastPart = event.Part.ID
			}
		}
	}
	if err := scan.Err(); err != nil {
		return "", err
	}
	if !received {
		return "", errors.New("OpenCode returned no response events")
	}
	return session, nil
}
