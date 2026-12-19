package mcpbridge

import (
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
	if !strings.Contains(msg, "Subject: [deepai-workflow] ok zi-831  injected (wf_123)\r\n") {
		t.Fatalf("subject header not sanitized or missing:\n%s", msg)
	}
	if !strings.Contains(msg, "https://github.com/dnsoa/zig-render/pull/73") {
		t.Fatalf("missing PR URL in body:\n%s", msg)
	}
	if !strings.Contains(msg, "Log: /tmp/wf_123.log") {
		t.Fatalf("missing log path in body:\n%s", msg)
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
