package mcpbridge

import (
	"context"
	"encoding/json"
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

func TestToolCallLogging(t *testing.T) {
	logPath := filepath.Join(t.TempDir(), "logs", "tools.jsonl")
	logger, closer, err := OpenToolLogger(logPath)
	if err != nil {
		t.Fatalf("OpenToolLogger: %v", err)
	}
	defer closer.Close()

	longScript := strings.Repeat("a", maxLoggedArgLen+50)
	logToolCall(logger, "local", "deepai", "run_code", true, map[string]any{
		"workspace": "deepai",
		"script":    longScript,
	}, 12*time.Millisecond, 256, "")
	logToolCall(logger, "local", "deepai", "read_file", true, map[string]any{
		"path": "missing.go",
	}, 2*time.Millisecond, 0, "file not found")

	if err := closer.Close(); err != nil {
		t.Fatalf("close logger: %v", err)
	}

	data, err := os.ReadFile(logPath)
	if err != nil {
		t.Fatalf("read log file: %v", err)
	}
	lines := strings.Split(strings.TrimSpace(string(data)), "\n")
	if len(lines) != 2 {
		t.Fatalf("expected 2 log lines, got %d: %s", len(lines), string(data))
	}

	var first map[string]any
	if err := json.Unmarshal([]byte(lines[0]), &first); err != nil {
		t.Fatalf("unmarshal line 0: %v", err)
	}
	if first["tool"] != "run_code" || first["workspace"] != "deepai" || first["status"] != "ok" {
		t.Fatalf("unexpected first record: %+v", first)
	}
	argsMap, _ := first["args"].(map[string]any)
	gotScript, _ := argsMap["script"].(string)
	if len(gotScript) != maxLoggedArgLen+3 || !strings.HasSuffix(gotScript, "...") {
		t.Fatalf("expected truncated script, got len=%d", len(gotScript))
	}

	var second map[string]any
	if err := json.Unmarshal([]byte(lines[1]), &second); err != nil {
		t.Fatalf("unmarshal line 1: %v", err)
	}
	if second["status"] != "error" || second["error"] != "file not found" {
		t.Fatalf("unexpected second record: %+v", second)
	}
}
