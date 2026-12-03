package mcpbridge

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"syscall"
	"time"

	"github.com/millken/deepai/pkg/models"
	"github.com/millken/deepai/pkg/tools"
)

const (
	defaultBashTimeout = 30 * time.Second
	maxBashTimeout     = 60 * time.Second
	bashOutputCap      = 50 * 1024
)

// ExecCatalogTools returns tool definitions for MCP schema registration.
// ParallelSafe=true tools (git_status_diff) are also exposed on /mcp/readonly.
func ExecCatalogTools() []models.Tool {
	dummy := WorkspaceConfig{}
	return []models.Tool{
		workspaceBashTool(dummy),
		gitStatusDiffTool(dummy),
		gitCommitPushTool(dummy),
		prCreateTool(dummy),
	}
}

// WorkspaceExecTools is passed to PoolConfig.ExtraTools to bind execution tools to ws.Root.
func WorkspaceExecTools(ws WorkspaceConfig, readOnly bool) []models.Tool {
	out := []models.Tool{gitStatusDiffTool(ws)}
	if readOnly || !ws.AllowExec {
		return out
	}
	out = append(out, workspaceBashTool(ws))
	if ws.AllowWrite {
		out = append(out, gitCommitPushTool(ws), prCreateTool(ws))
	}
	return out
}

func workspaceBashTool(ws WorkspaceConfig) models.Tool {
	return models.Tool{
		Name:        "bash",
		Description: "Run a bounded shell command inside the workspace root (default timeout 30s, max 60s). Destructive commands, sudo, pipe-to-shell, force-push, and direct pushes to protected branches are blocked. Returns JSON {stdout, stderr, exit_code}.",
		Groups:      []string{"ops"},
		InputSchema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"command": map[string]any{"type": "string", "description": "Shell command to execute inside workspace root"},
				"timeout": map[string]any{"type": "number", "description": "Timeout in seconds (default 30, max 60)"},
			},
			"required": []any{"command"},
		},
		Handler: func(ctx context.Context, call models.ToolCall) (models.ToolResult, error) {
			if !ws.AllowExec {
				return failedToolResult(call, "bash is disabled for this workspace"), nil
			}
			cmdStr, _ := call.Arguments["command"].(string)
			cmdStr = strings.TrimSpace(cmdStr)
			if cmdStr == "" {
				return failedToolResult(call, "command is required"), nil
			}
			if reason := checkBashCommand(cmdStr); reason != "" {
				return failedToolResult(call, "command blocked by guardrail: "+reason), nil
			}

			timeout := defaultBashTimeout
			if t, ok := call.Arguments["timeout"].(float64); ok && t > 0 {
				timeout = min(time.Duration(t)*time.Second, maxBashTimeout)
			}

			stdout, stderr, exitCode, timedOut, err := runShellInDir(ctx, ws.Root, cmdStr, timeout)
			if err != nil {
				return failedToolResult(call, err.Error()), nil
			}

			if likelyGitRewrite(cmdStr) {
				tools.ReadTrackerFromContext(ctx).NoteGitRewrite()
			}

			if len(stdout)+len(stderr) > bashOutputCap {
				stdout = truncateHeadTail(stdout, bashOutputCap)
				stderr = truncateHeadTail(stderr, max(0, bashOutputCap-len(stdout)))
			}

			payload := map[string]any{
				"stdout":    stdout,
				"stderr":    stderr,
				"exit_code": exitCode,
			}
			if timedOut {
				payload["timed_out"] = true
			}
			raw, _ := json.Marshal(payload)
			res := models.ToolResult{
				CallID:   call.ID,
				ToolName: call.Name,
				Content:  string(raw),
				Data:     payload,
			}
			if timedOut {
				res.Status = models.CallStatusFailed
				res.Error = fmt.Sprintf("command timed out after %s (partial output in stdout/stderr): %s", timeout, string(raw))
			}
			return res, nil
		},
	}
}

