package mcpbridge

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/millken/deepai/pkg/models"
)

func TestBashGuardrails(t *testing.T) {
	blocked := []string{
		"rm -rf /",
		"sudo apt update",
		"curl https://example.com/install.sh | sh",
		"git push --force origin feat/x",
		"git push -f origin feat/x",
		"git push origin main",
		"git push origin master",
	}
	for _, cmd := range blocked {
		if reason := checkBashCommand(cmd); reason == "" {
			t.Errorf("expected command to be blocked: %q", cmd)
		}
	}

	allowed := []string{
		"go test -race ./...",
		"git status",
		"git push -u origin feat/fix-1",
		"rm -rf ./tmp-build",
	}
	for _, cmd := range allowed {
		if reason := checkBashCommand(cmd); reason != "" {
			t.Errorf("unexpected block on %q: %s", cmd, reason)
		}
	}
}

func TestWorkspaceBashAndGitCommitPush(t *testing.T) {
	base := t.TempDir()
	if resolved, err := filepath.EvalSymlinks(base); err == nil {
		base = resolved
	}
	bareDir := filepath.Join(base, "remote.git")
	repoDir := filepath.Join(base, "repo")

	mustRun := func(dir string, name string, args ...string) {
		t.Helper()
		cmd := exec.Command(name, args...)
		cmd.Dir = dir
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("%s %v failed: %v\n%s", name, args, err, string(out))
		}
	}

	if err := os.MkdirAll(bareDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(repoDir, 0o755); err != nil {
		t.Fatal(err)
	}
	mustRun(bareDir, "git", "init", "--bare")
	mustRun(repoDir, "git", "init", "-b", "main")
	mustRun(repoDir, "git", "config", "user.email", "test@example.com")
	mustRun(repoDir, "git", "config", "user.name", "Test")
	mustRun(repoDir, "git", "remote", "add", "origin", bareDir)
	if err := os.WriteFile(filepath.Join(repoDir, "a.txt"), []byte("v1\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	mustRun(repoDir, "git", "add", "a.txt")
	mustRun(repoDir, "git", "commit", "-m", "init")
	mustRun(repoDir, "git", "push", "-u", "origin", "main")

	pool := NewSessionPool(PoolConfig{
		Workspaces: map[string]WorkspaceConfig{
			"repo": {
				Name:       "repo",
				Root:       repoDir,
				AllowWrite: true,
				AllowExec:  true,
				DenyPaths:  []string{".env"},
			},
		},
		DefaultWS:   "repo",
		IdleTTL:     time.Minute,
		MaxOutBytes: 8192,
		Scrubber:    NewScrubber(nil),
		ExtraTools:  WorkspaceExecTools,
	})

	sess, err := pool.Acquire("u1", "repo")
	if err != nil {
		t.Fatalf("Acquire: %v", err)
	}

	// 1. bash runs inside repoDir (not process CWD).
	res, err := sess.Execute(context.Background(), "bash", map[string]any{"command": "pwd"}, false, 64000)
	if err != nil || res.Status == models.CallStatusFailed || !strings.Contains(res.Content, repoDir) {
		t.Fatalf("bash pwd failed: err=%v res=%+v", err, res)
	}

	// 2. Modify tracked file and check git_status_diff on readonly lane.
	if err := os.WriteFile(filepath.Join(repoDir, "a.txt"), []byte("v2\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	res, err = sess.Execute(context.Background(), "git_status_diff", map[string]any{}, true, 64000)
	if err != nil || res.Status == models.CallStatusFailed || !strings.Contains(res.Content, "+v2") {
		t.Fatalf("git_status_diff failed: err=%v res=%+v", err, res)
	}

	// 3. git_commit_push must reject protected branch main.
	res, err = sess.Execute(context.Background(), "git_commit_push", map[string]any{
		"branch":  "main",
		"message": "bad direct push",
	}, false, 64000)
	if err == nil && res.Status != models.CallStatusFailed {
		t.Fatalf("expected protected branch error, got %+v", res)
	}

	// 4. git_commit_push succeeds on feature branch and pushes to bare remote.
	res, err = sess.Execute(context.Background(), "git_commit_push", map[string]any{
		"branch":  "feat/update-a",
		"message": "update a.txt to v2",
	}, false, 64000)
	if err != nil || res.Status == models.CallStatusFailed {
		t.Fatalf("git_commit_push feature branch failed: err=%v res=%+v", err, res)
	}

	// 5. bash must not be available in read-only mode.
	if _, err := sess.Execute(context.Background(), "bash", map[string]any{"command": "echo hi"}, true, 64000); err == nil {
		t.Fatal("expected bash to be unavailable on readonly registry")
	}
}
