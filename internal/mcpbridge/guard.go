package mcpbridge

import (
	"encoding/json"
	"os"
	"regexp"
	"strings"

	"github.com/millken/deepai/pkg/models"
)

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
	stdout, hasOut := res.Data["stdout"].(string)
	stderr, hasErr := res.Data["stderr"].(string)

	budget := bashOutputCap
	if maxOutBytes > 0 && maxOutBytes < budget {
		budget = maxOutBytes
	}

	if hasOut || hasErr {
		for range 4 {
			so, se := stdout, stderr
			if len(so)+len(se) > budget {
				so = truncateHeadTail(so, budget)
				se = truncateHeadTail(se, max(0, budget-len(so)))
			}
			if hasOut {
				res.Data["stdout"] = so
			}
			if hasErr {
				res.Data["stderr"] = se
			}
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
	} else if raw, err := json.Marshal(res.Data); err == nil {
		res.Content = string(raw)
	}

	// Trim task list items when action="list" exceeds maxOutBytes (keep newest tasks).
	if maxOutBytes > 0 && len(res.Content) > maxOutBytes {
		if _, hasTasks := res.Data["tasks"]; hasTasks {
			fitBashTaskList(res, maxOutBytes)
		}
	}

	// If metadata still exceeds maxOutBytes (e.g. tiny max_output_bytes), drop optional hint
	// and enforce a hard cap with truncation marker.
	if maxOutBytes > 0 && len(res.Content) > maxOutBytes {
		if _, hasHint := res.Data["hint"]; hasHint {
			delete(res.Data, "hint")
			if raw, err := json.Marshal(res.Data); err == nil {
				res.Content = string(raw)
			}
		}
	}
	if maxOutBytes > 0 && len(res.Content) > maxOutBytes {
		res.Content = truncateHeadTail(res.Content, maxOutBytes)
	}

	const timeoutMarker = " (partial output in stdout/stderr): "
	if idx := strings.Index(res.Error, timeoutMarker); idx > 0 {
		res.Error = res.Error[:idx+len(timeoutMarker)] + res.Content
	}
}

func fitBashTaskList(res *models.ToolResult, maxOutBytes int) {
	// Normalize tasks slice (may be []map[string]any or []any depending on whether scrubber ran).
	rawTasks, err := json.Marshal(res.Data["tasks"])
	if err != nil {
		return
	}
	var items []any
	if err := json.Unmarshal(rawTasks, &items); err != nil {
		return
	}
	for len(items) > 0 && len(res.Content) > maxOutBytes {
		items = items[1:]
		res.Data["tasks"] = items
		res.Data["truncated"] = true
		res.Data["note"] = "tasks capped to fit max_output_bytes"
		raw, merr := json.Marshal(res.Data)
		if merr != nil {
			return
		}
		res.Content = string(raw)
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

func firstStringArg(args map[string]any, keys ...string) (val, matchedKey string) {
	for _, k := range keys {
		if s, ok := args[k].(string); ok && strings.TrimSpace(s) != "" {
			return s, k
		}
	}
	return "", keys[0]
}