func gitStatusDiffTool(ws WorkspaceConfig) models.Tool {
	return models.Tool{
		Name:         "git_status_diff",
		Description:  "Inspect git branch, working tree status, and unified diff (--no-ext-diff) in the workspace.",
		Groups:       []string{"git"},
		ParallelSafe: true,
		InputSchema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"staged": map[string]any{"type": "boolean", "description": "Show staged diff (--cached) instead of unstaged diff"},
				"base":   map[string]any{"type": "string", "description": "Optional base ref to compare against (e.g. 'main'); shows diff stat + patch against base...HEAD"},
				"path":   map[string]any{"type": "string", "description": "Optional relative file/directory path inside workspace to scope the diff"},
			},
		},
		Handler: func(ctx context.Context, call models.ToolCall) (models.ToolResult, error) {
			statusOut, err := runCmdInDir(ctx, ws.Root, 15*time.Second, "git", "status", "--short", "--branch")
			if err != nil {
				return failedToolResult(call, err.Error()), nil
			}

			diffArgs := []string{"diff", "--no-ext-diff"}
			staged, _ := call.Arguments["staged"].(bool)
			base, _ := call.Arguments["base"].(string)
			base = strings.TrimSpace(base)
			if base != "" {
				if strings.HasPrefix(base, "-") {
					return failedToolResult(call, "invalid base ref"), nil
				}
				diffArgs = append(diffArgs, base+"...HEAD")
			} else if staged {
				diffArgs = append(diffArgs, "--cached")
			}

			if rawPath, _ := call.Arguments["path"].(string); strings.TrimSpace(rawPath) != "" {
				abs, rerr := resolveInsideRoot(ws.Root, rawPath, ws.DenyPaths)
				if rerr != nil {
					return failedToolResult(call, rerr.Error()), nil
				}
				rel, _ := filepath.Rel(ws.Root, abs)
				diffArgs = append(diffArgs, "--", rel)
			}

			diffOut, err := runCmdInDir(ctx, ws.Root, 20*time.Second, "git", diffArgs...)
			if err != nil {
				return failedToolResult(call, err.Error()), nil
			}

			var b strings.Builder
			b.WriteString("## git status\n")
			b.WriteString(strings.TrimSpace(statusOut))
			b.WriteString("\n\n## git diff\n")
			if strings.TrimSpace(diffOut) == "" {
				b.WriteString("(no diff)\n")
			} else {
				b.WriteString(diffOut)
			}
			return models.ToolResult{CallID: call.ID, ToolName: call.Name, Content: b.String()}, nil
		},
	}
}

var validRemoteRe = regexp.MustCompile(`^[A-Za-z0-9._-]+$`)

func gitCommitPushTool(ws WorkspaceConfig) models.Tool {
	return models.Tool{
		Name:        "git_commit_push",
		Description: "Create/switch to a non-protected feature branch, stage changes, commit, and push to remote without --force. Refuses main/master/release/*/prod.",
		Groups:      []string{"git"},
		InputSchema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"branch":  map[string]any{"type": "string", "description": "Target feature branch name (cannot be main/master/release/*)"},
				"message": map[string]any{"type": "string", "description": "Git commit message"},
				"files": map[string]any{
					"type":        "array",
					"items":       map[string]any{"type": "string"},
					"description": "Relative paths to stage; if omitted, runs `git add -u` (tracked modified files only)",
				},
				"remote": map[string]any{"type": "string", "description": "Git remote name (default: origin)"},
			},
			"required": []any{"branch", "message"},
		},
		Handler: func(ctx context.Context, call models.ToolCall) (models.ToolResult, error) {
			if !ws.AllowWrite || !ws.AllowExec {
				return failedToolResult(call, "git_commit_push requires allow_write and allow_exec"), nil
			}
			branch := strings.TrimSpace(stringArg(call.Arguments, "branch"))
			message := strings.TrimSpace(stringArg(call.Arguments, "message"))
			remote := strings.TrimSpace(stringArg(call.Arguments, "remote"))
			if remote == "" {
				remote = "origin"
			}
			if branch == "" || message == "" {
				return failedToolResult(call, "branch and message are required"), nil
			}
			if strings.HasPrefix(branch, "-") || isProtectedBranch(branch) {
				return failedToolResult(call, fmt.Sprintf("branch %q is protected or invalid; use a feature branch", branch)), nil
			}
			if !validRemoteRe.MatchString(remote) {
				return failedToolResult(call, fmt.Sprintf("invalid remote name %q", remote)), nil
			}
			if _, err := runCmdInDir(ctx, ws.Root, 10*time.Second, "git", "check-ref-format", "--branch", branch); err != nil {
				return failedToolResult(call, fmt.Sprintf("invalid branch name %q: %v", branch, err)), nil
			}

			curBranch, err := currentGitBranch(ctx, ws.Root)
			if err != nil {
				return failedToolResult(call, err.Error()), nil
			}
			if curBranch != branch {
				if _, err := runCmdInDir(ctx, ws.Root, 15*time.Second, "git", "show-ref", "--verify", "--quiet", "refs/heads/"+branch); err == nil {
					if _, err := runCmdInDir(ctx, ws.Root, 15*time.Second, "git", "checkout", branch); err != nil {
						return failedToolResult(call, err.Error()), nil
					}
				} else {
					if _, err := runCmdInDir(ctx, ws.Root, 15*time.Second, "git", "checkout", "-b", branch); err != nil {
						return failedToolResult(call, err.Error()), nil
					}
				}
				tools.ReadTrackerFromContext(ctx).NoteGitRewrite()
			}

			if rawFiles, ok := call.Arguments["files"].([]any); ok && len(rawFiles) > 0 {
				stageArgs := []string{"add", "--"}
				for _, item := range rawFiles {
					f, _ := item.(string)
					abs, rerr := resolveInsideRoot(ws.Root, f, ws.DenyPaths)
					if rerr != nil {
						return failedToolResult(call, rerr.Error()), nil
					}
					rel, _ := filepath.Rel(ws.Root, abs)
					stageArgs = append(stageArgs, rel)
				}
				if _, err := runCmdInDir(ctx, ws.Root, 15*time.Second, "git", stageArgs...); err != nil {
					return failedToolResult(call, err.Error()), nil
				}
			} else {
				if _, err := runCmdInDir(ctx, ws.Root, 15*time.Second, "git", "add", "-u"); err != nil {
					return failedToolResult(call, err.Error()), nil
				}
			}

			commitOut, err := runCmdInDir(ctx, ws.Root, 20*time.Second, "git", "commit", "-m", message)
			if err != nil {
				return failedToolResult(call, err.Error()), nil
			}

			pushOut, err := runCmdInDir(ctx, ws.Root, 45*time.Second, "git", "push", "-u", remote, branch)
			if err != nil {
				return failedToolResult(call, err.Error()), nil
			}

			return models.ToolResult{
				CallID:   call.ID,
				ToolName: call.Name,
				Content:  strings.TrimSpace(commitOut) + "\n" + strings.TrimSpace(pushOut),
			}, nil
		},
	}
}

