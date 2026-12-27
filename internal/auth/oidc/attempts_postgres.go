package oidc

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"errors"
	"strconv"
	"time"

	"github.com/stokaro/ptah-console/internal/postgres"
)

type postgresAttempts struct {
	db           *sql.DB
	seal         *postgres.Seal
	installation string
	generation   int64
	redirect     string
}

type storedAttempt struct {
	Nonce    string
	Verifier string
	Previous [sha256.Size]byte
}

// NewSharedSigner lets one replica complete an authorization flow that
// another started. The verifier and nonce are encrypted in PostgreSQL.
func NewSharedSigner(provider *Provider, now func() time.Time, db *sql.DB,
	seal *postgres.Seal, installation string, generation int64,
) *Signer {
	signer := NewSigner(provider, now)
	signer.attempts = &postgresAttempts{
		db: db, seal: seal, installation: installation, generation: generation, redirect: provider.oauth.RedirectURL,
	}
	return signer
}

func (a *postgresAttempts) scope(state string) []byte {
	key, _ := json.Marshal([]string{"oidc-attempt", a.installation, strconv.FormatInt(a.generation, 10), a.redirect, state})
	return key
}

func (a *postgresAttempts) save(ctx context.Context, state string, kept attempt) error {
	write, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	tx, err := a.db.BeginTx(write, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	var active int64
	if err := tx.QueryRowContext(write, `
		SELECT generation FROM ptah_state.installations WHERE id = $1 FOR UPDATE
	`, a.installation).Scan(&active); err != nil {
		return err
	}
	if active != a.generation {
		return ErrUnknownAttempt
	}
	if _, err := tx.ExecContext(write, `
		DELETE FROM ptah_state.oidc_attempts
		WHERE installation = $1 AND (generation <> $2 OR expires_at <= now())
	`, a.installation, a.generation); err != nil {
		return err
	}
	key := sha256.Sum256([]byte(state))
	data, _ := json.Marshal(storedAttempt{Nonce: kept.nonce, Verifier: kept.verifier, Previous: kept.previous})
	defer clear(data)
	ciphertext := a.seal.Encrypt(data, a.scope(state))
	result, err := tx.ExecContext(write, `
		INSERT INTO ptah_state.oidc_attempts (installation, generation, state_digest, provider, payload, expires_at)
		SELECT $1, $2, $3, $4, $5, now()+make_interval(secs=>$6)
		WHERE (SELECT count(*) FROM ptah_state.oidc_attempts WHERE installation = $1) < $7
	`, a.installation, a.generation, key[:], a.redirect, ciphertext, AttemptLifetime.Seconds(), MaxAttempts)
	if err != nil {
		return err
	}
	count, err := result.RowsAffected()
	if err != nil {
		return err
	}
	if count != 1 {
		return ErrTooManyAttempts
	}
	return tx.Commit()
}

func (a *postgresAttempts) take(ctx context.Context, state string) (attempt, error) {
	read, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	key := sha256.Sum256([]byte(state))
	var ciphertext []byte
	err := a.db.QueryRowContext(read, `
		DELETE FROM ptah_state.oidc_attempts AS attempt
		USING ptah_state.installations AS active
		WHERE attempt.installation = $1 AND attempt.generation = $2 AND attempt.state_digest = $3
		    AND attempt.provider = $4 AND attempt.expires_at > now()
		    AND active.id = attempt.installation AND active.generation = attempt.generation
		RETURNING attempt.payload
	`, a.installation, a.generation, key[:], a.redirect).Scan(&ciphertext)
	if errors.Is(err, sql.ErrNoRows) {
		return attempt{}, ErrUnknownAttempt
	}
	if err != nil {
		return attempt{}, err
	}
	raw, err := a.seal.Decrypt(ciphertext, a.scope(state))
	if err != nil {
		return attempt{}, err
	}
	defer clear(raw)
	var data storedAttempt
	if err := json.Unmarshal(raw, &data); err != nil {
		return attempt{}, err
	}
	return attempt{nonce: data.Nonce, verifier: data.Verifier, previous: data.Previous}, nil
}
