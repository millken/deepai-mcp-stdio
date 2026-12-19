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
	}, look, "wf-1", 0)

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
	t.Setenv(envWorkflowDepth, "0")
	exLimit := newCLIExecutor(config.WorkflowConfig{MaxDepth: 2}, func(string) (string, error) {
		return "/bin/sh", nil
	}, "wf-limit", 2)
	_, err := exLimit.Execute(context.Background(), &subagent.Task{
		ID:     "t1",
		Prompt: "hi",
		Config: subagent.SubagentConfig{AgentType: "claude"},
	}, nil)
	if err == nil || !strings.Contains(err.Error(), "recursion limit") {
		t.Fatalf("expected recursion limit error, got %v", err)
	}

	ctx := withWorkflowContext(context.Background(), "2", "wf-parent")
	if got := workflowDepthFromContext(ctx); got != 2 {
		t.Fatalf("workflowDepthFromContext = %d, want 2", got)
	}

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

	ex := newCLIExecutor(config.WorkflowConfig{MaxDepth: 2}, nil, "wf-resume", 0)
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

func TestCLIExecutor_ResumeUnsupportedProvider(t *testing.T) {
	ex := newCLIExecutor(config.WorkflowConfig{MaxDepth: 2}, func(bin string) (string, error) {
		if bin == "codex" {
			return "/usr/local/bin/codex", nil
		}
		return "", os.ErrNotExist
	}, "wf-noresume", 0)
	ex.sessions["reviewer"] = cliSession{provider: "codex", sessionID: "sess-1"}
	_, err := ex.Execute(context.Background(), &subagent.Task{
		ID:          "t2",
		Description: "reviewer",
		Prompt:      "second turn",
		Config:      subagent.SubagentConfig{AgentType: "codex"},
	}, nil)
	if err == nil || !strings.Contains(err.Error(), "does not support multi-turn session resume") {
		t.Fatalf("expected resume unsupported error, got %v", err)
	}

	tmp := t.TempDir()
	fakeCursor := filepath.Join(tmp, "cursor-agent")
	if err := os.WriteFile(fakeCursor, []byte("#!/bin/sh\necho plain-output\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", tmp+string(os.PathListSeparator)+os.Getenv("PATH"))
	cursorEx := newCLIExecutor(config.WorkflowConfig{MaxDepth: 2}, nil, "wf-cursor-noresume", 0)
	if _, err := cursorEx.Execute(context.Background(), &subagent.Task{
		ID:          "c1",
		Description: "cursor-reviewer",
		Prompt:      "first turn",
		Config:      subagent.SubagentConfig{AgentType: "cursor"},
	}, nil); err != nil {
		t.Fatalf("cursor turn 1 failed: %v", err)
	}
	_, err = cursorEx.Execute(context.Background(), &subagent.Task{
		ID:          "c2",
		Description: "cursor-reviewer",
		Prompt:      "second turn",
		Config:      subagent.SubagentConfig{AgentType: "cursor"},
	}, nil)
	if err == nil || !strings.Contains(err.Error(), "does not support multi-turn session resume") {
		t.Fatalf("expected cursor resume unsupported error on turn 2, got %v", err)
	}
}

func TestWorkflowClean_RefusesActiveRunAndRemovesLogs(t *testing.T) {
	tmp := t.TempDir()
	runsDir := filepath.Join(tmp, "runs")
	if err := os.MkdirAll(runsDir, 0o755); err != nil {
		t.Fatal(err)
	}
	wfLog := filepath.Join(runsDir, "wf_123.log")
	otherLog := filepath.Join(runsDir, "keep.log")
	if err := os.WriteFile(wfLog, []byte("log"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(otherLog, []byte("keep"), 0o644); err != nil {
		t.Fatal(err)
	}

	sess := NewLocalSession(LocalConfig{DefaultDir: tmp})
	defer sess.Close()
	sess.workflows.mu.Lock()
	sess.workflows.runs["wf_active"] = &workflowRunEntry{RunID: "wf_active", Status: "running"}
	sess.workflows.mu.Unlock()

	if _, err := sess.Execute(context.Background(), "workflow_clean", map[string]any{"all": true}, false, 128000); err == nil {
		t.Fatal("expected error when cleaning all=true with active run")
	}

	removed := cleanDaemonWorkflowLogs(runsDir, true, 0)
	if len(removed) != 1 || removed[0] != wfLog {
		t.Fatalf("removed = %v, want [%s]", removed, wfLog)
	}
	if _, err := os.Stat(otherLog); err != nil {
		t.Fatalf("expected non-wf log to remain: %v", err)
	}
}

func TestParseNDJSON_OpencodePartText(t *testing.T) {
	raw := strings.Join([]string{
		`{"type":"step_start","sessionID":"ses_abc123","part":{"type":"step-start"}}`,
		`{"type":"tool_use","sessionID":"ses_abc123","part":{"type":"tool","tool":"glob"}}`,
		`{"type":"text","sessionID":"ses_abc123","part":{"type":"text","text":"{\"module\":\"nexus-nsd\",\"findings\":[]}"}}`,
	}, "\n")
	text, sid, err := parseNDJSON(raw)
	if err != nil {
		t.Fatalf("parseNDJSON failed: %v", err)
	}
	if sid != "ses_abc123" {
		t.Fatalf("sid = %q, want ses_abc123", sid)
	}
	if text != `{"module":"nexus-nsd","findings":[]}` {
		t.Fatalf("text = %q, want JSON payload", text)
	}
}

func TestCLIExecutor_DeepAIDriver(t *testing.T) {
	drv, ok := builtinCLIDrivers()["deepai"]
	if !ok {
		t.Fatal("missing deepai driver")
	}
	if !drv.supportsResume {
		t.Fatal("deepai driver should support resume")
	}
	args := drv.build(cliRequest{
		prompt:     "review",
		permission: workflowPermissionRead,
		sessionID:  "sess-9",
		model:      "gpt-5",
	})
	joined := strings.Join(args, " ")
	for _, want := range []string{"exec -q review --output-format json", "--read-only", "-r sess-9", "-m gpt-5"} {
		if !strings.Contains(joined, want) {
			t.Fatalf("args %q missing %q", joined, want)
		}
	}
	if got := normalizeProvider("deep-ai"); got != "deepai" {
		t.Fatalf("normalizeProvider(deep-ai) = %q, want deepai", got)
	}
}
