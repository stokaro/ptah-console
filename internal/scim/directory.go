// Package scim lets an identity provider manage the lifecycle of the people
// whose Console account bindings an administrator already approved.
package scim

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"log/slog"
	"time"

	"github.com/stokaro/ptah-console/internal/audit"
	"github.com/stokaro/ptah-console/internal/auth/accounts"
)

var (
	errNotFound = errors.New("no approved user matches")
	errConflict = errors.New("the user already exists")
	errFenced   = errors.New("configuration is no longer active")
)

type approvedUser struct {
	id         string
	externalID string
	accountID  string
	username   string
}

// Directory is one provisioner's set of approved users.
type Directory struct {
	db           *sql.DB
	installation string
	generation   int64
	verifier     [sha256.Size]byte
	approved     map[string]approvedUser
	externals    map[string]string
	audit        *audit.Logger
	logger       *slog.Logger
}

// New returns a directory that can activate or deactivate the supplied
// administrator-approved bindings.
func New(ctx context.Context, db *sql.DB, config *accounts.Config, generation int64,
	auditLog *audit.Logger, logger *slog.Logger,
) (*Directory, error) {
	raw, err := hex.DecodeString(config.SCIM.CredentialSHA256)
	if err != nil || len(raw) != sha256.Size {
		return nil, errors.New("scim: invalid credential verifier")
	}
	check, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	rows, err := db.QueryContext(check, `SELECT external_id FROM ptah_state.directory LIMIT 0`)
	if err != nil {
		return nil, errors.New("scim: install the directory schema before enabling identity sync")
	}
	_ = rows.Close()
	directory := &Directory{
		db: db, installation: config.InstallationID, generation: generation, verifier: [sha256.Size]byte(raw),
		approved: make(map[string]approvedUser), externals: make(map[string]string), audit: auditLog, logger: logger,
	}
	logins := make(map[string]string, len(config.Accounts))
	for _, entry := range config.Accounts {
		logins[entry.ID] = entry.Login
	}
	for _, binding := range config.OIDC.AccountBindings {
		if binding.ExternalID != "" && binding.Issuer == config.SCIM.Issuer {
			id := identifier(binding)
			directory.approved[id] = approvedUser{id: id, externalID: binding.ExternalID, accountID: binding.AccountID, username: logins[binding.AccountID]}
			directory.externals[binding.ExternalID] = id
		}
	}
	return directory, nil
}

func identifier(binding accounts.OIDCAccountBinding) string {
	tuple, _ := json.Marshal([]string{binding.Issuer, binding.Subject, binding.AccountID, binding.ExternalID})
	raw := sha256.Sum256(tuple)
	return hex.EncodeToString(raw[:])
}

// Active returns the identity revision that a new session must bind to.
func (d *Directory) Active(ctx context.Context, binding accounts.OIDCAccountBinding) (string, int64, error) {
	id := identifier(binding)
	if _, approved := d.approved[id]; !approved {
		return "", 0, errNotFound
	}
	var revision int64
	query, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	err := d.db.QueryRowContext(query, `
		SELECT directory.revision
		FROM ptah_state.directory JOIN ptah_state.installations AS active ON active.id = directory.installation
		WHERE active.id = $1 AND active.generation = $2 AND directory.id = $3
		  AND directory.present AND directory.enabled
	`, d.installation, d.generation, id).Scan(&revision)
	return id, revision, err
}

func (d *Directory) change(ctx context.Context, entry approvedUser, operation string, enabled bool) error {
	write, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	tx, err := d.db.BeginTx(write, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	var generation int64
	if err := tx.QueryRowContext(write, `
		SELECT generation FROM ptah_state.installations WHERE id = $1 FOR UPDATE
	`, d.installation).Scan(&generation); err != nil {
		return err
	}
	if generation != d.generation {
		return errFenced
	}
	var result sql.Result
	if operation == "create" {
		result, err = tx.ExecContext(write, `
			INSERT INTO ptah_state.directory (installation, id, external_id, enabled, present)
			VALUES ($1, $2, $3, $4, true)
			ON CONFLICT (installation, id) DO UPDATE SET enabled = EXCLUDED.enabled,
			    present = true, revision = ptah_state.directory.revision + 1
			WHERE NOT ptah_state.directory.present
		`, d.installation, entry.id, entry.externalID, enabled)
	} else {
		result, err = tx.ExecContext(write, `
			UPDATE ptah_state.directory AS user_entry SET enabled = $3, present = $4,
			    revision = revision + (enabled IS DISTINCT FROM $3 OR present IS DISTINCT FROM $4)::int
			WHERE installation = $1 AND id = $2 AND present
		`, d.installation, entry.id, enabled, operation != "delete")
	}
	if err != nil {
		return err
	}
	count, err := result.RowsAffected()
	if err != nil {
		return err
	}
	if count != 1 {
		if operation == "create" {
			return errConflict
		}
		return errNotFound
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	d.audit.Record(ctx, audit.Event{Action: "scim-" + operation, Outcome: audit.Admitted,
		AccountID: entry.accountID, Reason: "identity provider provisioning"})
	return nil
}
