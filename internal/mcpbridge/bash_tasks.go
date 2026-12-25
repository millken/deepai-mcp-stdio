package mcpbridge

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/millken/deepai-mcp-stdio/internal/config"
	"github.com/millken/deepai/pkg/models"
)

const (
	defaultBashWaitTimeout = 30 * time.Second
	defaultBashMaxTimeout  = 300 * time.Second
	defaultMaxTaskRuntime  = 30 * time.Minute
	defaultProgressPeriod  = 3 * time.Second
	maxCompletedTasks      = 64
	maxLastLineLen         = 160
	runningOutputCap       = 4 * 1024
)

type progressFuncKey struct{}
type clientInfoKey struct{}
type bashTimeoutOverrideKey struct{}

// ProgressReporter emits an MCP notifications/progress update for the active tool call.
type ProgressReporter func(progress, total float64, message string)

type bashTimeoutOverride struct {
	Default time.Duration
	Max     time.Duration
}

func withProgressReporter(ctx context.Context, fn ProgressReporter) context.Context {
	if fn == nil {
		return ctx
	}
	return context.WithValue(ctx, progressFuncKey{}, fn)
}

func progressReporterFromContext(ctx context.Context) ProgressReporter {
	fn, _ := ctx.Value(progressFuncKey{}).(ProgressReporter)
	return fn
}

func withClientName(ctx context.Context, name string) context.Context {
	name = strings.TrimSpace(name)
	if name == "" {
		return ctx
	}
	return context.WithValue(ctx, clientInfoKey{}, name)
}

func clientNameFromContext(ctx context.Context) string {
	s, _ := ctx.Value(clientInfoKey{}).(string)
	return s
}

func withBashTimeoutOverride(ctx context.Context, def, maxDur time.Duration) context.Context {
	if def <= 0 && maxDur <= 0 {
		return ctx
	}
	return context.WithValue(ctx, bashTimeoutOverrideKey{}, bashTimeoutOverride{
		Default: def,
		Max:     maxDur,
	})
}

func bashTimeoutOverrideFromContext(ctx context.Context) bashTimeoutOverride {
	v, _ := ctx.Value(bashTimeoutOverrideKey{}).(bashTimeoutOverride)
	return v
}

type BashTaskConfig struct {
	DefaultTimeout   time.Duration
	MaxTimeout       time.Duration
	MaxTaskRuntime   time.Duration
	TaskLogDir       string
	ProgressInterval time.Duration
}

func (c BashTaskConfig) normalized() BashTaskConfig {
	if c.DefaultTimeout <= 0 {
		c.DefaultTimeout = defaultBashWaitTimeout
	}
	if c.MaxTimeout <= 0 {
		c.MaxTimeout = defaultBashMaxTimeout
	}
	if c.DefaultTimeout > c.MaxTimeout {
		c.DefaultTimeout = c.MaxTimeout
	}
	if c.MaxTaskRuntime <= 0 {
		c.MaxTaskRuntime = defaultMaxTaskRuntime
	}
	if c.ProgressInterval <= 0 {
		c.ProgressInterval = defaultProgressPeriod
	}
	c.TaskLogDir = config.ExpandHome(strings.TrimSpace(c.TaskLogDir))
	if c.TaskLogDir == "" {
		c.TaskLogDir = config.ExpandHome("~/.local/state/deepai/tasks")
	}
	return c
}

type bashTaskStatus string

const (
	taskStatusRunning   bashTaskStatus = "running"
	taskStatusCompleted bashTaskStatus = "completed"
	taskStatusFailed    bashTaskStatus = "failed"
	taskStatusKilled    bashTaskStatus = "killed"
	taskStatusTimedOut  bashTaskStatus = "timed_out"
)

type bashTaskManager struct {
	cfg    BashTaskConfig
	notify config.WorkflowNotifyConfig

	mu     sync.Mutex
	tasks  map[string]*bashTask
	order  []string
	nextID atomic.Uint64
	closed bool
}

type bashTaskSnapshot struct {
	ID         string
	Command    string
	Dir        string
	PID        int
	Status     bashTaskStatus
	ExitCode   int
	StartedAt  time.Time
	FinishedAt time.Time
	LogPath    string
	LastLine   string
	Stdout     string
	Stderr     string
}

