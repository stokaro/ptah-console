package oidc

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"errors"
	"net/http"
	"strconv"
	"time"

	"github.com/stokaro/ptah-console/internal/kube"
	"github.com/stokaro/ptah-console/internal/postgres"
)

// Credentials protects native tokens in the shared store. Its provider is
// the sole issuer the credential can be refreshed against.
type Credentials struct {
	db           *sql.DB
	seal         *postgres.Seal
	installation string
	generation   int64
	provider     *Provider
	now          func() time.Time
}

// NewCredentials returns the native credential store for one provider.
func NewCredentials(db *sql.DB, seal *postgres.Seal, installation string,
	generation int64, provider *Provider, now func() time.Time,
) *Credentials {
	return &Credentials{
		db: db, seal: seal, installation: installation, generation: generation, provider: provider, now: now,
	}
}

type tokenState struct {
	Raw      string
	Refresh  string
	Subject  string
	Expiry   time.Time
	FailedAt time.Time
}

func snapshot(value *Credential) tokenState {
	value.mu.Lock()
	defer value.mu.Unlock()
	return tokenState{Raw: value.raw, Refresh: value.refresh, Subject: value.subject, Expiry: value.expiry, FailedAt: value.failedAt}
}

func (c *Credentials) scope(principal kube.Principal) []byte {
	value, _ := json.Marshal([]string{
		"native-tokens", c.installation, strconv.FormatInt(c.generation, 10), principal.Context,
		principal.AccountID, c.provider.Issuer(), c.provider.ClientID(),
	})
	return value
}

func (c *Credentials) sealed(principal kube.Principal, state tokenState) []byte {
	data, _ := json.Marshal(state)
	defer clear(data)
	return c.seal.Encrypt(data, c.scope(principal))
}

// Save binds the credential to an existing verified browser session.
func (c *Credentials) Save(ctx context.Context, principal kube.Principal, token string, credential *Credential) error {
	write, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	key := sha256.Sum256([]byte(token))
	result, err := c.db.ExecContext(write, `
		INSERT INTO ptah_state.native_credentials (installation, generation, token_digest, target, sign_in, payload)
		SELECT installation, generation, token_digest, $4, $5, $6
		FROM ptah_state.valid_sessions WHERE installation = $1 AND generation = $2 AND token_digest = $3
		  AND principal->>'Context' = $4 AND principal->>'AccountID' = $5
	`, c.installation, c.generation, key[:], principal.Context, principal.AccountID,
		c.sealed(principal, snapshot(credential)))
	if err != nil {
		return err
	}
	count, err := result.RowsAffected()
	if err != nil || count != 1 {
		return ErrRefused
	}
	return nil
}

// For returns a bearer scoped to a verified native session. Every request
// checks the session and decrypts only that session's current credentials.
func (c *Credentials) For(principal kube.Principal) kube.Bearer {
	return &sharedBearer{credentials: c, principal: principal}
}

type sharedBearer struct {
	credentials *Credentials
	principal   kube.Principal
}

func (b *sharedBearer) Transport(next http.RoundTripper) http.RoundTripper {
	return &sharedTransport{bearer: b, next: next}
}

type sharedTransport struct {
	bearer *sharedBearer
	next   http.RoundTripper
}

func (t *sharedTransport) RoundTrip(request *http.Request) (*http.Response, error) {
	b := t.bearer
	raw, err := b.credentials.token(request.Context(), b.principal)
	if err != nil {
		return nil, err
	}
	signed := request.Clone(request.Context())
	signed.Header.Set("Authorization", "Bearer "+raw)
	response, err := t.next.RoundTrip(signed)
	if err == nil && response.StatusCode == http.StatusUnauthorized {
		b.credentials.end(request.Context(), b.principal)
	}
	return response, err
}

func (c *Credentials) token(ctx context.Context, who kube.Principal) (string, error) {
	bounded, cancel := context.WithTimeout(ctx, requestTimeout+3*time.Second)
	defer cancel()
	tx, err := c.db.BeginTx(bounded, nil)
	if err != nil {
		return "", err
	}
	defer func() { _ = tx.Rollback() }()
	var payload []byte
	err = tx.QueryRowContext(bounded, `
		SELECT credential.payload
		FROM ptah_state.native_credentials AS credential JOIN ptah_state.valid_sessions AS session
		  ON credential.installation = session.installation AND credential.generation = session.generation
		    AND credential.token_digest = session.token_digest
		WHERE credential.installation = $1 AND credential.generation = $2 AND credential.target = $3 AND credential.sign_in = $4
		FOR UPDATE OF credential
	`, c.installation, c.generation, who.Context, who.AccountID).Scan(&payload)
	if errors.Is(err, sql.ErrNoRows) {
		return "", ErrRefused
	}
	if err != nil {
		return "", err
	}
	raw, err := c.seal.Decrypt(payload, c.scope(who))
	if err != nil {
		return "", err
	}
	defer clear(raw)
	var before tokenState
	if err := json.Unmarshal(raw, &before); err != nil {
		return "", err
	}
	live := &Credential{
		provider: c.provider, now: c.now, subject: before.Subject, raw: before.Raw,
		refresh: before.Refresh, expiry: before.Expiry, failedAt: before.FailedAt,
	}
	token, err := live.Token(bounded)
	if err != nil {
		_ = tx.Rollback()
		if !errors.Is(err, context.Canceled) && !errors.Is(err, context.DeadlineExceeded) {
			c.end(ctx, who)
		}
		return "", err
	}
	if after := snapshot(live); after != before {
		_, err = tx.ExecContext(bounded, `
			UPDATE ptah_state.native_credentials SET payload = $5
			WHERE installation = $1 AND generation = $2 AND target = $3 AND sign_in = $4
		`, c.installation, c.generation, who.Context, who.AccountID, c.sealed(who, after))
		if err != nil {
			return "", err
		}
	}
	if err := tx.Commit(); err != nil {
		return "", err
	}
	return token, nil
}

func (c *Credentials) end(ctx context.Context, who kube.Principal) {
	end, cancel := context.WithTimeout(context.WithoutCancel(ctx), 3*time.Second)
	defer cancel()
	_, _ = c.db.ExecContext(end, `
		DELETE FROM ptah_state.sessions AS session USING ptah_state.native_credentials AS credential
		WHERE session.installation = credential.installation AND session.generation = credential.generation
		    AND session.token_digest = credential.token_digest AND credential.installation = $1
		    AND credential.generation = $2 AND credential.target = $3 AND credential.sign_in = $4
	`, c.installation, c.generation, who.Context, who.AccountID)
}
