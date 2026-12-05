package mcpbridge

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/millken/deepai-gemini-app/internal/config"
	"github.com/millken/deepai/pkg/tools"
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

func TestConfigLoadHTTPAndStdio(t *testing.T) {
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "local.yaml")
	raw := "server:\n  public_base_url: https://mcp.example.com\ntrust_local: true\ndefault_dir: " + dir + "\n"
	if err := os.WriteFile(cfgPath, []byte(raw), 0o600); err != nil {
		t.Fatalf("write config: %v", err)
	}
	for _, loadFn := range []func(string) (*config.Config, error){config.LoadForStdio, config.Load} {
		cfg, err := loadFn(cfgPath)
		if err != nil {
			t.Fatalf("load config failed: %v", err)
		}
		if !cfg.TrustLocal || cfg.DefaultDir == "" {
			t.Fatalf("unexpected config: %+v", cfg)
		}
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

func TestLocalReadTrackerIsolatedPerGitRepo(t *testing.T) {
	base := t.TempDir()
	repoA := filepath.Join(base, "repoA")
	repoB := filepath.Join(base, "repoB")
	outsideDir := filepath.Join(base, "plain")

	initRepo := func(dir, fileName, content string) string {
		t.Helper()
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		run := func(args ...string) {
			cmd := exec.Command("git", args...)
			cmd.Dir = dir
			if out, err := cmd.CombinedOutput(); err != nil {
				t.Fatalf("git %v: %v\n%s", args, err, string(out))
			}
		}
		run("init", "-b", "main")
		run("config", "user.email", "test@example.com")
		run("config", "user.name", "Test")
		p := filepath.Join(dir, fileName)
		if err := os.WriteFile(p, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
		run("add", fileName)
		run("commit", "-m", "init")
		return p
	}

	fileA := initRepo(repoA, "a.txt", "a1\n")
	fileB := initRepo(repoB, "b.txt", "b1\n")
	if err := os.MkdirAll(outsideDir, 0o755); err != nil {
		t.Fatal(err)
	}
	plainFile := filepath.Join(outsideDir, "plain.txt")
	if err := os.WriteFile(plainFile, []byte("p1\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	sess := NewLocalSession(LocalConfig{DefaultDir: base})

	if sess.trackerForPath(fileA) == sess.trackerForPath(fileB) {
		t.Fatal("expected distinct ReadTrackers for repoA and repoB")
	}
	if sess.trackerForPath(fileA) == sess.trackerForPath(plainFile) {
		t.Fatal("expected distinct ReadTrackers for repoA and non-git plain dir")
	}

	// Modify fileA locally, then read fileA, fileB, and plainFile.
	if err := os.WriteFile(fileA, []byte("a1-dirty\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, p := range []string{fileA, fileB, plainFile} {
		if _, err := sess.Execute(context.Background(), "read_file", map[string]any{"path": p}, false, 128000); err != nil {
			t.Fatalf("read_file %s: %v", p, err)
		}
	}

	// 1. git checkout in repoA reverts fileA and marks LikelyGitRewrite ONLY on repoA's tracker.
	if _, err := sess.Execute(context.Background(), "bash", map[string]any{
		"cwd":     repoA,
		"command": "git checkout -- a.txt",
	}, false, 128000); err != nil {
		t.Fatalf("bash git checkout in repoA: %v", err)
	}

	assertStale := func(path string, wantGitRewrite bool) {
		t.Helper()
		err := sess.trackerForPath(path).CheckEdit(path)
		var stale *tools.StaleReadError
		if !errors.As(err, &stale) {
			t.Fatalf("CheckEdit(%s) = %v, want *tools.StaleReadError", path, err)
		}
		if stale.LikelyGitRewrite != wantGitRewrite {
			t.Fatalf("CheckEdit(%s) LikelyGitRewrite = %v, want %v", path, stale.LikelyGitRewrite, wantGitRewrite)
		}
	}

	assertStale(fileA, true)

	// External edits to fileB and plainFile must NOT inherit repoA's gitRewriteAt flag.
	if err := os.WriteFile(fileB, []byte("b1-external\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(plainFile, []byte("p1-external\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	assertStale(fileB, false)
	assertStale(plainFile, false)

	// 2. Re-read fileA and fileB, then run `git -C repoB checkout -- b.txt` from non-git base dir.
	for _, p := range []string{fileA, fileB} {
		if _, err := sess.Execute(context.Background(), "read_file", map[string]any{"path": p}, false, 128000); err != nil {
			t.Fatalf("re-read %s: %v", p, err)
		}
	}
	if _, err := sess.Execute(context.Background(), "bash", map[string]any{
		"cwd":     base,
		"command": "git -C repoB checkout -- b.txt",
	}, false, 128000); err != nil {
		t.Fatalf("bash git -C repoB checkout: %v", err)
	}
	assertStale(fileB, true)

	// External edit to fileA after re-reading must NOT inherit repoB's git -C checkout.
	if err := os.WriteFile(fileA, []byte("a1-external\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	assertStale(fileA, false)
}
