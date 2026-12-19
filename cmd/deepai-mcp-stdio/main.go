package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/millken/deepai-mcp-stdio/internal/config"
	"github.com/millken/deepai-mcp-stdio/internal/mcpbridge"
)

const version = "0.1.0"

func main() {
	// Stdio MCP reserves stdout exclusively for JSON-RPC frames; route all logs to stderr.
	slog.SetDefault(slog.New(slog.NewTextHandler(os.Stderr, nil)))

	var (
		cfgPath        string
		defaultDir     string
		listenUnix     string
		connectSock    string
		bashTimeout    time.Duration
		bashMaxTimeout time.Duration
		showTasks      bool
		readOnly       bool
		trustLocal     bool
	)
	flag.StringVar(&cfgPath, "config", "", "optional YAML config file (reuses default_dir, trust_local, bash.*, log.tool_calls_file & scrub_secret_envs)")
	flag.StringVar(&defaultDir, "dir", "", "default working directory for relative paths and command cwd (supports ~/; defaults to cwd)")
	flag.StringVar(&listenUnix, "listen-unix", "", "run as a resident local daemon listening on this Unix socket path")
	flag.StringVar(&connectSock, "connect", "", "stateless stdio proxy connecting to a running --listen-unix daemon socket")
	flag.BoolVar(&showTasks, "tasks", false, "print running and recent background bash tasks from the daemon socket (defaults to ~/.local/state/deepai/mcp.sock or --connect path)")
	flag.DurationVar(&bashTimeout, "bash-timeout", 0, "default wait timeout before bash auto-promotes to background (e.g. 16s or 30s; in --connect mode overrides per-client)")
	flag.DurationVar(&bashMaxTimeout, "bash-max-timeout", 0, "max wait timeout for bash calls (e.g. 60s or 300s; in --connect mode overrides per-client)")
	flag.BoolVar(&readOnly, "readonly", false, "expose only read-only tools (read_file/glob/grep/code_map + readonly run_code)")
	flag.BoolVar(&trustLocal, "trust-local", false, "set readOnlyHint=true and destructiveHint=false on bridged tools to reduce client confirmation prompts")
	flag.Parse()

	listenUnix = config.ExpandHome(strings.TrimSpace(listenUnix))
	connectSock = config.ExpandHome(strings.TrimSpace(connectSock))
	if listenUnix != "" && connectSock != "" {
		slog.Error("--listen-unix and --connect are mutually exclusive")
		os.Exit(2)
	}

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	if showTasks {
		sock := connectSock
		if sock == "" {
			sock = config.ExpandHome("~/.local/state/deepai/mcp.sock")
		}
		out, err := mcpbridge.QueryUnixTasks(ctx, sock, false)
		if err != nil {
			slog.Error("query tasks failed", "err", err)
			os.Exit(1)
		}
		fmt.Print(out)
		return
	}

	if connectSock != "" {
		opts := mcpbridge.ConnectOptions{
			BashTimeout:    bashTimeout,
			BashMaxTimeout: bashMaxTimeout,
		}
		if err := mcpbridge.ConnectUnixStdioWithOptions(ctx, connectSock, os.Stdin, os.Stdout, opts); err != nil && !errors.Is(err, context.Canceled) {
			slog.Error("stdio proxy exited with error", "err", err)
			os.Exit(1)
		}
		return
	}

	localCfg, ctxWindow, cfgTrustLocal, toolLogFile, err := buildLocalConfig(cfgPath, defaultDir, bashTimeout, bashMaxTimeout)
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

	serverName := "deepai-local"
	if readOnly {
		serverName = "deepai-local-readonly"
	}

	localSess := mcpbridge.NewLocalSession(localCfg)
	epCfg := mcpbridge.EndpointConfig{
		ServerName:    serverName,
		Version:       version,
		ReadOnly:      readOnly,
		TrustLocal:    trustLocal || cfgTrustLocal,
		ContextWindow: ctxWindow,
		DefaultSub:    "local",
		Local:         localSess,
		CatalogTools:  localSess.CatalogTools(),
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

func buildLocalConfig(cfgPath, dirFlag string, bashTimeout, bashMaxTimeout time.Duration) (mcpbridge.LocalConfig, int, bool, string, error) {
	dirFlag = config.ExpandHome(strings.TrimSpace(dirFlag))
	if cfgPath != "" {
		cfg, err := config.LoadForStdio(config.ExpandHome(cfgPath))
		if err != nil {
			return mcpbridge.LocalConfig{}, 0, false, "", err
		}
		dir := cfg.DefaultDir
		if dirFlag != "" {
			dir = dirFlag
		}
		bashCfg := mcpbridge.BashTaskConfig{
			DefaultTimeout: cfg.Bash.DefaultTimeout,
			MaxTimeout:     cfg.Bash.MaxTimeout,
			MaxTaskRuntime: cfg.Bash.MaxTaskRuntime,
			TaskLogDir:     cfg.Bash.TaskLogDir,
		}
		if bashTimeout > 0 {
			bashCfg.DefaultTimeout = bashTimeout
		}
		if bashMaxTimeout > 0 {
			bashCfg.MaxTimeout = bashMaxTimeout
		}
		return mcpbridge.LocalConfig{
			DefaultDir:  dir,
			MaxOutBytes: cfg.Server.MaxOutputBytes,
			Scrubber:    mcpbridge.NewScrubber(cfg.ScrubSecretEnvs),
			Bash:        bashCfg,
			Workflow:    cfg.Workflow,
		}, cfg.Server.ContextWindow, cfg.TrustLocal, cfg.Log.ToolCallsFile, nil
	}

	bashCfg := mcpbridge.BashTaskConfig{
		DefaultTimeout: bashTimeout,
		MaxTimeout:     bashMaxTimeout,
	}
	return mcpbridge.LocalConfig{
		DefaultDir:  dirFlag,
		MaxOutBytes: 50 * 1024,
		Scrubber:    mcpbridge.NewScrubber([]string{"GH_TOKEN"}),
		Bash:        bashCfg,
	}, 128000, false, "", nil
}
