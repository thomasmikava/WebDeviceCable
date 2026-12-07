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
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"
)

// This private adapter only translates MCP stdio to the owning conversation.
// It has no provider credentials and cannot grant permissions itself.
func RunMCPHelper() error {
	endpoint, token := os.Getenv("WDC_HELPER_ENDPOINT"), os.Getenv("WDC_HELPER_TOKEN")
	u, err := url.Parse(endpoint)
	if err != nil || u.Scheme != "http" || u.Hostname() != "127.0.0.1" || u.User != nil || !validStorageID(token) {
		return errors.New("invalid private tool adapter")
	}
	client := &http.Client{Timeout: 6 * time.Minute, Transport: &http.Transport{Proxy: nil}, CheckRedirect: func(*http.Request, []*http.Request) error { return errors.New("redirect refused") }}
	scan := bufio.NewScanner(os.Stdin)
	scan.Buffer(make([]byte, 4096), 48<<10)
	for scan.Scan() {
		var in struct {
			ID     json.RawMessage `json:"id"`
			Method string          `json:"method"`
			Params json.RawMessage `json:"params"`
		}
		if json.Unmarshal(scan.Bytes(), &in) != nil {
			return errors.New("invalid MCP request")
		}
		if len(in.ID) == 0 {
			continue
		}
		var result any
		var callErr error
		switch in.Method {
		case "initialize":
			result = map[string]any{"protocolVersion": "2024-11-05", "capabilities": map[string]any{"tools": map[string]any{}}, "serverInfo": map[string]string{"name": "WebDeviceCable", "version": "0.1.0"}}
		case "ping":
			result = map[string]any{}
		case "tools/list", "tools/call":
			raw, _ := json.Marshal(map[string]any{"id": in.ID, "method": in.Method, "params": json.RawMessage(in.Params)})
			req, _ := http.NewRequest("POST", endpoint, bytes.NewReader(raw))
			req.Header.Set("Authorization", "Bearer "+token)
			req.Header.Set("Content-Type", "application/json")
			resp, e := client.Do(req)
			if e != nil {
				callErr = e
				break
			}
			data, e := io.ReadAll(io.LimitReader(resp.Body, (24<<20)+1))
			resp.Body.Close()
			if e != nil || len(data) > 24<<20 || resp.StatusCode != 200 || json.Unmarshal(data, &result) != nil {
				callErr = errors.New("private tool request failed")
			}
		default:
			callErr = errors.New("unsupported MCP request")
		}
		out := map[string]any{"jsonrpc": "2.0", "id": in.ID, "result": result}
		if callErr != nil {
			delete(out, "result")
			out["error"] = map[string]any{"code": -32603, "message": "WDC could not perform this tool request: " + callErr.Error()}
		}
		if err := json.NewEncoder(os.Stdout).Encode(out); err != nil {
			return err
		}
	}
	return scan.Err()
}
func (a *App) startToolAdapter(ctx context.Context, c *commandConversation, definitions []map[string]any) (map[string]any, func(), error) {
	listener, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		return nil, nil, err
	}
	token := secret()
	endpoint := "http://" + listener.Addr().String()
	exe, err := os.Executable()
	if err != nil {
		listener.Close()
		return nil, nil, err
	}
	seenCalls := map[string]bool{}
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != "POST" || r.URL.Path != "/" || r.Host != listener.Addr().String() || r.Header.Get("Origin") != "" || !equal(bearer(r), token) {
			http.Error(w, "denied", 403)
			return
		}
		var in struct {
			ID     json.RawMessage `json:"id"`
			Method string          `json:"method"`
			Params struct {
				Meta      json.RawMessage `json:"_meta,omitempty"`
				Name      string          `json:"name"`
				Arguments json.RawMessage `json:"arguments"`
			} `json:"params"`
		}
		if decode(w, r, &in) != nil {
			http.Error(w, "invalid request", 400)
			return
		}
		if in.Method == "tools/list" {
			writeJSON(w, 200, map[string]any{"tools": definitions})
			return
		}
		if in.Method != "tools/call" {
			http.Error(w, "denied", 403)
			return
		}
		callID, err := nativeToolCallID(in.ID)
		if err != nil {
			http.Error(w, "invalid call ID", 400)
			return
		}
		c.mu.Lock()
		active := c.active
		duplicate := seenCalls[callID] || len(seenCalls) >= 512
		if active != nil && !duplicate {
			seenCalls[callID] = true
		}
		c.mu.Unlock()
		if active == nil {
			http.Error(w, "no active turn", 409)
			return
		}
		if duplicate {
			http.Error(w, "tool call already consumed or session call limit reached; never retry an uncertain operation", 409)
			return
		}
		callCtx, cancel := context.WithCancel(active.ctx)
		defer cancel()
		stop := context.AfterFunc(r.Context(), cancel)
		defer stop()
		data, err := a.invokeConversationTool(callCtx, c, active, in.Params.Name, in.Params.Arguments)
		var content []any
		if err == nil {
			content, err = a.nativeToolContent(callCtx, active.jobID, data, false)
		}
		if err != nil {
			content = []any{map[string]any{"type": "text", "text": err.Error()}}
		}
		writeJSON(w, 200, map[string]any{"content": content, "isError": err != nil})
	})
	server := &http.Server{Handler: handler, ReadHeaderTimeout: 3 * time.Second, ReadTimeout: 5 * time.Second, WriteTimeout: 6 * time.Minute, MaxHeaderBytes: 4096}
	go server.Serve(listener)
	stop := func() { server.Close() }
	go func() { <-ctx.Done(); stop() }()
	configuration := map[string]any{"mcpServers": map[string]any{"wdc": map[string]any{"command": exe, "args": []string{"internal-mcp"}, "env": map[string]string{"WDC_HELPER_ENDPOINT": endpoint, "WDC_HELPER_TOKEN": token}}}}
	return configuration, stop, nil
}

