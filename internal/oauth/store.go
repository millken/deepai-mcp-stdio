package oauth

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
)

const schemaDDL = `
PRAGMA journal_mode = WAL;
PRAGMA foreign_keys = ON;
PRAGMA busy_timeout = 5000;

CREATE TABLE IF NOT EXISTS oauth_clients (
	client_id          TEXT PRIMARY KEY,
	client_secret_hash TEXT NOT NULL DEFAULT '',
	client_name        TEXT NOT NULL DEFAULT '',
	redirect_uris_json TEXT NOT NULL,
	token_auth_method  TEXT NOT NULL DEFAULT 'none',
	created_at         INTEGER NOT NULL
);

CREATE TABLE IF NOT EXISTS oauth_auth_codes (
	code_hash      TEXT PRIMARY KEY,
	grant_id       TEXT NOT NULL,
	client_id      TEXT NOT NULL REFERENCES oauth_clients(client_id) ON DELETE CASCADE,
	sub            TEXT NOT NULL,
	redirect_uri   TEXT NOT NULL,
	scope          TEXT NOT NULL,
	resource       TEXT NOT NULL DEFAULT '',
	code_challenge TEXT NOT NULL,
	expires_at     INTEGER NOT NULL,
	used_at        INTEGER
);
CREATE INDEX IF NOT EXISTS idx_oauth_codes_exp ON oauth_auth_codes(expires_at);

CREATE TABLE IF NOT EXISTS oauth_refresh_tokens (
	token_hash  TEXT PRIMARY KEY,
	grant_id    TEXT NOT NULL,
	client_id   TEXT NOT NULL REFERENCES oauth_clients(client_id) ON DELETE CASCADE,
	sub         TEXT NOT NULL,
	scope       TEXT NOT NULL,
	resource    TEXT NOT NULL DEFAULT '',
	created_at  INTEGER NOT NULL,
	expires_at  INTEGER NOT NULL,
	revoked_at  INTEGER
);
CREATE INDEX IF NOT EXISTS idx_oauth_rt_grant ON oauth_refresh_tokens(grant_id);

CREATE TABLE IF NOT EXISTS oauth_access_tokens (
	token_hash  TEXT PRIMARY KEY,
	grant_id    TEXT NOT NULL,
	client_id   TEXT NOT NULL REFERENCES oauth_clients(client_id) ON DELETE CASCADE,
	sub         TEXT NOT NULL,
	scope       TEXT NOT NULL,
	resource    TEXT NOT NULL DEFAULT '',
	expires_at  INTEGER NOT NULL,
	revoked_at  INTEGER
);
CREATE INDEX IF NOT EXISTS idx_oauth_at_grant ON oauth_access_tokens(grant_id);
CREATE INDEX IF NOT EXISTS idx_oauth_at_exp   ON oauth_access_tokens(expires_at);
`

type clientRecord struct {
	ClientID         string
	ClientSecretHash string
	ClientName       string
	RedirectURIs     []string
	TokenAuthMethod  string
	CreatedAt        int64
}

type authCodeRecord struct {
	CodeHash      string
	GrantID       string
	ClientID      string
	Sub           string
	RedirectURI   string
	Scope         string
	Resource      string
	CodeChallenge string
	ExpiresAt     int64
}

type refreshTokenRecord struct {
	TokenHash string
	GrantID   string
	ClientID  string
	Sub       string
	Scope     string
	Resource  string
	ExpiresAt int64
}

func initSchema(db *sql.DB) error {
	if _, err := db.Exec(schemaDDL); err != nil {
		return fmt.Errorf("oauth init schema: %w", err)
	}
	return nil
}

func (s *Server) insertClient(ctx context.Context, c clientRecord) error {
	rawURIs, err := json.Marshal(c.RedirectURIs)
	if err != nil {
		return err
	}
	_, err = s.db.ExecContext(ctx, `
		INSERT INTO oauth_clients (client_id, client_secret_hash, client_name, redirect_uris_json, token_auth_method, created_at)
		VALUES (?, ?, ?, ?, ?, ?)`,
		c.ClientID, c.ClientSecretHash, c.ClientName, string(rawURIs), c.TokenAuthMethod, c.CreatedAt,
	)
	return err
}

func (s *Server) getClient(ctx context.Context, clientID string) (clientRecord, error) {
	var c clientRecord
	var rawURIs string
	err := s.db.QueryRowContext(ctx, `
		SELECT client_id, client_secret_hash, client_name, redirect_uris_json, token_auth_method, created_at
		FROM oauth_clients WHERE client_id = ?`, clientID).
		Scan(&c.ClientID, &c.ClientSecretHash, &c.ClientName, &rawURIs, &c.TokenAuthMethod, &c.CreatedAt)
	if err != nil {
		return clientRecord{}, err
	}
	if err := json.Unmarshal([]byte(rawURIs), &c.RedirectURIs); err != nil {
		return clientRecord{}, err
	}
	return c, nil
}