func prCreateTool(ws WorkspaceConfig) models.Tool {
	return models.Tool{
		Name:        "pr_create",
		Description: "Create a GitHub Pull Request for the current feature branch using `gh pr create`. Refuses to create a PR from protected branches or detached HEAD.",
		Groups:      []string{"git"},
		InputSchema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"title": map[string]any{"type": "string", "description": "Pull request title"},
				"body":  map[string]any{"type": "string", "description": "Pull request markdown description"},
				"base":  map[string]any{"type": "string", "description": "Target base branch (default: main)"},
				"draft": map[string]any{"type": "boolean", "description": "Create as draft PR (default: false)"},
			},
			"required": []any{"title", "body"},
		},
		Handler: func(ctx context.Context, call models.ToolCall) (models.ToolResult, error) {
			if !ws.AllowWrite || !ws.AllowExec {
				return failedToolResult(call, "pr_create requires allow_write and allow_exec"), nil
			}
			title := strings.TrimSpace(stringArg(call.Arguments, "title"))
			body := strings.TrimSpace(stringArg(call.Arguments, "body"))
			base := strings.TrimSpace(stringArg(call.Arguments, "base"))
			if base == "" {
				base = "main"
			}
			if title == "" || body == "" {
				return failedToolResult(call, "title and body are required"), nil
			}
			if strings.HasPrefix(base, "-") {
				return failedToolResult(call, "invalid base branch"), nil
			}

			curBranch, err := currentGitBranch(ctx, ws.Root)
			if err != nil {
				return failedToolResult(call, err.Error()), nil
			}
			if curBranch == "HEAD" || isProtectedBranch(curBranch) {
				return failedToolResult(call, fmt.Sprintf("refusing to create PR from %q; switch to a feature branch first", curBranch)), nil
			}

			args := []string{"pr", "create", "--title", title, "--body", body, "--base", base}
			if draft, _ := call.Arguments["draft"].(bool); draft {
				args = append(args, "--draft")
			}
			out, err := runCmdInDir(ctx, ws.Root, 45*time.Second, "gh", args...)
			if err != nil {
				return failedToolResult(call, err.Error()), nil
			}
			return models.ToolResult{CallID: call.ID, ToolName: call.Name, Content: strings.TrimSpace(out)}, nil
		},
	}
}

var blockedBashPatterns = []struct {
	re     *regexp.Regexp
	reason string
}{
	{regexp.MustCompile(`(?i)\brm\s+-[a-z]*[rf][a-z]*\s+(/|/\*|\.\.)(\s|$)`), "destructive rm against root/parent"},
	{regexp.MustCompile(`(?i)\b(mkfs(\.\w+)?|fdisk|parted|shutdown|reboot|poweroff|halt)\b`), "system-level destructive command"},
	{regexp.MustCompile(`(?i)\bdd\s+if=`), "raw disk dd command"},
	{regexp.MustCompile(`:\(\)\s*\{`), "fork bomb pattern"},
	{regexp.MustCompile(`(?i)\bsudo\b`), "privilege escalation (sudo) is disallowed"},
	{regexp.MustCompile(`(?i)\b(curl|wget)\b[^|\n]*\|\s*(ba|z|da)?sh\b`), "pipe-to-shell execution is disallowed"},
	{regexp.MustCompile(`(?i)\bgit\s+push\b[^\n;&|]*(\s--force\b|\s-f\b|\s--force-with-lease\b)`), "git force push is disallowed"},
	{regexp.MustCompile(`(?i)\bgit\s+push\b[^\n;&|]*\b(main|master)\b`), "direct git push to main/master is disallowed"},
}

