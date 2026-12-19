package mcpbridge

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/millken/deepai-mcp-stdio/internal/config"
	"github.com/millken/deepai/pkg/subagent"
)

func TestCLIExecutor_ResolveProviderPriority(t *testing.T) {
	look := func(bin string) (string, error) {
		if bin == "claude" || bin == "codex" || bin == "opencode" {
			return "/usr/local/bin/" + bin, nil
		}
		return "", os.ErrNotExist
	}
	ex := newCLIExecutor(config.WorkflowConfig{
		DefaultProvider: "opencode",
		ProviderOrder:   []string{"codex", "claude", "opencode"},
		MaxDepth:        2,
	}, look, "wf-1")

	drv, err := ex.resolveProvider("claude", "cursor")
	if err != nil || drv.provider != "claude" {
		t.Fatalf("explicit provider = %q, err=%v; want claude", drv.provider, err)
	}
	drv, err = ex.resolveProvider("auto", "Codex CLI")
	if err != nil || drv.provider != "codex" {
		t.Fatalf("client fallback = %q, err=%v; want codex", drv.provider, err)
	}
	drv, err = ex.resolveProvider("", "unknown-host")
	if err != nil || drv.provider != "opencode" {
		t.Fatalf("config default = %q, err=%v; want opencode", drv.provider, err)
	}
	if _, err := ex.resolveProvider("cursor", ""); err == nil {
		t.Fatal("expected error for missing explicit provider binary")
	}
}

func TestCLIExecutor_PermissionMapping(t *testing.T) {
	if got := resolvePermission(subagent.SubagentConfig{Tools: []string{"read_file", "grep"}}); got != workflowPermissionRead {
		t.Fatalf("readonly tools = %q, want %q", got, workflowPermissionRead)
	}
	if got := resolvePermission(subagent.SubagentConfig{ConfineWrites: true, Tools: []string{"read_file", "edit_file"}}); got != workflowPermissionEdit {
		t.Fatalf("edit tools = %q, want %q", got, workflowPermissionEdit)
	}
	if got := resolvePermission(subagent.SubagentConfig{AgentType: "full"}); got != workflowPermissionFull {
		t.Fatalf("full role = %q, want %q", got, workflowPermissionFull)
	}
}

