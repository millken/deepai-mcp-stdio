package mcpbridge

import (
	"context"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/millken/deepai-gemini-app/internal/config"
	"github.com/millken/deepai/pkg/models"
	"github.com/millken/deepai/pkg/runcode"
	"github.com/millken/deepai/pkg/tools"
	"github.com/millken/deepai/pkg/tools/builtin"
)

type LocalConfig struct {
	DefaultDir  string
	MaxOutBytes int
	Scrubber    *Scrubber
}

// LocalSession executes bridged tools directly against local filesystem paths without
// workspace isolation, deny_paths, or command guardrails.
type LocalSession struct {
	defaultDir  string
	readTracker *tools.ReadTracker
	readOnlyReg *tools.Registry
	fullReg     *tools.Registry
	scrubber    *Scrubber
	maxOutBytes int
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
	s := &LocalSession{
		defaultDir:  dir,
		readTracker: tools.NewReadTracker(),
		scrubber:    cfg.Scrubber,
		maxOutBytes: cfg.MaxOutBytes,
	}
	s.readOnlyReg = s.buildRegistry(true)
	s.fullReg = s.buildRegistry(false)
	return s
}

func (s *LocalSession) DefaultDir() string {
	return s.defaultDir
}

// LocalCatalogTools returns tool definitions exposed by local stdio MCP mode.
func LocalCatalogTools() []models.Tool {
	out := make([]models.Tool, 0, len(DefaultCatalogTools())+2)
	out = append(out, DefaultCatalogTools()...)
	out = append(out, localBashTool(""), localGitStatusDiffTool(""))
	return out
}

func (s *LocalSession) buildRegistry(readOnly bool) *tools.Registry {
	reg := tools.NewRegistry()
	for _, t := range []models.Tool{
		builtin.ReadFileTool(),
		builtin.GlobTool(),
		builtin.GrepTool(),
		builtin.CodeMapTool(),
		localGitStatusDiffTool(s.defaultDir),
	} {
		_ = reg.Register(wrapToolForLocal(t, s.defaultDir, s.scrubber, s.maxOutBytes))
	}
	if !readOnly {
		for _, t := range []models.Tool{
			builtin.WriteFileTool(),
			builtin.EditFileTool(),
			localBashTool(s.defaultDir),
		} {
			_ = reg.Register(wrapToolForLocal(t, s.defaultDir, s.scrubber, s.maxOutBytes))
		}
	}
	return reg
}

func (s *LocalSession) Execute(ctx context.Context, toolName string, args map[string]any, readOnly bool, contextWindow int) (models.ToolResult, error) {
	reg := s.fullReg
	if readOnly {
		reg = s.readOnlyReg
	}

	ctx = tools.WithReadTracker(ctx, s.readTracker)
	ctx = tools.WithContextWindow(ctx, contextWindow)
	ctx = tools.WithDispatch(ctx, &tools.Dispatch{
		Registry:       reg,
		MaxConcurrency: 8,
	})

	call := models.ToolCall{
		ID:        fmt.Sprintf("mcp_%s_%d", toolName, time.Now().UnixNano()),
		Name:      toolName,
		Arguments: args,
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

func wrapToolForLocal(base models.Tool, defaultDir string, scrubber *Scrubber, maxOutBytes int) models.Tool {
	wrapped := base
	origHandler := base.Handler

	wrapped.Handler = func(ctx context.Context, call models.ToolCall) (models.ToolResult, error) {
		args := maps.Clone(call.Arguments)
		if args == nil {
			args = map[string]any{}
		}
		if err := rewriteLocalPaths(call.Name, args, defaultDir); err != nil {
			return models.ToolResult{
				CallID:   call.ID,
				ToolName: call.Name,
				Status:   models.CallStatusFailed,
				Error:    err.Error(),
			}, err
		}
		call.Arguments = args
		res, err := origHandler(ctx, call)
		finalizeToolResult(call.Name, &res, scrubber, maxOutBytes)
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
		rawRoot, key := firstStringArg(args, "root", "path")
		if rawRoot == "" {
			rawRoot = "."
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

func localBashTool(defaultDir string) models.Tool {
	return models.Tool{
		Name:        "bash",
		Description: "Run a shell command in cwd (default: configured default_dir; supports ~/ expansion; default timeout 30s, max 60s). Returns JSON {stdout, stderr, exit_code}.",
		Groups:      []string{"ops"},
		InputSchema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"command": map[string]any{"type": "string", "description": "Shell command to execute"},
				"cwd":     map[string]any{"type": "string", "description": "Working directory (absolute, ~/, or relative to default_dir)"},
				"timeout": map[string]any{"type": "number", "description": "Timeout in seconds (default 30, max 60)"},
			},
			"required": []any{"command"},
		},
		Handler: func(ctx context.Context, call models.ToolCall) (models.ToolResult, error) {
			cmdStr, _ := call.Arguments["command"].(string)
			cmdStr = strings.TrimSpace(cmdStr)
			if cmdStr == "" {
				return failedToolResult(call, "command is required"), nil
			}

			dir := defaultDir
			if rawCWD, _ := call.Arguments["cwd"].(string); strings.TrimSpace(rawCWD) != "" {
				dir = resolveLocalPath(defaultDir, rawCWD)
			}
			return execBashCall(ctx, call, dir, cmdStr), nil
		},
	}
}

func localGitStatusDiffTool(defaultDir string) models.Tool {
	return models.Tool{
		Name:         "git_status_diff",
		Description:  "Inspect git branch, working tree status, and unified diff (--no-ext-diff) in cwd.",
		Groups:       []string{"git"},
		ParallelSafe: true,
		InputSchema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"cwd":    map[string]any{"type": "string", "description": "Git repository directory (absolute, ~/, or relative to default_dir)"},
				"staged": map[string]any{"type": "boolean", "description": "Show staged diff (--cached) instead of unstaged diff"},
				"base":   map[string]any{"type": "string", "description": "Optional base ref to compare against (e.g. 'main'); shows diff stat + patch against base...HEAD"},
				"path":   map[string]any{"type": "string", "description": "Optional file/directory path to scope the diff"},
			},
		},
		Handler: func(ctx context.Context, call models.ToolCall) (models.ToolResult, error) {
			dir := defaultDir
			if rawCWD, _ := call.Arguments["cwd"].(string); strings.TrimSpace(rawCWD) != "" {
				dir = resolveLocalPath(defaultDir, rawCWD)
			}

			statusOut, err := runCmdInDir(ctx, dir, 15*time.Second, "git", "status", "--short", "--branch")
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
				diffArgs = append(diffArgs, "--", config.ExpandHome(strings.TrimSpace(rawPath)))
			}

			diffOut, err := runCmdInDir(ctx, dir, 20*time.Second, "git", diffArgs...)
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