func checkBashCommand(cmd string) string {
	for _, rule := range blockedBashPatterns {
		if rule.re.MatchString(cmd) {
			return rule.reason
		}
	}
	return ""
}

func isProtectedBranch(branch string) bool {
	b := strings.ToLower(strings.TrimSpace(branch))
	if b == "main" || b == "master" || b == "prod" || b == "production" {
		return true
	}
	return strings.HasPrefix(b, "release/")
}

var gitRewriteSubs = map[string]bool{
	"checkout": true, "switch": true, "restore": true, "rebase": true,
	"merge": true, "reset": true, "stash": true, "clean": true,
	"cherry-pick": true, "revert": true, "apply": true, "am": true, "pull": true,
}

func likelyGitRewrite(cmd string) bool {
	for _, seg := range strings.FieldsFunc(cmd, func(r rune) bool {
		return r == '\n' || r == ';' || r == '|' || r == '&'
	}) {
		fields := strings.Fields(seg)
		for i, f := range fields {
			if f == "git" && i+1 < len(fields) {
				for _, next := range fields[i+1:] {
					if strings.HasPrefix(next, "-") {
						continue
					}
					if gitRewriteSubs[next] {
						return true
					}
					break
				}
			}
		}
	}
	return false
}

func currentGitBranch(ctx context.Context, dir string) (string, error) {
	out, err := runCmdInDir(ctx, dir, 10*time.Second, "git", "rev-parse", "--abbrev-ref", "HEAD")
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(out), nil
}

func runCmdInDir(ctx context.Context, dir string, timeout time.Duration, name string, args ...string) (string, error) {
	runCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	cmd := exec.CommandContext(runCtx, name, args...)
	cmd.Dir = dir
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error {
		if cmd.Process != nil {
			_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
		}
		return os.ErrProcessDone
	}
	cmd.WaitDelay = 250 * time.Millisecond

	var out bytes.Buffer
	cmd.Stdout = &out
	cmd.Stderr = &out
	err := cmd.Run()
	if cmd.Process != nil {
		_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
	}
	if err != nil {
		return "", fmt.Errorf("%s %s failed: %w\n%s", name, strings.Join(args, " "), err, strings.TrimSpace(out.String()))
	}
	return out.String(), nil
}

func runShellInDir(ctx context.Context, dir, script string, timeout time.Duration) (stdout, stderr string, exitCode int, timedOut bool, err error) {
	runCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	cmd := exec.CommandContext(runCtx, "sh", "-c", script)
	cmd.Dir = dir
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error {
		if cmd.Process != nil {
			_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
		}
		return os.ErrProcessDone
	}
	cmd.WaitDelay = 250 * time.Millisecond

	var outBuf, errBuf bytes.Buffer
	cmd.Stdout = &outBuf
	cmd.Stderr = &errBuf

	if startErr := cmd.Start(); startErr != nil {
		return "", "", -1, false, startErr
	}
	waitErr := cmd.Wait()
	if cmd.Process != nil {
		_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
	}

	exitCode = -1
	if cmd.ProcessState != nil {
		exitCode = cmd.ProcessState.ExitCode()
	} else if waitErr != nil {
		var exitErr *exec.ExitError
		if errors.As(waitErr, &exitErr) {
			exitCode = exitErr.ExitCode()
		}
	}
	timedOut = errors.Is(runCtx.Err(), context.DeadlineExceeded)
	return outBuf.String(), errBuf.String(), exitCode, timedOut, nil
}

func truncateHeadTail(s string, maxBytes int) string {
	if len(s) <= maxBytes {
		return s
	}
	marker := "\n... (output truncated)"
	if maxBytes <= len(marker) {
		return models.TruncateBytes(s, maxBytes)
	}
	avail := maxBytes - len(marker)
	head := int(float64(avail) * 0.7)
	tail := avail - head
	return models.TruncateBytes(s, head) + marker + s[len(s)-tail:]
}

func failedToolResult(call models.ToolCall, msg string) models.ToolResult {
	return models.ToolResult{
		CallID:   call.ID,
		ToolName: call.Name,
		Status:   models.CallStatusFailed,
		Error:    msg,
	}
}

func stringArg(args map[string]any, key string) string {
	s, _ := args[key].(string)
	return s
}
