package session

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"errors"
	"maps"
	"sync"
	"time"

	"github.com/stokaro/ptah-console/internal/kube"
)

const (
	databaseTimeout    = 3 * time.Second
	invalidationPeriod = 250 * time.Millisecond
)

// PostgresStore keeps session authority in PostgreSQL. Local entries only
// hold cancellation contexts and request limits for this process.
type PostgresStore struct {
	db           *sql.DB
	installation string
	generation   int64
	options      Options
	mu           sync.Mutex
	local        map[[sha256.Size]byte]*Session
}

// NewPostgresStore attaches this process to a configuration generation.
// Changing the configuration requires a higher generation. A process with
// an older generation cannot activate its configuration again.
func NewPostgresStore(ctx context.Context, db *sql.DB, installation string,
	generation int64, revision string, options Options,
) (*PostgresStore, error) {
	check, cancel := context.WithTimeout(ctx, databaseTimeout)
	defer cancel()
	var active string
	err := db.QueryRowContext(check, `
		INSERT INTO ptah_state.installations (id, generation, revision) VALUES ($1, $2, $3)
		ON CONFLICT (id) DO UPDATE SET generation = EXCLUDED.generation, revision = EXCLUDED.revision
		WHERE ptah_state.installations.generation < EXCLUDED.generation
		   OR (ptah_state.installations.generation = EXCLUDED.generation
		       AND ptah_state.installations.revision = EXCLUDED.revision)
		RETURNING revision
	`, installation, generation, revision).Scan(&active)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, errors.New("session: advance the generation to activate a changed configuration")
	}
	if err != nil {
		return nil, err
	}
	return &PostgresStore{
		db: db, installation: installation, generation: generation, options: defaults(options),
		local: make(map[[sha256.Size]byte]*Session),
	}, nil
}

// Create adds a token digest and principal to the current generation. The
// installation row serializes the capacity check across replicas.
func (s *PostgresStore) Create(principal kube.Principal) (string, *Session, error) {
	if err := principal.Validate(); err != nil {
		return "", nil, err
	}
	token, err := newToken()
	if err != nil {
		return "", nil, err
	}
	encoded, err := json.Marshal(principal)
	if err != nil {
		return "", nil, err
	}
	ctx, cancel := context.WithTimeout(context.Background(), databaseTimeout)
	defer cancel()
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return "", nil, err
	}
	defer func() { _ = tx.Rollback() }()
	var active int64
	if err := tx.QueryRowContext(ctx, `
		SELECT generation FROM ptah_state.installations WHERE id = $1 FOR UPDATE
	`, s.installation).Scan(&active); err != nil {
		return "", nil, err
	}
	if active != s.generation {
		return "", nil, ErrNoSession
	}
	if principal.FederationID != "" {
		var activeBinding bool
		err := tx.QueryRowContext(ctx, `
			SELECT EXISTS (SELECT 1 FROM ptah_state.directory
			    WHERE installation = $1 AND id = $2 AND revision = $3 AND present AND enabled)
		`, s.installation, principal.FederationID, principal.FederationRevision).Scan(&activeBinding)
		if err != nil {
			return "", nil, err
		}
		if !activeBinding {
			return "", nil, ErrNoSession
		}
	}
	if _, err := tx.ExecContext(ctx, `
		DELETE FROM ptah_state.sessions
		WHERE installation = $1 AND (generation <> $2 OR idle_until <= now() OR expires_at <= now())
	`, s.installation, s.generation); err != nil {
		return "", nil, err
	}
	key := digest(token)
	var started time.Time
	err = tx.QueryRowContext(ctx, `
		INSERT INTO ptah_state.sessions (installation, generation, token_digest, principal, idle_until, expires_at)
		SELECT $1, $2, $3, $4::jsonb, now()+make_interval(secs=>$5), now()+make_interval(secs=>$6)
		WHERE (SELECT count(*) FROM ptah_state.sessions WHERE installation = $1) < $7
		RETURNING started_at
	`, s.installation, s.generation, key[:], string(encoded), s.options.IdleTimeout.Seconds(),
		s.options.AbsoluteLimit.Seconds(), s.options.MaxSessions).Scan(&started)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil, ErrFull
	}
	if err != nil {
		return "", nil, err
	}
	if err := tx.Commit(); err != nil {
		return "", nil, err
	}
	return token, s.onReplica(key, principal, started), nil
}

