package mcpbridge

import (
	"crypto/tls"
	"encoding/binary"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/smtp"
	"net/url"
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
	eventThreadSubject = "[deepai-events]"
	eventThreadRootID  = "<deepai-events-root@deepai.local>"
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

func writeEventHeaders(b *strings.Builder, from, to, msgIDTag string) {
	from = sanitizeHeaderValue(from)
	to = sanitizeHeaderValue(to)
	tag := sanitizeHeaderValue(msgIDTag)
	if tag == "" {
		tag = "event"
	}
	fmt.Fprintf(b, "From: %s\r\n", from)
	fmt.Fprintf(b, "To: %s\r\n", to)
	fmt.Fprintf(b, "Subject: %s\r\n", eventThreadSubject)
	fmt.Fprintf(b, "Message-ID: <%s-%d@deepai.local>\r\n", tag, time.Now().UnixNano())
	fmt.Fprintf(b, "In-Reply-To: %s\r\n", eventThreadRootID)
	fmt.Fprintf(b, "References: %s\r\n", eventThreadRootID)
	b.WriteString("MIME-Version: 1.0\r\n")
	b.WriteString("Content-Type: text/plain; charset=UTF-8\r\n")
	b.WriteString("\r\n")
}

func buildWorkflowNotifyMessage(from, to, workDir string, entry workflowRunEntry, prURLs []string) []byte {
	status := entry.Status
	if status == "" {
		status = "unknown"
	}

	var b strings.Builder
	writeEventHeaders(&b, from, to, sanitizeHeaderValue(entry.RunID))

	fmt.Fprintf(&b, "[workflow] %s %s (%s)\n", status, sanitizeHeaderValue(entry.Name), sanitizeHeaderValue(entry.RunID))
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

func buildBashTaskNotifyMessage(from, to string, snap bashTaskSnapshot, logTail string) []byte {
	var b strings.Builder
	writeEventHeaders(&b, from, to, sanitizeHeaderValue(snap.ID))

	fmt.Fprintf(&b, "[task] %s %s (exit=%d)\n", snap.Status, snap.ID, snap.ExitCode)
	fmt.Fprintf(&b, "Task ID: %s\n", snap.ID)
	fmt.Fprintf(&b, "Status: %s\n", snap.Status)
	fmt.Fprintf(&b, "Exit Code: %d\n", snap.ExitCode)
	if snap.Dir != "" {
		fmt.Fprintf(&b, "Work Dir: %s\n", snap.Dir)
	}
	fmt.Fprintf(&b, "Duration: %s\n", snap.elapsed().Round(time.Second))
	if snap.Command != "" {
		fmt.Fprintf(&b, "Command: %s\n", compactCommand(snap.Command, 300))
	}
	if snap.LogPath != "" {
		fmt.Fprintf(&b, "Log: %s\n", snap.LogPath)
	}
	if strings.TrimSpace(logTail) != "" {
		fmt.Fprintf(&b, "\nLog Tail:\n%s\n", logTail)
	}
	return []byte(b.String())
}

func readLogTail(logPath string, maxBytes int) string {
	if logPath == "" || maxBytes <= 0 {
		return ""
	}
	info, err := os.Stat(logPath)
	if err != nil || info.Size() == 0 {
		return ""
	}
	off := max(info.Size()-int64(maxBytes), 0)
	chunk, _, err := readLogSlice(logPath, off, maxBytes)
	if err != nil {
		return ""
	}
	return strings.TrimSpace(chunk)
}

func sendEventNotify(cfg config.WorkflowNotifyConfig, isOK bool, build func(from, to string) []byte, logf func(string)) {
	if !cfg.Enabled || strings.TrimSpace(cfg.To) == "" {
		return
	}
	if cfg.OnlyOnFailure && isOK {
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

	msg := build(from, to)
	if err := sendSMTPStartTLS(host, port, user, pass, from, to, strings.TrimSpace(cfg.ProxyURL), msg); err != nil {
		if logf != nil {
			logf(fmt.Sprintf("[notify] send failed: %v", err))
		}
		return
	}
	if logf != nil {
		logf(fmt.Sprintf("[notify] sent to %s", to))
	}
}

func sendWorkflowNotify(cfg config.WorkflowNotifyConfig, workDir string, entry workflowRunEntry, logf func(string)) {
	sendEventNotify(cfg, entry.Status == "ok", func(from, to string) []byte {
		var prURLs []string
		if entry.LogPath != "" {
			if raw, err := os.ReadFile(entry.LogPath); err == nil {
				prURLs = extractPRURLs(string(raw))
			}
		}
		return buildWorkflowNotifyMessage(from, to, workDir, entry, prURLs)
	}, logf)
}

func sendBashTaskNotify(cfg config.WorkflowNotifyConfig, snap bashTaskSnapshot) {
	sendEventNotify(cfg, snap.Status == taskStatusCompleted, func(from, to string) []byte {
		return buildBashTaskNotifyMessage(from, to, snap, readLogTail(snap.LogPath, 2000))
	}, func(msg string) {
		slog.Info("bash task notify", "task_id", snap.ID, "status", snap.Status, "detail", msg)
	})
}

func dialViaSOCKS5(proxyAddr, targetHost string, targetPort int, timeout time.Duration) (net.Conn, error) {
	conn, err := net.DialTimeout("tcp", proxyAddr, timeout)
	if err != nil {
		return nil, fmt.Errorf("dial socks5 %s: %w", proxyAddr, err)
	}
	_ = conn.SetDeadline(time.Now().Add(timeout))
	if _, err := conn.Write([]byte{0x05, 0x01, 0x00}); err != nil {
		_ = conn.Close()
		return nil, fmt.Errorf("socks5 greeting write: %w", err)
	}
	var greet [2]byte
	if _, err := io.ReadFull(conn, greet[:]); err != nil {
		_ = conn.Close()
		return nil, fmt.Errorf("socks5 greeting read: %w", err)
	}
	if greet[0] != 0x05 || greet[1] != 0x00 {
		_ = conn.Close()
		return nil, fmt.Errorf("socks5 auth rejected: %x", greet)
	}
	if len(targetHost) > 255 {
		_ = conn.Close()
		return nil, fmt.Errorf("socks5 target host too long: %d", len(targetHost))
	}
	req := make([]byte, 0, 7+len(targetHost))
	req = append(req, 0x05, 0x01, 0x00, 0x03, byte(len(targetHost)))
	req = append(req, targetHost...)
	req = binary.BigEndian.AppendUint16(req, uint16(targetPort))
	if _, err := conn.Write(req); err != nil {
		_ = conn.Close()
		return nil, fmt.Errorf("socks5 connect write: %w", err)
	}
	var hdr [4]byte
	if _, err := io.ReadFull(conn, hdr[:]); err != nil {
		_ = conn.Close()
		return nil, fmt.Errorf("socks5 connect read: %w", err)
	}
	if hdr[1] != 0x00 {
		_ = conn.Close()
		return nil, fmt.Errorf("socks5 connect failed with code %d", hdr[1])
	}
	var drain int
	switch hdr[3] {
	case 0x01:
		drain = 4 + 2
	case 0x03:
		var ln [1]byte
		if _, err := io.ReadFull(conn, ln[:]); err != nil {
			_ = conn.Close()
			return nil, fmt.Errorf("socks5 reply addr len: %w", err)
		}
		drain = int(ln[0]) + 2
	case 0x04:
		drain = 16 + 2
	default:
		_ = conn.Close()
		return nil, fmt.Errorf("socks5 unexpected atyp %d", hdr[3])
	}
	buf := make([]byte, drain)
	if _, err := io.ReadFull(conn, buf); err != nil {
		_ = conn.Close()
		return nil, fmt.Errorf("socks5 reply drain: %w", err)
	}
	return conn, nil
}

func sendSMTPStartTLS(host string, port int, user, pass, from, to, proxyURL string, msg []byte) error {
	var conn net.Conn
	var err error
	if proxyURL != "" {
		u, parseErr := url.Parse(proxyURL)
		if parseErr != nil {
			return fmt.Errorf("parse proxy_url: %w", parseErr)
		}
		if u.Scheme != "socks5" && u.Scheme != "socks5h" {
			return fmt.Errorf("unsupported proxy_url scheme %q (want socks5 or socks5h)", u.Scheme)
		}
		conn, err = dialViaSOCKS5(u.Host, host, port, smtpDialTimeout)
		if err != nil {
			return err
		}
	} else {
		addr := net.JoinHostPort(host, fmt.Sprintf("%d", port))
		conn, err = net.DialTimeout("tcp", addr, smtpDialTimeout)
		if err != nil {
			return fmt.Errorf("dial %s: %w", addr, err)
		}
	}
	_ = conn.SetDeadline(time.Now().Add(20 * time.Second))

	if port == 465 {
		tlsConn := tls.Client(conn, &tls.Config{ServerName: host})
		if err := tlsConn.Handshake(); err != nil {
			_ = conn.Close()
			return fmt.Errorf("tls handshake: %w", err)
		}
		conn = tlsConn
	}

	client, err := smtp.NewClient(conn, host)
	if err != nil {
		_ = conn.Close()
		return fmt.Errorf("smtp client: %w", err)
	}
	defer client.Close()

	if port != 465 {
		if err := client.StartTLS(&tls.Config{ServerName: host}); err != nil {
			return fmt.Errorf("starttls: %w", err)
		}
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
