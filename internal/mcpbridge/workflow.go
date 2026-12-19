package mcpbridge

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/millken/deepai-mcp-stdio/internal/config"
	"github.com/millken/deepai/pkg/models"
	"github.com/millken/deepai/pkg/subagent"
	"github.com/millken/deepai/pkg/workflow"
)

type workflowDepthKey struct{}
type workflowRunIDKey struct{}

func withWorkflowContext(ctx context.Context, rawDepth, rawRunID string) context.Context {
	if raw := strings.TrimSpace(rawDepth); raw != "" {
		if n, err := strconv.Atoi(raw); err == nil && n >= 0 {
			ctx = context.WithValue(ctx, workflowDepthKey{}, n)
		}
	}
	if rid := strings.TrimSpace(rawRunID); rid != "" {
		ctx = context.WithValue(ctx, workflowRunIDKey{}, rid)
	}
	return ctx
}

func workflowDepthFromContext(ctx context.Context) int {
	if n, ok := ctx.Value(workflowDepthKey{}).(int); ok && n >= 0 {
		return n
	}
	if raw := strings.TrimSpace(os.Getenv(envWorkflowDepth)); raw != "" {
		if n, err := strconv.Atoi(raw); err == nil && n >= 0 {
			return n
		}
	}
	return 0
}

const (
	maxCompletedWorkflowRuns = 64
	defaultWorkflowMaxDepth  = 2
	defaultWorkflowWait      = 15 * time.Second
	maxWorkflowWait          = 120 * time.Second
	workflowKillGrace        = 3 * time.Second
	envWorkflowDepth         = "MCP_WORKFLOW_DEPTH"
	envWorkflowRunID         = "MCP_WORKFLOW_RUN_ID"
	workflowPermissionRead   = "readonly"
	workflowPermissionEdit   = "edit"
	workflowPermissionFull   = "full"
)

var defaultProviderOrder = []string{"deepai", "claude", "codex", "opencode", "agy", "cursor"}

var readOnlyToolSet = map[string]struct{}{
	"read_file": {},
	"grep":      {},
	"glob":      {},
	"code_map":  {},
}

type cliDriver struct {
	provider       string
	binary         string
	supportsResume bool
	build          func(req cliRequest) []string
	parse          func(stdout string) (result, sessionID string, err error)
}

type cliRequest struct {
	prompt       string
	workDir      string
	permission   string
	sessionID    string
	schemaFile   string
	contextFiles []string
	model        string
}

type cliSession struct {
	provider  string
	sessionID string
}

type cliExecutor struct {
	cfg       config.WorkflowConfig
	lookPath  func(string) (string, error)
	drivers   map[string]cliDriver
	available []string

	mu       sync.Mutex
	sessions map[string]cliSession
	runID    string
	depth    int
}

func newCLIExecutor(cfg config.WorkflowConfig, lookPath func(string) (string, error), runID string, baseDepth int) *cliExecutor {
	if lookPath == nil {
		lookPath = exec.LookPath
	}
	if cfg.MaxDepth <= 0 {
		cfg.MaxDepth = defaultWorkflowMaxDepth
	}
	e := &cliExecutor{
		cfg:      cfg,
		lookPath: lookPath,
		drivers:  builtinCLIDrivers(),
		sessions: make(map[string]cliSession),
		runID:    runID,
		depth:    baseDepth,
	}
	for _, name := range e.probeOrder() {
		drv := e.drivers[name]
		if _, err := lookPath(drv.binary); err == nil {
			e.available = append(e.available, name)
		}
	}
	return e
}

func (e *cliExecutor) probeOrder() []string {
	if len(e.cfg.ProviderOrder) == 0 {
		return defaultProviderOrder
	}
	seen := make(map[string]struct{}, len(e.cfg.ProviderOrder)+len(defaultProviderOrder))
	out := make([]string, 0, len(e.cfg.ProviderOrder)+len(defaultProviderOrder))
	for _, p := range append(slices.Clone(e.cfg.ProviderOrder), defaultProviderOrder...) {
		p = normalizeProvider(p)
		if p == "" {
			continue
		}
		if _, ok := e.drivers[p]; !ok {
			continue
		}
		if _, dup := seen[p]; dup {
			continue
		}
		seen[p] = struct{}{}
		out = append(out, p)
	}
	return out
}

