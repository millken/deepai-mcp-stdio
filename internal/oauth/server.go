package oauth

import (
	"context"
	"crypto/subtle"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"html/template"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"
)

// VerifyUserFunc authenticates the host operator and returns the user subject identifier.
type VerifyUserFunc func(ctx context.Context, username, password, totp string) (sub string, ok bool)

type Config struct {
	Issuer                  string
	ResourceURL             string
	ScopesSupported         []string
	AllowedRedirectPrefixes []string
	AccessTokenTTL          time.Duration
	RefreshTokenTTL         time.Duration
	AuthCodeTTL             time.Duration
	VerifyUser              VerifyUserFunc
}

type Principal struct {
	Sub      string
	ClientID string
	GrantID  string
	Scopes   []string
	Resource string
}

type principalContextKey struct{}

func withPrincipal(ctx context.Context, p Principal) context.Context {
	return context.WithValue(ctx, principalContextKey{}, p)
}

func PrincipalFromContext(ctx context.Context) (Principal, bool) {
	if ctx == nil {
		return Principal{}, false
	}
	p, ok := ctx.Value(principalContextKey{}).(Principal)
	return p, ok
}

type Server struct {
	db  *sql.DB
	cfg Config
}

func NewServer(db *sql.DB, cfg Config) (*Server, error) {
	if db == nil {
		return nil, errors.New("oauth: db is required")
	}
	if strings.TrimSpace(cfg.Issuer) == "" || strings.TrimSpace(cfg.ResourceURL) == "" || cfg.VerifyUser == nil {
		return nil, errors.New("oauth: issuer, resource_url, and verify_user are required")
	}
	cfg.Issuer = strings.TrimRight(strings.TrimSpace(cfg.Issuer), "/")
	cfg.ResourceURL = strings.TrimSpace(cfg.ResourceURL)
	if len(cfg.ScopesSupported) == 0 {
		cfg.ScopesSupported = []string{"mcp:read", "mcp:write"}
	}
	if cfg.AccessTokenTTL <= 0 {
		cfg.AccessTokenTTL = time.Hour
	}
	if cfg.RefreshTokenTTL <= 0 {
		cfg.RefreshTokenTTL = 30 * 24 * time.Hour
	}
	if cfg.AuthCodeTTL <= 0 {
		cfg.AuthCodeTTL = 60 * time.Second
	}
	if err := initSchema(db); err != nil {
		return nil, err
	}
	return &Server{db: db, cfg: cfg}, nil
}

func (s *Server) RegisterRoutes(mux *http.ServeMux) {
	mux.HandleFunc("GET /.well-known/oauth-protected-resource", s.handleProtectedResourceMetadata)
	mux.HandleFunc("GET /.well-known/oauth-protected-resource/{path...}", s.handleProtectedResourceMetadata)
	mux.HandleFunc("GET /.well-known/oauth-authorization-server", s.handleAuthServerMetadata)

	mux.HandleFunc("POST /oauth/register", s.handleRegister)
	mux.HandleFunc("GET /oauth/authorize", s.handleAuthorizeGet)
	mux.HandleFunc("POST /oauth/authorize", s.handleAuthorizePost)
	mux.HandleFunc("POST /oauth/token", s.handleToken)
	mux.HandleFunc("POST /oauth/revoke", s.handleRevoke)
}

func (s *Server) handleProtectedResourceMetadata(w http.ResponseWriter, r *http.Request) {
	resource := s.cfg.ResourceURL
	scopes := s.cfg.ScopesSupported
	if p := strings.TrimPrefix(strings.TrimSpace(r.PathValue("path")), "/"); p != "" {
		resource = s.cfg.Issuer + "/" + p
		if p == "mcp/readonly" && slices.Contains(s.cfg.ScopesSupported, "mcp:read") {
			scopes = []string{"mcp:read"}
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"resource":                 resource,
		"authorization_servers":    []string{s.cfg.Issuer},
		"scopes_supported":         scopes,
		"bearer_methods_supported": []string{"header"},
	})
}

