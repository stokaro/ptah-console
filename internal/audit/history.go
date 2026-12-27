package audit

import (
	"context"
	"database/sql"
	"errors"
	"log/slog"
	"time"
)

// History appends the same fixed events as the console's audit stream.
type History struct {
	db           *sql.DB
	installation string
	logger       *slog.Logger
}

// NewHistory checks the permissions of the installed audit schema. The
// console runtime never installs the schema or gets a history reader's role.
func NewHistory(ctx context.Context, db *sql.DB, installation string, logger *slog.Logger) (*History, error) {
	check, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	var allowed bool
	if err := db.QueryRowContext(check, `
		SELECT has_column_privilege('ptah_audit.events', 'installation', 'INSERT')
		    AND has_column_privilege('ptah_audit.events', 'event', 'INSERT')
		    AND has_function_privilege('ptah_audit.prune()', 'EXECUTE')
		    AND NOT has_any_column_privilege('ptah_audit.events', 'SELECT, UPDATE')
		    AND NOT has_table_privilege('ptah_audit.events', 'DELETE, TRUNCATE')
	`).Scan(&allowed); err != nil || !allowed {
		return nil, errors.New("audit: install the audit schema and grant its writer role to the console")
	}
	return &History{db: db, installation: installation, logger: logger}, nil
}

func (h *History) record(ctx context.Context, event []byte) {
	write, cancel := context.WithTimeout(context.WithoutCancel(ctx), 2*time.Second)
	defer cancel()
	if _, err := h.db.ExecContext(write, `
		INSERT INTO ptah_audit.events (installation, event)
		VALUES ($1, $2::jsonb)
	`, h.installation, string(event)); err != nil {
		h.logger.WarnContext(ctx, "audit history write failed")
	}
}

// Run applies the database administrator's retention policy.
func (h *History) Run(ctx context.Context) {
	ticker := time.NewTicker(time.Hour)
	defer ticker.Stop()
	for {
		prune, cancel := context.WithTimeout(ctx, 10*time.Second)
		_, err := h.db.ExecContext(prune, "SELECT ptah_audit.prune()")
		cancel()
		if err != nil && ctx.Err() == nil {
			h.logger.WarnContext(ctx, "audit history retention check failed")
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}
