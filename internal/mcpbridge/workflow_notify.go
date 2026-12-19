package mcpbridge

import (
	"crypto/tls"
	"fmt"
	"net"
	"net/smtp"
	"os"
	"regexp"
	"strings"
	"time"

	"github.com/millken/deepai-mcp-stdio/internal/config"
)

const (
	defaultSMTPHost    = "smtp.gmail.com"
	defaultSMTPPort    = 587
	defaultPasswordEnv = "DEEPAI_SMTP_PASSWORD"
	smtpDialTimeout    = 10 * time.Second
)

var githubPRURLRe = regexp.MustCompile(`https://github\.com/[A-Za-z0-9_.-]+/[A-Za-z0-9_.-]+/pull/[0-9]+`)

func sanitizeHeaderValue(s string) string {
	s = strings.ReplaceAll(s, "\r", " ")
	s = strings.ReplaceAll(s, "\n", " ")
	return strings.TrimSpace(s)
}

func extractPRURLs(text string) []string {
	matches := githubPRURLRe.FindAllString(text, -1)
	if len(matches) == 0 {
		return nil
	}
	seen := make(map[string]struct{}, len(matches))
	out := make([]string, 0, len(matches))
	for _, m := range matches {
		if _, dup := seen[m]; dup {
			continue
		}
		seen[m] = struct{}{}
		out = append(out, m)
	}
	return out
}

func buildWorkflowNotifyMessage(from, to, workDir string, entry workflowRunEntry, prURLs []string) []byte {
	status := entry.Status
	if status == "" {
		status = "unknown"
	}
	subject := sanitizeHeaderValue(fmt.Sprintf("[deepai-workflow] %s %s (%s)", status, entry.Name, entry.RunID))
	from = sanitizeHeaderValue(from)
	to = sanitizeHeaderValue(to)

	var b strings.Builder
	fmt.Fprintf(&b, "From: %s\r\n", from)
	fmt.Fprintf(&b, "To: %s\r\n", to)
	fmt.Fprintf(&b, "Subject: %s\r\n", subject)
	b.WriteString("MIME-Version: 1.0\r\n")
	b.WriteString("Content-Type: text/plain; charset=UTF-8\r\n")
	b.WriteString("\r\n")

	fmt.Fprintf(&b, "Workflow: %s\n", entry.Name)
	fmt.Fprintf(&b, "Run ID: %s\n", entry.RunID)
	fmt.Fprintf(&b, "Status: %s\n", status)
	if workDir != "" {
		fmt.Fprintf(&b, "Work Dir: %s\n", workDir)
	}
	if entry.outcome.DurationMS > 0 {
		fmt.Fprintf(&b, "Duration: %s\n", (time.Duration(entry.outcome.DurationMS) * time.Millisecond).Round(time.Second))
	}
	if len(prURLs) > 0 {
		b.WriteString("PRs:\n")
		for _, u := range prURLs {
			fmt.Fprintf(&b, "- %s\n", u)
		}
	}
	if entry.Error != "" {
		errText := entry.Error
		if len(errText) > 2000 {
			errText = errText[:2000] + "...(truncated)"
		}
		fmt.Fprintf(&b, "\nError:\n%s\n", errText)
	}
	if entry.SummaryPath != "" {
		fmt.Fprintf(&b, "\nSummary: %s\n", entry.SummaryPath)
	}
	if entry.LogPath != "" {
		fmt.Fprintf(&b, "Log: %s\n", entry.LogPath)
	}
	return []byte(b.String())
}

func sendWorkflowNotify(cfg config.WorkflowNotifyConfig, workDir string, entry workflowRunEntry, logf func(string)) {
	if !cfg.Enabled || strings.TrimSpace(cfg.To) == "" {
		return
	}
	if cfg.OnlyOnFailure && entry.Status == "ok" {
		return
	}
	pwEnv := strings.TrimSpace(cfg.PasswordEnv)
	if pwEnv == "" {
		pwEnv = defaultPasswordEnv
	}
	pass := os.Getenv(pwEnv)
	if pass == "" {
		if logf != nil {
			logf(fmt.Sprintf("[notify] skipped: env %s is empty", pwEnv))
		}
		return
	}

	host := strings.TrimSpace(cfg.SMTPHost)
	if host == "" {
		host = defaultSMTPHost
	}
	port := cfg.SMTPPort
	if port <= 0 {
		port = defaultSMTPPort
	}
	to := strings.TrimSpace(cfg.To)
	user := strings.TrimSpace(cfg.SMTPUser)
	if user == "" {
		user = to
	}
	from := strings.TrimSpace(cfg.From)
	if from == "" {
		from = user
	}

	var prURLs []string
	if entry.LogPath != "" {
		if raw, err := os.ReadFile(entry.LogPath); err == nil {
			prURLs = extractPRURLs(string(raw))
		}
	}

	msg := buildWorkflowNotifyMessage(from, to, workDir, entry, prURLs)
	if err := sendSMTPStartTLS(host, port, user, pass, from, to, msg); err != nil {
		if logf != nil {
			logf(fmt.Sprintf("[notify] send failed: %v", err))
		}
		return
	}
	if logf != nil {
		logf(fmt.Sprintf("[notify] sent to %s", to))
	}
}

func sendSMTPStartTLS(host string, port int, user, pass, from, to string, msg []byte) error {
	addr := net.JoinHostPort(host, fmt.Sprintf("%d", port))
	conn, err := net.DialTimeout("tcp", addr, smtpDialTimeout)
	if err != nil {
		return fmt.Errorf("dial %s: %w", addr, err)
	}
	_ = conn.SetDeadline(time.Now().Add(20 * time.Second))

	client, err := smtp.NewClient(conn, host)
	if err != nil {
		_ = conn.Close()
		return fmt.Errorf("smtp client: %w", err)
	}
	defer client.Close()

	if err := client.StartTLS(&tls.Config{ServerName: host}); err != nil {
		return fmt.Errorf("starttls: %w", err)
	}
	if err := client.Auth(smtp.PlainAuth("", user, pass, host)); err != nil {
		return fmt.Errorf("auth: %w", err)
	}
	if err := client.Mail(from); err != nil {
		return fmt.Errorf("mail from: %w", err)
	}
	if err := client.Rcpt(to); err != nil {
		return fmt.Errorf("rcpt to: %w", err)
	}
	wc, err := client.Data()
	if err != nil {
		return fmt.Errorf("data: %w", err)
	}
	if _, err := wc.Write(msg); err != nil {
		_ = wc.Close()
		return fmt.Errorf("write body: %w", err)
	}
	if err := wc.Close(); err != nil {
		return fmt.Errorf("close body: %w", err)
	}
	return client.Quit()
}
