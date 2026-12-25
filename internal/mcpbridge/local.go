package mcpbridge

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/millken/deepai-mcp-stdio/internal/config"
	"github.com/millken/deepai/pkg/models"
	"github.com/millken/deepai/pkg/runcode"
	"github.com/millken/deepai/pkg/tools"
	"github.com/millken/deepai/pkg/tools/builtin"
)

type LocalConfig struct {
	DefaultDir  string
	MaxOutBytes int
	Scrubber    *Scrubber
	GuardBash   bool
	Bash        BashTaskConfig
	Workflow    config.WorkflowConfig
}

// LocalSession executes bridged tools directly against filesystem paths
// with per-repository ReadTracker isolation, async bash tasks, and secret scrubbing.
type LocalSession struct {
	defaultDir   string
	trackerMu    sync.Mutex
	readTrackers map[string]*tools.ReadTracker
	readOnlyReg  *tools.Registry
	fullReg      *tools.Registry
	scrubber     *Scrubber
	maxOutBytes  int
	guardBash    bool
	tasks        *bashTaskManager
	workflows    *workflowManager
}

func NewLocalSession(cfg LocalConfig) *LocalSession {
	dir := strings.TrimSpace(cfg.DefaultDir)
	if dir == "" {
		if cwd, err := os.Getwd(); err == nil && cwd != "/" {
			dir = cwd
		} else if home, err := os.UserHomeDir(); err == nil && home != "" {
			dir = home
		} else {
			dir = "."
		}
	}
	dir = resolveLocalPath(".", dir)
	if cfg.MaxOutBytes <= 0 {
		cfg.MaxOutBytes = 50 * 1024
	}
	tasksMgr := newBashTaskManager(cfg.Bash)
	tasksMgr.notify = cfg.Workflow.Notify
	s := &LocalSession{
		defaultDir:   dir,
		readTrackers: make(map[string]*tools.ReadTracker),
		scrubber:     cfg.Scrubber,
		maxOutBytes:  cfg.MaxOutBytes,
		guardBash:    cfg.GuardBash,
		tasks:        tasksMgr,
		workflows:    newWorkflowManager(dir, cfg.Workflow),
	}
	s.readOnlyReg = s.buildRegistry(true)
	s.fullReg = s.buildRegistry(false)
	return s
}

func (s *LocalSession) trackerForScope(scope string) *tools.ReadTracker {
	s.trackerMu.Lock()
	defer s.trackerMu.Unlock()
	if tr, ok := s.readTrackers[scope]; ok {
		return tr
	}
	tr := tools.NewReadTracker()
	s.readTrackers[scope] = tr
	return tr
}

func (s *LocalSession) trackerForPath(path string) *tools.ReadTracker {
	return s.trackerForScope(localTrackerScope(path))
}

func (s *LocalSession) noteGitRewrite(dir, cmdStr string, exitCode int) {
	scopes := gitRewriteScopes(dir, cmdStr)
	if len(scopes) > 0 {
		for _, sc := range scopes {
			s.trackerForScope(sc).NoteGitRewrite()
		}
		return
	}
	if exitCode != 0 {
		return
	}
	// Fallback when a git rewrite succeeded via an unresolvable path (e.g. shell variable):
	// invalidate git-repo trackers while preserving non-git file trackers.
	s.trackerMu.Lock()
	trackers := make([]*tools.ReadTracker, 0, len(s.readTrackers))
	for sc, tr := range s.readTrackers {
		if sc != "" {
			trackers = append(trackers, tr)
		}
	}
	s.trackerMu.Unlock()
	for _, tr := range trackers {
		tr.NoteGitRewrite()
	}
}

func (s *LocalSession) DefaultDir() string {
	return s.defaultDir
}

func (s *LocalSession) Close() {
	if s == nil {
		return
	}
	if s.tasks != nil {
		s.tasks.Close()
	}
	if s.workflows != nil {
		s.workflows.Close()
	}
}

