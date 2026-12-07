package bridge

// Codex owns authentication and inference. WDC speaks only the documented
// app-server stdio protocol; it never opens a provider credential file.
import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"
)

type nativeRPC struct {
	accountIdentity string
	toolHandler     func(context.Context, nativeMessage) error
	input           io.WriteCloser
	packets         chan conversationPacket
	cancel          context.CancelFunc
	stopped         chan struct{}
	next            int
	notifications   []nativeMessage
	readerStopped   chan struct{}
	spawn           func(map[string]any) (*nativeRPC, error)
}
type nativeMessage struct {
	ID     json.RawMessage `json:"id"`
	Method string          `json:"method"`
	Params json.RawMessage `json:"params"`
	Result json.RawMessage `json:"result"`
	Error  *struct {
		Code    int    `json:"code"`
		Message string `json:"message"`
	} `json:"error"`
}

func nativePath(name string) (string, error) {
	if p, e := exec.LookPath(name); e == nil {
		return p, nil
	}
	home, _ := os.UserHomeDir()
	paths := nativePlatformPaths(name)
	if name == "opencode" && filepath.IsAbs(home) {
		paths = append(paths, filepath.Join(home, ".opencode", "bin", name))
	}
	paths = append(paths, filepath.Join(home, ".local", "bin", name), filepath.Join(home, ".npm-global", "bin", name), "/opt/homebrew/bin/"+name, "/usr/local/bin/"+name)
	if name == "codex" {
		paths = append(paths, "/Applications/ChatGPT.app/Contents/Resources/codex-cli/CodexCLI.app/Contents/MacOS/codex")
	}
	for _, p := range paths {
		if resolved, e := exec.LookPath(p); e == nil {
			return resolved, nil
		}
	}
	return "", fmt.Errorf("%s is not installed", name)
}
func tomlValue(v any) string {
	switch value := v.(type) {
	case []any:
		parts := []string{}
		for _, item := range value {
			parts = append(parts, tomlValue(item))
		}
		return "[" + strings.Join(parts, ",") + "]"
	case map[string]any:
		keys := make([]string, 0, len(value))
		for key := range value {
			keys = append(keys, key)
		}
		sort.Strings(keys)
		parts := []string{}
		for _, key := range keys {
			parts = append(parts, strconv.Quote(key)+"="+tomlValue(value[key]))
		}
		return "{" + strings.Join(parts, ",") + "}"
	default:
		b, _ := json.Marshal(v)
		return string(b)
	}
}
func codexConfig(dir string, images bool) map[string]any {
	features := map[string]any{}
	for _, key := range []string{"apps", "plugins", "hooks", "shell_tool", "multi_agent", "multi_agent_v2", "memories", "skill_search", "web_search_request", "web_search_cached", "code_mode", "code_mode_host", "browser_use", "computer_use", "in_app_browser", "workspace_dependencies", "view_image", "remote_plugin", "skill_mcp_dependency_install", "tool_suggest", "enable_mcp_apps", "auth_elicitation"} {
		features[key] = false
	}
	features["image_generation"] = images
	features["code_mode_host"] = images
	return map[string]any{
		"features": features, "agents": map[string]any{"enabled": false},
		"mcp_servers": map[string]any{}, "plugins": map[string]any{}, "apps": map[string]any{"_default": map[string]any{"enabled": false}},
		"model_provider": "openai", "notify": []string{}, "web_search": "disabled", "project_doc_max_bytes": 0, "model_instructions_file": filepath.Join(dir, "instructions.txt"), "developer_instructions": "",
		"history": map[string]any{"persistence": "none"}, "analytics": map[string]any{"enabled": false}, "otel": map[string]any{"exporter": "none", "trace_exporter": "none", "metrics_exporter": "none", "log_user_prompt": false},
		"default_permissions": "wdc", "permissions": map[string]any{"wdc": map[string]any{"filesystem": map[string]any{":minimal": "read", dir: "write"}, "network": map[string]any{"enabled": false}}},
	}
}
func startNativeRPC(parent context.Context, path, dir string, config map[string]any, stderr io.Writer) (*nativeRPC, error) {
	args := []string{"app-server", "--stdio"}
	keys := []string{}
	for key := range config {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	for _, key := range keys {
		args = append(args, "-c", key+"="+tomlValue(config[key]))
	}
	rpc, e := startNativeProcess(parent, path, dir, args, stderr)
	if e != nil {
		return nil, e
	}
	rpc.spawn = func(configuration map[string]any) (*nativeRPC, error) {
		return startNativeRPC(parent, path, dir, configuration, stderr)
	}
	return rpc, nil
}

func startNativeProcess(parent context.Context, path, dir string, args []string, stderr io.Writer, env ...string) (*nativeRPC, error) {
	ctx, cancel := context.WithCancel(parent)
	program := contextProgram(parent)
	args = append(append([]string{}, program.Arguments...), args...)
	cmd := exec.CommandContext(ctx, path, args...)
	cmd.Dir = dir
	cmd.Env = append(programEnv(program), env...)
	cmd.Stderr = stderr
	cmd.WaitDelay = time.Second
	input, e := cmd.StdinPipe()
	if e != nil {
		cancel()
		return nil, e
	}
	reader, writer := io.Pipe()
	cmd.Stdout = writer
	cleanup, e := startOwnedCommand(cmd)
	if e != nil {
		cancel()
		input.Close()
		reader.Close()
		writer.Close()
		return nil, e
	}
	rpc := &nativeRPC{input: input, packets: make(chan conversationPacket, 8), cancel: cancel, stopped: make(chan struct{}), readerStopped: make(chan struct{})}
	go func() { e := cmd.Wait(); cleanup(); writer.CloseWithError(e); close(rpc.stopped) }()
	go func() {
		defer close(rpc.readerStopped)
		defer reader.Close()
		scanner := bufio.NewScanner(reader)
		scanner.Buffer(make([]byte, 4096), 24<<20)
		for scanner.Scan() {
			packet := conversationPacket{Data: append([]byte{}, scanner.Bytes()...)}
			select {
			case rpc.packets <- packet:
			case <-ctx.Done():
				return
			}
		}
		e := scanner.Err()
		if e == nil {
			e = io.EOF
		}
		select {
		case rpc.packets <- conversationPacket{Err: e}:
		case <-ctx.Done():
		}
	}()
	return rpc, nil
}
func (r *nativeRPC) relaunch(configuration map[string]any) error {
	if r.spawn == nil {
		return errors.New("native process cannot be isolated")
	}
	spawn := r.spawn
	r.close()
	fresh, e := spawn(configuration)
	if e != nil {
		return e
	}
	*r = *fresh
	return nil
}
func (r *nativeRPC) close() { r.cancel(); r.input.Close(); <-r.stopped; <-r.readerStopped }
func (r *nativeRPC) send(value any) error {
	data, e := json.Marshal(value)
	if e != nil {
		return e
	}
	_, e = r.input.Write(append(data, '\n'))
	return e
}
func (r *nativeRPC) receive(ctx context.Context) (nativeMessage, error) {
	for {
		if err := ctx.Err(); err != nil {
			return nativeMessage{}, err
		}
		var m nativeMessage
		if len(r.notifications) > 0 {
			m = r.notifications[0]
			r.notifications[0] = nativeMessage{}
			r.notifications = r.notifications[1:]
		} else {
			var err error
			m, err = r.receiveRaw(ctx)
			if err != nil {
				return m, err
			}
		}
		if r.isToolCall(m) {
			if err := r.toolHandler(ctx, m); err != nil {
				return m, err
			}
			continue
		}
		return m, r.rejectServerRequest(m)
	}
}

func (r *nativeRPC) isToolCall(m nativeMessage) bool {
	return len(m.ID) > 0 && m.Method == "item/tool/call" && r.toolHandler != nil
}

func (r *nativeRPC) rejectServerRequest(m nativeMessage) error {
	if len(m.ID) > 0 && m.Method != "" {
		_ = r.send(map[string]any{"id": m.ID, "error": map[string]any{"code": -32601, "message": "Tools and authentication requests are disabled in WebDeviceCable Restricted mode."}})
		return errors.New("unexpected native tool or authentication request")
	}
	return nil
}

func (r *nativeRPC) receiveRaw(ctx context.Context) (nativeMessage, error) {
	select {
	case <-ctx.Done():
		return nativeMessage{}, ctx.Err()
	case p := <-r.packets:
		if p.Err != nil {
			return nativeMessage{}, p.Err
		}
		var m nativeMessage
		if json.Unmarshal(p.Data, &m) != nil {
			return m, errors.New("invalid native protocol message")
		}
		return m, nil
	}
}
func (r *nativeRPC) call(ctx context.Context, method string, params any, out any) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	r.next++
	id := r.next
	if e := r.send(map[string]any{"id": id, "method": method, "params": params}); e != nil {
		return e
	}
	for {
		m, e := r.receiveRaw(ctx)
		if e != nil {
			return e
		}
		// A callback may need its own RPC (e.g. image steering). Defer callbacks
		// until this response is consumed so nested calls cannot steal replies.
		// The normal receive loop dispatches them in wire order, also after the
		// caller has bound turn/start's returned turn ID.
		if len(m.ID) == 0 || r.isToolCall(m) {
			if len(r.notifications) >= 128 {
				return errors.New("too many native startup events")
			}
			r.notifications = append(r.notifications, m)
			continue
		}
		if err := r.rejectServerRequest(m); err != nil {
			return err
		}
		var got int
		if json.Unmarshal(m.ID, &got) != nil || got != id {
			return errors.New("unexpected native response")
		}
		if m.Error != nil {
			return fmt.Errorf("%s: %s", method, m.Error.Message)
		}
		if out == nil {
			return nil
		}
		return json.Unmarshal(m.Result, out)
	}
}
func codexAccount(ctx context.Context, rpc *nativeRPC) (string, error) {
	var result struct {
		Account *struct {
			Type  string `json:"type"`
			Email string `json:"email"`
		} `json:"account"`
	}
	if e := rpc.call(ctx, "account/read", map[string]any{"refreshToken": false}, &result); e != nil {
		return "", e
	}
	if result.Account == nil {
		return "", fail(503, "authentication_required", "Sign in using the installed Codex application, then check again.")
	}
	if result.Account.Type != "chatgpt" {
		return "", fail(403, "api_key_not_allowed", "Codex must be signed in with your ChatGPT subscription. API billing is not used.")
	}
	if result.Account.Email == "" {
		return "", fail(503, "account_identity_unavailable", "Codex did not supply an account identity to pin. This account is not supported yet.")
	}
	rpc.accountIdentity = result.Account.Email
	return digest(strings.ToLower(result.Account.Email)), nil
}

