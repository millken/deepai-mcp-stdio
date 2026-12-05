package mcpbridge

import (
	"bufio"
	"context"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/millken/deepai/pkg/models"
)

func TestBashAutoPromoteWaitOffsetKillAndList(t *testing.T) {
	dir := t.TempDir()
	logDir := filepath.Join(dir, "task-logs")

	sess := NewLocalSession(LocalConfig{
		DefaultDir: dir,
		Bash: BashTaskConfig{
			DefaultTimeout: 120 * time.Millisecond,
			MaxTimeout:     5 * time.Second,
			MaxTaskRuntime: 30 * time.Second,
			TaskLogDir:     logDir,
		},
	})
	t.Cleanup(sess.Close)

	// 1. Command exceeding DefaultTimeout auto-promotes to background with command, cwd, elapsed, log_path.
	cmdStr := "echo STEP_ONE; sleep 0.35; echo STEP_TWO"
	res, err := sess.Execute(context.Background(), "bash", map[string]any{
		"command": cmdStr,
	}, false, 128000)
	if err != nil || res.Status == models.CallStatusFailed {
		t.Fatalf("bash auto-promote failed: err=%v res=%+v", err, res)
	}
	var running map[string]any
	if err := json.Unmarshal([]byte(res.Content), &running); err != nil {
		t.Fatalf("unmarshal running result: %v (%s)", err, res.Content)
	}
	taskID, _ := running["task_id"].(string)
	logPath, _ := running["log_path"].(string)
	if taskID == "" || running["status"] != "running" || logPath == "" || running["command"] != cmdStr || running["elapsed"] == "" {
		t.Fatalf("expected running background task metadata, got: %+v", running)
	}

	// 2. action="list" shows running count, command, elapsed, and last_line.
	listRes, err := sess.Execute(context.Background(), "bash", map[string]any{"action": "list"}, false, 128000)
	if err != nil || !strings.Contains(listRes.Content, taskID) || !strings.Contains(listRes.Content, `"running":1`) {
		t.Fatalf("bash list missing %s or running count: err=%v content=%s", taskID, err, listRes.Content)
	}

	// 3. action="wait" waits for completion and returns final exit_code + full output.
	waitRes, err := sess.Execute(context.Background(), "bash", map[string]any{
		"task_id": taskID,
		"action":  "wait",
		"timeout": 3.0,
	}, false, 128000)
	if err != nil || waitRes.Status == models.CallStatusFailed {
		t.Fatalf("bash wait failed: err=%v res=%+v", err, waitRes)
	}
	var done map[string]any
	if err := json.Unmarshal([]byte(waitRes.Content), &done); err != nil {
		t.Fatalf("unmarshal done result: %v", err)
	}
	if done["status"] != "completed" || done["exit_code"] != float64(0) {
		t.Fatalf("unexpected wait result: %+v", done)
	}
	if !strings.Contains(waitRes.Content, "STEP_ONE") || !strings.Contains(waitRes.Content, "STEP_TWO") {
		t.Fatalf("missing command output in wait result: %s", waitRes.Content)
	}

	// 4. Incremental log reading via offset=0 returns content and advancing next_offset.
	incRes, err := sess.Execute(context.Background(), "bash", map[string]any{
		"task_id": taskID,
		"action":  "status",
		"offset":  0.0,
	}, false, 128000)
	if err != nil {
		t.Fatalf("bash status with offset: %v", err)
	}
	var inc map[string]any
	_ = json.Unmarshal([]byte(incRes.Content), &inc)
	if !strings.Contains(inc["stdout"].(string), "STEP_TWO") || inc["next_offset"].(float64) <= 0 {
		t.Fatalf("unexpected incremental log response: %+v", inc)
	}

	// 5. Explicit background=true + action="kill" stops a long-running task.
	bgRes, err := sess.Execute(context.Background(), "bash", map[string]any{
		"command":    "sleep 30",
		"background": true,
	}, false, 128000)
	if err != nil {
		t.Fatalf("bash background start: %v", err)
	}
	var bg map[string]any
	_ = json.Unmarshal([]byte(bgRes.Content), &bg)
	bgID, _ := bg["task_id"].(string)
	if bgID == "" || bg["status"] != "running" {
		t.Fatalf("expected running background task, got: %+v", bg)
	}

	killRes, err := sess.Execute(context.Background(), "bash", map[string]any{
		"task_id": bgID,
		"action":  "kill",
	}, false, 128000)
	if err != nil {
		t.Fatalf("bash kill: %v", err)
	}
	if !strings.Contains(killRes.Content, `"status":"killed"`) {
		t.Fatalf("expected killed status, got: %s", killRes.Content)
	}
}

