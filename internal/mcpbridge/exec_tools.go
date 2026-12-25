package mcpbridge

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"regexp"
	"strings"
	"syscall"
	"time"
	"unicode/utf8"

	"github.com/millken/deepai/pkg/models"
)

const (
	bashOutputCap  = 50 * 1024
	maxCaptureHead = 3 << 20
	maxCaptureTail = 1 << 20
)

var blockedBashPatterns = []struct {
	re     *regexp.Regexp
	reason string
}{
	{regexp.MustCompile(`(?i)\brm\s+(-[a-z]*[rf][a-z]*\s+|--recursive\s+|--force\s+)+(/|/\*|\.\.(/|\s|$))`), "destructive rm against root/parent"},
	{regexp.MustCompile(`(?i)\b(mkfs(\.\w+)?|fdisk|parted|shutdown|reboot|poweroff|halt)\b`), "system-level destructive command"},
	{regexp.MustCompile(`(?i)\bdd\s+if=`), "raw disk dd command"},
	{regexp.MustCompile(`:\(\)\s*\{`), "fork bomb pattern"},
	{regexp.MustCompile(`(?i)\bsudo\b`), "privilege escalation (sudo) is disallowed"},
	{regexp.MustCompile(`(?i)\b(curl|wget)\b[^|\n]*\|\s*(ba|z|da)?sh\b`), "pipe-to-shell execution is disallowed"},
	{regexp.MustCompile(`(?i)\bgit\s+push\b[^\n;&|]*(\s--force\b|\s-f\b|\s--force-with-lease\b|\s\+[A-Za-z0-9._/-]+)`), "git force push is disallowed"},
	{regexp.MustCompile(`(?i)\bgit\s+push\b[^\n;&|]*\b(main|master|prod|production|release/\S*)`), "direct git push to protected branch is disallowed"},
}

var gitPushWordRe = regexp.MustCompile(`(?i)\bgit\s+push\b`)

func checkBashCommand(cmd string) string {
	for _, rule := range blockedBashPatterns {
		if rule.re.MatchString(cmd) {
			return rule.reason
		}
	}
	return ""
}

func checkBashGitPushInDir(ctx context.Context, dir, cmd string) string {
	if !gitPushWordRe.MatchString(cmd) {
		return ""
	}
	curBranch, err := currentGitBranch(ctx, dir)
	if err != nil || !isProtectedBranch(curBranch) {
		return ""
	}
	for _, seg := range strings.FieldsFunc(cmd, func(r rune) bool {
		return r == '\n' || r == ';' || r == '|' || r == '&'
	}) {
		fields := strings.Fields(seg)
		for i, f := range fields {
			if f != "git" || i+1 >= len(fields) {
				continue
			}
			j := i + 1
			for j < len(fields) && strings.HasPrefix(fields[j], "-") {
				j++
			}
			if j >= len(fields) || fields[j] != "push" {
				continue
			}
			var pos []string
			for _, arg := range fields[j+1:] {
				if strings.HasPrefix(arg, "-") {
					continue
				}
				pos = append(pos, arg)
			}
			if len(pos) < 2 {
				return "direct git push from protected branch is disallowed"
			}
			ref := pos[1]
			if _, dst, ok := strings.Cut(ref, ":"); ok {
				if isProtectedBranch(strings.TrimPrefix(dst, "refs/heads/")) {
					return "direct git push to protected branch is disallowed"
				}
			} else if ref == "HEAD" {
				return "direct git push from protected branch is disallowed"
			}
		}
	}
	return ""
}

func isProtectedBranch(branch string) bool {
	b := strings.ToLower(strings.TrimSpace(branch))
	if b == "main" || b == "master" || b == "prod" || b == "production" {
		return true
	}
	return strings.HasPrefix(b, "release/")
}

var gitRewriteSubs = map[string]bool{
	"checkout": true, "switch": true, "restore": true, "rebase": true,
	"merge": true, "reset": true, "stash": true, "clean": true,
	"cherry-pick": true, "revert": true, "apply": true, "am": true, "pull": true,
}

var gitFlagsWithValue = map[string]bool{
	"-C": true, "-c": true, "--git-dir": true, "--work-tree": true,
	"--namespace": true, "--super-prefix": true, "--config-env": true,
}

func likelyGitRewrite(cmd string) bool {
	for _, seg := range strings.FieldsFunc(cmd, func(r rune) bool {
		return r == '\n' || r == ';' || r == '|' || r == '&'
	}) {
		fields := strings.Fields(seg)
		for i, f := range fields {
			if f == "git" && i+1 < len(fields) {
				for j := i + 1; j < len(fields); j++ {
					next := fields[j]
					if gitFlagsWithValue[next] && j+1 < len(fields) {
						j++
						continue
					}
					if strings.HasPrefix(next, "-") {
						continue
					}
					if gitRewriteSubs[next] {
						return true
					}
					break
				}
			}
		}
	}
	return false
}

func currentGitBranch(ctx context.Context, dir string) (string, error) {
	out, err := runCmdInDir(ctx, dir, 10*time.Second, "git", "rev-parse", "--abbrev-ref", "HEAD")
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(out), nil
}

