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

		if err == nil {
			filterDeniedResult(call.Name, &res, ws)
		}
		finalizeToolResult(call.Name, &res, scrubber, maxOutBytes)
		return res, err
	}
	return wrapped
}

type globCappedPayload struct {
	Matches   []string `json:"matches"`
	Total     int      `json:"total"`
	Truncated bool     `json:"truncated"`
	Note      string   `json:"note"`
}

func finalizeToolResult(toolName string, res *models.ToolResult, scrubber *Scrubber, maxOutBytes int) {
	if scrubber != nil {
		res.Error = scrubber.Scrub(res.Error)
		if len(res.Data) > 0 {
			res.Data = scrubDataMap(scrubber, res.Data)
		}
	}

	switch toolName {
	case "bash":
		if len(res.Data) > 0 {
			fitBashResult(res, maxOutBytes)
			return
		}
	case "glob":
		if res.Content != "" {
			res.Content = fitGlobContent(res.Content, scrubber, maxOutBytes)
			return
		}
	}

	if scrubber != nil {
		res.Content = scrubber.Scrub(res.Content)
	}
	if maxOutBytes > 0 && len(res.Content) > maxOutBytes {
		res.Content = models.TruncateBytes(res.Content, maxOutBytes) + "\n... (output truncated)"
	}
}

func scrubDataMap(s *Scrubber, data map[string]any) map[string]any {
	raw, err := json.Marshal(data)
	if err != nil {
		return data
	}
	var normalized map[string]any
	if err := json.Unmarshal(raw, &normalized); err != nil {
		return data
	}
	for k, v := range normalized {
		normalized[k] = scrubJSONValue(s, v)
	}
	return normalized
}

func scrubJSONValue(s *Scrubber, v any) any {
	switch val := v.(type) {
	case string:
		return s.Scrub(val)
	case []any:
		for i, elem := range val {
			val[i] = scrubJSONValue(s, elem)
		}
		return val
	case map[string]any:
		for k, elem := range val {
			val[k] = scrubJSONValue(s, elem)
		}
		return val
	default:
		return v
	}
}

func fitBashResult(res *models.ToolResult, maxOutBytes int) {
	stdout, _ := res.Data["stdout"].(string)
	stderr, _ := res.Data["stderr"].(string)

	budget := bashOutputCap
	if maxOutBytes > 0 && maxOutBytes < budget {
		budget = maxOutBytes
	}

	for range 4 {
		so, se := stdout, stderr
		if len(so)+len(se) > budget {
			so = truncateHeadTail(so, budget)
			se = truncateHeadTail(se, max(0, budget-len(so)))
		}
		res.Data["stdout"] = so
		res.Data["stderr"] = se
		raw, err := json.Marshal(res.Data)
		if err != nil {
			break
		}
		res.Content = string(raw)
		if maxOutBytes <= 0 || len(raw) <= maxOutBytes || budget == 0 {
			break
		}
		excess := len(raw) - maxOutBytes
		budget = max(0, min(len(so)+len(se), budget)-excess-64)
	}

	const timeoutMarker = " (partial output in stdout/stderr): "
	if idx := strings.Index(res.Error, timeoutMarker); idx > 0 {
		res.Error = res.Error[:idx+len(timeoutMarker)] + res.Content
	}
}

func fitGlobContent(content string, scrubber *Scrubber, maxOutBytes int) string {
	var list []string
	if err := json.Unmarshal([]byte(content), &list); err == nil {
		if scrubber != nil {
			for i, p := range list {
				list[i] = scrubber.Scrub(p)
			}
		}
		if raw, err := json.Marshal(list); err == nil && (maxOutBytes <= 0 || len(raw) <= maxOutBytes) {
			return string(raw)
		}
		return marshalCappedGlob(globCappedPayload{
			Matches:   list,
			Total:     len(list),
			Truncated: true,
			Note:      "results capped to fit max_output_bytes",
		}, maxOutBytes)
	}

	var capped globCappedPayload
	if err := json.Unmarshal([]byte(content), &capped); err == nil && capped.Matches != nil {
		if scrubber != nil {
			for i, p := range capped.Matches {
				capped.Matches[i] = scrubber.Scrub(p)
			}
			capped.Note = scrubber.Scrub(capped.Note)
		}
		return marshalCappedGlob(capped, maxOutBytes)
	}

	if scrubber != nil {
		content = scrubber.Scrub(content)
	}
	if maxOutBytes > 0 && len(content) > maxOutBytes {
		return models.TruncateBytes(content, maxOutBytes) + "\n... (output truncated)"
	}
	return content
}

