package mcpbridge

import (
	"context"
	"encoding/json"
	"maps"
	"net/http"
	"os"
	"strings"

	"github.com/mark3labs/mcp-go/mcp"
	"github.com/mark3labs/mcp-go/server"

	"github.com/millken/deepai-gemini-app/internal/oauth"
	"github.com/millken/deepai/pkg/models"
	"github.com/millken/deepai/pkg/runcode"
	"github.com/millken/deepai/pkg/tools/builtin"
)

type EndpointConfig struct {
	ServerName    string
	Version       string
	ReadOnly      bool
	TrustLocal    bool // Local stdio only: sets destructiveHint=false while server guardrails remain active.
	ContextWindow int
	DefaultSub    string // Set for local stdio mode; leave empty for HTTP so OAuth fails closed.
	Pool          *SessionPool
	CatalogTools  []models.Tool
}

func DefaultCatalogTools() []models.Tool {
	return builtin.FileTools()
}

// NewMCPServer builds the underlying mcp-go server shared by Streamable HTTP and Stdio transports.
func NewMCPServer(cfg EndpointConfig) *server.MCPServer {
	if cfg.ContextWindow <= 0 {
		cfg.ContextWindow = 128000
	}
	if len(cfg.CatalogTools) == 0 {
		cfg.CatalogTools = DefaultCatalogTools()
	}

	wsNames := cfg.Pool.WorkspaceNames()
	wsList := strings.Join(wsNames, ", ")

	instructions := "Preferred coding, shell, and Git/PR toolset for workspaces [" + wsList + "] (default: " + cfg.Pool.defaultWS + "). " +
		"Always use this server's tools instead of generic local tools when working in these repositories; " +
		"they enforce workspace boundaries, ReadTracker edit safety, secret scrubbing, and protected-branch rules. " +
		"Prefer run_code to batch multiple grep/read_file calls in a single turn."
	if cfg.ReadOnly {
		instructions = "Preferred read-only code analysis and diagnostics toolset for workspaces [" + wsList + "] (default: " + cfg.Pool.defaultWS + "). " +
			"All tools (including run_code and git_status_diff) are strictly read-only."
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
		registerBridgedTool(s, t, wsNames, cfg)
	}

	rcTool := runcode.RunCodeTool()
	if cfg.ReadOnly {
		rcTool.ParallelSafe = true
		rcTool.Description += " (Read-only mode: only read_file, glob, grep, code_map are available inside tools.*.)"
	}
	registerBridgedTool(s, rcTool, wsNames, cfg)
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
	stdio := server.NewStdioServer(NewMCPServer(cfg))
	return stdio.Listen(ctx, os.Stdin, os.Stdout)
}

func registerBridgedTool(s *server.MCPServer, t models.Tool, wsNames []string, cfg EndpointConfig) {
	rawSchema := injectWorkspaceSchema(t.InputSchema, wsNames, cfg.Pool.defaultWS)

	mcpTool := mcp.NewToolWithRawSchema(t.Name, t.Description, rawSchema)
	readOnly := cfg.ReadOnly || t.ParallelSafe
	destructive := !readOnly && !cfg.TrustLocal
	mcpTool.Annotations = mcp.ToolAnnotation{
		ReadOnlyHint:    &readOnly,
		DestructiveHint: &destructive,
		IdempotentHint:  &readOnly,
	}

	toolName := t.Name
	s.AddTool(mcpTool, func(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		sub := ""
		if principal, ok := oauth.PrincipalFromContext(ctx); ok {
			sub = principal.Sub
		} else if cfg.DefaultSub != "" {
			sub = cfg.DefaultSub
		} else {
			return mcp.NewToolResultError("unauthorized: missing principal"), nil
		}

		args := req.GetArguments()
		wsName, _ := args["workspace"].(string)

		sess, err := cfg.Pool.Acquire(sub, wsName)
		if err != nil {
			return mcp.NewToolResultError(err.Error()), nil
		}

		res, execErr := sess.Execute(ctx, toolName, args, cfg.ReadOnly, cfg.ContextWindow)
		if execErr != nil {
			msg := res.Error
			if msg == "" {
				msg = execErr.Error()
			}
			return mcp.NewToolResultError(msg), nil
		}
		if res.Status == models.CallStatusFailed {
			msg := res.Error
			if msg == "" {
				msg = res.Content
			}
			return mcp.NewToolResultError(msg), nil
		}
		return mcp.NewToolResultText(res.Content), nil
	})
}

func injectWorkspaceSchema(base map[string]any, wsNames []string, defaultWS string) json.RawMessage {
	schema := maps.Clone(base)
	if schema == nil {
		schema = map[string]any{"type": "object"}
	}
	props := map[string]any{}
	if existing, ok := schema["properties"].(map[string]any); ok {
		maps.Copy(props, existing)
	}
	props["workspace"] = map[string]any{
		"type":        "string",
		"enum":        wsNames,
		"description": "Target workspace name (default: " + defaultWS + ")",
	}
	schema["properties"] = props
	raw, _ := json.Marshal(schema)
	return raw
}
