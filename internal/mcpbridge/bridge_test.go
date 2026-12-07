package mcpbridge

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/millken/deepai/pkg/models"
)

func setupTestSession(t *testing.T) (*LocalSession, string) {
	t.Helper()
	dir := t.TempDir()
	if resolved, err := filepath.EvalSymlinks(dir); err == nil {
		dir = resolved
	}
	if err := os.WriteFile(filepath.Join(dir, "hello.txt"), []byte("line1\nline2\n"), 0o644); err != nil {
		t.Fatalf("write hello.txt: %v", err)
	}

	sess := NewLocalSession(LocalConfig{
		DefaultDir:  dir,
		MaxOutBytes: 4096,
		Scrubber:    NewScrubber(nil),
	})
	return sess, dir
}

func TestReadTrackerAcrossCallsAndReadOnlyRunCode(t *testing.T) {
	sess, dir := setupTestSession(t)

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
	sess, dir := setupTestSession(t)
	fakeTok := "ghp_" + "1234567890abcdefghij1234567890"
	if err := os.WriteFile(filepath.Join(dir, "leak.txt"), []byte("token="+fakeTok+"\n"), 0o644); err != nil {
		t.Fatalf("write leak.txt: %v", err)
	}

	res, err := sess.Execute(context.Background(), "read_file", map[string]any{"path": "leak.txt"}, true, 64000)
	if err != nil {
		t.Fatalf("read_file: %v", err)
	}
	if strings.Contains(res.Content, fakeTok) || !strings.Contains(res.Content, "[REDACTED:SECRET]") {
		t.Fatalf("secret was not scrubbed: %q", res.Content)
	}

	rcRes, err := sess.Execute(context.Background(), "run_code", map[string]any{
		"script": `const g = await tools.grep({pattern: "token="}); return g.data.matches[0].content.split("").join(" ");`,
	}, true, 64000)
	if err != nil {
		t.Fatalf("run_code grep: %v", err)
	}
	if strings.Contains(rcRes.Content, "g h p _") || !strings.Contains(rcRes.Content, "R E D A C T E D") {
		t.Fatalf("run_code leaked unscrubbed grep Data: %q", rcRes.Content)
	}

	bigSub := filepath.Join(dir, "many")
	if err := os.MkdirAll(bigSub, 0o755); err != nil {
		t.Fatal(err)
	}
	for i := range 120 {
		name := fmt.Sprintf("long_file_name_for_json_cap_check_%03d.txt", i)
		if err := os.WriteFile(filepath.Join(bigSub, name), []byte("x"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	globCapRes, err := sess.Execute(context.Background(), "glob", map[string]any{"root": "many", "pattern": "*.txt"}, true, 64000)
	if err != nil {
		t.Fatalf("glob cap: %v", err)
	}
	if len(globCapRes.Content) > 4096 {
		t.Fatalf("glob content len = %d, want <= 4096", len(globCapRes.Content))
	}
	var parsed any
	if err := json.Unmarshal([]byte(globCapRes.Content), &parsed); err != nil {
		t.Fatalf("capped glob output is invalid JSON: %v\ncontent=%s", err, globCapRes.Content)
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
	logToolCall(logger, "local", "claude-code", "run_code", true, map[string]any{
		"script": longScript,
	}, 12*time.Millisecond, 256, "", nil, "", "")
	logToolCall(logger, "local", "", "read_file", true, map[string]any{
		"path": "missing.go",
	}, 2*time.Millisecond, 0, "file not found", nil, "", "")
	logToolCall(logger, "local", "gemini-client", "bash", false, map[string]any{
		"command": "zig build test",
	}, 20*time.Second, 1200, "", context.DeadlineExceeded, "t_43", "running")

	if err := closer.Close(); err != nil {
		t.Fatalf("close logger: %v", err)
	}

	data, err := os.ReadFile(logPath)
	if err != nil {
		t.Fatalf("read log file: %v", err)
	}
	lines := strings.Split(strings.TrimSpace(string(data)), "\n")
	if len(lines) != 3 {
		t.Fatalf("expected 3 log lines, got %d: %s", len(lines), string(data))
	}

	var first map[string]any
	if err := json.Unmarshal([]byte(lines[0]), &first); err != nil {
		t.Fatalf("unmarshal line 0: %v", err)
	}
	if first["tool"] != "run_code" || first["client"] != "claude-code" || first["status"] != "ok" {
		t.Fatalf("unexpected first record: %+v", first)
	}
	if _, hasWS := first["workspace"]; hasWS {
		t.Fatalf("unexpected workspace key in log record: %+v", first)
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
	if _, hasWS := second["workspace"]; hasWS {
		t.Fatalf("unexpected workspace key in second record: %+v", second)
	}
	if _, hasClient := second["client"]; hasClient {
		t.Fatalf("expected empty client to be omitted: %+v", second)
	}

	var third map[string]any
	if err := json.Unmarshal([]byte(lines[2]), &third); err != nil {
		t.Fatalf("unmarshal line 2: %v", err)
	}
	if third["status"] != "canceled" || third["client_canceled"] != true || third["task_id"] != "t_43" || third["task_status"] != "running" {
		t.Fatalf("unexpected third record: %+v", third)
	}
	if third["cancel_reason"] != context.DeadlineExceeded.Error() {
		t.Fatalf("unexpected cancel_reason: %+v", third)
	}
}
