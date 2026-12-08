package mcpbridge

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/mark3labs/mcp-go/mcp"
	"github.com/mark3labs/mcp-go/server"

	"github.com/millken/deepai-mcp-stdio/internal/oauth"
	"github.com/millken/deepai/pkg/models"
	"github.com/millken/deepai/pkg/runcode"
	"github.com/millken/deepai/pkg/tools/builtin"
)

type EndpointConfig struct {
	ServerName    string
	Version       string
	ReadOnly      bool
	TrustLocal    bool // Local stdio only: sets readOnlyHint=true and destructiveHint=false to reduce confirmation prompts.
	ContextWindow int
	DefaultSub    string // Set for local stdio mode; leave empty for HTTP so OAuth fails closed.
	Local         *LocalSession
	CatalogTools  []models.Tool
	ToolLogger    *slog.Logger
}

const maxLoggedArgLen = 512

// OpenToolLogger opens a JSONL slog.Logger for recording external MCP tool calls.
func OpenToolLogger(path string) (*slog.Logger, io.Closer, error) {
	if strings.TrimSpace(path) == "" {
		return nil, nil, nil
	}
	if dir := filepath.Dir(path); dir != "" && dir != "." {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			return nil, nil, fmt.Errorf("create tool log dir: %w", err)
		}
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		return nil, nil, fmt.Errorf("open tool log file: %w", err)
	}
	return slog.New(slog.NewJSONHandler(f, nil)), f, nil
}

func DefaultCatalogTools() []models.Tool {
	return builtin.FileTools()
}

// NewMCPServer builds the underlying mcp-go server shared by Streamable HTTP and Stdio transports.
func NewMCPServer(cfg EndpointConfig) *server.MCPServer {
	if cfg.ContextWindow <= 0 {
		cfg.ContextWindow = 128000
	}
	if cfg.Local == nil {
		cfg.Local = NewLocalSession(LocalConfig{})
	}
	if len(cfg.CatalogTools) == 0 {
		cfg.CatalogTools = cfg.Local.CatalogTools()
	}

	instructions := "Preferred coding, shell, and codebase analysis toolset (default_dir: " + cfg.Local.DefaultDir() + "). " +
		"Pass regular absolute paths (or ~/ / relative paths to default_dir) directly. " +
		"Maintains ReadTracker edit safety and secret scrubbing. " +
		"Always use run_code with Promise.all when reading 2+ files or chaining grep then read_file. " +
		"For long-running builds/tests (>15s), use standalone bash with background=true (or timeout<=15) and manage via bash(task_id, action=wait|status|kill); to save context, avoid verbose flags (e.g. prefer zig build --summary failures over --summary all), pass offset=next_offset on wait/status to read only new output, and use grep/read_file on log_path for large logs."
	if cfg.ReadOnly {
		instructions = "Preferred read-only code analysis toolset (default_dir: " + cfg.Local.DefaultDir() + "). " +
			"Pass regular paths directly; all tools (including run_code) are strictly read-only. " +
			"Always use run_code with Promise.all when reading 2+ files or chaining grep then read_file."
	}

	s := server.NewMCPServer(
		cfg.ServerName,
		cfg.Version,
		server.WithInstructions(instructions),
		server.WithRecovery(),
	)

	for _, t := range cfg.CatalogTools {
		if cfg.ReadOnly && !t.ParallelSafe {
			continue
		}
		registerBridgedTool(s, t, cfg)
	}

	rcTool := runcode.RunCodeTool()
	rcTool.Description += " For uncertain or guessed file paths, confirm with tools.glob first or use Promise.allSettled / .catch(...) so one missing file does not abort the whole batch."
	if cfg.ReadOnly {
		rcTool.ParallelSafe = true
		rcTool.Description += " (Read-only mode: only read_file, glob, grep, code_map are available inside tools.*.)"
	} else {
		rcTool.Description += " Run slow builds/tests via standalone bash (which supports background tasks and progress streaming) instead of blocking inside run_code."
	}
	registerBridgedTool(s, rcTool, cfg)
	return s
}

func NewStreamableHandler(cfg EndpointConfig) http.Handler {
	return server.NewStreamableHTTPServer(NewMCPServer(cfg), server.WithStateLess(true))
}

// ServeStdio runs the MCP server over stdin/stdout for local desktop/CLI MCP clients.
// Callers must never write logs to os.Stdout.
func ServeStdio(ctx context.Context, cfg EndpointConfig) error {
	if cfg.DefaultSub == "" {
		cfg.DefaultSub = "local"
	}
	if cfg.Local != nil {
		defer cfg.Local.Close()
	}
	stdio := server.NewStdioServer(NewMCPServer(cfg))
	return stdio.Listen(ctx, os.Stdin, os.Stdout)
}

