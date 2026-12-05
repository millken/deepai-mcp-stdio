package mcpbridge

import (
	"bufio"
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"
)

const (
	maxStdioMessageBytes  = 16 << 20 // 16 MiB per JSON-RPC frame (avoids bufio.Scanner's 64 KiB cap)
	maxStdioConcurrency   = 16
	unixMCPURL            = "http://unix/mcp"
	unixHealthURL         = "http://unix/healthz"
	unixTasksURL          = "http://unix/tasks"
	unixInstanceHeader    = "X-DeepAI-Instance"
	unixClientHeader      = "X-DeepAI-Client"
	unixBashTimeoutHeader = "X-DeepAI-Bash-Timeout"
	unixBashMaxHeader     = "X-DeepAI-Bash-Max-Timeout"
	toolsListChangedMsg   = `{"jsonrpc":"2.0","method":"notifications/tools/list_changed"}`
)

var unixDaemonWatchInterval = 2 * time.Second

// ConnectOptions configures per-client overrides forwarded from --connect to the shared Unix daemon.
type ConnectOptions struct {
	BashTimeout    time.Duration
	BashMaxTimeout time.Duration
}

// ServeUnix runs the MCP Streamable HTTP handler on a local Unix domain socket (0600)
// so a single resident daemon retains LocalSession and ReadTracker state across
// short-lived stdio proxy processes spawned by desktop MCP hosts.
func ServeUnix(ctx context.Context, sockPath string, cfg EndpointConfig) error {
	sockPath = strings.TrimSpace(sockPath)
	if sockPath == "" {
		return errors.New("unix socket path is required")
	}
	absSock, err := filepath.Abs(sockPath)
	if err != nil {
		return fmt.Errorf("resolve socket path: %w", err)
	}
	sockPath = absSock

	if dir := filepath.Dir(sockPath); dir != "" && dir != "." {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			return fmt.Errorf("create socket dir: %w", err)
		}
	}

	if fi, err := os.Lstat(sockPath); err == nil {
		if fi.Mode()&os.ModeSocket == 0 {
			return fmt.Errorf("refusing to overwrite non-socket file %q", sockPath)
		}
		if probeUnixDaemon(ctx, sockPath, 300*time.Millisecond) == nil {
			return fmt.Errorf("another MCP daemon is already listening on %s", sockPath)
		}
		if err := os.Remove(sockPath); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return fmt.Errorf("remove stale socket %s: %w", sockPath, err)
		}
	} else if !errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("stat socket %s: %w", sockPath, err)
	}

	ln, err := net.Listen("unix", sockPath)
	if err != nil {
		return fmt.Errorf("listen unix %s: %w", sockPath, err)
	}
	if err := os.Chmod(sockPath, 0o600); err != nil {
		_ = ln.Close()
		return fmt.Errorf("chmod socket %s: %w", sockPath, err)
	}

	cfg.DefaultSub = cmp.Or(cfg.DefaultSub, "local")
	instanceID := fmt.Sprintf("%d-%d", os.Getpid(), time.Now().UnixNano())
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("ok\n"))
	})
	mux.HandleFunc("GET /tasks", func(w http.ResponseWriter, r *http.Request) {
		snaps := cfg.Local.TaskSnapshots()
		if r.URL.Query().Get("format") == "text" {
			w.Header().Set("Content-Type", "text/plain; charset=utf-8")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(formatTaskListText(snaps)))
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_ = json.NewEncoder(w).Encode(taskListPayload(snaps))
	})
	mux.Handle("/mcp", NewStreamableHandler(cfg))

	if cfg.Local != nil {
		defer cfg.Local.Close()
	}

	srv := &http.Server{
		Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set(unixInstanceHeader, instanceID)
			rctx := r.Context()
			if clientName := strings.TrimSpace(r.Header.Get(unixClientHeader)); clientName != "" {
				rctx = withClientName(rctx, clientName)
			}
			var defTO, maxTO time.Duration
			if raw := strings.TrimSpace(r.Header.Get(unixBashTimeoutHeader)); raw != "" {
				if d, derr := time.ParseDuration(raw); derr == nil && d > 0 {
					defTO = d
				}
			}
			if raw := strings.TrimSpace(r.Header.Get(unixBashMaxHeader)); raw != "" {
				if d, derr := time.ParseDuration(raw); derr == nil && d > 0 {
					maxTO = d
				}
			}
			if defTO > 0 || maxTO > 0 {
				rctx = withBashTimeoutOverride(rctx, defTO, maxTO)
			}
			if rctx != r.Context() {
				r = r.WithContext(rctx)
			}
			mux.ServeHTTP(w, r)
		}),
		ReadHeaderTimeout: 10 * time.Second,
	}

	shutErrCh := make(chan error, 1)
	stopDone := make(chan struct{})
	go func() {
		select {
		case <-ctx.Done():
			shutCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
			defer cancel()
			shutErrCh <- srv.Shutdown(shutCtx)
		case <-stopDone:
			shutErrCh <- nil
		}
	}()

	slog.Info("local MCP unix daemon listening", "socket", sockPath, "readonly", cfg.ReadOnly, "trust_local", cfg.TrustLocal)
	err = srv.Serve(ln)
	close(stopDone)
	shutErr := <-shutErrCh
	if err != nil && !errors.Is(err, http.ErrServerClosed) {
		return err
	}
	return shutErr
}