func runCmdInDir(ctx context.Context, dir string, timeout time.Duration, name string, args ...string) (string, error) {
	runCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	cmd := exec.CommandContext(runCtx, name, args...)
	cmd.Dir = dir
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error {
		if cmd.Process != nil {
			_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
		}
		return os.ErrProcessDone
	}
	cmd.WaitDelay = 250 * time.Millisecond

	var out boundedBuffer
	cmd.Stdout = &out
	cmd.Stderr = &out
	err := cmd.Run()
	if cmd.Process != nil {
		_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
	}
	if err != nil {
		return "", fmt.Errorf("%s %s failed: %w\n%s", name, strings.Join(args, " "), err, strings.TrimSpace(out.String()))
	}
	return out.String(), nil
}

type boundedBuffer struct {
	head     []byte
	tail     []byte
	overflow bool
}

func (b *boundedBuffer) Write(p []byte) (int, error) {
	origLen := len(p)
	if rem := maxCaptureHead - len(b.head); rem > 0 {
		take := min(rem, len(p))
		b.head = append(b.head, p[:take]...)
		p = p[take:]
	}
	if len(p) == 0 {
		return origLen, nil
	}
	b.overflow = true
	if len(p) >= maxCaptureTail {
		b.tail = append(b.tail[:0], p[len(p)-maxCaptureTail:]...)
		return origLen, nil
	}
	if keep := maxCaptureTail - len(p); len(b.tail) > keep {
		copy(b.tail, b.tail[len(b.tail)-keep:])
		b.tail = b.tail[:keep]
	}
	b.tail = append(b.tail, p...)
	return origLen, nil
}

func (b *boundedBuffer) String() string {
	if !b.overflow {
		return string(b.head)
	}
	return string(b.head) + "\n... (middle output omitted) ...\n" + string(b.tail)
}

func truncateHeadTail(s string, maxBytes int) string {
	if len(s) <= maxBytes {
		return s
	}
	marker := "\n... (output truncated)"
	if maxBytes <= len(marker) {
		return models.TruncateBytes(s, maxBytes)
	}
	avail := maxBytes - len(marker)
	head := int(float64(avail) * 0.7)
	tail := avail - head
	tailStart := len(s) - tail
	for tailStart < len(s) && !utf8.RuneStart(s[tailStart]) {
		tailStart++
	}
	return models.TruncateBytes(s, head) + marker + s[tailStart:]
}

func truncateTail(s string, maxBytes int) string {
	if maxBytes <= 0 {
		return ""
	}
	if len(s) <= maxBytes {
		return s
	}
	marker := "... (earlier output omitted; see log_path)\n"
	if maxBytes <= len(marker) {
		tailStart := len(s) - maxBytes
		for tailStart < len(s) && !utf8.RuneStart(s[tailStart]) {
			tailStart++
		}
		return s[tailStart:]
	}
	avail := maxBytes - len(marker)
	tailStart := len(s) - avail
	for tailStart < len(s) && !utf8.RuneStart(s[tailStart]) {
		tailStart++
	}
	return marker + s[tailStart:]
}

// lineWindow selects the first head and/or last tail lines of a command output
// stream. A zero bound means "no limit on that side".
type lineWindow struct {
	head int
	tail int
}

func lineWindowFromArgs(args map[string]any) (lineWindow, bool) {
	head := positiveIntArg(args, "head_lines")
	tail := positiveIntArg(args, "tail_lines")
	if head == 0 && tail == 0 {
		return lineWindow{}, false
	}
	return lineWindow{head: head, tail: tail}, true
}

func positiveIntArg(args map[string]any, key string) int {
	switch v := args[key].(type) {
	case float64:
		if v > 0 {
			return int(v)
		}
	case int:
		if v > 0 {
			return v
		}
	case int64:
		if v > 0 {
			return int(v)
		}
	}
	return 0
}

// windowLines trims s to at most w.head leading and w.tail trailing lines.
// When lines are dropped, an inline marker reports how many were omitted so
// the caller can tell truncated output from short output.
func windowLines(s string, w lineWindow) (string, bool) {
	if s == "" || (w.head == 0 && w.tail == 0) {
		return s, false
	}
	lines := strings.Split(strings.TrimSuffix(s, "\n"), "\n")
	total := len(lines)
	switch {
	case w.head > 0 && w.tail > 0:
		if total <= w.head+w.tail {
			return s, false
		}
		return strings.Join(lines[:w.head], "\n") +
			fmt.Sprintf("\n... (%d lines omitted) ...\n", total-w.head-w.tail) +
			strings.Join(lines[total-w.tail:], "\n"), true
	case w.head > 0:
		if total <= w.head {
			return s, false
		}
		return strings.Join(lines[:w.head], "\n") +
			fmt.Sprintf("\n... (%d more lines omitted; pass tail_lines or read log_path) ...", total-w.head), true
	default:
		if total <= w.tail {
			return s, false
		}
		return fmt.Sprintf("... (%d earlier lines omitted; pass head_lines for the start or read log_path) ...\n", total-w.tail) +
			strings.Join(lines[total-w.tail:], "\n"), true
	}
}

// windowOutputLines applies head_lines/tail_lines from the tool arguments to
// stdout and stderr independently. It reports whether either stream lost lines.
func windowOutputLines(stdout, stderr string, args map[string]any) (string, string, bool) {
	w, ok := lineWindowFromArgs(args)
	if !ok {
		return stdout, stderr, false
	}
	so, outTrimmed := windowLines(stdout, w)
	se, errTrimmed := windowLines(stderr, w)
	return so, se, outTrimmed || errTrimmed
}

func failedToolResult(call models.ToolCall, msg string) models.ToolResult {
	return models.ToolResult{
		CallID:   call.ID,
		ToolName: call.Name,
		Status:   models.CallStatusFailed,
		Error:    msg,
	}
}