func (s *Server) handleAuthServerMetadata(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{
		"issuer":                                         s.cfg.Issuer,
		"authorization_endpoint":                         s.cfg.Issuer + "/oauth/authorize",
		"token_endpoint":                                 s.cfg.Issuer + "/oauth/token",
		"registration_endpoint":                          s.cfg.Issuer + "/oauth/register",
		"revocation_endpoint":                            s.cfg.Issuer + "/oauth/revoke",
		"response_types_supported":                       []string{"code"},
		"grant_types_supported":                          []string{"authorization_code", "refresh_token"},
		"code_challenge_methods_supported":               []string{"S256"},
		"token_endpoint_auth_methods_supported":          []string{"none", "client_secret_post", "client_secret_basic"},
		"scopes_supported":                               s.cfg.ScopesSupported,
		"authorization_response_iss_parameter_supported": true,
	})
}

func (s *Server) handleRegister(w http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(w, r.Body, 16<<10)
	var req struct {
		ClientName              string   `json:"client_name"`
		RedirectURIs            []string `json:"redirect_uris"`
		TokenEndpointAuthMethod string   `json:"token_endpoint_auth_method"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil || len(req.RedirectURIs) == 0 {
		writeOAuthError(w, http.StatusBadRequest, "invalid_client_metadata", "redirect_uris is required")
		return
	}
	for _, uri := range req.RedirectURIs {
		if !isAllowedRedirectURI(uri, s.cfg.AllowedRedirectPrefixes) {
			writeOAuthError(w, http.StatusBadRequest, "invalid_redirect_uri", "redirect_uri not in allowlist")
			return
		}
	}

	authMethod := req.TokenEndpointAuthMethod
	if authMethod == "" {
		authMethod = "none"
	}
	switch authMethod {
	case "none", "client_secret_post", "client_secret_basic":
	default:
		writeOAuthError(w, http.StatusBadRequest, "invalid_client_metadata", "unsupported token_endpoint_auth_method")
		return
	}

	clientID, err := randomToken(18)
	if err != nil {
		writeOAuthError(w, http.StatusInternalServerError, "server_error", "failed to generate client_id")
		return
	}
	var clientSecret, secretHash string
	if authMethod != "none" {
		clientSecret, err = randomToken(32)
		if err != nil {
			writeOAuthError(w, http.StatusInternalServerError, "server_error", "failed to generate client_secret")
			return
		}
		secretHash = sha256Hex(clientSecret)
	}

	if err := s.insertClient(r.Context(), clientRecord{
		ClientID:         clientID,
		ClientSecretHash: secretHash,
		ClientName:       strings.TrimSpace(req.ClientName),
		RedirectURIs:     req.RedirectURIs,
		TokenAuthMethod:  authMethod,
		CreatedAt:        time.Now().Unix(),
	}); err != nil {
		writeOAuthError(w, http.StatusInternalServerError, "server_error", "failed to store client")
		return
	}

	resp := map[string]any{
		"client_id":                  clientID,
		"client_name":                strings.TrimSpace(req.ClientName),
		"redirect_uris":              req.RedirectURIs,
		"token_endpoint_auth_method": authMethod,
		"grant_types":                []string{"authorization_code", "refresh_token"},
		"response_types":             []string{"code"},
	}
	if clientSecret != "" {
		resp["client_secret"] = clientSecret
		resp["client_secret_expires_at"] = 0
	}
	writeJSON(w, http.StatusCreated, resp)
}

type authRequestParams struct {
	ClientID            string
	ClientName          string
	RedirectURI         string
	Scope               string
	State               string
	Resource            string
	CodeChallenge       string
	CodeChallengeMethod string
	CSRFNonce           string
	ErrorMsg            string
}

func (s *Server) validateAuthorizeParams(ctx context.Context, q url.Values) (authRequestParams, error) {
	p := authRequestParams{
		ClientID:            strings.TrimSpace(q.Get("client_id")),
		RedirectURI:         strings.TrimSpace(q.Get("redirect_uri")),
		Scope:               strings.TrimSpace(q.Get("scope")),
		State:               q.Get("state"),
		Resource:            strings.TrimSpace(q.Get("resource")),
		CodeChallenge:       strings.TrimSpace(q.Get("code_challenge")),
		CodeChallengeMethod: strings.TrimSpace(q.Get("code_challenge_method")),
	}
	if q.Get("response_type") != "code" {
		return p, errors.New("response_type must be code")
	}
	if p.CodeChallengeMethod != "S256" || p.CodeChallenge == "" {
		return p, errors.New("PKCE S256 code_challenge is required")
	}
	client, err := s.getClient(ctx, p.ClientID)
	if err != nil {
		return p, errors.New("unknown client_id")
	}
	if !slices.Contains(client.RedirectURIs, p.RedirectURI) {
		return p, errors.New("redirect_uri does not match registered client")
	}
	if p.Resource != "" {
		normRes := strings.TrimRight(p.Resource, "/")
		if normRes != s.cfg.Issuer && !strings.HasPrefix(normRes, s.cfg.Issuer+"/") {
			return p, errors.New("invalid resource parameter")
		}
	}
	p.ClientName = client.ClientName
	if p.ClientName == "" {
		p.ClientName = client.ClientID
	}
	scope, err := s.resolveScopes(p.Scope, p.Resource)
	if err != nil {
		return p, err
	}
	p.Scope = scope
	return p, nil
}

func (s *Server) resolveScopes(requested, resource string) (string, error) {
	readOnlyRes := strings.TrimRight(resource, "/") == s.cfg.Issuer+"/mcp/readonly"
	fields := strings.Fields(requested)
	if len(fields) == 0 {
		if readOnlyRes && slices.Contains(s.cfg.ScopesSupported, "mcp:read") {
			return "mcp:read", nil
		}
		return strings.Join(s.cfg.ScopesSupported, " "), nil
	}
	var allowed []string
	for _, sc := range fields {
		if !slices.Contains(s.cfg.ScopesSupported, sc) {
			return "", errors.New("invalid_scope: unsupported scope")
		}
		if readOnlyRes && sc != "mcp:read" {
			return "", errors.New("invalid_scope: scope not permitted for readonly resource")
		}
		if !slices.Contains(allowed, sc) {
			allowed = append(allowed, sc)
		}
	}
	return strings.Join(allowed, " "), nil
}

const csrfCookieName = "deepai_oauth_csrf"

func (s *Server) handleAuthorizeGet(w http.ResponseWriter, r *http.Request) {
	params, err := s.validateAuthorizeParams(r.Context(), r.URL.Query())
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	nonce, err := randomToken(24)
	if err != nil {
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	params.CSRFNonce = nonce
	http.SetCookie(w, &http.Cookie{
		Name:     csrfCookieName,
		Value:    nonce,
		Path:     "/oauth/authorize",
		HttpOnly: true,
		Secure:   strings.HasPrefix(s.cfg.Issuer, "https://"),
		SameSite: http.SameSiteLaxMode,
		MaxAge:   300,
	})
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	_ = authorizeTemplate.Execute(w, params)
}

func (s *Server) handleAuthorizePost(w http.ResponseWriter, r *http.Request) {
	if err := r.ParseForm(); err != nil {
		http.Error(w, "invalid form", http.StatusBadRequest)
		return
	}
	params, err := s.validateAuthorizeParams(r.Context(), r.PostForm)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}

	cookie, err := r.Cookie(csrfCookieName)
	formNonce := r.PostFormValue("csrf_nonce")
	if err != nil || cookie.Value == "" || subtle.ConstantTimeCompare([]byte(cookie.Value), []byte(formNonce)) != 1 {
		http.Error(w, "invalid CSRF token", http.StatusForbidden)
		return
	}

	if r.PostFormValue("decision") == "deny" {
		s.redirectAuthError(w, r, params.RedirectURI, params.State, "access_denied")
		return
	}

	sub, ok := s.cfg.VerifyUser(
		r.Context(),
		r.PostFormValue("username"),
		r.PostFormValue("password"),
		r.PostFormValue("totp"),
	)
	if !ok || strings.TrimSpace(sub) == "" {
		params.CSRFNonce = cookie.Value
		params.ErrorMsg = "Invalid credentials or TOTP code."
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.WriteHeader(http.StatusUnauthorized)
		_ = authorizeTemplate.Execute(w, params)
		return
	}

	code, err := randomToken(32)
	if err != nil {
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	grantID, err := randomToken(18)
	if err != nil {
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}

	if err := s.insertAuthCode(r.Context(), authCodeRecord{
		CodeHash:      sha256Hex(code),
		GrantID:       grantID,
		ClientID:      params.ClientID,
		Sub:           sub,
		RedirectURI:   params.RedirectURI,
		Scope:         params.Scope,
		Resource:      params.Resource,
		CodeChallenge: params.CodeChallenge,
		ExpiresAt:     time.Now().Add(s.cfg.AuthCodeTTL).Unix(),
	}); err != nil {
		http.Error(w, "store error", http.StatusInternalServerError)
		return
	}

	u, err := url.Parse(params.RedirectURI)
	if err != nil {
		http.Error(w, "invalid redirect_uri", http.StatusBadRequest)
		return
	}
	q := u.Query()
	q.Set("code", code)
	if params.State != "" {
		q.Set("state", params.State)
	}
	q.Set("iss", s.cfg.Issuer)
	u.RawQuery = q.Encode()
	http.Redirect(w, r, u.String(), http.StatusFound)
}

func (s *Server) redirectAuthError(w http.ResponseWriter, r *http.Request, redirectURI, state, errCode string) {
	u, err := url.Parse(redirectURI)
	if err != nil {
		http.Error(w, errCode, http.StatusBadRequest)
		return
	}
	q := u.Query()
	q.Set("error", errCode)
	if state != "" {
		q.Set("state", state)
	}
	q.Set("iss", s.cfg.Issuer)
	u.RawQuery = q.Encode()
	http.Redirect(w, r, u.String(), http.StatusFound)
}

func (s *Server) handleToken(w http.ResponseWriter, r *http.Request) {
	if err := r.ParseForm(); err != nil {
		writeOAuthError(w, http.StatusBadRequest, "invalid_request", "malformed form body")
		return
	}
	clientID, clientSecret := extractClientAuth(r)
	client, err := s.getClient(r.Context(), clientID)
	if err != nil || !verifyClientSecret(client, clientSecret) {
		writeOAuthError(w, http.StatusUnauthorized, "invalid_client", "client authentication failed")
		return
	}

	switch r.PostFormValue("grant_type") {
	case "authorization_code":
		s.exchangeAuthCode(w, r, client)
	case "refresh_token":
		s.exchangeRefreshToken(w, r, client)
	default:
		writeOAuthError(w, http.StatusBadRequest, "unsupported_grant_type", "only authorization_code and refresh_token are supported")
	}
}

func (s *Server) exchangeAuthCode(w http.ResponseWriter, r *http.Request, client clientRecord) {
	code := r.PostFormValue("code")
	verifier := r.PostFormValue("code_verifier")
	redirectURI := r.PostFormValue("redirect_uri")

	now := time.Now()
	rec, alreadyUsed, err := s.consumeAuthCode(r.Context(), sha256Hex(code), now.Unix())
	if alreadyUsed {
		_ = s.revokeByGrant(r.Context(), rec.GrantID, now.Unix())
		writeOAuthError(w, http.StatusBadRequest, "invalid_grant", "authorization code already used")
		return
	}
	if err != nil || rec.ClientID != client.ClientID || rec.RedirectURI != redirectURI {
		writeOAuthError(w, http.StatusBadRequest, "invalid_grant", "invalid or expired authorization code")
		return
	}
	if !verifyPKCES256(verifier, rec.CodeChallenge) {
		writeOAuthError(w, http.StatusBadRequest, "invalid_grant", "PKCE verification failed")
		return
	}

	accessToken, err := randomToken(32)
	if err != nil {
		writeOAuthError(w, http.StatusInternalServerError, "server_error", "token generation failed")
		return
	}
	refreshToken, err := randomToken(32)
	if err != nil {
		writeOAuthError(w, http.StatusInternalServerError, "server_error", "token generation failed")
		return
	}

	if err := s.issueTokenPair(
		r.Context(),
		rec.GrantID, client.ClientID, rec.Sub, rec.Scope, rec.Resource,
		sha256Hex(accessToken), now.Add(s.cfg.AccessTokenTTL).Unix(),
		sha256Hex(refreshToken), now.Add(s.cfg.RefreshTokenTTL).Unix(),
		now.Unix(),
	); err != nil {
		writeOAuthError(w, http.StatusInternalServerError, "server_error", "persist token failed")
		return
	}

	writeTokenResponse(w, accessToken, refreshToken, rec.Scope, s.cfg.AccessTokenTTL)
}

func (s *Server) exchangeRefreshToken(w http.ResponseWriter, r *http.Request, client clientRecord) {
	rt := r.PostFormValue("refresh_token")
	if rt == "" {
		writeOAuthError(w, http.StatusBadRequest, "invalid_request", "refresh_token is required")
		return
	}

	now := time.Now()
	rtHash := sha256Hex(rt)
	rec, err := s.getValidRefreshToken(r.Context(), rtHash, now.Unix())
	if err != nil || rec.ClientID != client.ClientID {
		writeOAuthError(w, http.StatusBadRequest, "invalid_grant", "invalid or revoked refresh_token")
		return
	}

	newAccessToken, err := randomToken(32)
	if err != nil {
		writeOAuthError(w, http.StatusInternalServerError, "server_error", "token generation failed")
		return
	}

	if err := s.rotateAccessExtendRefresh(
		r.Context(),
		rec,
		sha256Hex(newAccessToken), now.Add(s.cfg.AccessTokenTTL).Unix(),
		rtHash, now.Add(s.cfg.RefreshTokenTTL).Unix(),
	); err != nil {
		writeOAuthError(w, http.StatusInternalServerError, "server_error", "refresh failed")
		return
	}

	// Persistent Linking: return the exact same refresh token value.
	writeTokenResponse(w, newAccessToken, rt, rec.Scope, s.cfg.AccessTokenTTL)
}

func (s *Server) handleRevoke(w http.ResponseWriter, r *http.Request) {
	_ = r.ParseForm()
	if tok := strings.TrimSpace(r.PostFormValue("token")); tok != "" {
		_ = s.revokeByTokenHash(r.Context(), sha256Hex(tok), time.Now().Unix())
	}
	w.WriteHeader(http.StatusOK)
}

func (s *Server) RequireBearer(requiredScope string, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		resourceMetaURL := s.cfg.Issuer + "/.well-known/oauth-protected-resource" + r.URL.Path
		raw, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
		if !ok || strings.TrimSpace(raw) == "" {
			w.Header().Set("WWW-Authenticate", fmt.Sprintf(
				`Bearer resource_metadata="%s", scope="%s"`, resourceMetaURL, requiredScope,
			))
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}

		p, err := s.lookupAccessToken(r.Context(), sha256Hex(strings.TrimSpace(raw)), time.Now().Unix())
		if err != nil {
			w.Header().Set("WWW-Authenticate", fmt.Sprintf(
				`Bearer error="invalid_token", resource_metadata="%s", scope="%s"`, resourceMetaURL, requiredScope,
			))
			http.Error(w, "invalid token", http.StatusUnauthorized)
			return
		}

		if normRes := strings.TrimRight(p.Resource, "/"); normRes != "" && normRes != s.cfg.Issuer {
			wantRes := strings.TrimRight(s.cfg.Issuer+r.URL.Path, "/")
			if normRes != wantRes {
				w.Header().Set("WWW-Authenticate", fmt.Sprintf(
					`Bearer error="invalid_token", resource_metadata="%s", scope="%s"`, resourceMetaURL, requiredScope,
				))
				http.Error(w, "token resource mismatch", http.StatusUnauthorized)
				return
			}
		}

		if requiredScope != "" && !slices.Contains(p.Scopes, requiredScope) {
			w.Header().Set("WWW-Authenticate", fmt.Sprintf(
				`Bearer error="insufficient_scope", resource_metadata="%s", scope="%s"`, resourceMetaURL, requiredScope,
			))
			http.Error(w, "insufficient scope", http.StatusForbidden)
			return
		}

		next.ServeHTTP(w, r.WithContext(withPrincipal(r.Context(), p)))
	})
}

func verifyClientSecret(c clientRecord, secret string) bool {
	if c.TokenAuthMethod == "none" {
		return true
	}
	if secret == "" || c.ClientSecretHash == "" {
		return false
	}
	return subtle.ConstantTimeCompare([]byte(sha256Hex(secret)), []byte(c.ClientSecretHash)) == 1
}

func extractClientAuth(r *http.Request) (clientID, clientSecret string) {
	if id, sec, ok := r.BasicAuth(); ok {
		return id, sec
	}
	return r.PostFormValue("client_id"), r.PostFormValue("client_secret")
}

func writeTokenResponse(w http.ResponseWriter, accessToken, refreshToken, scope string, accessTTL time.Duration) {
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Pragma", "no-cache")
	writeJSON(w, http.StatusOK, map[string]any{
		"access_token":  accessToken,
		"token_type":    "Bearer",
		"expires_in":    int(accessTTL.Seconds()),
		"refresh_token": refreshToken,
		"scope":         scope,
	})
}

func writeOAuthError(w http.ResponseWriter, status int, code, desc string) {
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, status, map[string]string{
		"error":             code,
		"error_description": desc,
	})
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

var authorizeTemplate = template.Must(template.New("authorize").Parse(`<!DOCTYPE html>
<html lang="en">
<head>
<meta charset="utf-8">
<meta name="viewport" content="width=device-width, initial-scale=1">
<title>Authorize deepai-gemini-app</title>
<style>
  body { font-family: system-ui, sans-serif; max-width: 420px; margin: 48px auto; padding: 0 16px; color: #111; }
  .card { border: 1px solid #ddd; border-radius: 12px; padding: 24px; }
  label { display: block; margin-top: 12px; font-size: 14px; font-weight: 600; }
  input[type=text], input[type=password] { width: 100%; box-sizing: border-box; padding: 8px 10px; margin-top: 4px; border: 1px solid #ccc; border-radius: 6px; }
  .actions { margin-top: 20px; display: flex; gap: 10px; }
  button { flex: 1; padding: 10px; border-radius: 6px; border: none; cursor: pointer; font-weight: 600; }
  .allow { background: #1a73e8; color: #fff; }
  .deny { background: #eee; color: #333; }
  .err { color: #c5221f; margin-top: 10px; font-size: 14px; }
  code { background: #f4f4f4; padding: 2px 6px; border-radius: 4px; }
</style>
</head>
<body>
<div class="card">
  <h2>Authorize MCP Access</h2>
  <p>Client: <strong>{{.ClientName}}</strong></p>
  <p>Scopes: <code>{{.Scope}}</code></p>
  {{if .ErrorMsg}}<div class="err">{{.ErrorMsg}}</div>{{end}}
  <form method="POST" action="/oauth/authorize">
    <input type="hidden" name="response_type" value="code">
    <input type="hidden" name="client_id" value="{{.ClientID}}">
    <input type="hidden" name="redirect_uri" value="{{.RedirectURI}}">
    <input type="hidden" name="scope" value="{{.Scope}}">
    <input type="hidden" name="state" value="{{.State}}">
    <input type="hidden" name="resource" value="{{.Resource}}">
    <input type="hidden" name="code_challenge" value="{{.CodeChallenge}}">
    <input type="hidden" name="code_challenge_method" value="{{.CodeChallengeMethod}}">
    <input type="hidden" name="csrf_nonce" value="{{.CSRFNonce}}">
    <label>Username <input type="text" name="username" required autocomplete="username"></label>
    <label>Password <input type="password" name="password" required autocomplete="current-password"></label>
    <label>TOTP (if enabled) <input type="text" name="totp" inputmode="numeric" autocomplete="one-time-code"></label>
    <div class="actions">
      <button class="deny" type="submit" name="decision" value="deny">Deny</button>
      <button class="allow" type="submit" name="decision" value="allow">Approve</button>
    </div>
  </form>
</div>
</body>
</html>`))