func normalizeProvider(raw string) string {
	s := strings.ToLower(strings.TrimSpace(raw))
	switch {
	case s == "", s == "auto":
		return ""
	case s == "deepai", s == "deep-ai", strings.Contains(s, "deepai"):
		return "deepai"
	case s == "claude", s == "claude-code", s == "claude_code", strings.Contains(s, "claude"):
		return "claude"
	case s == "codex", strings.Contains(s, "codex"):
		return "codex"
	case s == "opencode", s == "open-code", strings.Contains(s, "opencode"):
		return "opencode"
	case s == "agy", s == "antigravity", strings.Contains(s, "antigravity"):
		return "agy"
	case s == "cursor", s == "cursor-agent", strings.Contains(s, "cursor"):
		return "cursor"
	default:
		return s
	}
}

func (e *cliExecutor) resolveProvider(agentType, clientName string) (cliDriver, error) {
	// Priority: explicit step provider -> normalized X-DeepAI-Client -> config default -> PATH probe.
	candidates := []string{
		normalizeProvider(agentType),
		normalizeProvider(clientName),
		normalizeProvider(e.cfg.DefaultProvider),
	}
	explicit := normalizeProvider(agentType)
	if explicit != "" {
		if drv, ok := e.drivers[explicit]; ok {
			if _, err := e.lookPath(drv.binary); err == nil {
				return drv, nil
			}
			return cliDriver{}, fmt.Errorf("workflow provider %q binary %q not found in PATH", explicit, drv.binary)
		}
	}
	for _, c := range candidates[1:] {
		if c == "" {
			continue
		}
		if drv, ok := e.drivers[c]; ok && slices.Contains(e.available, c) {
			return drv, nil
		}
	}
	if len(e.available) > 0 {
		return e.drivers[e.available[0]], nil
	}
	return cliDriver{}, errors.New("no supported headless CLI provider found in PATH (checked deepai, claude, codex, opencode, agy, cursor-agent)")
}

func resolvePermission(cfg subagent.SubagentConfig) string {
	if strings.EqualFold(strings.TrimSpace(cfg.AgentType), "full") || strings.EqualFold(strings.TrimSpace(cfg.Skill), "full") {
		return workflowPermissionFull
	}
	if len(cfg.Tools) > 0 {
		allReadOnly := true
		for _, t := range cfg.Tools {
			if _, ok := readOnlyToolSet[strings.TrimSpace(t)]; !ok {
				allReadOnly = false
				break
			}
		}
		if allReadOnly {
			return workflowPermissionRead
		}
	}
	if cfg.ConfineWrites {
		return workflowPermissionEdit
	}
	return workflowPermissionEdit
}

func (e *cliExecutor) Execute(ctx context.Context, task *subagent.Task, emit func(subagent.TaskEvent)) (subagent.ExecutionResult, error) {
	nextDepth := e.depth + 1
	if nextDepth > e.cfg.MaxDepth {
		return subagent.ExecutionResult{}, fmt.Errorf("workflow recursion limit exceeded (%s=%d > max %d)", envWorkflowDepth, nextDepth, e.cfg.MaxDepth)
	}
	drv, err := e.resolveProvider(task.Config.EffectiveAgentType(), clientNameFromContext(ctx))
	if err != nil {
		return subagent.ExecutionResult{}, err
	}

	var schemaFile string
	if len(task.Config.OutputSchemaJSON) > 0 {
		f, err := os.CreateTemp("", "deepai-wf-schema-*.json")
		if err != nil {
			return subagent.ExecutionResult{}, fmt.Errorf("create temp schema file: %w", err)
		}
		schemaFile = f.Name()
		defer os.Remove(schemaFile)
		if _, err := f.Write(task.Config.OutputSchemaJSON); err != nil {
			_ = f.Close()
			return subagent.ExecutionResult{}, err
		}
		if err := f.Close(); err != nil {
			return subagent.ExecutionResult{}, err
		}
	}

	prompt := buildCLIPrompt(task, drv.provider)
	actorKey := strings.TrimSpace(task.Description)
	var resumeID string
	var seen bool
	if actorKey != "" {
		e.mu.Lock()
		if s, ok := e.sessions[actorKey]; ok && s.provider == drv.provider {
			seen = true
			resumeID = s.sessionID
		}
		e.mu.Unlock()
	}

	if seen && !drv.supportsResume {
		return subagent.ExecutionResult{}, fmt.Errorf("workflow provider %q does not support multi-turn session resume", drv.provider)
	}
	req := cliRequest{
		prompt:       prompt,
		workDir:      task.Config.WorkDir,
		permission:   resolvePermission(task.Config),
		sessionID:    resumeID,
		schemaFile:   schemaFile,
		contextFiles: task.Config.ContextFiles,
		model:        task.Config.Model,
	}
	args := drv.build(req)

	execCtx := ctx
	var cancel context.CancelFunc
	if task.Config.Timeout > 0 {
		execCtx, cancel = context.WithTimeout(ctx, task.Config.Timeout)
		defer cancel()
	}

	if emit != nil {
		emit(subagent.TaskEvent{TaskID: task.ID, Description: drv.provider + ":" + req.permission})
	}

	stdout, stderr, runErr := runCLICommand(execCtx, drv.binary, args, req.workDir, nextDepth, e.runID)
	if runErr != nil {
		msg := strings.TrimSpace(stderr)
		if msg == "" {
			msg = strings.TrimSpace(stdout)
		}
		if msg != "" {
			return subagent.ExecutionResult{RawOutput: stdout}, fmt.Errorf("%s failed: %w: %s", drv.provider, runErr, truncateRunText(msg, 1024))
		}
		return subagent.ExecutionResult{RawOutput: stdout}, fmt.Errorf("%s failed: %w", drv.provider, runErr)
	}

	resultText, newSessionID, parseErr := drv.parse(stdout)
	if parseErr != nil {
		return subagent.ExecutionResult{RawOutput: stdout}, fmt.Errorf("%s output error: %w", drv.provider, parseErr)
	}
	if actorKey != "" {
		e.mu.Lock()
		e.sessions[actorKey] = cliSession{provider: drv.provider, sessionID: newSessionID}
		e.mu.Unlock()
	}
	return subagent.ExecutionResult{
		Result:    resultText,
		RawOutput: stdout,
		Stats: &subagent.RunStats{
			AgentType: drv.provider,
			Model:     task.Config.Model,
		},
	}, nil
}

