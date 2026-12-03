package oauth

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	_ "modernc.org/sqlite"
)

func newTestServer(t *testing.T) (*Server, *http.ServeMux) {
	t.Helper()
	db, err := sql.Open("sqlite", ":memory:")
	if err != nil {
		t.Fatalf("open sqlite: %v", err)
	}
	db.SetMaxOpenConns(1)
	t.Cleanup(func() { _ = db.Close() })

	srv, err := NewServer(db, Config{
		Issuer:          "https://mcp.example.com",
		ResourceURL:     "https://mcp.example.com/mcp",
		ScopesSupported: []string{"mcp:read", "mcp:write"},
		AllowedRedirectPrefixes: []string{
			"https://oauth-redirect.googleusercontent.com/r/",
		},
		AccessTokenTTL:  time.Hour,
		RefreshTokenTTL: 30 * 24 * time.Hour,
		AuthCodeTTL:     time.Minute,
		VerifyUser: func(_ context.Context, user, pass, _ string) (string, bool) {
			if user == "admin" && pass == "test-pass" {
				return "user-1", true
			}
			return "", false
		},
	})
	if err != nil {
		t.Fatalf("NewServer: %v", err)
	}
	mux := http.NewServeMux()
	srv.RegisterRoutes(mux)
	mux.Handle("/mcp/readonly", srv.RequireBearer("mcp:read", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		p, _ := PrincipalFromContext(r.Context())
		writeJSON(w, http.StatusOK, map[string]string{"sub": p.Sub})
	})))
	mux.Handle("/mcp", srv.RequireBearer("mcp:write", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		p, _ := PrincipalFromContext(r.Context())
		writeJSON(w, http.StatusOK, map[string]string{"sub": p.Sub})
	})))
	return srv, mux
}

