package mcpbridge

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	_ "modernc.org/sqlite"

	"github.com/millken/deepai-gemini-app/internal/oauth"
)

func TestHTTPStreamableMCPAndOAuthEndToEnd(t *testing.T) {
	dir := t.TempDir()
	if resolved, err := filepath.EvalSymlinks(dir); err == nil {
		dir = resolved
	}
	if err := os.WriteFile(filepath.Join(dir, "main.go"), []byte("package main\n// FIND_ME_TOKEN\n"), 0o644); err != nil {
		t.Fatalf("write main.go: %v", err)
	}
	if err := os.WriteFile(filepath.Join(dir, "secret.pem"), []byte("FIND_ME_TOKEN_IN_PEM\n"), 0o644); err != nil {
		t.Fatalf("write secret.pem: %v", err)
	}

	db, err := sql.Open("sqlite", ":memory:")
	if err != nil {
		t.Fatalf("open sqlite: %v", err)
	}
	db.SetMaxOpenConns(1)
	t.Cleanup(func() { _ = db.Close() })

	pool := NewSessionPool(PoolConfig{
		Workspaces: map[string]WorkspaceConfig{
			"demo": {
				Name:       "demo",
				Root:       dir,
				AllowWrite: true,
				DenyPaths:  []string{".env", "*.pem"},
			},
		},
		DefaultWS:   "demo",
		IdleTTL:     time.Minute,
		MaxOutBytes: 8192,
		Scrubber:    NewScrubber(nil),
	})

	var ts *httptest.Server
	mux := http.NewServeMux()
	ts = httptest.NewServer(mux)
	t.Cleanup(ts.Close)

	authSrv, err := oauth.NewServer(db, oauth.Config{
		Issuer:                  ts.URL,
		ResourceURL:             ts.URL + "/mcp",
		ScopesSupported:         []string{"mcp:read", "mcp:write"},
		AllowedRedirectPrefixes: []string{"https://oauth-redirect.googleusercontent.com/r/"},
		VerifyUser: func(_ context.Context, user, pass, _ string) (string, bool) {
			return "admin", user == "admin" && pass == "pw"
		},
	})
	if err != nil {
		t.Fatalf("oauth.NewServer: %v", err)
	}
	authSrv.RegisterRoutes(mux)
	mux.Handle("/mcp/readonly", authSrv.RequireBearer("mcp:read", NewStreamableHandler(EndpointConfig{
		ServerName: "deepai-readonly",
		Version:    "0.1.0",
		ReadOnly:   true,
		Pool:       pool,
	})))

	client := &http.Client{
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}

	// 1. Unauthenticated /mcp/readonly returns 401 pointing to /mcp/readonly resource metadata.
	resp, err := client.Post(ts.URL+"/mcp/readonly", "application/json", strings.NewReader(`{}`))
	if err != nil {
		t.Fatalf("unauth post: %v", err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("unauth status = %d, want 401", resp.StatusCode)
	}
	wantMetaURL := ts.URL + "/.well-known/oauth-protected-resource/mcp/readonly"
	if !strings.Contains(resp.Header.Get("WWW-Authenticate"), wantMetaURL) {
		t.Fatalf("WWW-Authenticate = %q, want %q", resp.Header.Get("WWW-Authenticate"), wantMetaURL)
	}

	// 2. RFC 9728 protected resource metadata matches exact /mcp/readonly URL.
	resp, err = client.Get(wantMetaURL)
	if err != nil {
		t.Fatalf("get protected resource metadata: %v", err)
	}
	var prMeta map[string]any
	_ = json.NewDecoder(resp.Body).Decode(&prMeta)
	_ = resp.Body.Close()
	if prMeta["resource"] != ts.URL+"/mcp/readonly" {
		t.Fatalf("resource = %v, want %s", prMeta["resource"], ts.URL+"/mcp/readonly")
	}

	// 3. Complete DCR + Authorize + PKCE Token flow to obtain Bearer access token.
	redirectURI := "https://oauth-redirect.googleusercontent.com/r/gemini"
	resp, err = client.Post(ts.URL+"/oauth/register", "application/json", strings.NewReader(
		`{"client_name":"Gemini","redirect_uris":["`+redirectURI+`"],"token_endpoint_auth_method":"none"}`,
	))
	if err != nil || resp.StatusCode != http.StatusCreated {
		t.Fatalf("DCR failed: err=%v status=%d", err, resp.StatusCode)
	}
	var reg struct {
		ClientID string `json:"client_id"`
	}
	_ = json.NewDecoder(resp.Body).Decode(&reg)
	_ = resp.Body.Close()

	verifier := "0123456789abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ"
	sum := sha256.Sum256([]byte(verifier))
	challenge := base64.RawURLEncoding.EncodeToString(sum[:])

	q := url.Values{
		"response_type":         {"code"},
		"client_id":             {reg.ClientID},
		"redirect_uri":          {redirectURI},
		"scope":                 {"mcp:read"},
		"code_challenge":        {challenge},
		"code_challenge_method": {"S256"},
	}
	resp, err = client.Get(ts.URL + "/oauth/authorize?" + q.Encode())
	if err != nil || resp.StatusCode != http.StatusOK {
		t.Fatalf("authorize GET failed: err=%v status=%d", err, resp.StatusCode)
	}
	var csrf *http.Cookie
	for _, c := range resp.Cookies() {
		if c.Name == "deepai_oauth_csrf" {
			csrf = c
		}
	}
	_ = resp.Body.Close()
	if csrf == nil {
		t.Fatal("missing csrf cookie")
	}

	form := url.Values{
		"response_type":         {"code"},
		"client_id":             {reg.ClientID},
		"redirect_uri":          {redirectURI},
		"scope":                 {"mcp:read"},
		"code_challenge":        {challenge},
		"code_challenge_method": {"S256"},
		"csrf_nonce":            {csrf.Value},
		"username":              {"admin"},
		"password":              {"pw"},
		"decision":              {"allow"},
	}
	req, _ := http.NewRequest("POST", ts.URL+"/oauth/authorize", strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.AddCookie(csrf)
	resp, err = client.Do(req)
	if err != nil || resp.StatusCode != http.StatusFound {
		t.Fatalf("authorize POST failed: err=%v status=%d", err, resp.StatusCode)
	}
	loc, _ := url.Parse(resp.Header.Get("Location"))
	_ = resp.Body.Close()
	code := loc.Query().Get("code")

	tokForm := url.Values{
		"grant_type":    {"authorization_code"},
		"client_id":     {reg.ClientID},
		"redirect_uri":  {redirectURI},
		"code":          {code},
		"code_verifier": {verifier},
	}
	resp, err = client.PostForm(ts.URL+"/oauth/token", tokForm)
	if err != nil || resp.StatusCode != http.StatusOK {
		t.Fatalf("token exchange failed: err=%v status=%d", err, resp.StatusCode)
	}
	var tok struct {
		AccessToken string `json:"access_token"`
	}
	_ = json.NewDecoder(resp.Body).Decode(&tok)
	_ = resp.Body.Close()

	callMCP := func(payload map[string]any) map[string]any {
		t.Helper()
		b, _ := json.Marshal(payload)
		req, _ := http.NewRequest("POST", ts.URL+"/mcp/readonly", bytes.NewReader(b))
		req.Header.Set("Authorization", "Bearer "+tok.AccessToken)
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Accept", "application/json, text/event-stream")
		r, err := client.Do(req)
		if err != nil {
			t.Fatalf("MCP HTTP call failed: %v", err)
		}
		defer func() { _ = r.Body.Close() }()
		raw, _ := io.ReadAll(r.Body)
		if r.StatusCode != http.StatusOK {
			t.Fatalf("MCP status = %d, body = %s", r.StatusCode, string(raw))
		}
		return parseMCPJSONRPC(t, raw)
	}

	// 4. initialize + tools/list verify readOnlyHint and absence of write tools.
	_ = callMCP(map[string]any{
		"jsonrpc": "2.0",
		"id":      1,
		"method":  "initialize",
		"params": map[string]any{
			"protocolVersion": "2025-03-26",
			"clientInfo":      map[string]any{"name": "test", "version": "1.0"},
		},
	})

	listResp := callMCP(map[string]any{"jsonrpc": "2.0", "id": 2, "method": "tools/list"})
	listJSON, _ := json.Marshal(listResp)
	if strings.Contains(string(listJSON), `"write_file"`) || strings.Contains(string(listJSON), `"edit_file"`) {
		t.Fatalf("readonly endpoint exposed write tools: %s", string(listJSON))
	}
	if !strings.Contains(string(listJSON), `"readOnlyHint":true`) {
		t.Fatalf("missing readOnlyHint annotation in tools/list: %s", string(listJSON))
	}

	// 5. grep on "." must return main.go match but filter out secret.pem.
	grepResp := callMCP(map[string]any{
		"jsonrpc": "2.0",
		"id":      3,
		"method":  "tools/call",
		"params": map[string]any{
			"name":      "grep",
			"arguments": map[string]any{"workspace": "demo", "pattern": "FIND_ME_TOKEN"},
		},
	})
	grepStr, _ := json.Marshal(grepResp)
	if !strings.Contains(string(grepStr), "main.go") || strings.Contains(string(grepStr), "secret.pem") {
		t.Fatalf("grep DenyPaths filter failed: %s", string(grepStr))
	}

	// 6. run_code constructed secret must be scrubbed at Execute exit.
	rcResp := callMCP(map[string]any{
		"jsonrpc": "2.0",
		"id":      4,
		"method":  "tools/call",
		"params": map[string]any{
			"name":      "run_code",
			"arguments": map[string]any{"workspace": "demo", "script": `return "ghp_" + "1234567890abcdefghij1234567890";`},
		},
	})
	rcStr, _ := json.Marshal(rcResp)
	if strings.Contains(string(rcStr), "ghp_1234567890") || !strings.Contains(string(rcStr), "[REDACTED:SECRET]") {
		t.Fatalf("run_code output was not scrubbed: %s", string(rcStr))
	}
}

func parseMCPJSONRPC(t *testing.T, raw []byte) map[string]any {
	t.Helper()
	trimmed := bytes.TrimSpace(raw)
	var out map[string]any
	if err := json.Unmarshal(trimmed, &out); err == nil {
		return out
	}
	for _, line := range strings.Split(string(trimmed), "\n") {
		if data, ok := strings.CutPrefix(strings.TrimSpace(line), "data:"); ok {
			if err := json.Unmarshal([]byte(strings.TrimSpace(data)), &out); err == nil {
				return out
			}
		}
	}
	t.Fatalf("unable to parse MCP JSON-RPC response: %s", string(raw))
	return nil
}