func buildCLIPrompt(task *subagent.Task, provider string) string {
	var b strings.Builder
	if sys := strings.TrimSpace(task.Config.SystemPrompt); sys != "" {
		b.WriteString(sys)
		b.WriteString("\n\n")
	}
	if len(task.Config.ContextFiles) > 0 && provider != "opencode" {
		b.WriteString("Context files:\n")
		for _, f := range task.Config.ContextFiles {
			b.WriteString("- ")
			b.WriteString(f)
			b.WriteString("\n")
		}
		b.WriteString("\n")
	}
	b.WriteString(task.Prompt)
	if len(task.Config.OutputSchemaJSON) > 0 && provider != "claude" && provider != "codex" {
		b.WriteString("\n\nReturn ONLY a JSON object matching this schema:\n")
		b.Write(task.Config.OutputSchemaJSON)
	}
	return b.String()
}

func runCLICommand(ctx context.Context, binary string, args []string, workDir string, depth int, runID string) (stdout, stderr string, err error) {
	cmd := exec.Command(binary, args...)
	if workDir != "" {
		cmd.Dir = workDir
	}
	// Close stdin so headless CLIs cannot hang waiting for interactive confirmation.
	cmd.Stdin = nil
	cmd.Env = append(os.Environ(), fmt.Sprintf("%s=%d", envWorkflowDepth, depth))
	if runID != "" {
		cmd.Env = append(cmd.Env, envWorkflowRunID+"="+runID)
	}
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}

	var outBuf, errBuf bytes.Buffer
	cmd.Stdout = &outBuf
	cmd.Stderr = &errBuf
	if err := cmd.Start(); err != nil {
		return "", "", err
	}

	waitCh := make(chan error, 1)
	go func() {
		waitCh <- cmd.Wait()
	}()

	select {
	case err := <-waitCh:
		return outBuf.String(), errBuf.String(), err
	case <-ctx.Done():
		pgid := cmd.Process.Pid
		_ = syscall.Kill(-pgid, syscall.SIGTERM)
		select {
		case <-waitCh:
		case <-time.After(workflowKillGrace):
			_ = syscall.Kill(-pgid, syscall.SIGKILL)
			<-waitCh
		}
		return outBuf.String(), errBuf.String(), ctx.Err()
	}
}