type codexThread struct {
	NativeVersion string `json:"-"`
	Model         string `json:"model"`
	ModelProvider string `json:"modelProvider"`
	Reasoning     string `json:"reasoningEffort"`
	Cwd           string `json:"cwd"`
	Approval      string `json:"approvalPolicy"`
	Instructions  []any  `json:"instructionSources"`
	Profile       struct {
		ID      string  `json:"id"`
		Extends *string `json:"extends"`
	} `json:"activePermissionProfile"`
	Sandbox struct {
		Network bool `json:"networkAccess"`
	} `json:"sandbox"`
	Thread struct {
		ID        string  `json:"id"`
		Ephemeral bool    `json:"ephemeral"`
		Path      *string `json:"path"`
	} `json:"thread"`
}

func prepareCodex(ctx context.Context, rpc *nativeRPC, dir string, config map[string]any, target ExecutionTarget, tools ...[]map[string]any) (codexThread, string, error) {
	var definitions []map[string]any
	if len(tools) > 0 {
		definitions = tools[0]
	}
	return prepareCodexWithAccess(ctx, rpc, dir, config, target, definitions, nativeAccess{})
}

func configureCodexAccess(config map[string]any, access nativeAccess) {
	features := config["features"].(map[string]any)
	if access.web || access.folder != "" || len(access.integrations) != 0 {
		features["code_mode_host"] = true
	}
	if access.web {
		config["web_search"] = "live"
		features["standalone_web_search"] = true
	}
	if access.folder != "" {
		features["shell_tool"] = true
		configureCodexShellEnvironment(config)
		profile := config["permissions"].(map[string]any)["wdc"].(map[string]any)
		profile["filesystem"].(map[string]any)[access.folder] = "write"
		if access.network {
			features["network_proxy"] = true
			profile["network"] = map[string]any{"enabled": true, "domains": map[string]any{"*": "allow"}, "allow_local_binding": false}
		}
	}
	for _, grant := range access.integrations {
		if strings.HasPrefix(grant.ID, "connector:") {
			features["apps"] = true
		}
		if strings.HasPrefix(grant.ID, "plugin:") {
			features["plugins"] = true
		}
	}
}