func (s *LocalSession) TaskSnapshots() []bashTaskSnapshot {
	if s == nil || s.tasks == nil {
		return nil
	}
	return s.tasks.list()
}

// LocalCatalogTools returns tool definitions exposed by local stdio MCP mode.
func LocalCatalogTools() []models.Tool {
	return localCatalogToolsWith(nil)
}

func (s *LocalSession) CatalogTools() []models.Tool {
	if s == nil {
		return LocalCatalogTools()
	}
	out := localCatalogToolsWith(s.tasks)
	out = append(out, workflowTools(s)...)
	return out
}

func localCatalogToolsWith(tasks *bashTaskManager) []models.Tool {
	out := make([]models.Tool, 0, len(DefaultCatalogTools())+1)
	out = append(out, DefaultCatalogTools()...)
	out = append(out, localBashTool("", false, tasks, nil))
	return out
}

func (s *LocalSession) buildRegistry(readOnly bool) *tools.Registry {
	reg := tools.NewRegistry()
	for _, t := range []models.Tool{
		builtin.ReadFileTool(),
		builtin.GlobTool(),
		builtin.GrepTool(),
		builtin.CodeMapTool(),
	} {
		_ = reg.Register(wrapToolForLocal(t, s))
	}
	if !readOnly {
		for _, t := range append([]models.Tool{
			builtin.WriteFileTool(),
			builtin.EditFileTool(),
			localBashTool(s.defaultDir, s.guardBash, s.tasks, s.noteGitRewrite),
		}, workflowTools(s)...) {
			_ = reg.Register(wrapToolForLocal(t, s))
		}
	}
	return reg
}

func (s *LocalSession) Execute(ctx context.Context, toolName string, args map[string]any, readOnly bool, contextWindow int) (models.ToolResult, error) {
	reg := s.fullReg
	if readOnly {
		reg = s.readOnlyReg
	}

	ctx = tools.WithContextWindow(ctx, contextWindow)
	ctx = tools.WithDispatch(ctx, &tools.Dispatch{
		Registry:       reg,
		MaxConcurrency: 8,
	})

	call := models.ToolCall{
		ID:        fmt.Sprintf("mcp_%s_%d", toolName, time.Now().UnixNano()),
		Name:      toolName,
		Arguments: normalizeToolArgs(toolName, args),
		Status:    models.CallStatusPending,
	}

	var (
		res models.ToolResult
		err error
	)
	if toolName == "run_code" {
		res, err = runcode.RunCodeHandler(ctx, call)
		finalizeToolResult("run_code", &res, s.scrubber, s.maxOutBytes)
	} else {
		res, err = reg.Execute(ctx, call)
	}
	return res, err
}

func wrapToolForLocal(base models.Tool, s *LocalSession) models.Tool {
	wrapped := base
	origHandler := base.Handler

	wrapped.Handler = func(ctx context.Context, call models.ToolCall) (models.ToolResult, error) {
		args := maps.Clone(call.Arguments)
		if args == nil {
			args = map[string]any{}
		}
		if err := rewriteLocalPaths(call.Name, args, s.defaultDir); err != nil {
			return models.ToolResult{
				CallID:   call.ID,
				ToolName: call.Name,
				Status:   models.CallStatusFailed,
				Error:    err.Error(),
			}, err
		}
		switch call.Name {
		case "read_file", "write_file", "edit_file":
			if targetPath, _ := firstStringArg(args, "path", "file_path", "filePath"); targetPath != "" {
				ctx = tools.WithReadTracker(ctx, s.trackerForPath(targetPath))
			}
		}
		call.Arguments = args
		res, err := origHandler(ctx, call)
		finalizeToolResult(call.Name, &res, s.scrubber, s.maxOutBytes)
		return res, err
	}
	return wrapped
}