func nativeToolCallID(raw json.RawMessage) (string, error) {
	if len(raw) == 0 || len(raw) > 128 {
		return "", errors.New("invalid call ID")
	}
	var text string
	if json.Unmarshal(raw, &text) == nil && text != "" {
		return "s:" + text, nil
	}
	if n, err := strconv.ParseInt(string(raw), 10, 64); err == nil {
		return "n:" + strconv.FormatInt(n, 10), nil
	}
	return "", errors.New("invalid call ID")
}
func claudeToolArgs(base []string, config string) []string {
	return claudeAccessArgs(base, config, "", nativeAccess{}, true)
}

func claudeAccessArgs(base []string, config, dir string, access nativeAccess, adapter bool) []string {
	settings := map[string]any{
		"disableAllHooks": true, "disableClaudeAiConnectors": true,
		"autoMemoryEnabled": false, "syncClaudeAiSkills": false, "syncClaudeAiPlugins": false,
		"disableBundledSkills": true, "claudeMdExcludes": []string{"**"},
		"enabledPlugins": map[string]bool{"cc-plugin-agents-md@builtin": false},
		"pluginConfigs":  map[string]any{"cc-plugin-agents-md@builtin": map[string]any{"options": map[string]string{"instructionFiles": "managed-only"}}},
		"permissions":    map[string]any{"deny": []string{"Agent"}},
	}
	if len(access.claudeServerPolicy) != 0 {
		settings["disableClaudeAiConnectors"] = false
		settings["allowedMcpServers"] = access.claudeServerPolicy
	}
	var builtins, allowed []string
	if access.web {
		builtins = append(builtins, "WebSearch", "WebFetch")
	}
	if access.folder != "" {
		builtins = append(builtins, "Bash")
		allowedDomains := []string{}
		if access.network {
			allowedDomains = []string{"*"}
		}
		// Restricted settings are explicit even when a reviewed project MCP
		// server needs the coding folder as its working directory.
		settings["sandbox"] = map[string]any{
			"enabled": true, "failIfUnavailable": true, "allowUnsandboxedCommands": false,
			"autoAllowBashIfSandboxed": true,
			"network":                  map[string]any{"strictAllowlist": true, "allowedDomains": allowedDomains, "allowLocalBinding": false},
			"filesystem": map[string]any{
				"denyRead":   []string{"/", filepath.Join(dir, "wdc-mcp.json")},
				"denyWrite":  []string{filepath.Join(dir, "wdc-mcp.json")},
				"allowRead":  []string{access.folder, dir, "/usr", "/bin", "/sbin", "/System", "/Library/Developer/CommandLineTools", "/opt/homebrew", "/opt/local", "/etc"},
				"allowWrite": []string{access.folder},
			},
		}
	}
	allowed = append(allowed, builtins...)
	if adapter {
		allowed = append(allowed, "mcp__wdc__*")
	}
	for _, grant := range access.integrations {
		kind, name, _ := strings.Cut(grant.ID, ":")
		if kind == "mcp" || kind == "connector" {
			allowed = append(allowed, claudeToolPrefix(name)+"*")
		}
	}
	disabled := []string{}
	for _, name := range []string{"Bash", "PowerShell", "Read", "Write", "Edit", "Glob", "Grep", "WebFetch", "WebSearch", "Agent"} {
		if !slices.Contains(builtins, name) {
			disabled = append(disabled, name)
		}
	}
	raw, _ := json.Marshal(settings)
	out := make([]string, 0, len(base)+2)
	for _, arg := range base {
		if arg != "--safe-mode" {
			out = append(out, arg)
		}
	}
	for i := 0; i < len(out)-1; i++ {
		switch out[i] {
		case "--settings":
			out[i+1] = string(raw)
		case "--mcp-config":
			out[i+1] = config
		case "--tools":
			out[i+1] = strings.Join(builtins, ",")
		case "--disallowedTools":
			out[i+1] = strings.Join(disabled, ",")
		case "--system-prompt":
			out[i+1] = nativeInstructions(access)
		}
	}
	return append(out, "--allowedTools", strings.Join(allowed, ","))
}