// ConnectUnixStdio bridges newline-delimited MCP JSON-RPC frames between in/out
// and a resident ServeUnix daemon over sockPath.
func ConnectUnixStdio(ctx context.Context, sockPath string, in io.Reader, out io.Writer) error {
	return ConnectUnixStdioWithOptions(ctx, sockPath, in, out, ConnectOptions{})
}

// ConnectUnixStdioWithOptions bridges newline-delimited MCP JSON-RPC frames with optional per-client overrides.
func ConnectUnixStdioWithOptions(ctx context.Context, sockPath string, in io.Reader, out io.Writer, opts ConnectOptions) error {
	sockPath = strings.TrimSpace(sockPath)
	if sockPath == "" {
		return errors.New("unix socket path is required")
	}
	absSock, err := filepath.Abs(sockPath)
	if err != nil {
		return fmt.Errorf("resolve socket path: %w", err)
	}
	sockPath = absSock

	initInstance, err := waitUnixDaemonInstance(ctx, sockPath)
	if err != nil {
		return fmt.Errorf("local MCP daemon unreachable at %s (start it with `deepai-mcp-stdio --listen-unix %s ...`): %w", sockPath, sockPath, err)
	}

	client := newUnixHTTPClient(sockPath, 0)
	defer client.CloseIdleConnections()

	type readItem struct {
		line []byte
		err  error
	}
	linesCh := make(chan readItem, maxStdioConcurrency)
	go func() {
		defer close(linesCh)
		br := bufio.NewReaderSize(in, 64*1024)
		for {
			line, rerr := readJSONRPCLine(br, maxStdioMessageBytes)
			if len(line) > 0 {
				select {
				case linesCh <- readItem{line: line}:
				case <-ctx.Done():
					return
				}
			}
			if rerr != nil {
				if !errors.Is(rerr, io.EOF) {
					select {
					case linesCh <- readItem{err: rerr}:
					case <-ctx.Done():
					}
				}
				return
			}
		}
	}()

	var (
		outMu      sync.Mutex
		instMu     sync.Mutex
		lastInst   = initInstance
		clientMu   sync.RWMutex
		clientName string
		wg         sync.WaitGroup
		watchWG    sync.WaitGroup
		writeErr   error
	)
	sem := make(chan struct{}, maxStdioConcurrency)

	writeLine := func(payload []byte) {
		var compact bytes.Buffer
		if err := json.Compact(&compact, bytes.TrimSpace(payload)); err != nil {
			slog.Error("invalid JSON-RPC response from daemon", "err", err)
			return
		}
		compact.WriteByte('\n')

		outMu.Lock()
		defer outMu.Unlock()
		if writeErr != nil {
			return
		}
		if _, err := out.Write(compact.Bytes()); err != nil {
			writeErr = err
		}
	}

	observeInstance := func(newInst string) {
		newInst = strings.TrimSpace(newInst)
		if newInst == "" {
			return
		}
		instMu.Lock()
		changed := lastInst != "" && newInst != lastInst
		if lastInst == "" || changed {
			lastInst = newInst
		}
		instMu.Unlock()
		if changed {
			client.CloseIdleConnections()
			writeLine([]byte(toolsListChangedMsg))
		}
	}

	watchCtx, watchCancel := context.WithCancel(ctx)
	defer watchCancel()
	if unixDaemonWatchInterval > 0 {
		watchWG.Add(1)
		go func() {
			defer watchWG.Done()
			lastStat := socketStatKey(sockPath)
			ticker := time.NewTicker(unixDaemonWatchInterval)
			defer ticker.Stop()
			for {
				select {
				case <-watchCtx.Done():
					return
				case <-ticker.C:
					curStat := socketStatKey(sockPath)
					if curStat == lastStat && curStat != "" {
						continue
					}
					inst, err := probeUnixDaemonInstance(watchCtx, sockPath, 500*time.Millisecond)
					if err != nil {
						lastStat = ""
						continue
					}
					lastStat = socketStatKey(sockPath)
					if watchCtx.Err() == nil {
						observeInstance(inst)
					}
				}
			}
		}()
	}

	for {
		select {
		case <-ctx.Done():
			watchCancel()
			wg.Wait()
			watchWG.Wait()
			return ctx.Err()
		case item, ok := <-linesCh:
			if !ok {
				watchCancel()
				wg.Wait()
				watchWG.Wait()
				outMu.Lock()
				err := writeErr
				outMu.Unlock()
				return err
			}
			if item.err != nil {
				watchCancel()
				wg.Wait()
				watchWG.Wait()
				return item.err
			}
			trimmed := bytes.TrimSpace(item.line)
			if len(trimmed) == 0 {
				continue
			}

			select {
			case sem <- struct{}{}:
			case <-ctx.Done():
				watchCancel()
				wg.Wait()
				watchWG.Wait()
				return ctx.Err()
			}

			if initClient := extractInitializeClientName(trimmed); initClient != "" {
				clientMu.Lock()
				clientName = initClient
				clientMu.Unlock()
			}
			clientMu.RLock()
			curClient := clientName
			clientMu.RUnlock()

			wg.Add(1)
			go func(frame []byte, cName string) {
				defer wg.Done()
				defer func() { <-sem }()
				forwardStdioFrame(ctx, client, frame, cName, opts, writeLine, observeInstance)
			}(trimmed, curClient)
		}
	}
}

