package mcpbridge

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/millken/deepai-gemini-app/internal/config"
)

func TestLocalSessionDirectPathsAndNoGuardrails(t *testing.T) {
	dirA := t.TempDir()
	dirB := t.TempDir()

	envFile := filepath.Join(dirA, ".env")
	if err := os.WriteFile(envFile, []byte("APP_MODE=dev\n"), 0o600); err != nil {
		t.Fatalf("write .env: %v", err)
	}
	otherFile := filepath.Join(dirB, "note.txt")
	if err := os.WriteFile(otherFile, []byte("alpha\nbeta\n"), 0o600); err != nil {
		t.Fatalf("write note.txt: %v", err)
	}

	t.Setenv("TEST_LOCAL_SECRET", "super-secret-local-999")
	sess := NewLocalSession(LocalConfig{
		DefaultDir: dirA,
		Scrubber:   NewScrubber([]string{"TEST_LOCAL_SECRET"}),
	})

	// 1. Can read .env directly (deny_paths removed) using relative path against default_dir.
	res, err := sess.Execute(context.Background(), "read_file", map[string]any{"path": ".env"}, false, 128000)
	if err != nil || !strings.Contains(res.Content, "APP_MODE=dev") {
		t.Fatalf("read .env failed: err=%v content=%q", err, res.Content)
	}

	// 2. Can read & edit arbitrary absolute path outside default_dir.
	res, err = sess.Execute(context.Background(), "read_file", map[string]any{"path": otherFile}, false, 128000)
	if err != nil || !strings.Contains(res.Content, "alpha") {
		t.Fatalf("read outside default_dir failed: err=%v content=%q", err, res.Content)
	}
	res, err = sess.Execute(context.Background(), "edit_file", map[string]any{
		"path":       otherFile,
		"old_string": "alpha",
		"new_string": "ALPHA",
	}, false, 128000)
	if err != nil {
		t.Fatalf("edit outside default_dir failed: %v", err)
	}
	got, _ := os.ReadFile(otherFile)
	if !strings.Contains(string(got), "ALPHA") {
		t.Fatalf("note.txt not updated: %q", string(got))
	}

	// 3. bash supports custom cwd, allows previously-blocked shell syntax, and scrubs secrets.
	res, err = sess.Execute(context.Background(), "bash", map[string]any{
		"cwd":     dirB,
		"command": "pwd && echo $TEST_LOCAL_SECRET",
	}, false, 128000)
	if err != nil {
		t.Fatalf("bash failed: %v", err)
	}
	if strings.Contains(res.Content, "super-secret-local-999") {
		t.Fatalf("secret leaked in local bash output: %q", res.Content)
	}
	if !strings.Contains(res.Content, "[REDACTED:TEST_LOCAL_SECRET]") {
		t.Fatalf("expected scrubbed marker, got: %q", res.Content)
	}
}