func rewriteLocalPaths(toolName string, args map[string]any, defaultDir string) error {
	switch toolName {
	case "read_file", "write_file", "edit_file":
		raw, key := firstStringArg(args, "path", "file_path", "filePath")
		if raw == "" {
			return fmt.Errorf("%s: path is required", toolName)
		}
		args[key] = resolveLocalPath(defaultDir, raw)

	case "glob":
		rawRoot, key := firstStringArg(args, "root", "path", "cwd")
		if rawRoot == "" {
			rawRoot = "."
			key = "root"
		} else if key == "cwd" {
			key = "root"
		}
		args[key] = resolveLocalPath(defaultDir, rawRoot)

	case "grep", "code_map":
		rawPath, _ := args["path"].(string)
		if strings.TrimSpace(rawPath) == "" {
			rawPath = "."
		}
		args["path"] = resolveLocalPath(defaultDir, rawPath)
	}
	return nil
}

func resolveLocalPath(baseDir, raw string) string {
	p := config.ExpandHome(strings.TrimSpace(raw))
	if p == "" {
		p = "."
	}
	if !filepath.IsAbs(p) {
		p = filepath.Join(baseDir, p)
	}
	if abs, err := filepath.Abs(p); err == nil {
		p = abs
	}
	return filepath.Clean(p)
}