var codexIntegrationKinds = map[string]string{"mcp_servers": "mcp", "plugins": "plugin", "apps": "connector"}

func prepareCodexWithAccess(ctx context.Context, rpc *nativeRPC, dir string, config map[string]any, target ExecutionTarget, tools []map[string]any, access nativeAccess) (codexThread, string, error) {
	var thread codexThread
	version, e := initializeCodex(ctx, rpc)
	if e != nil {
		return thread, "", e
	}
	thread.NativeVersion = version
	account, e := codexAccount(ctx, rpc)
	if e != nil {
		return thread, "", e
	}
	effective, e := readCodexControls(ctx, rpc, config)
	if e != nil {
		return thread, "", e
	}
	selected := map[string]nativeIntegrationConfig{}
	if len(access.integrations) != 0 {
		available, err := codexIntegrations(ctx, rpc, contextProgram(ctx), account, effective, config["features"].(map[string]any)["apps"] == true)
		if err != nil {
			return thread, "", err
		}
		selected, err = selectedIntegrations(access.integrations, available)
		if err != nil {
			return thread, "", err
		}
	}
	// Empty tables merge with user config. Write a decision for every inherited entry.
	for key, kind := range codexIntegrationKinds {
		var entries map[string]any
		if json.Unmarshal(effective[key], &entries) != nil {
			return thread, "", errors.New("native integration configuration unavailable")
		}
		for name := range entries {
			_, allowed := selected[kind+":"+name]
			config[key].(map[string]any)[name] = map[string]any{"enabled": allowed}
		}
		for id := range selected {
			prefix, name, _ := strings.Cut(id, ":")
			if prefix == kind {
				config[key].(map[string]any)[name] = map[string]any{"enabled": true}
			}
		}
	}
	var skills struct {
		Data []struct {
			Skills []struct {
				Path string `json:"path"`
			} `json:"skills"`
		} `json:"data"`
	}
	if e = rpc.call(ctx, "skills/list", map[string]any{"cwds": []string{dir}}, &skills); e != nil {
		return thread, "", e
	}
	disabled := []any{}
	for _, entry := range skills.Data {
		for _, skill := range entry.Skills {
			disabled = append(disabled, map[string]any{"path": skill.Path, "enabled": false})
		}
	}
	config["skills"] = map[string]any{"config": disabled}
	// The metadata-only process has never received a model prompt. Start the
	// execution process with the complete per-entry allowlist, then verify its
	// effective settings. This also detects managed settings that override us.
	if e = rpc.relaunch(config); e != nil {
		return thread, "", e
	}
	version, e = initializeCodex(ctx, rpc)
	if e != nil {
		return thread, "", e
	}
	thread.NativeVersion = version
	current, e := codexAccount(ctx, rpc)
	if e != nil {
		return thread, "", e
	}
	if current != account {
		return thread, "", fail(403, "native_account_changed", "Codex changed accounts during setup. Reconnect the application.")
	}
	effective, e = readCodexControls(ctx, rpc, config)
	if e != nil {
		return thread, "", e
	}
	for key, kind := range codexIntegrationKinds {
		var entries map[string]map[string]any
		if json.Unmarshal(effective[key], &entries) != nil {
			return thread, "", errors.New("native integration controls unavailable")
		}
		for name, entry := range entries {
			authorized, allowed := selected[kind+":"+name]
			if entry["enabled"] != allowed {
				return thread, "", errors.New("native integration policy differs from the owner's grant")
			}
			if allowed && kind != "connector" {
				before := makeNativeIntegration(contextProgram(ctx), account, kind, name, name, entry)
				// Missing enabled is semantically equivalent to true. The launch
				// override adds the key, so compare without that override too.
				withoutOverride := maps.Clone(entry)
				delete(withoutOverride, "enabled")
				withoutEnabled := makeNativeIntegration(contextProgram(ctx), account, kind, name, name, withoutOverride)
				if before.entry.Hash != authorized.entry.Hash && withoutEnabled.entry.Hash != authorized.entry.Hash {
					return thread, "", errors.New("native integration configuration changed during startup")
				}
			}
		}
		for id := range selected {
			prefix, name, _ := strings.Cut(id, ":")
			if prefix == kind && entries[name]["enabled"] != true {
				return thread, "", errors.New("approved integration is disabled by the effective policy")
			}
		}
	}
	var selectedSkills struct {
		Config []struct {
			Enabled bool `json:"enabled"`
		} `json:"config"`
	}
	if json.Unmarshal(effective["skills"], &selectedSkills) != nil {
		return thread, "", errors.New("native skill controls unavailable")
	}
	for _, skill := range selectedSkills.Config {
		if skill.Enabled {
			return thread, "", errors.New("native managed skill could not be disabled")
		}
	}

	instructions := "You are a helpful assistant. Use supplied conversation inputs only. No application tools, shell, browsing or filesystem tools are available."
	if config["features"].(map[string]any)["image_generation"] == true {
		instructions += " The built-in image generation tool is available for requested image generation or editing."
	}
	params := map[string]any{"cwd": dir, "permissions": "wdc", "approvalPolicy": "never", "ephemeral": true, "baseInstructions": instructions, "environments": []string{}, "runtimeWorkspaceRoots": []string{dir}, "config": config, "modelProvider": "openai"}
	if len(tools) > 0 {
		params["dynamicTools"] = tools
		params["baseInstructions"] = "Use supplied inputs and the explicit WDC tools within the user's permissions."
	}
	if access.web || access.folder != "" || len(selected) != 0 {
		params["baseInstructions"] = nativeInstructions(access)
	}
	if access.web || access.folder != "" {
		delete(params, "environments")
	}
	if access.folder != "" {
		params["runtimeWorkspaceRoots"] = []string{access.folder}
	}
	if target.Model != "" {
		params["model"] = target.Model
	}
	if e = rpc.call(ctx, "thread/start", params, &thread); e != nil {
		return thread, "", e
	}
	if !thread.Thread.Ephemeral || thread.Thread.Path != nil {
		return thread, "", fail(503, "native_isolation_unavailable", "Codex could not confirm a temporary session.")
	}
	if target.Reasoning != "" && thread.Reasoning != target.Reasoning {
		return thread, "", errors.New("native reasoning preference was not enforced")
	}
	if thread.Profile.ID != "wdc" || thread.Profile.Extends != nil || thread.Approval != "never" || thread.Sandbox.Network != access.network || len(thread.Instructions) != 0 || thread.ModelProvider != "openai" || filepath.Clean(thread.Cwd) != filepath.Clean(dir) || thread.Thread.ID == "" {
		return thread, "", fail(503, "native_isolation_unavailable", "This Codex version or managed policy cannot enforce the required isolated session. Update Codex or review its managed settings.")
	}
	return thread, account, nil
}