func forwardStdioFrame(ctx context.Context, client *http.Client, frame []byte, clientName string, opts ConnectOptions, writeLine func([]byte), observeInstance func(string)) {
	reqID, hasID := extractRequestID(frame)

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, unixMCPURL, bytes.NewReader(frame))
	if err != nil {
		if hasID {
			writeLine(marshalRPCError(reqID, -32603, err.Error()))
		}
		return
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	if clientName != "" {
		req.Header.Set(unixClientHeader, clientName)
	}
	if opts.BashTimeout > 0 {
		req.Header.Set(unixBashTimeoutHeader, opts.BashTimeout.String())
	}
	if opts.BashMaxTimeout > 0 {
		req.Header.Set(unixBashMaxHeader, opts.BashMaxTimeout.String())
	}

	resp, err := client.Do(req)
	if err != nil {
		client.CloseIdleConnections()
		if ctx.Err() == nil {
			slog.Error("forward frame to unix daemon failed", "err", err)
			if hasID {
				writeLine(marshalRPCError(reqID, -32603, "local MCP daemon transport error: "+err.Error()))
			}
		}
		return
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode == http.StatusAccepted {
		_, _ = io.Copy(io.Discard, resp.Body)
		observeInstance(resp.Header.Get(unixInstanceHeader))
		return
	}
	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(resp.Body)
		msg := fmt.Sprintf("daemon HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(body)))
		slog.Error("daemon returned non-OK status", "status", resp.StatusCode, "body", strings.TrimSpace(string(body)))
		if hasID {
			writeLine(marshalRPCError(reqID, -32603, msg))
		}
		return
	}

	if strings.HasPrefix(resp.Header.Get("Content-Type"), "text/event-stream") {
		if err := streamSSEDataPayloads(resp.Body, writeLine); err != nil && ctx.Err() == nil && hasID {
			writeLine(marshalRPCError(reqID, -32603, "read daemon SSE stream: "+err.Error()))
		}
		observeInstance(resp.Header.Get(unixInstanceHeader))
		return
	}

	body, err := io.ReadAll(resp.Body)
	if err != nil {
		if ctx.Err() == nil && hasID {
			writeLine(marshalRPCError(reqID, -32603, "read daemon response: "+err.Error()))
		}
		return
	}
	if len(bytes.TrimSpace(body)) == 0 {
		observeInstance(resp.Header.Get(unixInstanceHeader))
		return
	}
	writeLine(body)
	observeInstance(resp.Header.Get(unixInstanceHeader))
}

func streamSSEDataPayloads(r io.Reader, emit func([]byte)) error {
	br := bufio.NewReaderSize(r, 64*1024)
	var cur [][]byte
	flush := func() {
		if len(cur) == 0 {
			return
		}
		joined := bytes.TrimSpace(bytes.Join(cur, []byte("\n")))
		if len(joined) > 0 {
			emit(joined)
		}
		cur = cur[:0]
	}
	for {
		line, err := readJSONRPCLine(br, maxStdioMessageBytes)
		if len(line) > 0 || err == nil {
			line = bytes.TrimRight(line, "\r")
			if len(bytes.TrimSpace(line)) == 0 {
				flush()
			} else if after, ok := bytes.CutPrefix(line, []byte("data:")); ok {
				cur = append(cur, bytes.TrimPrefix(after, []byte(" ")))
			}
		}
		if err != nil {
			flush()
			if errors.Is(err, io.EOF) {
				return nil
			}
			return err
		}
	}
}

func extractInitializeClientName(frame []byte) string {
	var env struct {
		Method string `json:"method"`
		Params struct {
			ClientInfo struct {
				Name string `json:"name"`
			} `json:"clientInfo"`
		} `json:"params"`
	}
	if err := json.Unmarshal(frame, &env); err != nil {
		return ""
	}
	if env.Method != "initialize" {
		return ""
	}
	return strings.TrimSpace(env.Params.ClientInfo.Name)
}

func extractSSEDataPayloads(raw []byte) [][]byte {
	var (
		out [][]byte
		cur [][]byte
	)
	flush := func() {
		if len(cur) == 0 {
			return
		}
		joined := bytes.TrimSpace(bytes.Join(cur, []byte("\n")))
		if len(joined) > 0 {
			out = append(out, joined)
		}
		cur = cur[:0]
	}
	for line := range bytes.SplitSeq(raw, []byte("\n")) {
		line = bytes.TrimRight(line, "\r")
		if len(bytes.TrimSpace(line)) == 0 {
			flush()
			continue
		}
		if after, ok := bytes.CutPrefix(line, []byte("data:")); ok {
			cur = append(cur, bytes.TrimPrefix(after, []byte(" ")))
		}
	}
	flush()
	return out
}

func extractRequestID(frame []byte) (json.RawMessage, bool) {
	var env struct {
		ID     json.RawMessage `json:"id"`
		Method string          `json:"method"`
	}
	if err := json.Unmarshal(frame, &env); err != nil {
		return nil, false
	}
	id := bytes.TrimSpace(env.ID)
	if env.Method == "" || len(id) == 0 || bytes.Equal(id, []byte("null")) {
		return nil, false
	}
	return id, true
}

func marshalRPCError(id json.RawMessage, code int, message string) []byte {
	resp := map[string]any{
		"jsonrpc": "2.0",
		"id":      id,
		"error": map[string]any{
			"code":    code,
			"message": message,
		},
	}
	b, _ := json.Marshal(resp)
	return b
}

func readJSONRPCLine(br *bufio.Reader, maxBytes int) ([]byte, error) {
	var line []byte
	for {
		frag, isPrefix, err := br.ReadLine()
		if len(frag) > 0 {
			if len(line)+len(frag) > maxBytes {
				for isPrefix && err == nil {
					_, isPrefix, err = br.ReadLine()
				}
				return nil, fmt.Errorf("stdio JSON-RPC message exceeds %d bytes", maxBytes)
			}
			if !isPrefix && len(line) == 0 {
				return bytes.Clone(frag), err
			}
			line = append(line, frag...)
		}
		if !isPrefix || err != nil {
			return line, err
		}
	}
}

// QueryUnixTasks queries the resident ServeUnix daemon for active and recent background bash tasks.
func QueryUnixTasks(ctx context.Context, sockPath string, asJSON bool) (string, error) {
	sockPath = strings.TrimSpace(sockPath)
	if sockPath == "" {
		return "", errors.New("unix socket path is required")
	}
	absSock, err := filepath.Abs(sockPath)
	if err != nil {
		return "", fmt.Errorf("resolve socket path: %w", err)
	}
	client := newUnixHTTPClient(absSock, 5*time.Second)
	defer client.CloseIdleConnections()

	endpoint := unixTasksURL
	if !asJSON {
		endpoint += "?format=text"
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return "", err
	}
	resp, err := client.Do(req)
	if err != nil {
		return "", fmt.Errorf("query daemon tasks at %s: %w", absSock, err)
	}
	defer func() { _ = resp.Body.Close() }()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return "", err
	}
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("daemon HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(body)))
	}
	return string(body), nil
}