func TestUnixStdioStreamsProgressNotificationsAndTasksEndpoint(t *testing.T) {
	dir := t.TempDir()
	logPath := filepath.Join(dir, "tools.jsonl")
	logger, closer, err := OpenToolLogger(logPath)
	if err != nil {
		t.Fatalf("OpenToolLogger: %v", err)
	}
	defer func() { _ = closer.Close() }()

	sess := NewLocalSession(LocalConfig{
		DefaultDir: dir,
		Bash: BashTaskConfig{
			DefaultTimeout:   5 * time.Second,
			MaxTimeout:       10 * time.Second,
			TaskLogDir:       filepath.Join(dir, "tasks"),
			ProgressInterval: 60 * time.Millisecond,
		},
	})
	t.Cleanup(sess.Close)

	sockPath := newShortSocketPath(t)
	dCtx, dCancel := context.WithCancel(context.Background())
	dDone := make(chan error, 1)
	go func() {
		dDone <- ServeUnix(dCtx, sockPath, EndpointConfig{
			ServerName:   "deepai-local",
			Version:      "0.1.0",
			TrustLocal:   true,
			DefaultSub:   "local",
			Local:        sess,
			CatalogTools: LocalCatalogTools(),
			ToolLogger:   logger,
		})
	}()
	t.Cleanup(func() {
		dCancel()
		if err := <-dDone; err != nil {
			t.Errorf("ServeUnix error: %v", err)
		}
	})
	if err := waitUnixDaemonReady(dCtx, sockPath); err != nil {
		t.Fatalf("daemon not ready: %v", err)
	}

	inR, inW := io.Pipe()
	outR, outW := io.Pipe()
	pCtx, pCancel := context.WithCancel(context.Background())
	pDone := make(chan error, 1)
	go func() {
		pDone <- ConnectUnixStdioWithOptions(pCtx, sockPath, inR, outW, ConnectOptions{
			BashTimeout: 350 * time.Millisecond,
		})
		_ = outW.Close()
	}()
	t.Cleanup(func() {
		_ = inW.Close()
		pCancel()
		<-pDone
	})

	lines := make(chan string, 32)
	go func() {
		sc := bufio.NewScanner(outR)
		sc.Buffer(make([]byte, 64*1024), 1024*1024)
		for sc.Scan() {
			lines <- sc.Text()
		}
		close(lines)
	}()

	readLine := func() string {
		t.Helper()
		select {
		case line, ok := <-lines:
			if !ok {
				t.Fatal("stdout closed unexpectedly")
			}
			return line
		case <-time.After(5 * time.Second):
			t.Fatal("timed out waiting for JSON-RPC line")
			return ""
		}
	}

	// 1. initialize with clientInfo.name so --connect attaches X-DeepAI-Client.
	_, _ = io.WriteString(inW, `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-03-26","clientInfo":{"name":"test-ide","version":"1.0"}}}`+"\n")
	if line := readLine(); !strings.Contains(line, `"id":1`) {
		t.Fatalf("unexpected initialize response: %s", line)
	}

	// 2. Call bash with _meta.progressToken; expect streamed notifications/progress containing command + latest output.
	_, _ = io.WriteString(inW, `{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"bash","arguments":{"command":"echo BUILDING_STEP_1; sleep 2; echo DONE_BUILD"},"_meta":{"progressToken":"tok-build"}}}`+"\n")

	var sawProgress bool
	var finalLine string
	for {
		line := readLine()
		if strings.Contains(line, `"notifications/progress"`) {
			if !strings.Contains(line, `"tok-build"`) || !strings.Contains(line, "BUILDING_STEP_1") {
				t.Fatalf("progress notification missing token or command preview: %s", line)
			}
			sawProgress = true
			continue
		}
		if strings.Contains(line, `"id":2`) {
			finalLine = line
			break
		}
	}
	if !sawProgress {
		t.Fatalf("expected at least one streamed notifications/progress frame before final response (final=%s)", finalLine)
	}
	if !strings.Contains(finalLine, `\"running\"`) || !strings.Contains(finalLine, `\"task_id\"`) {
		t.Fatalf("expected per-client 350ms BashTimeout override to auto-promote task, got: %s", finalLine)
	}

	// 3. QueryUnixTasks (/tasks) reports the running command, elapsed duration, and last output line.
	textOut, err := QueryUnixTasks(dCtx, sockPath, false)
	if err != nil {
		t.Fatalf("QueryUnixTasks(text): %v", err)
	}
	if !strings.Contains(textOut, "running") || !strings.Contains(textOut, "BUILDING_STEP_1") || !strings.Contains(textOut, "ELAPSED") {
		t.Fatalf("unexpected /tasks text output:\n%s", textOut)
	}
	jsonOut, err := QueryUnixTasks(dCtx, sockPath, true)
	if err != nil {
		t.Fatalf("QueryUnixTasks(json): %v", err)
	}
	if !strings.Contains(jsonOut, `"running":1`) || !strings.Contains(jsonOut, `"elapsed":`) {
		t.Fatalf("unexpected /tasks JSON output: %s", jsonOut)
	}

	// 4. Tool call audit log recorded client="test-ide".
	_ = closer.Close()
	logBytes, err := os.ReadFile(logPath)
	if err != nil || !strings.Contains(string(logBytes), `"client":"test-ide"`) {
		t.Fatalf("expected client='test-ide' in tool call log, err=%v log=%s", err, string(logBytes))
	}
}