func TestDiscoveryAndDCRAllowlist(t *testing.T) {
	_, mux := newTestServer(t)

	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest("GET", "/.well-known/oauth-authorization-server", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("discovery status = %d, want 200", rec.Code)
	}
	var meta map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &meta); err != nil {
		t.Fatalf("decode meta: %v", err)
	}
	if meta["registration_endpoint"] != "https://mcp.example.com/oauth/register" {
		t.Fatalf("unexpected registration_endpoint: %v", meta["registration_endpoint"])
	}

	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest("GET", "/.well-known/oauth-protected-resource", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("protected resource status = %d, want 200", rec.Code)
	}

	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest("GET", "/.well-known/oauth-protected-resource/mcp/readonly", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("readonly protected resource status = %d, want 200", rec.Code)
	}
	var roMeta struct {
		ScopesSupported []string `json:"scopes_supported"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &roMeta); err != nil {
		t.Fatalf("decode readonly meta: %v", err)
	}
	if len(roMeta.ScopesSupported) != 1 || roMeta.ScopesSupported[0] != "mcp:read" {
		t.Fatalf("readonly scopes_supported = %v, want [mcp:read]", roMeta.ScopesSupported)
	}

	badBody := `{"client_name":"other","redirect_uris":["https://other.example/cb"]}`
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest("POST", "/oauth/register", strings.NewReader(badBody)))
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("bad DCR status = %d, want 400", rec.Code)
	}
}

func TestFullOAuthPKCEPersistentRefreshAndRevoke(t *testing.T) {
	_, mux := newTestServer(t)
	redirectURI := "https://oauth-redirect.googleusercontent.com/r/project123"

	regBody := `{"client_name":"Gemini","redirect_uris":["` + redirectURI + `"],"token_endpoint_auth_method":"none"}`
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest("POST", "/oauth/register", strings.NewReader(regBody)))
	if rec.Code != http.StatusCreated {
		t.Fatalf("DCR status = %d, body = %s", rec.Code, rec.Body.String())
	}
	var regResp struct {
		ClientID string `json:"client_id"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &regResp); err != nil || regResp.ClientID == "" {
		t.Fatalf("decode DCR response: %v", err)
	}

	verifier := "abcdefghijklmnopqrstuvwxyz0123456789ABCDEFGHIJKLMNOPQRSTUVWXYZ"
	sum := sha256.Sum256([]byte(verifier))
	challenge := base64.RawURLEncoding.EncodeToString(sum[:])

	authQ := url.Values{
		"response_type":         {"code"},
		"client_id":             {regResp.ClientID},
		"redirect_uri":          {redirectURI},
		"scope":                 {"mcp:read"},
		"state":                 {"st-123"},
		"code_challenge":        {challenge},
		"code_challenge_method": {"S256"},
	}

	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest("GET", "/oauth/authorize?"+authQ.Encode(), nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("authorize GET status = %d, body = %s", rec.Code, rec.Body.String())
	}
	var csrfCookie *http.Cookie
	for _, c := range rec.Result().Cookies() {
		if c.Name == csrfCookieName {
			csrfCookie = c
		}
	}
	if csrfCookie == nil {
		t.Fatal("missing CSRF cookie")
	}

	form := url.Values{
		"response_type":         {"code"},
		"client_id":             {regResp.ClientID},
		"redirect_uri":          {redirectURI},
		"scope":                 {"mcp:read"},
		"state":                 {"st-123"},
		"code_challenge":        {challenge},
		"code_challenge_method": {"S256"},
		"csrf_nonce":            {csrfCookie.Value},
		"username":              {"admin"},
		"password":              {"test-pass"},
		"decision":              {"allow"},
	}
	req := httptest.NewRequest("POST", "/oauth/authorize", strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.AddCookie(csrfCookie)
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	if rec.Code != http.StatusFound {
		t.Fatalf("authorize POST status = %d, body = %s", rec.Code, rec.Body.String())
	}
	loc, err := url.Parse(rec.Header().Get("Location"))
	if err != nil {
		t.Fatalf("parse redirect: %v", err)
	}
	code := loc.Query().Get("code")
	if code == "" || loc.Query().Get("iss") != "https://mcp.example.com" || loc.Query().Get("state") != "st-123" {
		t.Fatalf("unexpected redirect query: %s", loc.RawQuery)
	}

	tokForm := url.Values{
		"grant_type":    {"authorization_code"},
		"client_id":     {regResp.ClientID},
		"redirect_uri":  {redirectURI},
		"code":          {code},
		"code_verifier": {verifier},
	}
	req = httptest.NewRequest("POST", "/oauth/token", strings.NewReader(tokForm.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("token exchange status = %d, body = %s", rec.Code, rec.Body.String())
	}
	var tokResp struct {
		AccessToken  string `json:"access_token"`
		RefreshToken string `json:"refresh_token"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &tokResp); err != nil {
		t.Fatalf("decode token response: %v", err)
	}
	if tokResp.AccessToken == "" || tokResp.RefreshToken == "" {
		t.Fatalf("empty tokens: %+v", tokResp)
	}

	req = httptest.NewRequest("GET", "/mcp/readonly", nil)
	req.Header.Set("Authorization", "Bearer "+tokResp.AccessToken)
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("readonly status = %d, want 200", rec.Code)
	}

	req = httptest.NewRequest("GET", "/mcp", nil)
	req.Header.Set("Authorization", "Bearer "+tokResp.AccessToken)
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("write status = %d, want 403", rec.Code)
	}

	refForm := url.Values{
		"grant_type":    {"refresh_token"},
		"client_id":     {regResp.ClientID},
		"refresh_token": {tokResp.RefreshToken},
	}
	req = httptest.NewRequest("POST", "/oauth/token", strings.NewReader(refForm.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("refresh status = %d, body = %s", rec.Code, rec.Body.String())
	}
	var refResp struct {
		AccessToken  string `json:"access_token"`
		RefreshToken string `json:"refresh_token"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &refResp); err != nil {
		t.Fatalf("decode refresh: %v", err)
	}
	if refResp.RefreshToken != tokResp.RefreshToken {
		t.Fatalf("refresh_token rotated: got %q, want %q", refResp.RefreshToken, tokResp.RefreshToken)
	}
	if refResp.AccessToken == tokResp.AccessToken {
		t.Fatal("expected new access_token on refresh")
	}

	revForm := url.Values{"token": {tokResp.RefreshToken}}
	req = httptest.NewRequest("POST", "/oauth/revoke", bytes.NewBufferString(revForm.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("revoke status = %d, want 200", rec.Code)
	}

	req = httptest.NewRequest("GET", "/mcp/readonly", nil)
	req.Header.Set("Authorization", "Bearer "+refResp.AccessToken)
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("revoked token status = %d, want 401", rec.Code)
	}
}

func TestReadonlyResourceBindingAndInvalidScopeRejection(t *testing.T) {
	_, mux := newTestServer(t)
	redirectURI := "https://oauth-redirect.googleusercontent.com/r/ro-test"

	regBody := `{"client_name":"GeminiRO","redirect_uris":["` + redirectURI + `"],"token_endpoint_auth_method":"none"}`
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest("POST", "/oauth/register", strings.NewReader(regBody)))
	if rec.Code != http.StatusCreated {
		t.Fatalf("DCR status = %d", rec.Code)
	}
	var regResp struct {
		ClientID string `json:"client_id"`
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &regResp)

	verifier := "abcdefghijklmnopqrstuvwxyz0123456789ABCDEFGHIJKLMNOPQRSTUVWXYZ"
	sum := sha256.Sum256([]byte(verifier))
	challenge := base64.RawURLEncoding.EncodeToString(sum[:])

	badQ := url.Values{
		"response_type":         {"code"},
		"client_id":             {regResp.ClientID},
		"redirect_uri":          {redirectURI},
		"scope":                 {"unknown:scope"},
		"code_challenge":        {challenge},
		"code_challenge_method": {"S256"},
	}
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest("GET", "/oauth/authorize?"+badQ.Encode(), nil))
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("unknown scope status = %d, want 400", rec.Code)
	}

	roQ := url.Values{
		"response_type":         {"code"},
		"client_id":             {regResp.ClientID},
		"redirect_uri":          {redirectURI},
		"resource":              {"https://mcp.example.com/mcp/readonly"},
		"code_challenge":        {challenge},
		"code_challenge_method": {"S256"},
	}
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest("GET", "/oauth/authorize?"+roQ.Encode(), nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("readonly authorize GET status = %d, body = %s", rec.Code, rec.Body.String())
	}
	var csrf *http.Cookie
	for _, c := range rec.Result().Cookies() {
		if c.Name == csrfCookieName {
			csrf = c
		}
	}

	form := url.Values{
		"response_type":         {"code"},
		"client_id":             {regResp.ClientID},
		"redirect_uri":          {redirectURI},
		"resource":              {"https://mcp.example.com/mcp/readonly"},
		"code_challenge":        {challenge},
		"code_challenge_method": {"S256"},
		"csrf_nonce":            {csrf.Value},
		"username":              {"admin"},
		"password":              {"test-pass"},
		"decision":              {"allow"},
	}
	req := httptest.NewRequest("POST", "/oauth/authorize", strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.AddCookie(csrf)
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	if rec.Code != http.StatusFound {
		t.Fatalf("authorize POST status = %d", rec.Code)
	}
	loc, _ := url.Parse(rec.Header().Get("Location"))

	tokForm := url.Values{
		"grant_type":    {"authorization_code"},
		"client_id":     {regResp.ClientID},
		"redirect_uri":  {redirectURI},
		"code":          {loc.Query().Get("code")},
		"code_verifier": {verifier},
	}
	req = httptest.NewRequest("POST", "/oauth/token", strings.NewReader(tokForm.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("token status = %d, body = %s", rec.Code, rec.Body.String())
	}
	var tokResp struct {
		AccessToken string `json:"access_token"`
		Scope       string `json:"scope"`
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &tokResp)
	if tokResp.Scope != "mcp:read" {
		t.Fatalf("scope = %q, want mcp:read", tokResp.Scope)
	}

	req = httptest.NewRequest("GET", "/mcp/readonly", nil)
	req.Header.Set("Authorization", "Bearer "+tokResp.AccessToken)
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("readonly endpoint status = %d, want 200", rec.Code)
	}

	req = httptest.NewRequest("GET", "/mcp", nil)
	req.Header.Set("Authorization", "Bearer "+tokResp.AccessToken)
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("write endpoint with /mcp/readonly-bound token status = %d, want 401", rec.Code)
	}
}