func localBashTool(defaultDir string, guardBash bool, tasks *bashTaskManager, onGitRewrite func(dir, cmdStr string, exitCode int)) models.Tool {
	defSec := int(defaultBashWaitTimeout / time.Second)
	maxSec := int(defaultBashMaxTimeout / time.Second)
	if tasks != nil {
		defSec = max(1, int(tasks.cfg.DefaultTimeout/time.Second))
		maxSec = max(1, int(tasks.cfg.MaxTimeout/time.Second))
	}
	return models.Tool{
		Name:        "bash",
		Description: `Run a shell command in cwd (default: configured default_dir; supports ~/ expansion). Short commands return JSON {stdout, stderr, exit_code} directly. Commands that exceed the wait timeout (or started with background=true) continue running in the daemon background (up to max_task_runtime, default 30m) with live log_path and return {task_id, status: "running", log_path, next_offset, stdout, stderr}. Manage background tasks via task_id + action (status|wait|kill) or action="list". To save context on verbose builds/tests, pass head_lines/tail_lines to keep only the first/last N lines of stdout/stderr, pass offset=next_offset on subsequent wait/status calls to read only new output, or use grep/read_file on log_path instead of dumping full logs.`,
		Groups:      []string{"ops"},
		InputSchema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"command":    map[string]any{"type": "string", "description": "Shell command to execute (required unless task_id or action='list' is set)"},
				"cwd":        map[string]any{"type": "string", "description": "Working directory (absolute, ~/, or relative to default_dir)"},
				"timeout":    map[string]any{"type": "number", "description": fmt.Sprintf("Seconds to wait before returning (default %d, max %d). If still running, the command is promoted to background instead of killed.", defSec, maxSec)},
				"background": map[string]any{"type": "boolean", "description": "Start immediately in background and return task_id + log_path without waiting"},
				"task_id":    map[string]any{"type": "string", "description": "Background task ID to inspect, wait on, or kill"},
				"action":     map[string]any{"type": "string", "enum": []any{"status", "wait", "kill", "list"}, "description": "Task management action (defaults to 'status' when task_id is provided)"},
				"offset":     map[string]any{"type": "number", "description": "Byte offset into task log (pass prior next_offset on wait/status to read only new output and save context)"},
				"head_lines": map[string]any{"type": "number", "description": "Keep only the first N lines of stdout/stderr (applied before byte caps; saves context on verbose output)"},
				"tail_lines": map[string]any{"type": "number", "description": "Keep only the last N lines of stdout/stderr (applied before byte caps; saves context on verbose output)"},
			},
		},
		Handler: func(ctx context.Context, call models.ToolCall) (models.ToolResult, error) {
			if tasks == nil {
				return failedToolResult(call, "bash task manager is not initialized"), nil
			}

			action := strings.ToLower(strings.TrimSpace(stringArg(call.Arguments, "action")))
			taskID := strings.TrimSpace(stringArg(call.Arguments, "task_id"))
			offsetVal, hasOffset := call.Arguments["offset"].(float64)
			offset := int64(offsetVal)

			if action == "list" {
				payload := taskListPayload(tasks.list())
				raw, _ := json.Marshal(payload)
				return models.ToolResult{CallID: call.ID, ToolName: call.Name, Content: string(raw), Data: payload}, nil
			}

			if taskID != "" {
				_, maxWait := tasks.effectiveTimeouts(ctx)
				if action == "" {
					action = "status"
				}
				switch action {
				case "status":
					t, ok := tasks.get(taskID)
					if !ok {
						return failedToolResult(call, fmt.Sprintf("unknown task_id %q", taskID)), nil
					}
					t.mu.Lock()
					snap := t.snapshotLocked()
					t.mu.Unlock()
					return formatTaskResult(call, snap, hasOffset, offset, maxWait), nil

				case "wait":
					t, ok := tasks.get(taskID)
					if !ok {
						return failedToolResult(call, fmt.Sprintf("unknown task_id %q", taskID)), nil
					}
					waitDur := tasks.resolveWaitTimeout(ctx, call.Arguments)
					_ = tasks.wait(ctx, t, waitDur)
					t.mu.Lock()
					snap := t.snapshotLocked()
					t.mu.Unlock()
					return formatTaskResult(call, snap, hasOffset, offset, maxWait), nil

				case "kill":
					snap, err := tasks.kill(taskID)
					if err != nil {
						return failedToolResult(call, err.Error()), nil
					}
					return formatTaskResult(call, snap, false, 0, maxWait), nil

				default:
					return failedToolResult(call, fmt.Sprintf("unsupported bash action %q (use status, wait, kill, or list)", action)), nil
				}
			}

			cmdStr, _ := firstStringArg(call.Arguments, "command", "CommandLine")
			if cmdStr == "" {
				return failedToolResult(call, "command is required (or pass task_id / action='list')"), nil
			}

			dir := defaultDir
			if rawCWD, _ := call.Arguments["cwd"].(string); strings.TrimSpace(rawCWD) != "" {
				dir = resolveLocalPath(defaultDir, rawCWD)
			}
			if guardBash {
				if reason := checkBashCommand(cmdStr); reason != "" {
					return failedToolResult(call, "command blocked by guardrail: "+reason), nil
				}
				if reason := checkBashGitPushInDir(ctx, dir, cmdStr); reason != "" {
					return failedToolResult(call, "command blocked by guardrail: "+reason), nil
				}
			}

			var onFinish func(int)
			if onGitRewrite != nil && likelyGitRewrite(cmdStr) {
				onFinish = func(exitCode int) {
					onGitRewrite(dir, cmdStr, exitCode)
				}
			}

			task, err := tasks.start(dir, cmdStr, onFinish)
			if err != nil {
				return failedToolResult(call, err.Error()), nil
			}

			_, maxWait := tasks.effectiveTimeouts(ctx)
			bg, _ := call.Arguments["background"].(bool)
			if bg {
				if err := tasks.promote(task); err != nil {
					return failedToolResult(call, err.Error()), nil
				}
				task.mu.Lock()
				snap := task.snapshotLocked()
				task.mu.Unlock()
				return formatTaskResult(call, snap, false, 0, maxWait), nil
			}

			waitDur := tasks.resolveWaitTimeout(ctx, call.Arguments)
			if finished := tasks.wait(ctx, task, waitDur); finished {
				task.mu.Lock()
				snap := task.snapshotLocked()
				task.mu.Unlock()

				stdout := snap.Stdout
				stderr := snap.Stderr
				var linesTrimmed bool
				stdout, stderr, linesTrimmed = windowOutputLines(stdout, stderr, call.Arguments)
				if len(stdout)+len(stderr) > bashOutputCap {
					stdout = truncateHeadTail(stdout, bashOutputCap)
					stderr = truncateHeadTail(stderr, max(0, bashOutputCap-len(stdout)))
				}
				payload := map[string]any{
					"stdout":    stdout,
					"stderr":    stderr,
					"exit_code": snap.ExitCode,
				}
				if linesTrimmed {
					payload["lines_truncated"] = true
				}
				raw, _ := json.Marshal(payload)
				return models.ToolResult{
					CallID:   call.ID,
					ToolName: call.Name,
					Content:  string(raw),
					Data:     payload,
				}, nil
			}

			// Wait elapsed or client cancelled: promote to background instead of killing long-running builds/tests.
			if err := tasks.promote(task); err != nil {
				return failedToolResult(call, err.Error()), nil
			}
			task.mu.Lock()
			snap := task.snapshotLocked()
			task.mu.Unlock()
			return formatTaskResult(call, snap, false, 0, maxWait), nil
		},
	}
}