func builtinCLIDrivers() map[string]cliDriver {
	return map[string]cliDriver{
		"deepai": {
			provider:       "deepai",
			binary:         "deepai",
			supportsResume: true,
			build: func(req cliRequest) []string {
				args := []string{"exec", "-q", req.prompt, "--output-format", "json"}
				if req.permission == workflowPermissionRead {
					args = append(args, "--read-only")
				}
				if req.sessionID != "" {
					args = append(args, "-r", req.sessionID)
				}
				if req.model != "" {
					args = append(args, "-m", req.model)
				}
				return args
			},
			parse: parseClaudeJSON,
		},
		"claude": {
			provider:       "claude",
			binary:         "claude",
			supportsResume: true,
			build: func(req cliRequest) []string {
				args := []string{"-p", req.prompt, "--output-format", "json"}
				switch req.permission {
				case workflowPermissionRead:
					args = append(args, "--allowedTools", "Read,Grep,Glob")
				case workflowPermissionEdit:
					args = append(args, "--permission-mode", "acceptEdits")
				}
				if req.schemaFile != "" {
					if raw, err := os.ReadFile(req.schemaFile); err == nil {
						args = append(args, "--json-schema", string(raw))
					}
				}
				if req.sessionID != "" {
					args = append(args, "--resume", req.sessionID)
				}
				if req.model != "" {
					args = append(args, "--model", req.model)
				}
				return args
			},
			parse: parseClaudeJSON,
		},
		"agy": {
			provider:       "agy",
			binary:         "agy",
			supportsResume: true,
			build: func(req cliRequest) []string {
				args := []string{"-p", req.prompt, "--output-format", "json"}
				if req.sessionID != "" {
					args = append(args, "--conversation", req.sessionID)
				}
				return args
			},
			parse: parseGenericJSON,
		},
		"cursor": {
			provider: "cursor",
			binary:   "cursor-agent",
			build: func(req cliRequest) []string {
				args := []string{"-p", req.prompt}
				if req.permission != workflowPermissionRead {
					args = append(args, "--approve-mcps", "--force")
				}
				return args
			},
			parse: func(stdout string) (string, string, error) {
				return strings.TrimSpace(stdout), "", nil
			},
		},
		"codex": {
			provider: "codex",
			binary:   "codex",
			build: func(req cliRequest) []string {
				args := []string{"exec", req.prompt, "--json"}
				if req.schemaFile != "" {
					args = append(args, "--output-schema", req.schemaFile)
				}
				if req.permission != workflowPermissionRead {
					args = append(args, "--full-auto")
				}
				return args
			},
			parse: parseNDJSON,
		},
		"opencode": {
			provider: "opencode",
			binary:   "opencode",
			build: func(req cliRequest) []string {
				args := []string{"run", "--format", "json"}
				switch req.permission {
				case workflowPermissionRead:
					args = append(args, "--agent", "plan")
				default:
					args = append(args, "--agent", "build")
				}
				for _, f := range req.contextFiles {
					args = append(args, "--file", f)
				}
				if req.model != "" {
					args = append(args, "--model", req.model)
				}
				args = append(args, req.prompt)
				return args
			},
			parse: parseNDJSON,
		},
	}
}

func parseClaudeJSON(stdout string) (string, string, error) {
	var env struct {
		Result    string `json:"result"`
		IsError   bool   `json:"is_error"`
		SessionID string `json:"session_id"`
		Error     string `json:"error"`
	}
	if err := json.Unmarshal([]byte(strings.TrimSpace(stdout)), &env); err != nil {
		return strings.TrimSpace(stdout), "", nil
	}
	if env.IsError {
		if env.Error != "" {
			return "", env.SessionID, errors.New(env.Error)
		}
		if env.Result != "" {
			return "", env.SessionID, errors.New(env.Result)
		}
		return "", env.SessionID, errors.New("claude returned is_error=true")
	}
	if env.Result != "" {
		return env.Result, env.SessionID, nil
	}
	return strings.TrimSpace(stdout), env.SessionID, nil
}

func parseGenericJSON(stdout string) (string, string, error) {
	var env struct {
		Result         string `json:"result"`
		SessionID      string `json:"session_id"`
		ConversationID string `json:"conversation_id"`
	}
	if err := json.Unmarshal([]byte(strings.TrimSpace(stdout)), &env); err != nil {
		return strings.TrimSpace(stdout), "", nil
	}
	sid := env.SessionID
	if sid == "" {
		sid = env.ConversationID
	}
	if env.Result != "" {
		return env.Result, sid, nil
	}
	return strings.TrimSpace(stdout), sid, nil
}