type bashTask struct {
	id        string
	command   string
	dir       string
	startedAt time.Time

	cmd       *exec.Cmd
	cancel    context.CancelFunc
	done      chan struct{}
	onFinish  func(exitCode int)
	maxRunDur time.Duration

	mu         sync.Mutex
	pid        int
	status     bashTaskStatus
	exitCode   int
	finishedAt time.Time
	promoted   bool
	killed     bool
	timedOut   bool
	logPath    string
	logFile    *os.File
	stdout     boundedBuffer
	stderr     boundedBuffer
	lastLine   string
}

func newBashTaskManager(cfg BashTaskConfig) *bashTaskManager {
	return &bashTaskManager{
		cfg:   cfg.normalized(),
		tasks: make(map[string]*bashTask),
	}
}

func (m *bashTaskManager) effectiveTimeouts(ctx context.Context) (def, maxDur time.Duration) {
	def = m.cfg.DefaultTimeout
	maxDur = m.cfg.MaxTimeout
	if ov := bashTimeoutOverrideFromContext(ctx); ov.Default > 0 || ov.Max > 0 {
		if ov.Max > 0 {
			maxDur = ov.Max
		}
		if ov.Default > 0 {
			def = ov.Default
		}
		if def > maxDur {
			def = maxDur
		}
	}
	return def, maxDur
}

func (m *bashTaskManager) resolveWaitTimeout(ctx context.Context, args map[string]any) time.Duration {
	def, maxDur := m.effectiveTimeouts(ctx)
	wait := def
	if t, ok := args["timeout"].(float64); ok && t > 0 {
		wait = min(time.Duration(t*float64(time.Second)), maxDur)
	}
	return wait
}

func (m *bashTaskManager) start(dir, cmdStr string, onFinish func(exitCode int)) (*bashTask, error) {
	runCtx, cancel := context.WithTimeout(context.Background(), m.cfg.MaxTaskRuntime)
	cmd := exec.CommandContext(runCtx, "sh", "-c", cmdStr)
	cmd.Dir = dir
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error {
		if cmd.Process != nil {
			_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
		}
		return os.ErrProcessDone
	}
	cmd.WaitDelay = 250 * time.Millisecond

	id := fmt.Sprintf("t_%d", m.nextID.Add(1))
	task := &bashTask{
		id:        id,
		command:   cmdStr,
		dir:       dir,
		startedAt: time.Now(),
		cmd:       cmd,
		cancel:    cancel,
		done:      make(chan struct{}),
		onFinish:  onFinish,
		maxRunDur: m.cfg.MaxTaskRuntime,
		status:    taskStatusRunning,
		exitCode:  -1,
	}

	cmd.Stdout = &taskStreamWriter{task: task, isStderr: false}
	cmd.Stderr = &taskStreamWriter{task: task, isStderr: true}

	if err := cmd.Start(); err != nil {
		cancel()
		return nil, err
	}
	task.mu.Lock()
	if cmd.Process != nil {
		task.pid = cmd.Process.Pid
	}
	task.mu.Unlock()

	go m.waitProcess(runCtx, task)
	return task, nil
}

func (m *bashTaskManager) waitProcess(runCtx context.Context, task *bashTask) {
	waitErr := task.cmd.Wait()
	if task.cmd.Process != nil {
		_ = syscall.Kill(-task.cmd.Process.Pid, syscall.SIGKILL)
	}
	task.cancel()

	exitCode := -1
	if task.cmd.ProcessState != nil {
		exitCode = task.cmd.ProcessState.ExitCode()
	} else if waitErr != nil {
		var exitErr *exec.ExitError
		if errors.As(waitErr, &exitErr) {
			exitCode = exitErr.ExitCode()
		}
	}
	timedOut := errors.Is(runCtx.Err(), context.DeadlineExceeded)

	task.mu.Lock()
	task.exitCode = exitCode
	task.finishedAt = time.Now()
	task.timedOut = timedOut
	switch {
	case task.killed:
		task.status = taskStatusKilled
	case timedOut:
		task.status = taskStatusTimedOut
	case exitCode == 0:
		task.status = taskStatusCompleted
	default:
		task.status = taskStatusFailed
	}
	promoted := task.promoted
	var notifySnap bashTaskSnapshot
	if promoted && m.notify.Enabled {
		notifySnap = task.snapshotLocked()
	}
	if task.logFile != nil {
		_ = task.logFile.Close()
		task.logFile = nil
	}
	task.mu.Unlock()

	if task.onFinish != nil {
		task.onFinish(exitCode)
	}
	close(task.done)

	if promoted && m.notify.Enabled {
		go sendBashTaskNotify(m.notify, notifySnap)
	}

	if promoted {
		m.pruneCompleted()
	}
}

