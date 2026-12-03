package main

import (
	"context"
	"crypto/subtle"
	"database/sql"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"golang.org/x/crypto/bcrypt"
	_ "modernc.org/sqlite"

	"github.com/millken/deepai-gemini-app/internal/config"
	"github.com/millken/deepai-gemini-app/internal/mcpbridge"
	"github.com/millken/deepai-gemini-app/internal/oauth"
)

const version = "0.1.0"

func main() {
	if len(os.Args) < 2 {
		usage()
		os.Exit(2)
	}

	var err error
	switch os.Args[1] {
	case "serve":
		err = runServe(os.Args[2:])
	case "hash-password":
		err = runHashPassword(os.Args[2:])
	default:
		usage()
		os.Exit(2)
	}

	if err != nil {
		slog.Error("command failed", "err", err)
		os.Exit(1)
	}
}

func usage() {
	fmt.Fprintf(os.Stderr, "Usage:\n  deepai-gemini-app serve --config <path>\n  deepai-gemini-app hash-password --password <plain>\n")
}

func runHashPassword(args []string) error {
	fs := flag.NewFlagSet("hash-password", flag.ExitOnError)
	plain := fs.String("password", "", "plaintext password to hash with bcrypt")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *plain == "" {
		return errors.New("--password is required")
	}
	hash, err := bcrypt.GenerateFromPassword([]byte(*plain), bcrypt.DefaultCost)
	if err != nil {
		return err
	}
	fmt.Println(string(hash))
	return nil
}

func runServe(args []string) error {
	fs := flag.NewFlagSet("serve", flag.ExitOnError)
	cfgPath := fs.String("config", "config.yaml", "path to YAML config file")
	if err := fs.Parse(args); err != nil {
		return err
	}

	cfg, err := config.Load(*cfgPath)
	if err != nil {
		return err
	}

	toolLogger, toolLogCloser, err := mcpbridge.OpenToolLogger(cfg.Log.ToolCallsFile)
	if err != nil {
		return err
	}
	if toolLogCloser != nil {
		defer func() { _ = toolLogCloser.Close() }()
	}

	passwordHash := strings.TrimSpace(os.Getenv(cfg.OAuth.PasswordHashEnv))
	if passwordHash == "" {
		return fmt.Errorf("env %q is empty; generate one with `deepai-gemini-app hash-password`", cfg.OAuth.PasswordHashEnv)
	}
	totpSecret := strings.TrimSpace(os.Getenv(cfg.OAuth.TOTPSecretEnv))

	if dir := filepath.Dir(cfg.OAuth.DBPath); dir != "" && dir != "." {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			return fmt.Errorf("create db dir: %w", err)
		}
	}
	db, err := sql.Open("sqlite", cfg.OAuth.DBPath)
	if err != nil {
		return fmt.Errorf("open sqlite: %w", err)
	}
	db.SetMaxOpenConns(1)
	defer func() { _ = db.Close() }()

	authSrv, err := oauth.NewServer(db, oauth.Config{
		Issuer:                  cfg.Server.PublicBaseURL,
		ResourceURL:             cfg.Server.PublicBaseURL + "/mcp",
		ScopesSupported:         []string{"mcp:read", "mcp:write"},
		AllowedRedirectPrefixes: cfg.OAuth.AllowedRedirectPrefixes,
		AccessTokenTTL:          cfg.OAuth.AccessTokenTTL,
		RefreshTokenTTL:         cfg.OAuth.RefreshTokenTTL,
		AuthCodeTTL:             cfg.OAuth.AuthCodeTTL,
		VerifyUser: func(_ context.Context, username, password, totp string) (string, bool) {
			if subtle.ConstantTimeCompare([]byte(username), []byte(cfg.OAuth.Username)) != 1 {
				return "", false
			}
			if bcrypt.CompareHashAndPassword([]byte(passwordHash), []byte(password)) != nil {
				return "", false
			}
			if totpSecret != "" && !oauth.VerifyTOTP(totpSecret, totp, time.Now()) {
				return "", false
			}
			return cfg.OAuth.Username, true
		},
	})
	if err != nil {
		return err
	}

	workspaces := make(map[string]mcpbridge.WorkspaceConfig, len(cfg.Workspaces))
	for name, ws := range cfg.Workspaces {
		workspaces[name] = mcpbridge.WorkspaceConfig{
			Name:       name,
			Root:       ws.Root,
			AllowWrite: ws.AllowWrite,
			AllowExec:  ws.AllowExec,
			DenyPaths:  ws.DenyPaths,
		}
	}

	pool := mcpbridge.NewSessionPool(mcpbridge.PoolConfig{
		Workspaces:  workspaces,
		DefaultWS:   cfg.DefaultWorkspace,
		IdleTTL:     cfg.Server.SessionIdleTTL,
		MaxOutBytes: cfg.Server.MaxOutputBytes,
		Scrubber:    mcpbridge.NewScrubber(cfg.ScrubSecretEnvs),
		ExtraTools:  mcpbridge.WorkspaceExecTools,
	})

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	pool.StartJanitor(ctx)

	catalog := append(mcpbridge.DefaultCatalogTools(), mcpbridge.ExecCatalogTools()...)

	mux := http.NewServeMux()
	authSrv.RegisterRoutes(mux)
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("ok\n"))
	})

	readonlyHandler := mcpbridge.NewStreamableHandler(mcpbridge.EndpointConfig{
		ServerName:    "deepai-readonly",
		Version:       version,
		ReadOnly:      true,
		ContextWindow: cfg.Server.ContextWindow,
		Pool:          pool,
		CatalogTools:  catalog,
		ToolLogger:    toolLogger,
	})
	fullHandler := mcpbridge.NewStreamableHandler(mcpbridge.EndpointConfig{
		ServerName:    "deepai",
		Version:       version,
		ReadOnly:      false,
		ContextWindow: cfg.Server.ContextWindow,
		Pool:          pool,
		CatalogTools:  catalog,
		ToolLogger:    toolLogger,
	})

	mux.Handle("/mcp/readonly", authSrv.RequireBearer("mcp:read", readonlyHandler))
	mux.Handle("/mcp", authSrv.RequireBearer("mcp:write", fullHandler))

	srv := &http.Server{
		Addr:              cfg.Server.Listen,
		Handler:           mux,
		ReadHeaderTimeout: 10 * time.Second,
	}

	shutErrCh := make(chan error, 1)
	stopDone := make(chan struct{})
	go func() {
		select {
		case <-ctx.Done():
			shutCtx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
			defer cancel()
			shutErrCh <- srv.Shutdown(shutCtx)
		case <-stopDone:
			shutErrCh <- nil
		}
	}()

	slog.Info("deepai-gemini-app listening", "addr", cfg.Server.Listen, "public_base_url", cfg.Server.PublicBaseURL)
	err = srv.ListenAndServe()
	close(stopDone)
	shutErr := <-shutErrCh
	if err != nil && !errors.Is(err, http.ErrServerClosed) {
		return err
	}
	return shutErr
}
