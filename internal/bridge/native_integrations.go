package bridge

import (
	"context"
	"encoding/json"
	"errors"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

type nativeIntegration struct {
	IntegrationGrant
	Name string `json:"name"`
	Kind string `json:"kind"`
}

type nativeIntegrationConfig struct {
	entry  nativeIntegration
	config map[string]any
}

func makeNativeIntegration(program AIProgram, account, kind, id, name string, config map[string]any) nativeIntegrationConfig {
	raw, _ := json.Marshal(config)
	return nativeIntegrationConfig{
		entry: nativeIntegration{
			IntegrationGrant: IntegrationGrant{ID: kind + ":" + id, Local: config["command"] != nil || kind == "plugin", Hash: digest(program.hash() + "\x00" + account + "\x00" + kind + "\x00" + id + "\x00" + string(raw))},
			Name:             name, Kind: kind,
		},
		config: config,
	}
}

func selectedIntegrations(grants []IntegrationGrant, available []nativeIntegrationConfig) (map[string]nativeIntegrationConfig, error) {
	result := map[string]nativeIntegrationConfig{}
	for _, grant := range grants {
		for _, item := range available {
			if item.entry.IntegrationGrant == grant {
				result[grant.ID] = item
				break
			}
		}
		if _, ok := result[grant.ID]; !ok {
			return nil, fail(409, "native_integration_changed", "An approved integration is unavailable or changed. Review the connection’s permissions in WDC.")
		}
	}
	return result, nil
}

func codexIntegrations(ctx context.Context, rpc *nativeRPC, program AIProgram, account string, effective map[string]json.RawMessage, apps bool) ([]nativeIntegrationConfig, error) {
	var result []nativeIntegrationConfig
	for _, key := range []string{"mcp_servers", "plugins"} {
		kind := "mcp"
		if key == "plugins" {
			kind = "plugin"
		}
		var configs map[string]map[string]any
		if json.Unmarshal(effective[key], &configs) != nil {
			return nil, errors.New("native integration configuration unavailable")
		}
		for id, config := range configs {
			if config != nil && config["enabled"] != false {
				result = append(result, makeNativeIntegration(program, account, kind, id, id, config))
			}
		}
	}
	if apps {
		var installed struct {
			Apps []struct {
				ID      string `json:"id"`
				Name    string `json:"runtimeName"`
				Enabled bool   `json:"enabled"`
			} `json:"apps"`
		}
		if err := rpc.call(ctx, "app/installed", map[string]any{"forceRefresh": true}, &installed); err != nil {
			return nil, err
		}
		for _, item := range installed.Apps {
			if item.ID == "" || !item.Enabled {
				continue
			}
			name := item.Name
			if name == "" {
				name = item.ID
			}
			result = append(result, makeNativeIntegration(program, account, "connector", item.ID, name, nil))
		}
	}
	return result, nil
}

func claudeIntegrations(ctx context.Context, program AIProgram, auth claudeAuth, executable, workdir string, cloud bool) ([]nativeIntegrationConfig, error) {
	// Claude stores user-scoped servers in .claude.json. With a custom config
	// directory the file sits inside that directory instead of the home folder.
	dir := auth.ConfigDirectory
	if program.ProfileDir == "" && os.Getenv("CLAUDE_CONFIG_DIR") == "" {
		home, err := os.UserHomeDir()
		if err != nil {
			return nil, err
		}
		dir = home
	}
	raw, err := ReadLocalFile(filepath.Join(dir, ".claude.json"), 16<<20)
	var config struct {
		Servers map[string]map[string]any `json:"mcpServers"`
	}
	if !errors.Is(err, os.ErrNotExist) {
		if err != nil {
			return nil, err
		}
		if err := json.Unmarshal(raw, &config); err != nil {
			return nil, err
		}
	}
	result := make([]nativeIntegrationConfig, 0, len(config.Servers))
	account := auth.OrgID + ":" + strings.ToLower(auth.Email)
	for id, server := range config.Servers {
		if actionID.MatchString(id) && id != "wdc" && !strings.Contains(id, "__") && server != nil {
			result = append(result, makeNativeIntegration(program, account, "mcp", id, id, server))
		}
	}
	if cloud {
		// Strict empty configuration prevents this metadata probe from starting
		// anyone's local MCP executables. Cloud entries are provider-discovered.
		out, err := nativeOutputWithin(ctx, 8*time.Second, executable, workdir, "--restricted", "--strict-mcp-config", "--mcp-config", `{"mcpServers":{}}`, "--setting-sources", "", "--settings", `{"disableAllHooks":true,"disableClaudeAiConnectors":false}`, "mcp", "list")
		if err == nil {
			result = append(result, claudeConnectorEntries(program, account, out)...)
		}
	}
	return result, nil
}

func claudeConnectorEntries(program AIProgram, account, inventory string) []nativeIntegrationConfig {
	var entries []nativeIntegrationConfig
	for line := range strings.SplitSeq(inventory, "\n") {
		name, details, ok := strings.Cut(strings.TrimSpace(line), ": ")
		if !ok || !strings.HasPrefix(name, "claude.ai ") || len(name) > 240 || strings.ContainsAny(name, "\r\t\x00") {
			continue
		}
		endpoint, _, _ := strings.Cut(details, " ")
		u, err := url.Parse(endpoint)
		if err != nil || u.Scheme != "https" || u.Hostname() == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" || strings.ContainsAny(endpoint, "*$") {
			continue
		}
		entries = append(entries, makeNativeIntegration(program, account, "connector", name, strings.TrimPrefix(name, "claude.ai "), map[string]any{"url": endpoint}))
	}
	return entries
}

func (a *App) discoverNativeIntegrations(ctx context.Context, program AIProgram) ([]nativeIntegration, error) {
	ctx, cancel := context.WithTimeout(withProgram(ctx, program), 12*time.Second)
	defer cancel()
	dir, err := os.MkdirTemp(a.dir, "native-catalog-")
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(dir)
	path, err := program.path()
	if err != nil {
		return nil, err
	}
	var entries []nativeIntegrationConfig
	switch program.Type {
	case "codex":
		config := codexConfig(dir, false)
		config["features"].(map[string]any)["apps"] = true
		// Run a metadata-only process. No thread, prompt, or MCP connection is created.
		delete(config, "apps")
		rpc, err := startNativeRPC(ctx, path, dir, config, nil)
		if err != nil {
			return nil, err
		}
		defer rpc.close()
		if _, err := initializeCodex(ctx, rpc); err != nil {
			return nil, err
		}
		account, err := codexAccount(ctx, rpc)
		if err != nil {
			return nil, err
		}
		effective, err := readCodexControls(ctx, rpc, config)
		if err != nil {
			return nil, err
		}
		entries, err = codexIntegrations(ctx, rpc, program, account, effective, true)
		if err != nil {
			// Older app servers still have a readable MCP and plugin catalog.
			entries, err = codexIntegrations(ctx, rpc, program, account, effective, false)
			if err != nil {
				return nil, err
			}
		}
	case "claude":
		account, err := claudeAccount(path, dir, program)
		if err != nil {
			return nil, err
		}
		if err := claudePolicy(account); err != nil {
			return nil, err
		}
		entries, err = claudeIntegrations(ctx, program, account, path, dir, true)
		if err != nil {
			return nil, err
		}
	}
	items := make([]nativeIntegration, 0, len(entries))
	for _, entry := range entries {
		items = append(items, entry.entry)
	}
	sort.Slice(items, func(i, j int) bool { return items[i].ID < items[j].ID })
	return items, nil
}
