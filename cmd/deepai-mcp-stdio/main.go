package main

import (
	"context"
	"errors"
	"flag"
	"log/slog"
	"os"
	"os/signal"
	"strings"
	"syscall"

	"github.com/millken/deepai-gemini-app/internal/config"
	"github.com/millken/deepai-gemini-app/internal/mcpbridge"
)

const version = "0.1.0"

func main() {
	// Stdio MCP reserves stdout exclusively for JSON-RPC frames; route all logs to stderr.
	slog.SetDefault(slog.New(slog.NewTextHandler(os.Stderr, nil)))

	var (
		cfgPath     string
		defaultDir  string
		listenUnix  string
		connectSock string
		readOnly    bool
		trustLocal  bool
	)
	flag.StringVar(&cfgPath, "config", "", "optional YAML config file (reuses default_dir, trust_local, log.tool_calls_file & scrub_secret_envs)")
	flag.StringVar(&defaultDir, "dir", "", "default working directory for relative paths and command cwd (supports ~/; defaults to cwd)")
	flag.StringVar(&listenUnix, "listen-unix", "", "run as a resident local daemon listening on this Unix socket path")
	flag.StringVar(&connectSock, "connect", "", "stateless stdio proxy connecting to a running --listen-unix daemon socket")
	flag.BoolVar(&readOnly, "readonly", false, "expose only read-only tools (read_file/glob/grep/code_map/git_status_diff + readonly run_code)")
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

	if connectSock != "" {
		if err := mcpbridge.ConnectUnixStdio(ctx, connectSock, os.Stdin, os.Stdout); err != nil && !errors.Is(err, context.Canceled) {
			slog.Error("stdio proxy exited with error", "err", err)
			os.Exit(1)
		}
		return
	}

	localCfg, ctxWindow, cfgTrustLocal, toolLogFile, err := buildLocalConfig(cfgPath, defaultDir)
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

	epCfg := mcpbridge.EndpointConfig{
		ServerName:    serverName,
		Version:       version,
		ReadOnly:      readOnly,
		TrustLocal:    trustLocal || cfgTrustLocal,
		ContextWindow: ctxWindow,
		DefaultSub:    "local",
		Local:         mcpbridge.NewLocalSession(localCfg),
		CatalogTools:  mcpbridge.LocalCatalogTools(),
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

func buildLocalConfig(cfgPath, dirFlag string) (mcpbridge.LocalConfig, int, bool, string, error) {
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
		return mcpbridge.LocalConfig{
			DefaultDir:  dir,
			MaxOutBytes: cfg.Server.MaxOutputBytes,
			Scrubber:    mcpbridge.NewScrubber(cfg.ScrubSecretEnvs),
		}, cfg.Server.ContextWindow, cfg.TrustLocal, cfg.Log.ToolCallsFile, nil
	}

	return mcpbridge.LocalConfig{
		DefaultDir:  dirFlag,
		MaxOutBytes: 50 * 1024,
		Scrubber:    mcpbridge.NewScrubber([]string{"GH_TOKEN"}),
	}, 128000, false, "", nil
}
