package bridge

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
)

const openCodeVersionHelp = "Install OpenCode 1.19 or later in the 1.x series, or 2.4.3 or later in the 2.x series, for session-scoped subagent policy."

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
	if major == 2 && versionAtLeast(version, "2.4.3") || major == 1 && minor >= 19 {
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
	var server openCodeServer
	defer func() {
		c.cancel()
		server.close()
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

	for {
		err := a.openCodeTurn(ctx, c, dir, turn, &server)
		var failure *Failure
		if err != nil {
			server.close()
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

func (a *App) openCodeTurn(parent context.Context, c *commandConversation, dir string, turn conversationTurn, server *openCodeServer) error {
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
	dir, err = filepath.EvalSymlinks(dir)
	if err != nil {
		return err
	}
	access, err := a.nativeAccessForJob(turn.JobID, program)
	if err != nil {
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

	setup, stopSetup := context.WithTimeout(ctx, 15*time.Second)
	defer stopSetup()
	if server.process == nil {
		serverParent := parent
		if access.subagents {
			// Keep the private server alive long enough to stop its child
			// sessions after the parent is cancelled.
			serverParent = context.WithoutCancel(parent)
		}
		started, err := startOpenCodeServer(withProgram(serverParent, program), setup, path, dir, major, version, access.subagents, conversationStderr{c})
		if err != nil {
			return err
		}
		*server = started
	}
	if server.version != version {
		return fail(503, "opencode_client_unsupported", "OpenCode changed versions during this session. Start a new session.")
	}
	// Read back the exact session that run will attach to before it receives
	// the prompt. Session rules take precedence over agent settings.
	verifiedSession, err := verifyOpenCodeSession(setup, server.client, server.endpoint, server.password, dir, server.session, major, access.subagents)
	if err != nil {
		turn.Run.writeDiagnostic([]byte(err.Error()))
		return openCodeSubagentPolicyError()
	}
	firstTurn := server.session == ""
	server.session = verifiedSession
	if access.subagents && firstTurn {
		if err := server.checkDelegation(setup); err != nil {
			turn.Run.writeDiagnostic([]byte(err.Error()))
			return openCodeSubagentPolicyError()
		}
	}
	stopSetup()
	serverArg := "--attach"
	if major == 2 {
		serverArg = "--server"
	}
	args := []string{"run", "--format", "json", serverArg, server.endpoint, "--session", verifiedSession}
	cmd := exec.CommandContext(ctx, path, args...)
	cmd.Dir = dir
	cmd.Env = append(programEnv(program), openCodeSessionEnv(major, server.password, access.subagents)...)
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
	readErr := readOpenCodeEvents(reader, verifiedSession, turn.Run, access.subagents)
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
	if access.subagents {
		ownershipCtx, stopOwnership := context.WithTimeout(ctx, 3*time.Second)
		defer stopOwnership()
		if _, err := server.sessionTree(ownershipCtx); err != nil {
			turn.Run.writeDiagnostic([]byte(err.Error()))
			return openCodeSubagentPolicyError()
		}
	}
	if major == 2 {
		// The v2 prompt route unarchives sessions when it accepts user input.
		// Restore the archive once the turn has finished.
		archiveCtx, stopArchive := context.WithTimeout(ctx, 3*time.Second)
		defer stopArchive()
		return archiveOpenCodeSession(archiveCtx, server.client, server.endpoint+"/api/session/"+verifiedSession, server.password, dir)
	}
	return nil
}

type openCodeRuleV1 struct {
	Permission string `json:"permission"`
	Pattern    string `json:"pattern"`
	Action     string `json:"action"`
}

type openCodeRuleV2 struct {
	Action   string `json:"action"`
	Resource string `json:"resource"`
	Effect   string `json:"effect"`
}

func openCodePassword(major int, password string) string {
	if major == 1 {
		return "OPENCODE_SERVER_PASSWORD=" + password
	}
	return "OPENCODE_PASSWORD=" + password
}

func openCodeSessionEnv(major int, password string, subagents bool) []string {
	env := []string{openCodePassword(major, password)}
	if subagents {
		// Native children can be recovered after a server exits when using
		// OpenCode's shared session database. Keep delegated requests private
		// to their owned server, including when it has to be killed.
		env = append(env, "OPENCODE_DB=:memory:")
	}
	return env
}

type openCodeServer struct {
	process   *nativeRPC
	client    *http.Client
	endpoint  string
	password  string
	version   string
	session   string
	dir       string
	major     int
	subagents bool
}

func openCodeSubagentPolicyError() error {
	return fail(503, "subagent_policy_unavailable", "OpenCode could not verify its private session policy or subagent controls. Review the installed version and OpenCode configuration.")
}

func startOpenCodeServer(parent, setup context.Context, path, dir string, major int, version string, subagents bool, stderr io.Writer) (openCodeServer, error) {
	password := secret()
	args := []string{"serve", "--hostname", "127.0.0.1", "--port", "0"}
	if major == 2 {
		args = append(args, "--stdio")
	}
	server, err := startNativeProcess(parent, path, dir, args, stderr, openCodeSessionEnv(major, password, subagents)...)
	if err != nil {
		return openCodeServer{}, openCodeSubagentPolicyError()
	}
	keep := false
	defer func() {
		if !keep {
			server.close()
		}
	}()
	var endpoint string
	select {
	case <-setup.Done():
		return openCodeServer{}, openCodeSubagentPolicyError()
	case packet := <-server.packets:
		if packet.Err != nil {
			return openCodeServer{}, openCodeSubagentPolicyError()
		}
		if major == 1 {
			endpoint, _ = strings.CutPrefix(strings.TrimSpace(string(packet.Data)), "opencode server listening on ")
		} else {
			var ready struct {
				URL string `json:"url"`
			}
			if json.Unmarshal(packet.Data, &ready) == nil {
				endpoint = ready.URL
			}
		}
	}
	u, err := url.Parse(endpoint)
	if err != nil || u.Scheme != "http" || u.Hostname() != "127.0.0.1" || u.Port() == "" || u.User != nil || u.Path != "" || u.RawQuery != "" || u.Fragment != "" {
		return openCodeServer{}, openCodeSubagentPolicyError()
	}
	client := &http.Client{
		Transport:     &http.Transport{DialContext: (&net.Dialer{Timeout: 3 * time.Second}).DialContext},
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
	keep = true
	return openCodeServer{process: server, client: client, endpoint: endpoint, password: password, version: version, dir: dir, major: major, subagents: subagents}, nil
}

func verifyOpenCodeSession(ctx context.Context, client *http.Client, endpoint, password, dir, session string, major int, subagents bool) (string, error) {
	route := "/session"
	rulesV1 := []openCodeRuleV1{
		{"question", "*", "deny"}, {"plan_enter", "*", "deny"}, {"plan_exit", "*", "deny"},
	}
	rulesV2 := []openCodeRuleV2{}
	if !subagents {
		rulesV1 = append(rulesV1, openCodeRuleV1{"task", "*", "deny"})
		rulesV2 = append(rulesV2, openCodeRuleV2{"subagent", "*", "deny"})
	}
	input := map[string]any{"permission": rulesV1}
	if major == 2 {
		route = "/api/session"
		input = map[string]any{"permissions": rulesV2, "location": map[string]string{"directory": dir}}
	}
	type sessionResponse struct {
		ID         string           `json:"id"`
		ParentID   string           `json:"parentID"`
		Directory  string           `json:"directory"`
		Permission []openCodeRuleV1 `json:"permission"`
		Data       struct {
			ID          string           `json:"id"`
			ParentID    string           `json:"parentID"`
			Permissions []openCodeRuleV2 `json:"permissions"`
			Location    struct {
				Directory string `json:"directory"`
			} `json:"location"`
		} `json:"data"`
	}
	newSession := session == ""
	if newSession {
		var created sessionResponse
		if err := openCodeSessionRequest(ctx, client, http.MethodPost, endpoint+route, password, dir, input, 200, &created); err != nil {
			return "", err
		}
		session = created.ID
		if major == 2 {
			session = created.Data.ID
		}
	}
	if !openCodeSessionID.MatchString(session) {
		return "", errors.New("invalid OpenCode session ID")
	}
	target := endpoint + route + "/" + session
	if err := openCodeSessionRequest(ctx, client, http.MethodGet, target, "", dir, nil, 401, nil); err != nil {
		return "", err
	}
	if major == 2 && newSession {
		if err := archiveOpenCodeSession(ctx, client, target, password, dir); err != nil {
			return "", err
		}
	}
	// A fresh read must confirm the complete ordered session policy, not an
	// echoed create request or a fallback rule in the profile.
	var response sessionResponse
	if err := openCodeSessionRequest(ctx, client, http.MethodGet, target, password, dir, nil, 200, &response); err != nil {
		return "", err
	}
	if major == 1 && response.ID == session && response.ParentID == "" && filepath.Clean(response.Directory) == dir && slices.Equal(response.Permission, rulesV1) {
		return session, nil
	}
	if major == 2 && response.Data.ID == session && response.Data.ParentID == "" && filepath.Clean(response.Data.Location.Directory) == dir && slices.Equal(response.Data.Permissions, rulesV2) {
		return session, nil
	}
	return "", errors.New("OpenCode session policy differs from the requested rule")
}

func archiveOpenCodeSession(ctx context.Context, client *http.Client, target, password, dir string) error {
	return openCodeSessionRequest(ctx, client, http.MethodPatch, target, password, dir, map[string]bool{"archived": true}, 204, nil)
}

func openCodeSessionRequest(ctx context.Context, client *http.Client, method, target, password, dir string, input any, wantStatus int, result any) error {
	var body io.Reader
	if input != nil {
		data, err := json.Marshal(input)
		if err != nil {
			return err
		}
		body = bytes.NewReader(data)
	}
	req, err := http.NewRequestWithContext(ctx, method, target, body)
	if err != nil {
		return err
	}
	if input != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if password != "" {
		req.SetBasicAuth("opencode", password)
	}
	req.Header.Set("X-OpenCode-Directory", strings.ReplaceAll(url.QueryEscape(dir), "+", "%20"))
	res, err := client.Do(req)
	if err != nil {
		return err
	}
	defer res.Body.Close()
	if res.StatusCode != wantStatus {
		return errors.New("unexpected OpenCode session API status")
	}
	if result == nil {
		return nil
	}
	return json.NewDecoder(io.LimitReader(res.Body, 1<<20)).Decode(result)
}

func readOpenCodeEvents(r io.Reader, session string, run *commandRun, subagents bool) error {
	scan := bufio.NewScanner(r)
	scan.Buffer(make([]byte, 4096), 8<<20)
	var output []byte
	var messageID, lastPart string
	seenMessages := map[string]bool{}
	toolStep := false
	limit := run.outputLimit() + 1
	appendText := func(text string) {
		output = append(output, text[:min(len(text), limit-len(output))]...)
	}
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
				MessageID string `json:"messageID"`
				Text      string `json:"text"`
				Tool      string `json:"tool"`
				Reason    string `json:"reason"`
			} `json:"part"`
		}
		if err := json.Unmarshal([]byte(line), &event); err != nil {
			return errors.New("invalid OpenCode event")
		}
		if event.Part.SessionID != "" && event.Part.SessionID != event.SessionID {
			return errors.New("unexpected OpenCode part session identifier")
		}
		if event.SessionID != "" && session != event.SessionID {
			return errors.New("unexpected OpenCode session identifier")
		}
		switch event.Type {
		case "tool_use":
			if !subagents && (event.Part.Tool == "task" || event.Part.Tool == "subagent") {
				return fail(403, "permission_denied", "Subagents are off for this connection.")
			}
		case "error":
			run.writeDiagnostic(event.Error)
			return errors.New("OpenCode reported a request error")
		case "step_start", "text", "step_finish":
			if event.SessionID == "" {
				return errors.New("missing OpenCode session identifier")
			}
			received = received || event.Type != "step_start"
			if id := event.Part.MessageID; id != "" && id != messageID {
				// OpenCode can emit additional text for an earlier message at EOF.
				if seenMessages[id] {
					continue
				}
				seenMessages[id] = true
				messageID = id
				output, lastPart = output[:0], ""
				toolStep = false
			}
			if event.Type == "step_start" || event.Type == "step_finish" && event.Part.Reason == "tool-calls" {
				output, lastPart = output[:0], ""
				toolStep = event.Type == "step_finish"
			}
			if event.Type == "text" && event.Part.Type == "text" && event.Part.Text != "" && (!toolStep || event.Part.MessageID == "") {
				if lastPart != "" && event.Part.ID != lastPart {
					appendText("\n\n")
				}
				appendText(event.Part.Text)
				lastPart = event.Part.ID
				run.setOutput(string(output), false)
			}
		}
	}
	if err := scan.Err(); err != nil {
		return err
	}
	if !received {
		return errors.New("OpenCode returned no response events")
	}
	run.setOutput(string(output), true)
	return nil
}