func claudeToolPrefix(name string) string {
	name = strings.Map(func(r rune) rune {
		if r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '_' || r == '-' {
			return r
		}
		return '_'
	}, name)
	return "mcp__" + name + "__"
}

func (e *claudeEvent) isolatedTools(dir, version string, definitions []map[string]any) bool {
	return e.isolatedAccess(dir, version, definitions, nativeAccess{})
}

func (e *claudeEvent) isolatedAccess(dir, version string, definitions []map[string]any, access nativeAccess) bool {
	copy := *e
	empty := []string{}
	mcp := []json.RawMessage{}
	copy.Tools = &empty
	copy.MCP = &mcp
	if !copy.isolated(dir, version) || e.Tools == nil || e.MCP == nil {
		return false
	}
	required := map[string]bool{}
	servers := map[string]bool{}
	for _, tool := range definitions {
		required["mcp__wdc__"+tool["name"].(string)] = true
	}
	if len(definitions) != 0 {
		servers["wdc"] = true
	}
	if access.web {
		required["WebFetch"], required["WebSearch"] = true, true
	}
	if access.folder != "" {
		required["Bash"] = true
	}
	for _, grant := range access.integrations {
		kind, name, _ := strings.Cut(grant.ID, ":")
		if kind == "mcp" || kind == "connector" {
			servers[name] = true
		}
	}
	for _, name := range *e.Tools {
		if required[name] {
			delete(required, name)
		} else if !claudeAllowedTool(name, access, false) {
			return false
		}
	}
	if len(required) != 0 {
		return false
	}
	for _, raw := range *e.MCP {
		var server struct {
			Name   string `json:"name"`
			Status string `json:"status"`
		}
		if json.Unmarshal(raw, &server) != nil || !servers[server.Name] || server.Status != "connected" {
			return false
		}
		delete(servers, server.Name)
	}
	return len(servers) == 0
}

func claudeAllowedTool(name string, access nativeAccess, adapter bool) bool {
	switch name {
	case "WebFetch", "WebSearch", "web_fetch", "web_search":
		return access.web
	case "Bash":
		return access.folder != ""
	}
	if adapter && strings.HasPrefix(name, claudeToolPrefix("wdc")) {
		return true
	}
	for _, grant := range access.integrations {
		kind, id, _ := strings.Cut(grant.ID, ":")
		if (kind == "mcp" || kind == "connector") && strings.HasPrefix(name, claudeToolPrefix(id)) {
			return true
		}
	}
	return false
}
