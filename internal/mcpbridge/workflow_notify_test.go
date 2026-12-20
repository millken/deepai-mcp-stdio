package mcpbridge

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/millken/deepai-mcp-stdio/internal/config"
)

func TestExtractPRURLs(t *testing.T) {
	in := "[log] Opened PR: https://github.com/dnsoa/zig-render/pull/73\n" +
		"dup https://github.com/dnsoa/zig-render/pull/73 and https://github.com/podto/zi-video/pull/5"
	got := extractPRURLs(in)
	if len(got) != 2 {
		t.Fatalf("got %d URLs: %v", len(got), got)
	}
	if got[0] != "https://github.com/dnsoa/zig-render/pull/73" || got[1] != "https://github.com/podto/zi-video/pull/5" {
		t.Fatalf("unexpected URLs: %v", got)
	}
}

func TestBuildWorkflowNotifyMessage(t *testing.T) {
	entry := workflowRunEntry{
		RunID:       "wf_123",
		Name:        "zi-831\r\ninjected",
		Status:      "ok",
		LogPath:     "/tmp/wf_123.log",
		SummaryPath: "/tmp/summary.json",
	}
	msg := string(buildWorkflowNotifyMessage("a@gmail.com", "b@gmail.com", "/repo", entry, []string{"https://github.com/dnsoa/zig-render/pull/73"}))
	if !strings.Contains(msg, "Subject: [deepai-events]\r\n") {
		t.Fatalf("expected fixed thread subject:\n%s", msg)
	}
	if !strings.Contains(msg, "In-Reply-To: <deepai-events-root@deepai.local>\r\n") {
		t.Fatalf("missing In-Reply-To thread header:\n%s", msg)
	}
	if !strings.Contains(msg, "[workflow] ok zi-831  injected (wf_123)\n") {
		t.Fatalf("missing sanitized workflow summary line:\n%s", msg)
	}
	if !strings.Contains(msg, "https://github.com/dnsoa/zig-render/pull/73") {
		t.Fatalf("missing PR URL in body:\n%s", msg)
	}
	if !strings.Contains(msg, "Log: /tmp/wf_123.log") {
		t.Fatalf("missing log path in body:\n%s", msg)
	}
}

func TestBuildBashTaskNotifyMessage(t *testing.T) {
	snap := bashTaskSnapshot{
		ID:       "t_42",
		Command:  "zig fmt --check src && zig build test",
		Dir:      "/Users/millken/repo",
		Status:   taskStatusCompleted,
		ExitCode: 0,
		LogPath:  "/tmp/t_42.log",
	}
	msg := string(buildBashTaskNotifyMessage("a@gmail.com", "b@gmail.com", snap, "all 32 tests passed"))
	if !strings.Contains(msg, "Subject: [deepai-events]\r\n") {
		t.Fatalf("expected fixed thread subject:\n%s", msg)
	}
	if !strings.Contains(msg, "References: <deepai-events-root@deepai.local>\r\n") {
		t.Fatalf("missing References thread header:\n%s", msg)
	}
	if !strings.Contains(msg, "[task] completed t_42 (exit=0)\n") {
		t.Fatalf("missing task summary line:\n%s", msg)
	}
	if !strings.Contains(msg, "all 32 tests passed") {
		t.Fatalf("missing log tail in body:\n%s", msg)
	}
}

func TestSendWorkflowNotify_Skips(t *testing.T) {
	var logs []string
	logf := func(s string) { logs = append(logs, s) }

	sendWorkflowNotify(config.WorkflowNotifyConfig{Enabled: false, To: "u@gmail.com"}, "/repo", workflowRunEntry{Status: "ok"}, logf)
	if len(logs) != 0 {
		t.Fatalf("expected no log when disabled, got %v", logs)
	}

	sendWorkflowNotify(config.WorkflowNotifyConfig{Enabled: true, To: "u@gmail.com", OnlyOnFailure: true}, "/repo", workflowRunEntry{Status: "ok"}, logf)
	if len(logs) != 0 {
		t.Fatalf("expected skip on success when OnlyOnFailure=true, got %v", logs)
	}

	t.Setenv("TEST_EMPTY_SMTP_PW", "")
	sendWorkflowNotify(config.WorkflowNotifyConfig{Enabled: true, To: "u@gmail.com", PasswordEnv: "TEST_EMPTY_SMTP_PW"}, "/repo", workflowRunEntry{Status: "failed"}, logf)
	if len(logs) != 1 || !strings.Contains(logs[0], "env TEST_EMPTY_SMTP_PW is empty") {
		t.Fatalf("expected empty env skip log, got %v", logs)
	}
}

func TestReadLogTail_Bounded(t *testing.T) {
	p := filepath.Join(t.TempDir(), "big.log")
	content := strings.Repeat("a", 2096) + strings.Repeat("b", 2000)
	if err := os.WriteFile(p, []byte(content), 0o600); err != nil {
		t.Fatalf("write: %v", err)
	}
	got := readLogTail(p, 2000)
	if len(got) != 2000 || strings.Contains(got, "a") {
		t.Fatalf("expected last 2000 bytes of 'b', got len=%d hasA=%v", len(got), strings.Contains(got, "a"))
	}
}
