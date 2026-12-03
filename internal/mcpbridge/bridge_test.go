package mcpbridge

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/millken/deepai/pkg/models"
)

func setupTestPool(t *testing.T) (*SessionPool, string) {
	t.Helper()
	dir := t.TempDir()
	if resolved, err := filepath.EvalSymlinks(dir); err == nil {
		dir = resolved
	}
	if err := os.WriteFile(filepath.Join(dir, "hello.txt"), []byte("line1\nline2\n"), 0o644); err != nil {
		t.Fatalf("write hello.txt: %v", err)
	}
	if err := os.WriteFile(filepath.Join(dir, ".env"), []byte("SECRET=123\n"), 0o644); err != nil {
		t.Fatalf("write .env: %v", err)
	}

	pool := NewSessionPool(PoolConfig{
		Workspaces: map[string]WorkspaceConfig{
			"demo": {
				Name:       "demo",
				Root:       dir,
				AllowWrite: true,
				DenyPaths:  []string{".env", "*.pem"},
			},
		},
		DefaultWS:   "demo",
		IdleTTL:     time.Minute,
		MaxOutBytes: 4096,
		Scrubber:    NewScrubber(nil),
	})
	return pool, dir
}

func TestPathEscapeAndDenyList(t *testing.T) {
	pool, _ := setupTestPool(t)
	sess, err := pool.Acquire("u1", "demo")
	if err != nil {
		t.Fatalf("Acquire: %v", err)
	}

	if _, err := sess.Execute(context.Background(), "read_file", map[string]any{"path": "../etc/passwd"}, true, 64000); err == nil {
		t.Fatal("expected path escape error")
	}
	if _, err := sess.Execute(context.Background(), "read_file", map[string]any{"path": ".env"}, true, 64000); err == nil {
		t.Fatal("expected deny_paths error for .env")
	}
}

func TestReadTrackerAcrossCallsAndReadOnlyRunCode(t *testing.T) {
	pool, dir := setupTestPool(t)
	sess, err := pool.Acquire("u1", "demo")
	if err != nil {
		t.Fatalf("Acquire: %v", err)
	}

	res, err := sess.Execute(context.Background(), "edit_file", map[string]any{
		"path":       "hello.txt",
		"old_string": "line1",
		"new_string": "LINE1",
	}, false, 64000)
	if err == nil && res.Status != models.CallStatusFailed {
		t.Fatalf("expected edit_file before read_file to fail, got status=%s content=%q", res.Status, res.Content)
	}

	if _, err := sess.Execute(context.Background(), "read_file", map[string]any{"path": "hello.txt"}, false, 64000); err != nil {
		t.Fatalf("read_file: %v", err)
	}
	res, err = sess.Execute(context.Background(), "edit_file", map[string]any{
		"path":       "hello.txt",
		"old_string": "line1",
		"new_string": "LINE1",
	}, false, 64000)
	if err != nil || res.Status == models.CallStatusFailed {
		t.Fatalf("edit_file after read_file failed: err=%v res=%+v", err, res)
	}
	got, err := os.ReadFile(filepath.Join(dir, "hello.txt"))
	if err != nil || !strings.Contains(string(got), "LINE1") {
		t.Fatalf("unexpected hello.txt content: %q (err=%v)", string(got), err)
	}

	res, err = sess.Execute(context.Background(), "run_code", map[string]any{
		"script": `const r = await tools.read_file({path: "hello.txt"}); return r.text;`,
	}, true, 64000)
	if err != nil || res.Status == models.CallStatusFailed || !strings.Contains(res.Content, "LINE1") {
		t.Fatalf("readonly run_code read failed: err=%v res=%+v", err, res)
	}

	res, err = sess.Execute(context.Background(), "run_code", map[string]any{
		"script": `return await tools.write_file({path: "x.txt", content: "bad"});`,
	}, true, 64000)
	if err == nil && res.Status != models.CallStatusFailed {
		t.Fatalf("expected readonly run_code write_file to fail, got: %+v", res)
	}
}

func TestSecretScrubbing(t *testing.T) {
	pool, dir := setupTestPool(t)
	fakeTok := "ghp_1234567890abcdefghij1234567890"
	if err := os.WriteFile(filepath.Join(dir, "leak.txt"), []byte("token="+fakeTok+"\n"), 0o644); err != nil {
		t.Fatalf("write leak.txt: %v", err)
	}

	sess, err := pool.Acquire("u1", "demo")
	if err != nil {
		t.Fatalf("Acquire: %v", err)
	}
	res, err := sess.Execute(context.Background(), "read_file", map[string]any{"path": "leak.txt"}, true, 64000)
	if err != nil {
		t.Fatalf("read_file: %v", err)
	}
	if strings.Contains(res.Content, fakeTok) || !strings.Contains(res.Content, "[REDACTED:SECRET]") {
		t.Fatalf("secret was not scrubbed: %q", res.Content)
	}
}