func initializeCodex(ctx context.Context, rpc *nativeRPC) (string, error) {
	var initialized struct {
		UserAgent string `json:"userAgent"`
	}
	if e := rpc.call(ctx, "initialize", map[string]any{"clientInfo": map[string]any{"name": "webdevicecable", "title": "WebDeviceCable", "version": "0.1.0"}, "capabilities": map[string]any{"experimentalApi": true}}, &initialized); e != nil {
		return "", e
	}
	if e := rpc.send(map[string]any{"method": "initialized"}); e != nil {
		return "", e
	}
	return nativeVersionPattern.FindString(strings.Split(initialized.UserAgent, " ")[0]), nil
}
func readCodexControls(ctx context.Context, rpc *nativeRPC, config map[string]any) (map[string]json.RawMessage, error) {
	var read struct {
		Config map[string]json.RawMessage `json:"config"`
	}
	if e := rpc.call(ctx, "config/read", map[string]any{"includeLayers": false}, &read); e != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, codexSubagentPolicyError()
	}
	// Codex can select multi-agent v2 from the model catalog regardless of
	// the legacy flag. agents.enabled is the cross-version kill switch.
	var agents struct {
		Enabled *bool `json:"enabled"`
	}
	var effectiveFeatures map[string]any
	if json.Unmarshal(read.Config["agents"], &agents) != nil || agents.Enabled == nil || *agents.Enabled ||
		json.Unmarshal(read.Config["features"], &effectiveFeatures) != nil ||
		effectiveFeatures["multi_agent"] != false || effectiveFeatures["multi_agent_v2"] != false {
		return nil, codexSubagentPolicyError()
	}
	// Managed policy must not silently turn a disabled capability back on.
	for key, wanted := range config["features"].(map[string]any) {
		if effectiveFeatures[key] != wanted {
			return nil, fmt.Errorf("native feature policy could not verify %s", key)
		}
	}
	if expected, ok := config["shell_environment_policy"].(map[string]any); ok {
		if err := verifyCodexShellEnvironment(read.Config, expected); err != nil {
			return nil, err
		}
	}
	var permissionProfiles map[string]struct {
		Extends    *string        `json:"extends"`
		Filesystem map[string]any `json:"filesystem"`
		Network    struct {
			Enabled           bool `json:"enabled"`
			AllowLocalBinding bool `json:"allow_local_binding"`
		} `json:"network"`
	}
	if json.Unmarshal(read.Config["permissions"], &permissionProfiles) != nil {
		return nil, errors.New("native permissions unavailable")
	}
	permission, exists := permissionProfiles["wdc"]
	expected := config["permissions"].(map[string]any)["wdc"].(map[string]any)
	filesystem := expected["filesystem"].(map[string]any)
	network := expected["network"].(map[string]any)
	if !exists || permission.Extends != nil || permission.Network.Enabled != (network["enabled"] == true) || permission.Network.Enabled && permission.Network.AllowLocalBinding {
		return nil, errors.New("native permissions profile could not be enforced")
	}
	for key, value := range filesystem {
		if permission.Filesystem[key] != value {
			return nil, errors.New("native filesystem profile differs from the owner's grant")
		}
	}
	for key, value := range permission.Filesystem {
		if value != nil && filesystem[key] == nil {
			return nil, errors.New("native filesystem profile inherited additional access")
		}
	}
	var search string
	if json.Unmarshal(read.Config["web_search"], &search) != nil || search != config["web_search"] {
		return nil, errors.New("native web search policy differs from the owner's grant")
	}
	// Custom inference endpoints are not an eligible subscription path.
	var providers map[string]any
	_ = json.Unmarshal(read.Config["model_providers"], &providers)
	if _, exists := providers["openai"]; exists {
		return nil, errors.New("custom OpenAI provider configuration is not supported")
	}
	var base string
	_ = json.Unmarshal(read.Config["chatgpt_base_url"], &base)
	if base != "" && strings.TrimSuffix(base, "/") != "https://chatgpt.com/backend-api" {
		return nil, errors.New("custom ChatGPT endpoint is not supported")
	}
	return read.Config, nil
}

func codexSubagentPolicyError() error {
	return fail(503, "subagent_policy_unavailable", "Codex could not confirm that agents.enabled, multi_agent and multi_agent_v2 are off. Update Codex or review its managed settings.")
}