func parseNDJSON(stdout string) (string, string, error) {
	sc := bufio.NewScanner(strings.NewReader(stdout))
	sc.Buffer(make([]byte, 0, 64*1024), 4*1024*1024)
	var lastText, sessionID string
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" {
			continue
		}
		var obj map[string]any
		if err := json.Unmarshal([]byte(line), &obj); err != nil {
			continue
		}
		if sid, ok := obj["session_id"].(string); ok && sid != "" {
			sessionID = sid
		} else if sid, ok := obj["sessionID"].(string); ok && sid != "" {
			sessionID = sid
		} else if sid, ok := obj["thread_id"].(string); ok && sid != "" {
			sessionID = sid
		}
		for _, k := range []string{"result", "text", "content", "message"} {
			if s, ok := obj[k].(string); ok && strings.TrimSpace(s) != "" {
				lastText = s
			}
		}
		if item, ok := obj["item"].(map[string]any); ok {
			if s, ok := item["text"].(string); ok && strings.TrimSpace(s) != "" {
				lastText = s
			}
		}
		if part, ok := obj["part"].(map[string]any); ok {
			if s, ok := part["text"].(string); ok && strings.TrimSpace(s) != "" {
				lastText = s
			}
		}
	}
	if lastText != "" {
		return lastText, sessionID, nil
	}
	return strings.TrimSpace(stdout), sessionID, nil
}

func truncateRunText(s string, maxBytes int) string {
	if len(s) <= maxBytes {
		return s
	}
	return s[:maxBytes] + "..."
}

type workflowRunEntry struct {
	RunID       string `json:"run_id"`
	Name        string `json:"name"`
	Status      string `json:"status"`
	LogPath     string `json:"log_path"`
	SummaryPath string `json:"summary_path,omitempty"`
	Error       string `json:"error,omitempty"`
	StartedAt   string `json:"started_at"`
	done        chan struct{}
	cancel      context.CancelFunc
	outcome     workflow.RunSummary
}

type workflowManager struct {
	defaultDir string
	cfg        config.WorkflowConfig
	mu         sync.Mutex
	runs       map[string]*workflowRunEntry
	order      []string
}

func newWorkflowManager(defaultDir string, cfg config.WorkflowConfig) *workflowManager {
	if cfg.MaxDepth <= 0 {
		cfg.MaxDepth = defaultWorkflowMaxDepth
	}
	return &workflowManager{
		defaultDir: defaultDir,
		cfg:        cfg,
		runs:       make(map[string]*workflowRunEntry),
	}
}

func (m *workflowManager) Close() {
	m.mu.Lock()
	cancels := make([]context.CancelFunc, 0, len(m.runs))
	for _, r := range m.runs {
		if r.Status == "running" && r.cancel != nil {
			cancels = append(cancels, r.cancel)
		}
	}
	m.mu.Unlock()
	for _, fn := range cancels {
		fn()
	}
}

func (m *workflowManager) resolveWorkDir(raw string) string {
	if strings.TrimSpace(raw) == "" {
		return m.defaultDir
	}
	return resolveLocalPath(m.defaultDir, raw)
}

func (m *workflowManager) snapshots() []workflowRunEntry {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([]workflowRunEntry, 0, len(m.order))
	for i := len(m.order) - 1; i >= 0; i-- {
		if r, ok := m.runs[m.order[i]]; ok {
			out = append(out, workflowRunEntry{
				RunID:       r.RunID,
				Name:        r.Name,
				Status:      r.Status,
				LogPath:     r.LogPath,
				SummaryPath: r.SummaryPath,
				Error:       r.Error,
				StartedAt:   r.StartedAt,
				outcome:     r.outcome,
			})
		}
	}
	return out
}

func workflowTools(s *LocalSession) []models.Tool {
	return []models.Tool{
		workflowNewTool(s),
		workflowValidateTool(s),
		workflowRunTool(s),
		workflowListTool(s),
		workflowCleanTool(s),
	}
}

func workflowToolResult(call models.ToolCall, payload any, err error) (models.ToolResult, error) {
	if err != nil {
		return models.ToolResult{
			CallID:   call.ID,
			ToolName: call.Name,
			Status:   models.CallStatusFailed,
			Error:    err.Error(),
		}, err
	}
	raw, _ := json.Marshal(payload)
	return models.ToolResult{
		CallID:   call.ID,
		ToolName: call.Name,
		Status:   models.CallStatusCompleted,
		Content:  string(raw),
	}, nil
}