// Lookup checks revocation and expiry in the shared store for every request.
func (s *PostgresStore) Lookup(token string, use Use) (*Session, error) {
	key := digest(token)
	ctx, cancel := context.WithTimeout(context.Background(), databaseTimeout)
	defer cancel()
	var encoded []byte
	var started time.Time
	var err error
	if use == Action {
		err = s.db.QueryRowContext(ctx, `
			UPDATE ptah_state.sessions AS session
			SET idle_until = now()+make_interval(secs=>$4)
			FROM ptah_state.valid_sessions AS valid
			WHERE session.installation = $1 AND session.generation = $2 AND session.token_digest = $3
			    AND valid.installation = session.installation AND valid.generation = session.generation
			    AND valid.token_digest = session.token_digest
			    AND session.idle_until > now() AND session.expires_at > now()
			RETURNING session.principal, session.started_at
		`, s.installation, s.generation, key[:], s.options.IdleTimeout.Seconds()).Scan(&encoded, &started)
	} else {
		err = s.db.QueryRowContext(ctx, `
			SELECT session.principal, session.started_at
			FROM ptah_state.valid_sessions AS session
			WHERE session.installation = $1 AND session.generation = $2 AND session.token_digest = $3
			    AND session.idle_until > now() AND session.expires_at > now()
		`, s.installation, s.generation, key[:]).Scan(&encoded, &started)
	}
	if errors.Is(err, sql.ErrNoRows) {
		s.forget(key)
		return nil, ErrNoSession
	}
	if err != nil {
		s.forget(key)
		return nil, err
	}
	var principal kube.Principal
	if err := json.Unmarshal(encoded, &principal); err != nil {
		return nil, err
	}
	if err := principal.Validate(); err != nil {
		return nil, err
	}
	return s.onReplica(key, principal, started), nil
}

// End removes the digest for all replicas. The call reports database failure
// so the caller can distinguish it from a completed sign-out.
func (s *PostgresStore) End(token string) error {
	return s.EndDigest(digest(token))
}

// EndDigest revokes a session retained by its digest during an OIDC redirect.
func (s *PostgresStore) EndDigest(key [sha256.Size]byte) error {
	ctx, cancel := context.WithTimeout(context.Background(), databaseTimeout)
	defer cancel()
	_, err := s.db.ExecContext(ctx, `
		DELETE FROM ptah_state.sessions WHERE installation = $1 AND generation = $2 AND token_digest = $3
	`, s.installation, s.generation, key[:])
	s.forget(key)
	return err
}

func (s *PostgresStore) onReplica(key [sha256.Size]byte, principal kube.Principal, started time.Time) *Session {
	s.mu.Lock()
	defer s.mu.Unlock()
	if current := s.local[key]; current != nil {
		return current
	}
	current := newSession(principal, started, s.options.MaxConcurrency)
	s.local[key] = current
	return current
}

func (s *PostgresStore) forget(key [sha256.Size]byte) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if current := s.local[key]; current != nil {
		current.cancel()
		delete(s.local, key)
	}
}

// Run ends in-flight work on this replica when another replica revokes its
// session. An unavailable store closes local contexts.
func (s *PostgresStore) Run(ctx context.Context, _ time.Duration) {
	ticker := time.NewTicker(invalidationPeriod)
	defer ticker.Stop()
	purge := time.NewTicker(time.Minute)
	defer purge.Stop()
	for {
		select {
		case <-ctx.Done():
			s.mu.Lock()
			for key, current := range s.local {
				current.cancel()
				delete(s.local, key)
			}
			s.mu.Unlock()
			return
		case <-ticker.C:
			s.invalidation(ctx)
		case <-purge.C:
			s.removeExpired(ctx)
		}
	}
}

func (s *PostgresStore) removeExpired(ctx context.Context) {
	bounded, cancel := context.WithTimeout(ctx, databaseTimeout)
	defer cancel()
	_, _ = s.db.ExecContext(bounded, `
		DELETE FROM ptah_state.sessions AS expired
		USING ptah_state.installations AS active
		WHERE expired.installation = $1 AND active.id = expired.installation AND active.generation = $2
		  AND NOT EXISTS (SELECT 1 FROM ptah_state.valid_sessions AS valid
		      WHERE valid.installation = expired.installation AND valid.generation = expired.generation
		        AND valid.token_digest = expired.token_digest)
	`, s.installation, s.generation)
}

func (s *PostgresStore) invalidation(ctx context.Context) {
	s.mu.Lock()
	snapshot := maps.Clone(s.local)
	s.mu.Unlock()
	if len(snapshot) == 0 {
		return
	}
	check, cancel := context.WithTimeout(ctx, databaseTimeout)
	defer cancel()
	rows, err := s.db.QueryContext(check, `
		SELECT session.token_digest
		FROM ptah_state.valid_sessions AS session
		WHERE session.installation = $1 AND session.generation = $2
		    AND session.idle_until > now() AND session.expires_at > now()
	`, s.installation, s.generation)
	if err == nil {
		for rows.Next() {
			var raw []byte
			if rows.Scan(&raw) == nil && len(raw) == sha256.Size {
				delete(snapshot, [sha256.Size]byte(raw))
			}
		}
		_ = rows.Close()
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	for key, stale := range snapshot {
		if s.local[key] == stale {
			stale.cancel()
			delete(s.local, key)
		}
	}
}