func (m *bashTaskManager) terminate(task *bashTask, wait bool) {
	if task == nil {
		return
	}
	task.mu.Lock()
	running := task.status == taskStatusRunning
	pid := task.pid
	if running {
		task.killed = true
	}
	task.mu.Unlock()

	if !running {
		return
	}
	if pid > 0 {
		_ = syscall.Kill(-pid, syscall.SIGKILL)
	}
	task.cancel()
	if wait {
		select {
		case <-task.done:
		case <-time.After(2 * time.Second):
		}
	}
}

func (m *bashTaskManager) promote(task *bashTask) error {
	task.mu.Lock()
	if task.promoted {
		task.mu.Unlock()
		return nil
	}
	if err := os.MkdirAll(m.cfg.TaskLogDir, 0o700); err != nil {
		task.mu.Unlock()
		m.terminate(task, true)
		return fmt.Errorf("create task log dir: %w", err)
	}
	logPath := filepath.Join(m.cfg.TaskLogDir, task.id+".log")
	f, err := os.OpenFile(logPath, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
	if err != nil {
		task.mu.Unlock()
		m.terminate(task, true)
		return fmt.Errorf("create task log file: %w", err)
	}
	existingOut := task.stdout.String()
	if existingOut != "" {
		_, _ = io.WriteString(f, existingOut)
	}
	if existingErr := task.stderr.String(); existingErr != "" {
		if existingOut != "" && !strings.HasSuffix(existingOut, "\n") {
			_, _ = io.WriteString(f, "\n")
		}
		_, _ = io.WriteString(f, existingErr)
	}
	task.logPath = logPath
	if task.status == taskStatusRunning {
		task.logFile = f
	} else {
		_ = f.Close()
	}
	task.promoted = true
	task.mu.Unlock()

	m.mu.Lock()
	closed := m.closed
	if !closed {
		if _, exists := m.tasks[task.id]; !exists {
			m.tasks[task.id] = task
			m.order = append(m.order, task.id)
		}
	}
	m.mu.Unlock()
	if closed {
		m.terminate(task, true)
		return errors.New("bash task manager is closed")
	}
	m.pruneCompleted()
	return nil
}

func (m *bashTaskManager) get(id string) (*bashTask, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	t, ok := m.tasks[id]
	return t, ok
}

func (m *bashTaskManager) list() []bashTaskSnapshot {
	m.mu.Lock()
	ids := slices.Clone(m.order)
	tasks := make([]*bashTask, 0, len(ids))
	for _, id := range ids {
		if t, ok := m.tasks[id]; ok {
			tasks = append(tasks, t)
		}
	}
	m.mu.Unlock()

	out := make([]bashTaskSnapshot, 0, len(tasks))
	for _, t := range tasks {
		t.mu.Lock()
		out = append(out, t.snapshotLocked())
		t.mu.Unlock()
	}
	return out
}

func (m *bashTaskManager) kill(id string) (bashTaskSnapshot, error) {
	task, ok := m.get(id)
	if !ok {
		return bashTaskSnapshot{}, fmt.Errorf("unknown task_id %q", id)
	}
	m.terminate(task, true)
	task.mu.Lock()
	snap := task.snapshotLocked()
	task.mu.Unlock()
	return snap, nil
}

func (m *bashTaskManager) wait(ctx context.Context, task *bashTask, waitDur time.Duration) (finished bool) {
	timer := time.NewTimer(waitDur)
	defer timer.Stop()

	reporter := progressReporterFromContext(ctx)
	var progTicker *time.Ticker
	var progCh <-chan time.Time
	if reporter != nil && m.cfg.ProgressInterval > 0 {
		progTicker = time.NewTicker(m.cfg.ProgressInterval)
		defer progTicker.Stop()
		progCh = progTicker.C
	}

	cmdPreview := compactCommand(task.command, 60)
	for {
		select {
		case <-task.done:
			return true
		case <-timer.C:
			return false
		case <-ctx.Done():
			return false
		case <-progCh:
			task.mu.Lock()
			elapsed := time.Since(task.startedAt).Round(time.Second)
			lastLine := task.lastLine
			id := task.id
			task.mu.Unlock()
			msg := fmt.Sprintf("[%s] %s (%s)", elapsed, cmdPreview, id)
			if lastLine != "" {
				msg = fmt.Sprintf("[%s] %s | %s", elapsed, cmdPreview, lastLine)
			}
			reporter(elapsed.Seconds(), 0, msg)
		}
	}
}

func (m *bashTaskManager) Close() {
	m.mu.Lock()
	m.closed = true
	running := make([]*bashTask, 0, len(m.tasks))
	for _, t := range m.tasks {
		running = append(running, t)
	}
	m.mu.Unlock()

	for _, t := range running {
		m.terminate(t, false)
	}
}

func (m *bashTaskManager) pruneCompleted() {
	m.mu.Lock()
	defer m.mu.Unlock()
	completedCount := 0
	for _, id := range m.order {
		if t, ok := m.tasks[id]; ok {
			t.mu.Lock()
			done := t.status != taskStatusRunning
			t.mu.Unlock()
			if done {
				completedCount++
			}
		}
	}
	if completedCount <= maxCompletedTasks {
		return
	}
	toDrop := completedCount - maxCompletedTasks
	kept := make([]string, 0, len(m.order))
	for _, id := range m.order {
		if toDrop > 0 {
			if t, ok := m.tasks[id]; ok {
				t.mu.Lock()
				done := t.status != taskStatusRunning
				t.mu.Unlock()
				if done {
					delete(m.tasks, id)
					toDrop--
					continue
				}
			}
		}
		kept = append(kept, id)
	}
	m.order = kept
}

func (t *bashTask) snapshotLocked() bashTaskSnapshot {
	return bashTaskSnapshot{
		ID:         t.id,
		Command:    t.command,
		Dir:        t.dir,
		PID:        t.pid,
		Status:     t.status,
		ExitCode:   t.exitCode,
		StartedAt:  t.startedAt,
		FinishedAt: t.finishedAt,
		LogPath:    t.logPath,
		LastLine:   t.lastLine,
		Stdout:     t.stdout.String(),
		Stderr:     t.stderr.String(),
	}
}

func (s bashTaskSnapshot) elapsed() time.Duration {
	if !s.FinishedAt.IsZero() {
		return s.FinishedAt.Sub(s.StartedAt).Round(time.Second)
	}
	return time.Since(s.StartedAt).Round(time.Second)
}

type taskStreamWriter struct {
	task     *bashTask
	isStderr bool
}

func (w *taskStreamWriter) Write(p []byte) (int, error) {
	w.task.mu.Lock()
	defer w.task.mu.Unlock()
	if w.isStderr {
		_, _ = w.task.stderr.Write(p)
	} else {
		_, _ = w.task.stdout.Write(p)
	}
	if w.task.logFile != nil {
		_, _ = w.task.logFile.Write(p)
	}
	if line := lastNonEmptyLine(p); line != "" {
		w.task.lastLine = line
	}
	return len(p), nil
}

func compactCommand(cmd string, maxLen int) string {
	s := strings.Join(strings.Fields(strings.TrimSpace(cmd)), " ")
	if maxLen > 0 && len(s) > maxLen {
		return s[:maxLen] + "..."
	}
	return s
}

func lastNonEmptyLine(p []byte) string {
	trimmed := bytes.TrimRight(p, "\r\n")
	if len(trimmed) == 0 {
		return ""
	}
	for len(trimmed) > 0 {
		idx := bytes.LastIndexAny(trimmed, "\r\n")
		var line []byte
		if idx < 0 {
			line = trimmed
			trimmed = nil
		} else {
			line = trimmed[idx+1:]
			trimmed = bytes.TrimRight(trimmed[:idx], "\r\n")
		}
		s := strings.TrimSpace(string(line))
		if s != "" {
			if len(s) > maxLastLineLen {
				s = s[:maxLastLineLen] + "..."
			}
			return s
		}
	}
	return ""
}

func readLogSlice(logPath string, offset int64, maxBytes int) (chunk string, nextOffset int64, err error) {
	if logPath == "" {
		return "", offset, nil
	}
	f, err := os.Open(logPath)
	if err != nil {
		return "", offset, err
	}
	defer func() { _ = f.Close() }()

	if offset < 0 {
		offset = 0
	}
	info, err := f.Stat()
	if err != nil {
		return "", offset, err
	}
	if offset >= info.Size() {
		return "", info.Size(), nil
	}
	if _, err := f.Seek(offset, io.SeekStart); err != nil {
		return "", offset, err
	}
	if maxBytes <= 0 || maxBytes > bashOutputCap {
		maxBytes = bashOutputCap
	}
	buf := make([]byte, maxBytes)
	n, rerr := f.Read(buf)
	if rerr != nil && !errors.Is(rerr, io.EOF) {
		return "", offset, rerr
	}
	return string(buf[:n]), offset + int64(n), nil
}

func taskListPayload(snaps []bashTaskSnapshot) map[string]any {
	items := make([]map[string]any, 0, len(snaps))
	runningCount := 0
	for _, sn := range snaps {
		if sn.Status == taskStatusRunning {
			runningCount++
		}
		elapsed := sn.elapsed()
		item := map[string]any{
			"task_id":     sn.ID,
			"status":      string(sn.Status),
			"pid":         sn.PID,
			"elapsed":     elapsed.String(),
			"elapsed_sec": int(elapsed.Seconds()),
			"started_at":  sn.StartedAt.Format(time.RFC3339),
			"command":     compactCommand(sn.Command, 200),
			"cwd":         sn.Dir,
			"log_path":    sn.LogPath,
		}
		if sn.Status != taskStatusRunning {
			item["exit_code"] = sn.ExitCode
		}
		if sn.LastLine != "" {
			item["last_line"] = sn.LastLine
		}
		items = append(items, item)
	}
	return map[string]any{
		"running": runningCount,
		"tasks":   items,
	}
}

func formatTaskListText(snaps []bashTaskSnapshot) string {
	if len(snaps) == 0 {
		return "No background tasks.\n"
	}
	var b strings.Builder
	fmt.Fprintf(&b, "%-6s %-9s %-9s %-7s %s\n", "TASK", "STATUS", "ELAPSED", "PID", "COMMAND")
	for _, sn := range snaps {
		elapsed := sn.elapsed()
		status := string(sn.Status)
		if sn.Status != taskStatusRunning {
			status = fmt.Sprintf("%s(%d)", sn.Status, sn.ExitCode)
		}
		fmt.Fprintf(&b, "%-6s %-9s %-9s %-7d %s\n", sn.ID, status, elapsed.String(), sn.PID, compactCommand(sn.Command, 100))
		fmt.Fprintf(&b, "  cwd:  %s\n", sn.Dir)
		if sn.LogPath != "" {
			fmt.Fprintf(&b, "  log:  %s\n", sn.LogPath)
		}
		if sn.LastLine != "" {
			fmt.Fprintf(&b, "  last: %s\n", sn.LastLine)
		}
	}
	return b.String()
}

func formatTaskResult(call models.ToolCall, snap bashTaskSnapshot, hasOffset bool, offset int64, maxWait time.Duration) models.ToolResult {
	elapsed := snap.elapsed()
	payload := map[string]any{
		"task_id":     snap.ID,
		"status":      string(snap.Status),
		"pid":         snap.PID,
		"elapsed":     elapsed.String(),
		"elapsed_sec": int(elapsed.Seconds()),
		"started_at":  snap.StartedAt.Format(time.RFC3339),
		"command":     compactCommand(snap.Command, 200),
		"cwd":         snap.Dir,
		"log_path":    snap.LogPath,
	}
	if snap.LastLine != "" {
		payload["last_line"] = snap.LastLine
	}
	if snap.Status != taskStatusRunning {
		payload["exit_code"] = snap.ExitCode
	}
	var nextOffset int64
	var hasNextOffset bool
	truncated := false
	if hasOffset {
		chunk, nextOff, err := readLogSlice(snap.LogPath, offset, bashOutputCap)
		if err != nil {
			payload["log_error"] = err.Error()
		} else {
			var linesTrimmed bool
			chunk, _, linesTrimmed = windowOutputLines(chunk, "", call.Arguments)
			if linesTrimmed {
				payload["lines_truncated"] = true
			}
			payload["stdout"] = chunk
			payload["next_offset"] = nextOff
			nextOffset = nextOff
			hasNextOffset = true
		}
	} else {
		stdout := snap.Stdout
		stderr := snap.Stderr
		var linesTrimmed bool
		stdout, stderr, linesTrimmed = windowOutputLines(stdout, stderr, call.Arguments)
		if linesTrimmed {
			payload["lines_truncated"] = true
		}
		if snap.LogPath != "" {
			if info, err := os.Stat(snap.LogPath); err == nil {
				nextOffset = info.Size()
				hasNextOffset = true
				payload["next_offset"] = nextOffset
				payload["log_bytes"] = nextOffset
			}
		}
		if snap.Status == taskStatusRunning {
			if len(stdout)+len(stderr) > runningOutputCap {
				truncated = true
				stderrBudget := min(len(stderr), runningOutputCap)
				stdoutBudget := runningOutputCap - stderrBudget
				if len(stdout) > stdoutBudget {
					stdout = truncateTail(stdout, stdoutBudget)
				}
				if len(stderr) > stderrBudget {
					stderr = truncateTail(stderr, stderrBudget)
				}
			}
		} else if len(stdout)+len(stderr) > bashOutputCap {
			truncated = true
			stdout = truncateHeadTail(stdout, bashOutputCap)
			stderr = truncateHeadTail(stderr, max(0, bashOutputCap-len(stdout)))
		}
		if truncated {
			payload["output_truncated"] = true
		}
		payload["stdout"] = stdout
		payload["stderr"] = stderr
	}
	if snap.Status == taskStatusRunning {
		hintSec := 60
		if maxWait > 0 {
			hintSec = min(60, max(1, int(maxWait/time.Second)))
		}
		if hasNextOffset {
			payload["hint"] = fmt.Sprintf(
				`Still running (%s): %s (log: %s). To save context, pass offset=%d on wait/status: bash({task_id: %q, action: "wait", timeout: %d, offset: %d}), bash({task_id: %q, action: "kill"}), or grep/read_file on log_path.`,
				elapsed.String(), compactCommand(snap.Command, 60), snap.LogPath, nextOffset, snap.ID, hintSec, nextOffset, snap.ID,
			)
		} else {
			payload["hint"] = fmt.Sprintf(
				`Still running (%s): %s (log: %s). Use bash({task_id: %q, action: "wait", timeout: %d}), bash({task_id: %q, action: "status"}), or bash({task_id: %q, action: "kill"}).`,
				elapsed.String(), compactCommand(snap.Command, 60), snap.LogPath, snap.ID, hintSec, snap.ID, snap.ID,
			)
		}
	} else if truncated && snap.LogPath != "" {
		payload["hint"] = fmt.Sprintf(
			`Output truncated to save context (full log: %s). Use grep(path=%q, pattern="error|FAIL") or ranged read_file on log_path instead of dumping the full log.`,
			snap.LogPath, snap.LogPath,
		)
	}
	raw, _ := json.Marshal(payload)
	return models.ToolResult{
		CallID:   call.ID,
		ToolName: call.Name,
		Content:  string(raw),
		Data:     payload,
	}
}