func workflowNewTool(s *LocalSession) models.Tool {
	return models.Tool{
		Name:         "workflow_new",
		Description:  "Initialize .deepai/workflows/workflow.d.ts and return the target path and authoring constraints so the host agent can write a validated .dwf.js workflow (no server-side LLM).",
		ParallelSafe: false,
		InputSchema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"name":     map[string]any{"type": "string", "description": "Workflow slug name (without .dwf.js)"},
				"work_dir": map[string]any{"type": "string", "description": "Repository path (defaults to default_dir)"},
			},
			"required": []any{"name"},
		},
		Handler: func(_ context.Context, call models.ToolCall) (models.ToolResult, error) {
			name, _ := call.Arguments["name"].(string)
			name = strings.TrimSpace(strings.TrimSuffix(name, ".dwf.js"))
			if name == "" {
				return workflowToolResult(call, nil, errors.New("name is required"))
			}
			wdRaw, _ := call.Arguments["work_dir"].(string)
			wd := s.workflows.resolveWorkDir(wdRaw)
			dtsPath, err := workflow.EnsureDTS(wd)
			if err != nil {
				return workflowToolResult(call, nil, err)
			}
			target := filepath.Join(workflow.WorkflowDir(wd), name+".dwf.js")
			return workflowToolResult(call, map[string]any{
				"dts_path":    dtsPath,
				"target_path": target,
				"next_step":   "Write the .dwf.js script following workflow.d.ts (top-level defineSchema/defineAgent/artifact.board, single workflow(async () => {...})), then call workflow_validate.",
			}, nil)
		},
	}
}

func workflowValidateTool(s *LocalSession) models.Tool {
	return models.Tool{
		Name:         "workflow_validate",
		Description:  "Statically validate a .dwf.js workflow file without executing workflow(fn).",
		ParallelSafe: true,
		InputSchema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"path":      map[string]any{"type": "string", "description": "Workflow name or path to .dwf.js"},
				"work_dir":  map[string]any{"type": "string", "description": "Repository path (defaults to default_dir)"},
				"typecheck": map[string]any{"type": "boolean", "description": "Run optional tsc --noEmit check when available"},
			},
			"required": []any{"path"},
		},
		Handler: func(_ context.Context, call models.ToolCall) (models.ToolResult, error) {
			p, _ := call.Arguments["path"].(string)
			wdRaw, _ := call.Arguments["work_dir"].(string)
			wd := s.workflows.resolveWorkDir(wdRaw)
			tc, _ := call.Arguments["typecheck"].(bool)
			wfPath, err := workflow.ResolveWorkflowPath(wd, p)
			if err != nil {
				return workflowToolResult(call, nil, err)
			}
			rep, valErr := workflow.ValidateFile(wfPath, workflow.ValidateOptions{
				WorkDir:   wd,
				Typecheck: tc,
			})
			out := map[string]any{
				"valid":   valErr == nil,
				"path":    wfPath,
				"schemas": rep.Schemas,
				"agents":  rep.Agents,
				"boards":  rep.Boards,
				"args":    rep.Header.Args,
			}
			if rep.TypecheckNote != "" {
				out["typecheck_note"] = rep.TypecheckNote
			}
			if valErr != nil {
				out["error"] = valErr.Error()
				out["errors"] = rep.Errors
			}
			return workflowToolResult(call, out, nil)
		},
	}
}