func marshalCappedGlob(capped globCappedPayload, maxOutBytes int) string {
	raw, err := json.Marshal(capped)
	if err != nil {
		return "[]"
	}
	for maxOutBytes > 0 && len(raw) > maxOutBytes && len(capped.Matches) > 0 {
		next := len(capped.Matches)*maxOutBytes/len(raw) - 1
		next = max(0, min(next, len(capped.Matches)-1))
		capped.Matches = capped.Matches[:next]
		capped.Truncated = true
		if capped.Note == "" {
			capped.Note = "results capped to fit max_output_bytes"
		}
		raw, err = json.Marshal(capped)
		if err != nil {
			return "[]"
		}
	}
	return string(raw)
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
		rawRoot, _ := firstStringArg(args, "root", "path")
		if rawRoot == "" {
			rawRoot = "."
		}
		absRoot, err := resolveInsideRoot(ws.Root, rawRoot, ws.DenyPaths)
		if err != nil {
			return err
		}
		delete(args, "path")
		args["root"] = absRoot
		args["include_hidden"] = false
		if pat, ok := args["pattern"].(string); ok {
			pat = strings.TrimSpace(pat)
			if pat != "" && (filepath.IsAbs(pat) || strings.HasPrefix(pat, "~") || strings.Contains(pat, "..")) {
				return fmt.Errorf("glob pattern must be relative and cannot contain '..' or '~'")
			}
			args["pattern"] = pat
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
		args["include_hidden"] = false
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
				if isAllowedWorkspacePath(ws, p) {
					filtered = append(filtered, p)
				}
			}
			if raw, err := json.Marshal(filtered); err == nil {
				res.Content = string(raw)
			}
			return
		}
		var capped globCappedPayload
		if err := json.Unmarshal([]byte(res.Content), &capped); err == nil && capped.Matches != nil {
			filtered := make([]string, 0, len(capped.Matches))
			for _, p := range capped.Matches {
				if isAllowedWorkspacePath(ws, p) {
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
				if p, ok := extractGrepLinePath(line); ok && !isAllowedWorkspacePath(ws, p) {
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
							if isAllowedWorkspacePath(ws, m.File) {
								filtered = append(filtered, m)
							}
						}
						res.Data["matches"] = filtered
					}
				}
			}
		}

	case "code_map":
		if res.Content != "" {
			res.Content = filterCodeMapContent(res.Content, ws)
		}
	}
}

func filterCodeMapContent(content string, ws WorkspaceConfig) string {
	lines := strings.Split(content, "\n")
	kept := make([]string, 0, len(lines))

	if strings.HasPrefix(content, "===== ") || strings.Contains(content, "\n===== ") {
		skipBlock := false
		for _, line := range lines {
			if rest, ok := strings.CutPrefix(line, "===== "); ok && strings.HasSuffix(rest, " =====") {
				if idx := strings.LastIndex(rest, " ("); idx > 0 {
					skipBlock = !isAllowedWorkspacePath(ws, rest[:idx])
					if skipBlock {
						continue
					}
				}
			} else if isCodeMapTrailer(line) {
				skipBlock = false
			} else if !skipBlock && !strings.HasPrefix(line, " ") && !strings.HasPrefix(line, "[") {
				if idx := strings.LastIndex(line, "  ("); idx > 0 && !isAllowedWorkspacePath(ws, line[:idx]) {
					continue
				}
			}
			if !skipBlock {
				kept = append(kept, line)
			}
		}
		return strings.Join(kept, "\n")
	}

	skipSym := false
	for _, line := range lines {
		if line == "" || strings.HasPrefix(line, "[") {
			skipSym = false
			kept = append(kept, line)
			continue
		}
		if strings.HasPrefix(line, "  L ") {
			if !skipSym {
				kept = append(kept, line)
			}
			continue
		}
		if idx := strings.LastIndex(line, "  ("); idx > 0 {
			skipSym = !isAllowedWorkspacePath(ws, line[:idx])
			if !skipSym {
				kept = append(kept, line)
			}
			continue
		}
		kept = append(kept, line)
	}
	return strings.Join(kept, "\n")
}

func isCodeMapTrailer(line string) bool {
	return strings.HasPrefix(line, "[") && strings.HasSuffix(line, "]") &&
		(strings.Contains(line, "files with content") ||
			strings.Contains(line, "Showing ") ||
			strings.Contains(line, "Use depth=api") ||
			strings.Contains(line, "test files/dirs skipped"))
}

func extractGrepLinePath(line string) (string, bool) {
	if idx := strings.IndexByte(line, ':'); idx > 0 {
		return line[:idx], true
	}
	if idx := strings.LastIndex(line, " ("); idx > 0 && strings.HasSuffix(line, ")") {
		return line[:idx], true
	}
	return "", false
}

func isAllowedWorkspacePath(ws WorkspaceConfig, target string) bool {
	_, err := resolveInsideRoot(ws.Root, target, ws.DenyPaths)
	return err == nil
}

func isDeniedPath(root, target string, denyPatterns []string) bool {
	if len(denyPatterns) == 0 || strings.TrimSpace(target) == "" {
		return false
	}
	cleanRoot := filepath.Clean(root)
	clean := filepath.Clean(target)
	rel := clean
	if filepath.IsAbs(clean) {
		r, err := filepath.Rel(cleanRoot, clean)
		if err != nil {
			return false
		}
		rel = r
	}
	slashRel := filepath.ToSlash(rel)
	if slashRel == "." || slashRel == "" {
		return false
	}
	segs := strings.Split(slashRel, "/")
	for _, rawPat := range denyPatterns {
		pat := strings.TrimSpace(filepath.ToSlash(rawPat))
		pat = strings.TrimPrefix(pat, "./")
		pat = strings.TrimSuffix(pat, "/**")
		pat = strings.TrimSuffix(pat, "/")
		if pat == "" {
			continue
		}
		if !strings.Contains(pat, "/") {
			for _, seg := range segs {
				if matched, _ := filepath.Match(pat, seg); matched {
					return true
				}
			}
			continue
		}
		prefix := ""
		for i, seg := range segs {
			if i == 0 {
				prefix = seg
			} else {
				prefix += "/" + seg
			}
			if matched, _ := filepath.Match(pat, prefix); matched {
				return true
			}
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
