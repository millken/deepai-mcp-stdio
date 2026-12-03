package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/millken/deepai-gemini-app/internal/config"
	"github.com/millken/deepai-gemini-app/internal/mcpbridge"
)

const version = "0.1.0"

type workspaceFlags []string

func (w *workspaceFlags) String() string { return strings.Join(*w, ",") }
func (w *workspaceFlags) Set(v string) error {
	*w = append(*w, v)
	return nil
}

func main() {
	// Stdio MCP 协议严格占用 stdout 传输 JSON-RPC，所有日志必须输出到 stderr。
	slog.SetDefault(slog.New(slog.NewTextHandler(os.Stderr, nil)))

	var (
		cfgPath     string
		listenUnix  string
		connectSock string
		readOnly    bool
		trustLocal  bool
		noWrite     bool
		noExec      bool
		workspaces  workspaceFlags
	)
	flag.StringVar(&cfgPath, "config", "", "optional YAML config file (reuses workspaces & scrub_secret_envs)")
	flag.StringVar(&listenUnix, "listen-unix", "", "run as a resident local daemon listening on this Unix socket path")
	flag.StringVar(&connectSock, "connect", "", "stateless stdio proxy connecting to a running --listen-unix daemon socket")
	flag.Var(&workspaces, "workspace", "workspace mapping '[name=]path' (repeatable; defaults to cwd when --config is omitted)")
	flag.BoolVar(&readOnly, "readonly", false, "expose only read-only tools (read_file/glob/grep/code_map/git_status_diff + readonly run_code)")
	flag.BoolVar(&trustLocal, "trust-local", false, "set destructiveHint=false on bridged tools to reduce client confirmation prompts (server guardrails stay active)")
	flag.BoolVar(&noWrite, "no-write", false, "disable file writes and git_commit_push for CLI --workspace entries")
	flag.BoolVar(&noExec, "no-exec", false, "disable bash/git_commit_push/pr_create for CLI --workspace entries")
	flag.Parse()

	listenUnix = config.ExpandHome(strings.TrimSpace(listenUnix))
	connectSock = config.ExpandHome(strings.TrimSpace(connectSock))
	if listenUnix != "" && connectSock != "" {
		slog.Error("--listen-unix and --connect are mutually exclusive")
		os.Exit(2)
	}

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	if connectSock != "" {
		if err := mcpbridge.ConnectUnixStdio(ctx, connectSock, os.Stdin, os.Stdout); err != nil && !errors.Is(err, context.Canceled) {
			slog.Error("stdio proxy exited with error", "err", err)
			os.Exit(1)
		}
		return
	}

	poolCfg, ctxWindow, cfgTrustLocal, toolLogFile, err := buildPoolConfig(cfgPath, workspaces, !noWrite, !noExec)
	if err != nil {
		slog.Error("invalid configuration", "err", err)
		os.Exit(1)
	}

	toolLogger, toolLogCloser, err := mcpbridge.OpenToolLogger(toolLogFile)
	if err != nil {
		slog.Error("open tool logger", "err", err)
		os.Exit(1)
	}
	if toolLogCloser != nil {
		defer func() { _ = toolLogCloser.Close() }()
	}

	pool := mcpbridge.NewSessionPool(poolCfg)
	pool.StartJanitor(ctx)

	catalog := append(mcpbridge.DefaultCatalogTools(), mcpbridge.ExecCatalogTools()...)
	serverName := "deepai-local"
	if readOnly {
		serverName = "deepai-local-readonly"
	}

	epCfg := mcpbridge.EndpointConfig{
		ServerName:    serverName,
		Version:       version,
		ReadOnly:      readOnly,
		TrustLocal:    trustLocal || cfgTrustLocal,
		ContextWindow: ctxWindow,
		DefaultSub:    "local",
		Pool:          pool,
		CatalogTools:  catalog,
		ToolLogger:    toolLogger,
	}

	if listenUnix != "" {
		if err := mcpbridge.ServeUnix(ctx, listenUnix, epCfg); err != nil && ctx.Err() == nil {
			slog.Error("unix daemon exited with error", "err", err)
			os.Exit(1)
		}
		return
	}

	if err := mcpbridge.ServeStdio(ctx, epCfg); err != nil && ctx.Err() == nil {
		slog.Error("stdio server exited with error", "err", err)
		os.Exit(1)
	}
}

func buildPoolConfig(cfgPath string, wsFlags []string, allowWrite, allowExec bool) (mcpbridge.PoolConfig, int, bool, string, error) {
	if cfgPath != "" {
		cfg, err := config.LoadForStdio(config.ExpandHome(cfgPath))
		if err != nil {
			return mcpbridge.PoolConfig{}, 0, false, "", err
		}
		wsMap := make(map[string]mcpbridge.WorkspaceConfig, len(cfg.Workspaces))
		for name, ws := range cfg.Workspaces {
			wsMap[name] = mcpbridge.WorkspaceConfig{
				Name:       name,
				Root:       ws.Root,
				AllowWrite: ws.AllowWrite,
				AllowExec:  ws.AllowExec,
				DenyPaths:  ws.DenyPaths,
			}
		}
		return mcpbridge.PoolConfig{
			Workspaces:  wsMap,
			DefaultWS:   cfg.DefaultWorkspace,
			IdleTTL:     cfg.Server.SessionIdleTTL,
			MaxOutBytes: cfg.Server.MaxOutputBytes,
			Scrubber:    mcpbridge.NewScrubber(cfg.ScrubSecretEnvs),
			ExtraTools:  mcpbridge.WorkspaceExecTools,
		}, cfg.Server.ContextWindow, cfg.TrustLocal, cfg.Log.ToolCallsFile, nil
	}

	if len(wsFlags) == 0 {
		cwd, err := os.Getwd()
		if err != nil {
			return mcpbridge.PoolConfig{}, 0, false, "", err
		}
		wsFlags = []string{cwd}
	}

	wsMap := make(map[string]mcpbridge.WorkspaceConfig, len(wsFlags))
	defaultWS := ""
	defaultDeny := []string{".env", ".env.*", "*.pem", "*.key", ".git/config"}

	for _, raw := range wsFlags {
		name, path, hasEq := strings.Cut(raw, "=")
		if !hasEq {
			path = name
			name = filepath.Base(filepath.Clean(path))
		}
		name = strings.TrimSpace(name)
		absPath, err := filepath.Abs(config.ExpandHome(strings.TrimSpace(path)))
		if err != nil {
			return mcpbridge.PoolConfig{}, 0, false, "", fmt.Errorf("workspace %q: %w", raw, err)
		}
		if resolved, err := filepath.EvalSymlinks(absPath); err == nil {
			absPath = resolved
		}
		wsMap[name] = mcpbridge.WorkspaceConfig{
			Name:       name,
			Root:       absPath,
			AllowWrite: allowWrite,
			AllowExec:  allowExec,
			DenyPaths:  defaultDeny,
		}
		if defaultWS == "" {
			defaultWS = name
		}
	}

	return mcpbridge.PoolConfig{
		Workspaces:  wsMap,
		DefaultWS:   defaultWS,
		IdleTTL:     30 * time.Minute,
		MaxOutBytes: 50 * 1024,
		Scrubber:    mcpbridge.NewScrubber([]string{"GH_TOKEN"}),
		ExtraTools:  mcpbridge.WorkspaceExecTools,
	}, 128000, false, "", nil
}