func workflowRunTool(s *LocalSession) models.Tool {
	return models.Tool{
		Name:         "workflow_run",
		Description:  "Execute a .dwf.js workflow via headless CLI providers (claude/codex/opencode/agy/cursor). Returns immediately with run_id and log_path if execution exceeds wait_seconds.",
		ParallelSafe: false,
		InputSchema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"path":         map[string]any{"type": "string", "description": "Workflow name or path to .dwf.js"},
				"work_dir":     map[string]any{"type": "string", "description": "Repository path (defaults to default_dir)"},
				"args":         map[string]any{"type": "object", "description": "Key-value workflow arguments"},
				"dry_run":      map[string]any{"type": "boolean", "description": "Pass args.dryRun=true"},
				"concurrency":  map[string]any{"type": "integer", "description": "Max concurrent CLI calls (default 4)"},
				"wait_seconds": map[string]any{"type": "integer", "description": "Seconds to wait before returning running status (default 15, max 120)"},
			},
			"required": []any{"path"},
		},
		Handler: func(ctx context.Context, call models.ToolCall) (models.ToolResult, error) {
			p, _ := call.Arguments["path"].(string)
			wdRaw, _ := call.Arguments["work_dir"].(string)
			wd := s.workflows.resolveWorkDir(wdRaw)
			wfPath, err := workflow.ResolveWorkflowPath(wd, p)
			if err != nil {
				return workflowToolResult(call, nil, err)
			}
			scriptBytes, err := os.ReadFile(wfPath)
			if err != nil {
				return workflowToolResult(call, nil, err)
			}

			rawArgs := map[string]string{}
			if m, ok := call.Arguments["args"].(map[string]any); ok {
				for k, v := range m {
					rawArgs[k] = fmt.Sprint(v)
				}
			}
			dryRun, _ := call.Arguments["dry_run"].(bool)
			concurrency := 4
			if v, ok := call.Arguments["concurrency"].(float64); ok && int(v) > 0 {
				concurrency = int(v)
			}
			waitDur := defaultWorkflowWait
			if v, ok := call.Arguments["wait_seconds"].(float64); ok && v >= 0 {
				waitDur = min(time.Duration(v)*time.Second, maxWorkflowWait)
			}

			runID := fmt.Sprintf("wf_%d", time.Now().UnixNano())
			logDir := workflow.DefaultRunsDir(wd)
			_ = os.MkdirAll(logDir, 0o755)
			logPath := filepath.Join(logDir, runID+".log")
			logFile, err := os.OpenFile(logPath, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
			if err != nil {
				return workflowToolResult(call, nil, err)
			}

			runCtx, cancel := context.WithCancel(context.WithoutCancel(ctx))
			entry := &workflowRunEntry{
				RunID:     runID,
				Name:      strings.TrimSuffix(filepath.Base(wfPath), ".dwf.js"),
				Status:    "running",
				LogPath:   logPath,
				StartedAt: time.Now().UTC().Format(time.RFC3339),
				done:      make(chan struct{}),
				cancel:    cancel,
			}
			s.workflows.mu.Lock()
			for len(s.workflows.order) >= maxCompletedWorkflowRuns {
				pruned := false
				for i, id := range s.workflows.order {
					if r, ok := s.workflows.runs[id]; ok && r.Status != "running" {
						delete(s.workflows.runs, id)
						s.workflows.order = slices.Delete(s.workflows.order, i, i+1)
						pruned = true
						break
					}
				}
				if !pruned {
					break
				}
			}
			s.workflows.runs[runID] = entry
			s.workflows.order = append(s.workflows.order, runID)
			s.workflows.mu.Unlock()

			execAdapter := newCLIExecutor(s.workflows.cfg, nil, runID, workflowDepthFromContext(ctx))
			var logMu sync.Mutex
			writeLog := func(line string) {
				logMu.Lock()
				_, _ = io.WriteString(logFile, line+"\n")
				logMu.Unlock()
			}

			runner := workflow.NewRunner(workflow.RunnerConfig{
				WorkDir:             wd,
				Executor:            execAdapter,
				MaxAgentConcurrency: concurrency,
				OnEvent: func(ev workflow.Event) {
					writeLog(fmt.Sprintf("[%s] %s %s", ev.Type, ev.Phase, ev.Message))
				},
			})

			go func() {
				defer close(entry.done)
				defer cancel()
				defer logFile.Close()
				res, runErr := runner.Run(runCtx, workflow.RunOptions{
					Name:     entry.Name,
					Filename: filepath.Base(wfPath),
					Script:   string(scriptBytes),
					RawArgs:  rawArgs,
					DryRun:   dryRun,
				})
				s.workflows.mu.Lock()
				entry.outcome = res.Summary
				if res.Summary.OutDir != "" {
					entry.SummaryPath = filepath.Join(res.Summary.OutDir, "summary.json")
				}
				if runErr != nil {
					entry.Status = "failed"
					entry.Error = runErr.Error()
					writeLog("[error] " + runErr.Error())
				} else {
					entry.Status = string(res.Summary.Outcome)
				}
				snapshot := workflowRunEntry{
					RunID:       entry.RunID,
					Name:        entry.Name,
					Status:      entry.Status,
					LogPath:     entry.LogPath,
					SummaryPath: entry.SummaryPath,
					Error:       entry.Error,
					StartedAt:   entry.StartedAt,
					outcome:     entry.outcome,
				}
				s.workflows.mu.Unlock()
				sendWorkflowNotify(s.workflows.cfg.Notify, wd, snapshot, writeLog)
			}()

			select {
			case <-entry.done:
			case <-time.After(waitDur):
			}

			s.workflows.mu.Lock()
			out := map[string]any{
				"run_id":       entry.RunID,
				"name":         entry.Name,
				"status":       entry.Status,
				"log_path":     entry.LogPath,
				"summary_path": entry.SummaryPath,
				"providers":    execAdapter.available,
			}
			if entry.Error != "" {
				out["error"] = entry.Error
			}
			s.workflows.mu.Unlock()
			return workflowToolResult(call, out, nil)
		},
	}
}