func stringArg(args map[string]any, key string) string {
	s, _ := args[key].(string)
	return s
}

func localTrackerScope(path string) string {
	p := filepath.Clean(path)
	if p == "" || p == "." {
		return ""
	}
	dir := p
	if fi, err := os.Stat(p); err != nil || !fi.IsDir() {
		dir = filepath.Dir(p)
	}
	for {
		if _, err := os.Stat(filepath.Join(dir, ".git")); err == nil {
			if resolved, rerr := filepath.EvalSymlinks(dir); rerr == nil {
				return filepath.Clean(resolved)
			}
			return filepath.Clean(dir)
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			return ""
		}
		dir = parent
	}
}

func gitRewriteScopes(dir, cmdStr string) []string {
	curDir := dir
	seen := make(map[string]struct{})
	var scopes []string
	addScope := func(target string) {
		if sc := localTrackerScope(target); sc != "" {
			if _, ok := seen[sc]; !ok {
				seen[sc] = struct{}{}
				scopes = append(scopes, sc)
			}
		}
	}

	for _, seg := range strings.FieldsFunc(cmdStr, func(r rune) bool {
		return r == '\n' || r == ';' || r == '|' || r == '&'
	}) {
		fields := strings.Fields(seg)
		if len(fields) == 0 {
			continue
		}
		if fields[0] == "cd" && len(fields) >= 2 {
			target := stripShellQuotes(fields[1])
			if target != "" && target != "-" && !strings.ContainsAny(target, "$`") {
				curDir = resolveLocalPath(curDir, target)
			}
			continue
		}
		for i, f := range fields {
			if f != "git" || i+1 >= len(fields) {
				continue
			}
			targetDir := curDir
			sub := ""
			for j := i + 1; j < len(fields); j++ {
				arg := fields[j]
				if arg == "-C" && j+1 < len(fields) {
					cDir := stripShellQuotes(fields[j+1])
					if cDir != "" && !strings.ContainsAny(cDir, "$`") {
						targetDir = resolveLocalPath(targetDir, cDir)
					}
					j++
					continue
				}
				if strings.HasPrefix(arg, "-C") && len(arg) > 2 {
					cDir := stripShellQuotes(arg[2:])
					if cDir != "" && !strings.ContainsAny(cDir, "$`") {
						targetDir = resolveLocalPath(targetDir, cDir)
					}
					continue
				}
				if gitFlagsWithValue[arg] && j+1 < len(fields) {
					j++
					continue
				}
				if strings.HasPrefix(arg, "-") {
					continue
				}
				sub = arg
				break
			}
			if gitRewriteSubs[sub] {
				addScope(targetDir)
			}
		}
	}
	return scopes
}

func stripShellQuotes(s string) string {
	s = strings.TrimSpace(s)
	if len(s) >= 2 && ((s[0] == '"' && s[len(s)-1] == '"') || (s[0] == '\'' && s[len(s)-1] == '\'')) {
		return s[1 : len(s)-1]
	}
	return s
}