func TestCLIExecutor_RecursionLimitAndResumeAndEnv(t *testing.T) {
	t.Setenv(envWorkflowDepth, "2")
	exLimit := newCLIExecutor(config.WorkflowConfig{MaxDepth: 2}, func(string) (string, error) {
		return "/bin/sh", nil
	}, "wf-limit")
	_, err := exLimit.Execute(context.Background(), &subagent.Task{
		ID:     "t1",
		Prompt: "hi",
		Config: subagent.SubagentConfig{AgentType: "claude"},
	}, nil)
	if err == nil || !strings.Contains(err.Error(), "recursion limit") {
		t.Fatalf("expected recursion limit error, got %v", err)
	}

	t.Setenv(envWorkflowDepth, "0")
	tmp := t.TempDir()
	fakeBin := filepath.Join(tmp, "claude")
	argsLog := filepath.Join(tmp, "args.log")
	script := "#!/bin/sh\n" +
		"echo \"DEPTH=$MCP_WORKFLOW_DEPTH RUN=$MCP_WORKFLOW_RUN_ID ARGS=$*\" >> " + argsLog + "\n" +
		"printf '{\"result\":\"ok\",\"session_id\":\"sess-42\",\"is_error\":false}\\n'\n"
	if err := os.WriteFile(fakeBin, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", tmp+string(os.PathListSeparator)+os.Getenv("PATH"))

	ex := newCLIExecutor(config.WorkflowConfig{MaxDepth: 2}, nil, "wf-resume")
	task := &subagent.Task{
		ID:          "t1",
		Description: "reviewer",
		Prompt:      "first turn",
		Config:      subagent.SubagentConfig{AgentType: "claude", Tools: []string{"read_file"}},
	}
	res1, err := ex.Execute(context.Background(), task, nil)
	if err != nil || res1.Result != "ok" {
		t.Fatalf("turn 1 = %+v, err=%v", res1, err)
	}
	task.ID = "t2"
	task.Prompt = "second turn"
	if _, err := ex.Execute(context.Background(), task, nil); err != nil {
		t.Fatalf("turn 2 failed: %v", err)
	}
	logBytes, err := os.ReadFile(argsLog)
	if err != nil {
		t.Fatal(err)
	}
	logStr := string(logBytes)
	if !strings.Contains(logStr, "DEPTH=1 RUN=wf-resume") {
		t.Fatalf("missing depth/run env in %q", logStr)
	}
	if !strings.Contains(logStr, "--resume sess-42") {
		t.Fatalf("missing --resume sess-42 on turn 2: %q", logStr)
	}
}

func TestRunCLICommand_CancelTermThenKill(t *testing.T) {
	tmp := t.TempDir()
	bin := filepath.Join(tmp, "slow")
	script := "#!/bin/sh\ntrap '' TERM\nsleep 30\n"
	if err := os.WriteFile(bin, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 150*time.Millisecond)
	defer cancel()
	start := time.Now()
	_, _, err := runCLICommand(ctx, bin, nil, tmp, 1, "wf-kill")
	elapsed := time.Since(start)
	if err == nil {
		t.Fatal("expected deadline error")
	}
	if elapsed < workflowKillGrace {
		t.Fatalf("expected >= %v grace before SIGKILL, got %v", workflowKillGrace, elapsed)
	}
}

func TestWorkflowMCPTools_Lifecycle(t *testing.T) {
	tmp := t.TempDir()
	sess := NewLocalSession(LocalConfig{DefaultDir: tmp})
	defer sess.Close()

	var names []string
	for _, tl := range sess.CatalogTools() {
		names = append(names, tl.Name)
	}
	for _, want := range []string{"workflow_new", "workflow_validate", "workflow_run", "workflow_list", "workflow_clean"} {
		if !slices.Contains(names, want) {
			t.Fatalf("missing tool %q in catalog %v", want, names)
		}
	}

	resNew, err := sess.Execute(context.Background(), "workflow_new", map[string]any{"name": "demo"}, false, 128000)
	if err != nil {
		t.Fatalf("workflow_new failed: %v", err)
	}
	var newOut map[string]any
	if err := json.Unmarshal([]byte(resNew.Content), &newOut); err != nil {
		t.Fatal(err)
	}
	target, _ := newOut["target_path"].(string)
	if err := os.WriteFile(target, []byte("workflow(async () => { log('hello'); });\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	resVal, err := sess.Execute(context.Background(), "workflow_validate", map[string]any{"path": "demo"}, false, 128000)
	if err != nil {
		t.Fatalf("workflow_validate failed: %v", err)
	}
	if !strings.Contains(resVal.Content, `"valid":true`) {
		t.Fatalf("expected valid=true, got %s", resVal.Content)
	}

	resRun, err := sess.Execute(context.Background(), "workflow_run", map[string]any{"path": "demo", "wait_seconds": 10}, false, 128000)
	if err != nil {
		t.Fatalf("workflow_run failed: %v", err)
	}
	if !strings.Contains(resRun.Content, `"status":"ok"`) {
		t.Fatalf("expected ok run, got %s", resRun.Content)
	}

	resList, err := sess.Execute(context.Background(), "workflow_list", map[string]any{}, false, 128000)
	if err != nil || !strings.Contains(resList.Content, "demo") {
		t.Fatalf("workflow_list = %s, err=%v", resList.Content, err)
	}

	resClean, err := sess.Execute(context.Background(), "workflow_clean", map[string]any{"all": true}, false, 128000)
	if err != nil || resClean.Content == "" {
		t.Fatalf("workflow_clean = %s, err=%v", resClean.Content, err)
	}
}
