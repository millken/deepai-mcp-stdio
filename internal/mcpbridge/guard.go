package mcpbridge

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"strings"

	"github.com/millken/deepai/pkg/models"
)

type WorkspaceConfig struct {
	Name       string
	Root       string
	AllowWrite bool
	AllowExec  bool
	DenyPaths  []string
}

type Scrubber struct {
	envSecrets map[string]string
}

var tokenPatterns = []*regexp.Regexp{
	regexp.MustCompile(`gh[pousr]_[A-Za-z0-9_]{20,}`),
	regexp.MustCompile(`github_pat_[A-Za-z0-9_]{20,}`),
	regexp.MustCompile(`-----BEGIN [A-Z ]*PRIVATE KEY-----[\s\S]*?-----END [A-Z ]*PRIVATE KEY-----`),
}

func NewScrubber(envNames []string) *Scrubber {
	m := make(map[string]string, len(envNames))
	for _, name := range envNames {
		name = strings.TrimSpace(name)
		if name == "" {
			continue
		}
		if v := os.Getenv(name); v != "" {
			m[name] = v
		}
	}
	return &Scrubber{envSecrets: m}
}

func (s *Scrubber) Scrub(text string) string {
	if s == nil || text == "" {
		return text
	}
	out := text
	for name, val := range s.envSecrets {
		out = strings.ReplaceAll(out, val, "[REDACTED:"+name+"]")
	}
	for _, re := range tokenPatterns {
		out = re.ReplaceAllString(out, "[REDACTED:SECRET]")
	}
	return out
}

func wrapToolForWorkspace(base models.Tool, ws WorkspaceConfig, scrubber *Scrubber, maxOutBytes int) models.Tool {
	wrapped := base
	origHandler := base.Handler

	wrapped.Handler = func(ctx context.Context, call models.ToolCall) (models.ToolResult, error) {
		args := maps.Clone(call.Arguments)
		if args == nil {
			args = map[string]any{}
		}
		delete(args, "workspace")

		if err := rewriteAndCheckPaths(call.Name, args, ws); err != nil {
			return models.ToolResult{
				CallID:   call.ID,
				ToolName: call.Name,
				Status:   models.CallStatusFailed,
				Error:    err.Error(),
			}, err
		}

		call.Arguments = args
		res, err := origHandler(ctx, call)

		if err == nil && len(ws.DenyPaths) > 0 {
			filterDeniedResult(call.Name, &res, ws)
		}
		finalizeResult(&res, scrubber, maxOutBytes)
		return res, err
	}
	return wrapped
}

func finalizeResult(res *models.ToolResult, scrubber *Scrubber, maxOutBytes int) {
	if maxOutBytes > 0 && len(res.Content) > maxOutBytes {
		res.Content = models.TruncateBytes(res.Content, maxOutBytes) + "\n... (output truncated)"
	}
	if scrubber != nil {
		res.Content = scrubber.Scrub(res.Content)
		res.Error = scrubber.Scrub(res.Error)
	}
}

func rewriteAndCheckPaths(toolName string, args map[string]any, ws WorkspaceConfig) error {
	switch toolName {
	case "read_file", "write_file", "edit_file":
		raw, key := firstStringArg(args, "path", "file_path", "filePath")
		if raw == "" {
			return fmt.Errorf("%s: path is required", toolName)
		}
		abs, err := resolveInsideRoot(ws.Root, raw, ws.DenyPaths)
		if err != nil {
			return err
		}
		args[key] = abs

	case "glob":
		rawRoot, key := firstStringArg(args, "root", "path")
		if rawRoot == "" {
			rawRoot = "."
			key = "root"
		}
		absRoot, err := resolveInsideRoot(ws.Root, rawRoot, nil)
		if err != nil {
			return err
		}
		args[key] = absRoot
		args["include_hidden"] = false
		if pat, _ := args["pattern"].(string); pat != "" && (filepath.IsAbs(pat) || strings.Contains(pat, "..")) {
			return fmt.Errorf("glob pattern must be relative and cannot contain '..'")
		}

	case "grep", "code_map":
		rawPath, _ := args["path"].(string)
		if strings.TrimSpace(rawPath) == "" {
			rawPath = "."
		}
		abs, err := resolveInsideRoot(ws.Root, rawPath, ws.DenyPaths)
		if err != nil {
			return err
		}
		args["path"] = abs
		if toolName == "grep" {
			args["include_hidden"] = false
		}
	}
	return nil
}

