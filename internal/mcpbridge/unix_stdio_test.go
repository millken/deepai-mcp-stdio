package mcpbridge

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func newShortSocketPath(t *testing.T) string {
	t.Helper()
	// macOS sockaddr_un.sun_path is capped at 104 bytes; t.TempDir() paths exceed that.
	dir, err := os.MkdirTemp("/tmp", "deepai-uds-*")
	if err != nil {
		t.Fatalf("MkdirTemp: %v", err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	return filepath.Join(dir, "mcp.sock")
}

func startTestUnixDaemon(t *testing.T, sess *LocalSession, trustLocal bool) string {
	t.Helper()
	sockPath := newShortSocketPath(t)
	ctx, cancel := context.WithCancel(context.Background())

	errCh := make(chan error, 1)
	go func() {
		errCh <- ServeUnix(ctx, sockPath, EndpointConfig{
			ServerName: "deepai-local",
			Version:    "0.1.0",
			TrustLocal: trustLocal,
			DefaultSub: "local",
			Local:      sess,
		})
	}()

	t.Cleanup(func() {
		cancel()
		if err := <-errCh; err != nil {
			t.Errorf("ServeUnix returned error: %v", err)
		}
	})

	if err := waitUnixDaemonReady(ctx, sockPath); err != nil {
		t.Fatalf("daemon did not become ready: %v", err)
	}
	return sockPath
}

func runStdioSession(t *testing.T, sockPath string, requests []map[string]any) []map[string]any {
	t.Helper()
	var inBuf, outBuf bytes.Buffer
	for _, req := range requests {
		b, err := json.Marshal(req)
		if err != nil {
			t.Fatalf("marshal request: %v", err)
		}
		inBuf.Write(b)
		inBuf.WriteByte('\n')
	}

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	if err := ConnectUnixStdio(ctx, sockPath, &inBuf, &outBuf); err != nil {
		t.Fatalf("ConnectUnixStdio failed: %v", err)
	}

	rawOut := strings.TrimSpace(outBuf.String())
	if rawOut == "" {
		return nil
	}
	lines := strings.Split(rawOut, "\n")
	resps := make([]map[string]any, 0, len(lines))
	for i, line := range lines {
		var m map[string]any
		if err := json.Unmarshal([]byte(line), &m); err != nil {
			t.Fatalf("response line %d is not valid single-line JSON: %v\nline=%q", i, err, line)
		}
		resps = append(resps, m)
	}
	return resps
}

func TestUnixDaemonPersistsReadTrackerAcrossStdioRestarts(t *testing.T) {
	sess, dir := setupTestSession(t)
	sockPath := startTestUnixDaemon(t, sess, true)

	fi, err := os.Lstat(sockPath)
	if err != nil {
		t.Fatalf("Lstat socket: %v", err)
	}
	if got := fi.Mode().Perm(); got != 0o600 {
		t.Fatalf("socket perm = %o, want 0600", got)
	}

	// Stdio process #1: initialize + notification (must emit 0 lines) + tools/list + read_file, then disconnect (EOF).
	resps1 := runStdioSession(t, sockPath, []map[string]any{
		{
			"jsonrpc": "2.0",
			"id":      1,
			"method":  "initialize",
			"params": map[string]any{
				"protocolVersion": "2025-03-26",
				"clientInfo":      map[string]any{"name": "gemini-desktop", "version": "1.0"},
			},
		},
		{
			"jsonrpc": "2.0",
			"method":  "notifications/initialized",
		},
		{
			"jsonrpc": "2.0",
			"id":      2,
			"method":  "tools/list",
		},
		{
			"jsonrpc": "2.0",
			"id":      3,
			"method":  "tools/call",
			"params": map[string]any{
				"name":      "read_file",
				"arguments": map[string]any{"path": "hello.txt"},
			},
		},
	})
	if len(resps1) != 3 {
		t.Fatalf("session #1 got %d responses, want 3 (notification must not emit output): %+v", len(resps1), resps1)
	}
	raw1, _ := json.Marshal(resps1)
	if !strings.Contains(string(raw1), `"destructiveHint":false`) ||
		!strings.Contains(string(raw1), `"idempotentHint":true`) ||
		!strings.Contains(string(raw1), `"openWorldHint":false`) {
		t.Fatalf("expected trust_local annotations in tools/list: %s", string(raw1))
	}

	// Stdio process #2: fresh connection calls edit_file WITHOUT re-reading hello.txt;
	// succeeds because ReadTracker state lives in the resident daemon's LocalSession.
	resps2 := runStdioSession(t, sockPath, []map[string]any{
		{
			"jsonrpc": "2.0",
			"id":      10,
			"method":  "initialize",
			"params": map[string]any{
				"protocolVersion": "2025-03-26",
				"clientInfo":      map[string]any{"name": "gemini-desktop", "version": "1.0"},
			},
		},
		{
			"jsonrpc": "2.0",
			"id":      11,
			"method":  "tools/call",
			"params": map[string]any{
				"name": "edit_file",
				"arguments": map[string]any{
					"path":       "hello.txt",
					"old_string": "line1",
					"new_string": "PERSISTED_ACROSS_STDIO_RESTART",
				},
			},
		},
	})
	if len(resps2) != 2 {
		t.Fatalf("session #2 got %d responses, want 2: %+v", len(resps2), resps2)
	}
	for _, r := range resps2 {
		if r["error"] != nil {
			t.Fatalf("unexpected RPC error in session #2: %+v", r)
		}
		if resObj, ok := r["result"].(map[string]any); ok && resObj["isError"] == true {
			t.Fatalf("edit_file failed across stdio restart: %+v", r)
		}
	}

	gotBytes, err := os.ReadFile(filepath.Join(dir, "hello.txt"))
	if err != nil {
		t.Fatalf("read hello.txt: %v", err)
	}
	if !strings.Contains(string(gotBytes), "PERSISTED_ACROSS_STDIO_RESTART") {
		t.Fatalf("hello.txt was not updated: %q", string(gotBytes))
	}
}

func TestUnixStdioLargePayloadAndConcurrentCalls(t *testing.T) {
	sess, dir := setupTestSession(t)
	sockPath := startTestUnixDaemon(t, sess, true)

	// 1. Payload > 64 KiB (exceeds Go bufio.Scanner default MaxScanTokenSize).
	largeContent := strings.Repeat("0123456789abcdef", 8*1024) // 128 KiB
	resps := runStdioSession(t, sockPath, []map[string]any{
		{
			"jsonrpc": "2.0",
			"id":      1,
			"method":  "tools/call",
			"params": map[string]any{
				"name": "write_file",
				"arguments": map[string]any{
					"path":    "large.txt",
					"content": largeContent,
				},
			},
		},
	})
	if len(resps) != 1 || resps[0]["error"] != nil {
		t.Fatalf("large write_file failed: %+v", resps)
	}
	diskLarge, err := os.ReadFile(filepath.Join(dir, "large.txt"))
	if err != nil || string(diskLarge) != largeContent {
		t.Fatalf("large.txt len = %d (err=%v), want %d", len(diskLarge), err, len(largeContent))
	}

	// 2. Concurrent burst of 8 requests on a single stdio stream must return 8 valid JSON-RPC lines.
	const burst = 8
	reqs := make([]map[string]any, 0, burst)
	for i := range burst {
		reqs = append(reqs, map[string]any{
			"jsonrpc": "2.0",
			"id":      100 + i,
			"method":  "tools/call",
			"params": map[string]any{
				"name":      "read_file",
				"arguments": map[string]any{"path": "hello.txt"},
			},
		})
	}
	burstResps := runStdioSession(t, sockPath, reqs)
	if len(burstResps) != burst {
		t.Fatalf("got %d responses for concurrent burst, want %d", len(burstResps), burst)
	}
	seenIDs := make(map[int]bool, burst)
	for _, r := range burstResps {
		idFloat, ok := r["id"].(float64)
		if !ok {
			t.Fatalf("missing numeric id in response: %+v", r)
		}
		seenIDs[int(idFloat)] = true
	}
	if len(seenIDs) != burst {
		t.Fatalf("unique response IDs = %d, want %d", len(seenIDs), burst)
	}
}

func TestServeUnixSocketSafetyAndStaleRecovery(t *testing.T) {
	sess, _ := setupTestSession(t)
	liveSock := startTestUnixDaemon(t, sess, false)

	// 1. Second ServeUnix against a live daemon socket must fail without unlinking it.
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	err := ServeUnix(ctx, liveSock, EndpointConfig{ServerName: "dup", Version: "0.1.0", Local: sess})
	if err == nil || !strings.Contains(err.Error(), "already listening") {
		t.Fatalf("expected 'already listening' error, got: %v", err)
	}
	if err := probeUnixDaemon(ctx, liveSock, 500*time.Millisecond); err != nil {
		t.Fatalf("live daemon broken after duplicate ServeUnix attempt: %v", err)
	}

	// 2. Passing a regular file path must fail without deleting the file.
	regFile := filepath.Join(filepath.Dir(liveSock), "keep.yaml")
	if err := os.WriteFile(regFile, []byte("keep: true\n"), 0o600); err != nil {
		t.Fatalf("write keep.yaml: %v", err)
	}
	err = ServeUnix(ctx, regFile, EndpointConfig{ServerName: "bad", Version: "0.1.0", Local: sess})
	if err == nil || !strings.Contains(err.Error(), "non-socket") {
		t.Fatalf("expected non-socket error, got: %v", err)
	}
	if _, err := os.Stat(regFile); err != nil {
		t.Fatalf("regular file was removed: %v", err)
	}

	// 3. Stale dead socket file left on disk must be automatically cleaned up and rebound.
	staleSock := newShortSocketPath(t)
	ln, err := net.Listen("unix", staleSock)
	if err != nil {
		t.Fatalf("create stale socket: %v", err)
	}
	ln.(*net.UnixListener).SetUnlinkOnClose(false)
	_ = ln.Close()

	staleCtx, staleCancel := context.WithCancel(context.Background())
	doneCh := make(chan error, 1)
	go func() {
		doneCh <- ServeUnix(staleCtx, staleSock, EndpointConfig{
			ServerName: "recovered",
			Version:    "0.1.0",
			Local:      sess,
		})
	}()
	if err := waitUnixDaemonReady(staleCtx, staleSock); err != nil {
		staleCancel()
		t.Fatalf("failed to recover stale socket: %v", err)
	}
	staleCancel()
	if err := <-doneCh; err != nil {
		t.Fatalf("recovered ServeUnix returned error: %v", err)
	}
}

func TestServeUnixWaitsForInFlightRequestsOnShutdown(t *testing.T) {
	dir := t.TempDir()
	sockPath := newShortSocketPath(t)
	ctx, cancel := context.WithCancel(context.Background())

	doneCh := make(chan error, 1)
	go func() {
		doneCh <- ServeUnix(ctx, sockPath, EndpointConfig{
			ServerName:   "drain-test",
			Version:      "0.1.0",
			TrustLocal:   true,
			DefaultSub:   "local",
			Local:        NewLocalSession(LocalConfig{DefaultDir: dir}),
			CatalogTools: LocalCatalogTools(),
		})
	}()
	if err := waitUnixDaemonReady(ctx, sockPath); err != nil {
		cancel()
		t.Fatalf("daemon not ready: %v", err)
	}

	reqDone := make(chan []map[string]any, 1)
	go func() {
		reqDone <- runStdioSession(t, sockPath, []map[string]any{
			{
				"jsonrpc": "2.0",
				"id":      1,
				"method":  "tools/call",
				"params": map[string]any{
					"name":      "bash",
					"arguments": map[string]any{"command": "sleep 0.25 && echo DRAIN_OK"},
				},
			},
		})
	}()

	time.Sleep(80 * time.Millisecond)
	cancel()

	if err := <-doneCh; err != nil {
		t.Fatalf("ServeUnix returned error: %v", err)
	}
	resps := <-reqDone
	raw, _ := json.Marshal(resps)
	if !strings.Contains(string(raw), "DRAIN_OK") {
		t.Fatalf("in-flight request did not complete cleanly before ServeUnix returned: %s", string(raw))
	}
}

func TestUnixConnectNotifiesToolsListChangedOnDaemonRestart(t *testing.T) {
	origInterval := unixDaemonWatchInterval
	unixDaemonWatchInterval = 30 * time.Millisecond
	t.Cleanup(func() { unixDaemonWatchInterval = origInterval })

	dir := t.TempDir()
	sockPath := newShortSocketPath(t)

	startDaemon := func(readOnly bool) func() error {
		ctx, cancel := context.WithCancel(context.Background())
		done := make(chan error, 1)
		go func() {
			done <- ServeUnix(ctx, sockPath, EndpointConfig{
				ServerName:   "deepai-local",
				Version:      "0.1.0",
				ReadOnly:     readOnly,
				TrustLocal:   true,
				DefaultSub:   "local",
				Local:        NewLocalSession(LocalConfig{DefaultDir: dir}),
				CatalogTools: LocalCatalogTools(),
			})
		}()
		if err := waitUnixDaemonReady(ctx, sockPath); err != nil {
			cancel()
			<-done
			t.Fatalf("daemon not ready: %v", err)
		}
		var stopped bool
		return func() error {
			if stopped {
				return nil
			}
			stopped = true
			cancel()
			return <-done
		}
	}

	stop1 := startDaemon(false)
	t.Cleanup(func() { _ = stop1() })

	inR, inW := io.Pipe()
	outR, outW := io.Pipe()
	proxyCtx, proxyCancel := context.WithCancel(context.Background())
	proxyDone := make(chan error, 1)
	go func() {
		proxyDone <- ConnectUnixStdio(proxyCtx, sockPath, inR, outW)
		_ = outW.Close()
	}()
	t.Cleanup(func() {
		_ = inW.Close()
		proxyCancel()
		<-proxyDone
	})

	lines := make(chan string, 16)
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
			t.Fatal("timed out waiting for stdout JSON-RPC line")
			return ""
		}
	}

	// 1. Initial tools/list sees full toolset (including write_file).
	if _, err := io.WriteString(inW, "{\"jsonrpc\":\"2.0\",\"id\":1,\"method\":\"tools/list\"}\n"); err != nil {
		t.Fatal(err)
	}
	if line := readLine(); !strings.Contains(line, `"write_file"`) {
		t.Fatalf("initial tools/list missing write_file: %s", line)
	}

	// 2. Restart daemon in readonly mode on the same socket.
	if err := stop1(); err != nil {
		t.Fatalf("daemon #1 shutdown error: %v", err)
	}
	stop2 := startDaemon(true)
	t.Cleanup(func() {
		if err := stop2(); err != nil {
			t.Errorf("daemon #2 shutdown error: %v", err)
		}
	})

	// 3. Long-lived --connect proxy must automatically emit notifications/tools/list_changed.
	notif := readLine()
	if !strings.Contains(notif, `"notifications/tools/list_changed"`) {
		t.Fatalf("expected notifications/tools/list_changed after daemon restart, got: %s", notif)
	}

	// 4. Subsequent tools/list on the same open stdio stream reflects the restarted daemon.
	if _, err := io.WriteString(inW, "{\"jsonrpc\":\"2.0\",\"id\":2,\"method\":\"tools/list\"}\n"); err != nil {
		t.Fatal(err)
	}
	if line := readLine(); strings.Contains(line, `"write_file"`) {
		t.Fatalf("restarted readonly daemon should not expose write_file: %s", line)
	}
}
