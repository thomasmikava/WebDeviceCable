package bridge

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

type nativeIntegration struct {
	IntegrationGrant
	Name  string `json:"name"`
	Kind  string `json:"kind"`
	Scope string `json:"scope,omitempty"`
	// Account-level local programs use a different approval when Claude starts in a project.
	ProjectLaunchHash string `json:"projectLaunchHash,omitempty"`
}

type nativeIntegrationConfig struct {
	entry  nativeIntegration
	config map[string]any
}

func makeNativeIntegration(program AIProgram, account, kind, id, name string, config map[string]any) nativeIntegrationConfig {
	raw, _ := json.Marshal(config)
	return nativeIntegrationConfig{
		entry: nativeIntegration{
			IntegrationGrant: IntegrationGrant{ID: kind + ":" + id, Local: config["command"] != nil || config["headersHelper"] != nil || kind == "plugin", Hash: digest(program.hash() + "\x00" + account + "\x00" + kind + "\x00" + id + "\x00" + string(raw))},
			Name:             name, Kind: kind,
		},
		config: config,
	}
}

func selectedIntegrations(grants []IntegrationGrant, available []nativeIntegrationConfig) (map[string]nativeIntegrationConfig, error) {
	result := map[string]nativeIntegrationConfig{}
	for _, grant := range grants {
		for _, item := range available {
			entry := item.entry.IntegrationGrant
			if item.entry.ProjectLaunchHash != "" {
				entry.Hash = item.entry.ProjectLaunchHash
			}
			if entry.sameSelection(grant) {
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

type claudeMCPConfig struct {
	Servers map[string]map[string]any `json:"mcpServers"`
}

func (a *App) claudeIntegrations(ctx context.Context, program AIProgram, auth claudeAuth, executable, workdir string, project FolderGrant, cloud bool) ([]nativeIntegrationConfig, error) {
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
		claudeMCPConfig
		Projects map[string]claudeMCPConfig `json:"projects"`
	}
	if !errors.Is(err, os.ErrNotExist) {
		if err != nil {
			return nil, err
		}
		if err := json.Unmarshal(raw, &config); err != nil {
			return nil, err
		}
	}
	account := auth.OrgID + ":" + strings.ToLower(auth.Email)
	var result []nativeIntegrationConfig
	seen := map[string]bool{}
	appendScope := func(servers map[string]map[string]any, scope string) {
		for id, server := range servers {
			if seen[id] || !actionID.MatchString(id) || id == "wdc" || strings.Contains(id, "__") || server == nil {
				continue
			}
			seen[id] = true
			item := makeNativeIntegration(program, account, "mcp", id, id, server)
			item.entry.Scope = scope
			if scope != "user" {
				item.entry.ProjectFolder = project.ID
				item.entry.Hash = digest(strings.Join([]string{item.entry.Hash, scope, project.ID, project.Path, project.Identity}, "\x00"))
			} else if item.entry.Local && project.ID != "" {
				item.entry.ProjectLaunchHash = digest(strings.Join([]string{item.entry.Hash, "project-launch", project.ID, project.Path, project.Identity}, "\x00"))
			}
			result = append(result, item)
		}
	}
	if project.ID != "" {
		projectConfig, err := a.readClaudeProjectMCP(program, project)
		if err != nil {
			return nil, err
		}
		local, exact := config.Projects[project.Path]
		if !exact {
			// Claude may store the spelling used to reach the directory, such
			// as /var instead of /private/var on macOS.
			for key, candidate := range config.Projects {
				if !filepath.IsAbs(key) {
					continue
				}
				if canonical, err := filepath.EvalSymlinks(key); err == nil && canonical == project.Path {
					if exact {
						return nil, errors.New("multiple Claude project entries match the coding folder")
					}
					local, exact = candidate, true
				}
			}
		}
		// Claude uses local, then project, then user precedence for duplicate names.
		appendScope(local.Servers, "local")
		appendScope(projectConfig.Servers, "project")
	}
	appendScope(config.Servers, "user")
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

func (a *App) readClaudeProjectMCP(program AIProgram, project FolderGrant) (claudeMCPConfig, error) {
	var config claudeMCPConfig
	root, err := a.openNativeCodingFolder(program, project)
	if err != nil {
		return config, err
	}
	defer root.Close()
	file, err := openWorkspaceFile(root, ".mcp.json")
	if errors.Is(err, os.ErrNotExist) {
		return config, nil
	}
	if err != nil {
		return config, err
	}
	defer file.Close()
	const limit = 1 << 20
	info, err := file.Stat()
	if err != nil || !info.Mode().IsRegular() || info.Size() > limit {
		return config, errors.New("invalid project MCP config file")
	}
	raw, err := io.ReadAll(io.LimitReader(file, limit+1))
	if err != nil || len(raw) > limit {
		return config, errors.New("project MCP config could not be read")
	}
	err = json.Unmarshal(raw, &config)
	return config, err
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

func (a *App) discoverNativeIntegrations(ctx context.Context, program AIProgram, project FolderGrant) ([]nativeIntegration, error) {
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
		if err := os.WriteFile(filepath.Join(dir, "instructions.txt"), []byte("Use supplied inputs only.\n"), 0600); err != nil {
			return nil, err
		}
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
		entries, err = a.claudeIntegrations(ctx, program, account, path, dir, project, true)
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