func waitUnixDaemonReady(ctx context.Context, sockPath string) error {
	_, err := waitUnixDaemonInstance(ctx, sockPath)
	return err
}

func waitUnixDaemonInstance(ctx context.Context, sockPath string) (string, error) {
	var lastErr error
	for attempt := range 4 {
		if attempt > 0 {
			select {
			case <-ctx.Done():
				return "", ctx.Err()
			case <-time.After(150 * time.Millisecond):
			}
		}
		if inst, err := probeUnixDaemonInstance(ctx, sockPath, 500*time.Millisecond); err == nil {
			return inst, nil
		} else {
			lastErr = err
		}
	}
	return "", lastErr
}

func probeUnixDaemon(ctx context.Context, sockPath string, timeout time.Duration) error {
	_, err := probeUnixDaemonInstance(ctx, sockPath, timeout)
	return err
}

func probeUnixDaemonInstance(ctx context.Context, sockPath string, timeout time.Duration) (string, error) {
	client := newUnixHTTPClient(sockPath, timeout)
	defer client.CloseIdleConnections()

	pctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	req, err := http.NewRequestWithContext(pctx, http.MethodGet, unixHealthURL, nil)
	if err != nil {
		return "", err
	}
	resp, err := client.Do(req)
	if err != nil {
		return "", err
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("unexpected healthz status %d", resp.StatusCode)
	}
	return strings.TrimSpace(resp.Header.Get(unixInstanceHeader)), nil
}

func socketStatKey(sockPath string) string {
	fi, err := os.Lstat(sockPath)
	if err != nil {
		return ""
	}
	if st, ok := fi.Sys().(*syscall.Stat_t); ok {
		return fmt.Sprintf("%d:%d:%d", st.Dev, st.Ino, fi.ModTime().UnixNano())
	}
	return fmt.Sprintf("%d", fi.ModTime().UnixNano())
}

func newUnixHTTPClient(sockPath string, timeout time.Duration) *http.Client {
	dialer := &net.Dialer{Timeout: 2 * time.Second}
	tr := &http.Transport{
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			return dialer.DialContext(ctx, "unix", sockPath)
		},
		MaxIdleConnsPerHost: maxStdioConcurrency,
	}
	return &http.Client{
		Transport: tr,
		Timeout:   timeout,
	}
}