func filterDeniedResult(toolName string, res *models.ToolResult, ws WorkspaceConfig) {
	switch toolName {
	case "glob":
		var list []string
		if err := json.Unmarshal([]byte(res.Content), &list); err == nil {
			filtered := make([]string, 0, len(list))
			for _, p := range list {
				if !isDeniedPath(ws.Root, p, ws.DenyPaths) {
					filtered = append(filtered, p)
				}
			}
			if raw, err := json.Marshal(filtered); err == nil {
				res.Content = string(raw)
			}
			return
		}
		var capped struct {
			Matches   []string `json:"matches"`
			Total     int      `json:"total"`
			Truncated bool     `json:"truncated"`
			Note      string   `json:"note"`
		}
		if err := json.Unmarshal([]byte(res.Content), &capped); err == nil && capped.Matches != nil {
			filtered := make([]string, 0, len(capped.Matches))
			for _, p := range capped.Matches {
				if !isDeniedPath(ws.Root, p, ws.DenyPaths) {
					filtered = append(filtered, p)
				}
			}
			capped.Matches = filtered
			if raw, err := json.Marshal(capped); err == nil {
				res.Content = string(raw)
			}
		}

	case "grep":
		if res.Content != "" {
			lines := strings.Split(res.Content, "\n")
			kept := make([]string, 0, len(lines))
			for _, line := range lines {
				if p, ok := extractGrepLinePath(line); ok && isDeniedPath(ws.Root, p, ws.DenyPaths) {
					continue
				}
				kept = append(kept, line)
			}
			res.Content = strings.Join(kept, "\n")
		}
		if res.Data != nil {
			if rawMatches, ok := res.Data["matches"]; ok {
				if b, err := json.Marshal(rawMatches); err == nil {
					var matches []struct {
						File    string `json:"file"`
						Line    int    `json:"line"`
						Content string `json:"content"`
					}
					if err := json.Unmarshal(b, &matches); err == nil {
						filtered := matches[:0]
						for _, m := range matches {
							if !isDeniedPath(ws.Root, m.File, ws.DenyPaths) {
								filtered = append(filtered, m)
							}
						}
						res.Data["matches"] = filtered
					}
				}
			}
		}
	}
}

func extractGrepLinePath(line string) (string, bool) {
	if idx := strings.IndexByte(line, ':'); idx > 0 {
		return line[:idx], true
	}
	if idx := strings.Index(line, " ("); idx > 0 && strings.HasSuffix(line, ")") {
		return line[:idx], true
	}
	return "", false
}

func isDeniedPath(root, target string, denyPatterns []string) bool {
	if len(denyPatterns) == 0 || strings.TrimSpace(target) == "" {
		return false
	}
	clean := filepath.Clean(target)
	rel := clean
	if filepath.IsAbs(clean) {
		if r, err := filepath.Rel(root, clean); err == nil {
			rel = r
		}
	}
	slashRel := filepath.ToSlash(rel)
	base := filepath.Base(clean)
	for _, pat := range denyPatterns {
		if matched, _ := filepath.Match(pat, base); matched {
			return true
		}
		if matched, _ := filepath.Match(pat, slashRel); matched {
			return true
		}
	}
	return false
}

func resolveInsideRoot(root, raw string, denyPatterns []string) (string, error) {
	raw = strings.TrimSpace(raw)
	if strings.HasPrefix(raw, "~") {
		return "", fmt.Errorf("home-relative path %q is not allowed", raw)
	}
	candidate := raw
	if !filepath.IsAbs(candidate) {
		candidate = filepath.Join(root, candidate)
	}
	candidate = filepath.Clean(candidate)

	resolved, err := evalSymlinksAllowMissing(candidate)
	if err != nil {
		return "", fmt.Errorf("resolve path %q: %w", raw, err)
	}
	rel, err := filepath.Rel(root, resolved)
	if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return "", fmt.Errorf("path %q escapes workspace root", raw)
	}

	if isDeniedPath(root, resolved, denyPatterns) {
		return "", fmt.Errorf("access to %q is denied by workspace policy", filepath.ToSlash(rel))
	}
	return resolved, nil
}

func evalSymlinksAllowMissing(p string) (string, error) {
	if resolved, err := filepath.EvalSymlinks(p); err == nil {
		return resolved, nil
	}
	dir := filepath.Dir(p)
	if dir == p {
		return p, nil
	}
	resolvedDir, err := evalSymlinksAllowMissing(dir)
	if err != nil {
		return "", err
	}
	return filepath.Join(resolvedDir, filepath.Base(p)), nil
}

func firstStringArg(args map[string]any, keys ...string) (val, matchedKey string) {
	for _, k := range keys {
		if s, ok := args[k].(string); ok && strings.TrimSpace(s) != "" {
			return s, k
		}
	}
	return "", keys[0]
}