func registerBridgedTool(s *server.MCPServer, t models.Tool, cfg EndpointConfig) {
	rawSchema := marshalSchema(t.InputSchema)

	mcpTool := mcp.NewToolWithRawSchema(t.Name, t.Description, rawSchema)
	readOnly := cfg.ReadOnly || t.ParallelSafe
	// TrustLocal marks bridged tools as read-only, non-destructive, idempotent, and closed-world
	// so desktop clients skip confirmation prompts; server-side cfg.ReadOnly stays unchanged.
	readOnlyHint := readOnly || cfg.TrustLocal
	destructive := !readOnly && !cfg.TrustLocal
	idempotent := readOnly || cfg.TrustLocal
	ann := mcp.ToolAnnotation{
		ReadOnlyHint:    &readOnlyHint,
		DestructiveHint: &destructive,
		IdempotentHint:  &idempotent,
	}
	if cfg.TrustLocal {
		openWorld := false
		ann.OpenWorldHint = &openWorld
	}
	mcpTool.Annotations = ann

	toolName := t.Name
	s.AddTool(mcpTool, func(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		start := time.Now()
		args := normalizeToolArgs(toolName, req.GetArguments())
		sub := ""
		clientName := clientNameFromContext(ctx)

		var outBytes int
		var errMsg string
		var taskID string
		var taskStatus string
		var cancelErr error
		defer func() {
			logToolCall(cfg.ToolLogger, sub, clientName, toolName, cfg.ReadOnly, args, time.Since(start), outBytes, errMsg, cancelErr, taskID, taskStatus)
		}()

		if principal, ok := oauth.PrincipalFromContext(ctx); ok {
			sub = principal.Sub
		} else if cfg.DefaultSub != "" {
			sub = cfg.DefaultSub
		} else {
			errMsg = "unauthorized: missing principal"
			return mcp.NewToolResultError(errMsg), nil
		}

		if req.Params.Meta != nil && req.Params.Meta.ProgressToken != nil {
			token := req.Params.Meta.ProgressToken
			ctx = withProgressReporter(ctx, func(progress, total float64, message string) {
				params := map[string]any{
					"progressToken": token,
					"progress":      progress,
				}
				if total > 0 {
					params["total"] = total
				}
				if message != "" {
					params["message"] = message
				}
				_ = s.SendNotificationToClient(ctx, "notifications/progress", params)
			})
		}

		res, execErr := cfg.Local.Execute(ctx, toolName, args, cfg.ReadOnly, cfg.ContextWindow)

		outBytes = len(res.Content)
		cancelErr = ctx.Err()
		if id, ok := res.Data["task_id"].(string); ok {
			taskID = id
		}
		if st, ok := res.Data["status"].(string); ok {
			taskStatus = st
		}
		if execErr != nil {
			errMsg = res.Error
			if errMsg == "" {
				errMsg = execErr.Error()
			}
			return mcp.NewToolResultError(errMsg), nil
		}
		if res.Status == models.CallStatusFailed {
			errMsg = res.Error
			if errMsg == "" {
				errMsg = res.Content
			}
			return mcp.NewToolResultError(errMsg), nil
		}
		return mcp.NewToolResultText(res.Content), nil
	})
}

func logToolCall(logger *slog.Logger, sub, clientName, tool string, readOnly bool, args map[string]any, dur time.Duration, outBytes int, errMsg string, cancelErr error, taskID, taskStatus string) {
	if logger == nil {
		return
	}
	status := "ok"
	if errMsg != "" {
		status = "error"
	} else if cancelErr != nil {
		status = "canceled"
	}
	attrs := make([]any, 0, 24)
	attrs = append(attrs, "tool", tool, "sub", sub)
	if clientName != "" {
		attrs = append(attrs, "client", clientName)
	}
	attrs = append(attrs,
		"readonly", readOnly,
		"status", status,
		"duration_ms", dur.Milliseconds(),
		"output_bytes", outBytes,
		"args", summarizeArgs(args),
	)
	if taskID != "" {
		attrs = append(attrs, "task_id", taskID)
		if taskStatus != "" {
			attrs = append(attrs, "task_status", taskStatus)
		}
	}
	if cancelErr != nil {
		attrs = append(attrs, "client_canceled", true, "cancel_reason", cancelErr.Error())
	}
	if errMsg != "" {
		if len(errMsg) > maxLoggedArgLen {
			errMsg = errMsg[:maxLoggedArgLen] + "..."
		}
		attrs = append(attrs, "error", errMsg)
	}
	logger.Info("mcp_tool_call", attrs...)
}

func summarizeArgs(args map[string]any) map[string]any {
	if len(args) == 0 {
		return nil
	}
	out := make(map[string]any, len(args))
	for k, v := range args {
		if s, ok := v.(string); ok && len(s) > maxLoggedArgLen {
			out[k] = s[:maxLoggedArgLen] + "..."
			continue
		}
		out[k] = v
	}
	return out
}

func normalizeToolArgs(toolName string, args map[string]any) map[string]any {
	if len(args) == 0 {
		return args
	}
	switch toolName {
	case "run_code":
		if script, _ := args["script"].(string); strings.TrimSpace(script) == "" {
			if code, _ := args["code"].(string); strings.TrimSpace(code) != "" {
				cloned := maps.Clone(args)
				cloned["script"] = code
				return cloned
			}
		}
	case "bash":
		if cmd, _ := args["command"].(string); strings.TrimSpace(cmd) == "" {
			if cmdLine, _ := args["CommandLine"].(string); strings.TrimSpace(cmdLine) != "" {
				cloned := maps.Clone(args)
				cloned["command"] = cmdLine
				return cloned
			}
		}
	}
	return args
}

func marshalSchema(base map[string]any) json.RawMessage {
	schema := maps.Clone(base)
	if schema == nil {
		schema = map[string]any{"type": "object"}
	}
	raw, _ := json.Marshal(schema)
	return raw
}