func workflowListTool(s *LocalSession) models.Tool {
	return models.Tool{
		Name:         "workflow_list",
		Description:  "List available .dwf.js workflows and recent daemon workflow runs.",
		ParallelSafe: true,
		InputSchema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"work_dir": map[string]any{"type": "string", "description": "Repository path (defaults to default_dir)"},
			},
		},
		Handler: func(_ context.Context, call models.ToolCall) (models.ToolResult, error) {
			wdRaw, _ := call.Arguments["work_dir"].(string)
			wd := s.workflows.resolveWorkDir(wdRaw)
			items, err := workflow.ListWorkflows(wd)
			if err != nil {
				return workflowToolResult(call, nil, err)
			}
			return workflowToolResult(call, map[string]any{
				"workflows": items,
				"runs":      s.workflows.snapshots(),
			}, nil)
		},
	}
}

func workflowCleanTool(s *LocalSession) models.Tool {
	return models.Tool{
		Name:         "workflow_clean",
		Description:  "Clean expired workflow run artifacts and finished managed worktrees.",
		ParallelSafe: false,
		InputSchema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"work_dir":   map[string]any{"type": "string", "description": "Repository path (defaults to default_dir)"},
				"all":        map[string]any{"type": "boolean", "description": "Remove all run directories regardless of age"},
				"older_than": map[string]any{"type": "string", "description": "Duration threshold (e.g. 168h)"},
				"force":      map[string]any{"type": "boolean", "description": "Also remove dirty/unpushed worktrees"},
			},
		},
		Handler: func(ctx context.Context, call models.ToolCall) (models.ToolResult, error) {
			wdRaw, _ := call.Arguments["work_dir"].(string)
			wd := s.workflows.resolveWorkDir(wdRaw)
			all, _ := call.Arguments["all"].(bool)
			force, _ := call.Arguments["force"].(bool)
			olderThan := 168 * time.Hour
			if raw, _ := call.Arguments["older_than"].(string); strings.TrimSpace(raw) != "" {
				d, err := time.ParseDuration(strings.TrimSpace(raw))
				if err != nil {
					return workflowToolResult(call, nil, err)
				}
				olderThan = d
			}
			if all {
				s.workflows.mu.Lock()
				hasRunning := false
				for _, r := range s.workflows.runs {
					if r.Status == "running" {
						hasRunning = true
						break
					}
				}
				s.workflows.mu.Unlock()
				if hasRunning {
					return workflowToolResult(call, nil, errors.New("cannot run workflow_clean with all=true while a workflow run is active"))
				}
			}
			res, err := workflow.Clean(ctx, wd, workflow.CleanOptions{
				All:       all,
				OlderThan: olderThan,
				Force:     force,
			})
			if err != nil {
				return workflowToolResult(call, nil, err)
			}
			removedLogs := cleanDaemonWorkflowLogs(workflow.DefaultRunsDir(wd), all, olderThan)
			return workflowToolResult(call, map[string]any{
				"removed_runs":      res.RemovedRuns,
				"removed_worktrees": res.RemovedWorktrees,
				"skipped_worktrees": res.SkippedWorktrees,
				"removed_logs":      removedLogs,
			}, nil)
		},
	}
}

func cleanDaemonWorkflowLogs(runsDir string, all bool, olderThan time.Duration) []string {
	entries, err := os.ReadDir(runsDir)
	if err != nil {
		return nil
	}
	cutoff := time.Now().Add(-olderThan)
	var removed []string
	for _, e := range entries {
		if e.IsDir() || !strings.HasPrefix(e.Name(), "wf_") || !strings.HasSuffix(e.Name(), ".log") {
			continue
		}
		full := filepath.Join(runsDir, e.Name())
		if !all {
			info, err := e.Info()
			if err != nil || !info.ModTime().Before(cutoff) {
				continue
			}
		}
		if os.Remove(full) == nil {
			removed = append(removed, full)
		}
	}
	return removed
}
