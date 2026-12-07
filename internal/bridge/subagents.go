package bridge

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
)

const subagentTool = "wdc_spawn_agent"
const subagentLimit = 4
const subagentTaskLimit = 8192

func (a *App) conversationTools(c *commandConversation, jobID string) []map[string]any {
	tools := a.nativeToolDefinitions(jobID)
	if c.subagent {
		return tools
	}
	a.mu.Lock()
	job := findJob(&a.state, jobID)
	delegation := job != nil && job.Plan != nil && job.Plan.NativePermissions.AllowSubagents
	a.mu.Unlock()
	if !delegation {
		return tools
	}
	return append(tools, map[string]any{
		"name":        subagentTool,
		"description": "Delegate a text task to a separate agent on the same connection. Supply the task and any context it needs. Returns the result when the agent finishes.",
		"inputSchema": map[string]any{
			"type": "object",
			"properties": map[string]any{
				"task": map[string]any{"type": "string", "description": "A self-contained task for the subagent"},
			},
			"required": []string{"task"}, "additionalProperties": false,
		},
	})
}

func (r *commandRun) beginSubagent() bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.childrenClosed || r.ctx.Err() != nil || r.childCalls >= subagentLimit {
		return false
	}
	r.childCalls++
	r.children.Add(1)
	return true
}

func (r *commandRun) cancelAndWaitForSubagents() {
	r.mu.Lock()
	r.childrenClosed = true
	r.mu.Unlock()
	r.cancel()
	r.children.Wait()
}

func (a *App) invokeConversationTool(ctx context.Context, c *commandConversation, active *commandRun, name string, args json.RawMessage) (json.RawMessage, error) {
	if name != subagentTool {
		return a.invokeNativeTool(ctx, active.jobID, name, args)
	}
	if c.subagent {
		return nil, fail(403, "permission_denied", "Only the parent request can start subagents.")
	}

	var data map[string]json.RawMessage
	var task string
	if len(args) > 32<<10 || json.Unmarshal(args, &data) != nil || len(data) != 1 ||
		json.Unmarshal(data["task"], &task) != nil {
		return nil, fail(400, "invalid_tool_arguments", "Provide a task for the subagent.")
	}
	task = strings.TrimSpace(task)
	if task == "" || len(task) > subagentTaskLimit {
		return nil, fail(400, "invalid_tool_arguments", "The subagent task must be between 1 and 8192 bytes.")
	}
	target, provider, err := a.subagentTarget(active.jobID)
	if err != nil {
		return nil, err
	}
	if !active.beginSubagent() {
		return nil, fail(409, "subagent_unavailable", "The parent request ended or reached its four-subagent limit.")
	}
	defer active.children.Done()
	childCtx, cancel := context.WithCancel(active.ctx)
	stop := context.AfterFunc(ctx, cancel)
	defer stop()
	defer cancel()
	if err := childCtx.Err(); err != nil {
		return nil, err
	}

	id := secret()
	dir := filepath.Join(a.dir, "runs", "subagent-"+id)
	if err := os.Mkdir(dir, 0700); err != nil {
		return nil, err
	}
	// Child runs use the original job for every permission and account check.
	// Their native session, output, workspace and process lifetime are separate.
	run := &commandRun{jobID: active.jobID, ctx: childCtx, cancel: cancel, stopped: make(chan struct{}), limit: 64 << 10}
	child := &commandConversation{cancel: cancel, stopped: make(chan struct{}), active: run, subagent: true}
	turn := conversationTurn{JobID: active.jobID, Prompt: task, Run: run}
	if provider == "claude" {
		a.claudeLoop(childCtx, child, dir, turn, target, false)
	} else {
		a.codexLoop(childCtx, child, dir, turn, target, false, "text")
	}
	if err := active.ctx.Err(); err != nil {
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	output, truncated, done, err, _, _ := run.snapshot()
	if !done || err != nil && !truncated {
		return nil, fail(503, "subagent_failed", "The subagent did not complete its task.")
	}
	return json.Marshal(map[string]any{"agentId": id, "output": output, "truncated": truncated})
}

func (a *App) subagentTarget(jobID string) (ExecutionTarget, string, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	job := findJob(&a.state, jobID)
	if job == nil || job.Status != "running" || job.Plan == nil {
		return ExecutionTarget{}, "", context.Canceled
	}
	pair := a.state.Pairings[job.PairingID]
	if pair == nil || pair.Revoked || pair.Paused || !a.state.Enabled {
		return ExecutionTarget{}, "", context.Canceled
	}
	if l, ok := a.leases[job.LeaseID]; !ok || l.PairingID != pair.ID || !a.now().Before(l.ExpiresAt) {
		return ExecutionTarget{}, "", fail(410, "tab_disconnected", "The requesting tab disconnected.")
	}
	program, ok := a.program(jobProvider(job))
	if !ok || (program.Type != "codex" && program.Type != "claude") || jobKind(job) != "text" ||
		!job.Plan.NativePermissions.AllowSubagents || !pair.NativePermissions.AllowSubagents {
		return ExecutionTarget{}, "", fail(403, "permission_denied", "Subagents are off for this request.")
	}
	return job.Plan.ExecutionTarget, program.Type, nil
}