func TestLocalUnixDaemonSchemaAndPersistence(t *testing.T) {
	dir := t.TempDir()
	filePath := filepath.Join(dir, "demo.txt")
	if err := os.WriteFile(filePath, []byte("v1\n"), 0o600); err != nil {
		t.Fatalf("write demo.txt: %v", err)
	}

	sockPath := newShortSocketPath(t)
	ctx, cancel := context.WithCancel(context.Background())
	errCh := make(chan error, 1)
	go func() {
		errCh <- ServeUnix(ctx, sockPath, EndpointConfig{
			ServerName:   "deepai-local",
			Version:      "0.1.0",
			TrustLocal:   true,
			DefaultSub:   "local",
			Local:        NewLocalSession(LocalConfig{DefaultDir: dir}),
			CatalogTools: LocalCatalogTools(),
		})
	}()
	t.Cleanup(func() {
		cancel()
		if err := <-errCh; err != nil {
			t.Errorf("ServeUnix error: %v", err)
		}
	})
	if err := waitUnixDaemonReady(ctx, sockPath); err != nil {
		t.Fatalf("daemon not ready: %v", err)
	}

	resps1 := runStdioSession(t, sockPath, []map[string]any{
		{"jsonrpc": "2.0", "id": 1, "method": "tools/list"},
		{
			"jsonrpc": "2.0",
			"id":      2,
			"method":  "tools/call",
			"params": map[string]any{
				"name":      "read_file",
				"arguments": map[string]any{"path": filePath},
			},
		},
	})
	if len(resps1) != 2 {
		t.Fatalf("got %d responses, want 2", len(resps1))
	}
	rawList, _ := json.Marshal(resps1[0])
	listStr := string(rawList)
	for _, forbidden := range []string{`"workspace"`, `"git_status_diff"`, `"git_commit_push"`, `"pr_create"`} {
		if strings.Contains(listStr, forbidden) {
			t.Fatalf("local tools/list should not contain %s: %s", forbidden, listStr)
		}
	}

	// Second stdio process edits without re-reading (ReadTracker persists in daemon).
	resps2 := runStdioSession(t, sockPath, []map[string]any{
		{
			"jsonrpc": "2.0",
			"id":      3,
			"method":  "tools/call",
			"params": map[string]any{
				"name": "edit_file",
				"arguments": map[string]any{
					"path":       filePath,
					"old_string": "v1",
					"new_string": "v2",
				},
			},
		},
	})
	if len(resps2) != 1 || resps2[0]["error"] != nil {
		t.Fatalf("edit across restart failed: %+v", resps2)
	}
	got, _ := os.ReadFile(filePath)
	if strings.TrimSpace(string(got)) != "v2" {
		t.Fatalf("demo.txt = %q, want v2", string(got))
	}
}

func TestConfigLoadForStdioWithoutWorkspaces(t *testing.T) {
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "local.yaml")
	raw := "trust_local: true\ndefault_dir: " + dir + "\n"
	if err := os.WriteFile(cfgPath, []byte(raw), 0o600); err != nil {
		t.Fatalf("write config: %v", err)
	}
	cfg, err := config.LoadForStdio(cfgPath)
	if err != nil {
		t.Fatalf("LoadForStdio failed without workspaces: %v", err)
	}
	if !cfg.TrustLocal || cfg.DefaultDir == "" {
		t.Fatalf("unexpected config: %+v", cfg)
	}
}

func TestLocalArgAliases(t *testing.T) {
	dir := t.TempDir()
	sess := NewLocalSession(LocalConfig{DefaultDir: dir})

	// run_code accepts "code" as an alias for "script".
	res, err := sess.Execute(context.Background(), "run_code", map[string]any{
		"code": "return 40 + 2;",
	}, false, 128000)
	if err != nil || !strings.Contains(res.Content, "42") {
		t.Fatalf("run_code with code alias failed: err=%v status=%v content=%q error=%q", err, res.Status, res.Content, res.Error)
	}

	// bash accepts "CommandLine" as an alias for "command".
	res, err = sess.Execute(context.Background(), "bash", map[string]any{
		"CommandLine": "echo alias-ok",
	}, false, 128000)
	if err != nil || !strings.Contains(res.Content, "alias-ok") {
		t.Fatalf("bash with CommandLine alias failed: err=%v status=%v content=%q error=%q", err, res.Status, res.Content, res.Error)
	}

	// glob accepts "cwd" as an alias for "root" instead of falling back to defaultDir.
	subDir := t.TempDir()
	target := filepath.Join(subDir, "needle.txt")
	if err := os.WriteFile(target, []byte("ok\n"), 0o600); err != nil {
		t.Fatalf("write needle.txt: %v", err)
	}
	res, err = sess.Execute(context.Background(), "glob", map[string]any{
		"cwd":     subDir,
		"pattern": "**/*.txt",
	}, false, 128000)
	if err != nil || !strings.Contains(res.Content, target) {
		t.Fatalf("glob with cwd alias failed: err=%v status=%v content=%q error=%q", err, res.Status, res.Content, res.Error)
	}
}