func (s *Server) insertAuthCode(ctx context.Context, rec authCodeRecord) error {
	_, err := s.db.ExecContext(ctx, `
		INSERT INTO oauth_auth_codes (code_hash, grant_id, client_id, sub, redirect_uri, scope, resource, code_challenge, expires_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		rec.CodeHash, rec.GrantID, rec.ClientID, rec.Sub, rec.RedirectURI, rec.Scope, rec.Resource, rec.CodeChallenge, rec.ExpiresAt,
	)
	return err
}

func (s *Server) consumeAuthCode(ctx context.Context, codeHash string, nowUnix int64) (authCodeRecord, bool, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return authCodeRecord{}, false, err
	}
	defer func() { _ = tx.Rollback() }()

	var rec authCodeRecord
	var usedAt sql.NullInt64
	err = tx.QueryRowContext(ctx, `
		SELECT code_hash, grant_id, client_id, sub, redirect_uri, scope, resource, code_challenge, expires_at, used_at
		FROM oauth_auth_codes WHERE code_hash = ?`, codeHash).
		Scan(&rec.CodeHash, &rec.GrantID, &rec.ClientID, &rec.Sub, &rec.RedirectURI, &rec.Scope, &rec.Resource, &rec.CodeChallenge, &rec.ExpiresAt, &usedAt)
	if err != nil {
		return authCodeRecord{}, false, err
	}
	if usedAt.Valid {
		return rec, true, errors.New("authorization code already used")
	}
	if rec.ExpiresAt < nowUnix {
		return rec, false, errors.New("authorization code expired")
	}

	res, err := tx.ExecContext(ctx, `
		UPDATE oauth_auth_codes SET used_at = ? WHERE code_hash = ? AND used_at IS NULL`,
		nowUnix, codeHash,
	)
	if err != nil {
		return authCodeRecord{}, false, err
	}
	n, err := res.RowsAffected()
	if err != nil || n != 1 {
		return rec, true, errors.New("authorization code already used")
	}
	return rec, false, tx.Commit()
}

func (s *Server) issueTokenPair(
	ctx context.Context,
	grantID, clientID, sub, scope, resource string,
	accessHash string, accessExp int64,
	refreshHash string, refreshExp int64,
	nowUnix int64,
) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()

	if _, err := tx.ExecContext(ctx, `
		INSERT INTO oauth_refresh_tokens (token_hash, grant_id, client_id, sub, scope, resource, created_at, expires_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?)`,
		refreshHash, grantID, clientID, sub, scope, resource, nowUnix, refreshExp,
	); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `
		INSERT INTO oauth_access_tokens (token_hash, grant_id, client_id, sub, scope, resource, expires_at)
		VALUES (?, ?, ?, ?, ?, ?, ?)`,
		accessHash, grantID, clientID, sub, scope, resource, accessExp,
	); err != nil {
		return err
	}
	return tx.Commit()
}

func (s *Server) getValidRefreshToken(ctx context.Context, tokenHash string, nowUnix int64) (refreshTokenRecord, error) {
	var rec refreshTokenRecord
	err := s.db.QueryRowContext(ctx, `
		SELECT token_hash, grant_id, client_id, sub, scope, resource, expires_at
		FROM oauth_refresh_tokens
		WHERE token_hash = ? AND revoked_at IS NULL AND expires_at >= ?`,
		tokenHash, nowUnix,
	).Scan(&rec.TokenHash, &rec.GrantID, &rec.ClientID, &rec.Sub, &rec.Scope, &rec.Resource, &rec.ExpiresAt)
	return rec, err
}

func (s *Server) rotateAccessExtendRefresh(
	ctx context.Context,
	rec refreshTokenRecord,
	newAccessHash string, accessExp int64,
	refreshHash string, newRefreshExp int64,
) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()

	// Persistent Linking: extend the same refresh token in place without rotating its value.
	res, err := tx.ExecContext(ctx, `
		UPDATE oauth_refresh_tokens SET expires_at = ? WHERE token_hash = ? AND revoked_at IS NULL`,
		newRefreshExp, refreshHash,
	)
	if err != nil {
		return err
	}
	if n, err := res.RowsAffected(); err != nil || n != 1 {
		return errors.New("refresh token revoked")
	}

	if _, err := tx.ExecContext(ctx, `
		INSERT INTO oauth_access_tokens (token_hash, grant_id, client_id, sub, scope, resource, expires_at)
		VALUES (?, ?, ?, ?, ?, ?, ?)`,
		newAccessHash, rec.GrantID, rec.ClientID, rec.Sub, rec.Scope, rec.Resource, accessExp,
	); err != nil {
		return err
	}
	return tx.Commit()
}

func (s *Server) lookupAccessToken(ctx context.Context, tokenHash string, nowUnix int64) (Principal, error) {
	var p Principal
	var scopeStr string
	err := s.db.QueryRowContext(ctx, `
		SELECT sub, client_id, grant_id, scope, resource
		FROM oauth_access_tokens
		WHERE token_hash = ? AND revoked_at IS NULL AND expires_at >= ?`,
		tokenHash, nowUnix,
	).Scan(&p.Sub, &p.ClientID, &p.GrantID, &scopeStr, &p.Resource)
	if err != nil {
		return Principal{}, err
	}
	p.Scopes = strings.Fields(scopeStr)
	return p, nil
}

func (s *Server) revokeByGrant(ctx context.Context, grantID string, nowUnix int64) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()

	if _, err := tx.ExecContext(ctx, `UPDATE oauth_refresh_tokens SET revoked_at = ? WHERE grant_id = ? AND revoked_at IS NULL`, nowUnix, grantID); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `UPDATE oauth_access_tokens SET revoked_at = ? WHERE grant_id = ? AND revoked_at IS NULL`, nowUnix, grantID); err != nil {
		return err
	}
	return tx.Commit()
}

func (s *Server) revokeByTokenHash(ctx context.Context, tokenHash string, nowUnix int64) error {
	var grantID string
	err := s.db.QueryRowContext(ctx, `SELECT grant_id FROM oauth_refresh_tokens WHERE token_hash = ?`, tokenHash).Scan(&grantID)
	if errors.Is(err, sql.ErrNoRows) {
		err = s.db.QueryRowContext(ctx, `SELECT grant_id FROM oauth_access_tokens WHERE token_hash = ?`, tokenHash).Scan(&grantID)
	}
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		return err
	}
	return s.revokeByGrant(ctx, grantID, nowUnix)
}
