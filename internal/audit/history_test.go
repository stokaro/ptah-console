package audit_test

import (
	"bytes"
	"database/sql"
	"encoding/json"
	"log/slog"
	"os"
	"strconv"
	"testing"
	"time"

	qt "github.com/frankban/quicktest"

	"github.com/stokaro/ptah-console/internal/audit"
	"github.com/stokaro/ptah-console/internal/postgres"
)

func TestAuditWriterAndReaderHaveDistinctPostgresGrants(t *testing.T) {
	t.Parallel()
	c := qt.New(t)
	writer := auditDatabase(t, "PTAH_TEST_AUDIT_WRITER_FILE")
	reader := auditDatabase(t, "PTAH_TEST_AUDIT_READER_FILE")
	installation := "test-" + strconv.FormatInt(time.Now().UnixNano(), 10)
	history, err := audit.NewHistory(t.Context(), writer, installation, slog.New(slog.DiscardHandler))
	c.Assert(err, qt.IsNil)
	_, err = audit.NewHistory(t.Context(), reader, installation, slog.New(slog.DiscardHandler))
	c.Assert(err, qt.ErrorMatches, "audit: install the audit schema and grant its writer role to the console")
	var stream bytes.Buffer
	logger := audit.New(&stream).WithHistory(history)
	logger.Record(t.Context(), audit.Event{Action: "approve-schema-plan", Outcome: audit.Admitted, AccountID: "alex", Context: "production"})

	var stored []byte
	c.Assert(reader.QueryRowContext(t.Context(), `
		SELECT event
		FROM ptah_audit.events WHERE installation = $1
	`, installation).Scan(&stored), qt.IsNil)
	var databaseEvent, collectorEvent map[string]any
	c.Assert(json.Unmarshal(stored, &databaseEvent), qt.IsNil)
	c.Assert(json.Unmarshal(stream.Bytes(), &collectorEvent), qt.IsNil)
	c.Assert(databaseEvent, qt.DeepEquals, collectorEvent)
	c.Assert(databaseEvent["action"], qt.Equals, "approve-schema-plan")
	c.Assert(databaseEvent["account"], qt.Equals, "alex")
	c.Assert(databaseEvent["context"], qt.Equals, "production")
	c.Assert(databaseEvent["msg"], qt.Equals, "audit")
	_, err = writer.ExecContext(t.Context(), "SELECT event FROM ptah_audit.events")
	c.Assert(err, qt.ErrorMatches, ".*permission denied.*")
	_, err = writer.ExecContext(t.Context(), "UPDATE ptah_audit.events SET event = '{}' WHERE false")
	c.Assert(err, qt.ErrorMatches, ".*permission denied.*")
	_, err = writer.ExecContext(t.Context(), "DELETE FROM ptah_audit.events WHERE false")
	c.Assert(err, qt.ErrorMatches, ".*permission denied.*")
	_, err = reader.ExecContext(t.Context(), "INSERT INTO ptah_audit.events (installation, event) VALUES ('test', '{}')")
	c.Assert(err, qt.ErrorMatches, ".*permission denied.*")
}

func auditDatabase(t *testing.T, environmentKey string) *sql.DB {
	t.Helper()
	connectionFile := os.Getenv(environmentKey)
	if connectionFile == "" {
		t.Skipf("set %s for the PostgreSQL integration test", environmentKey)
	}
	db, err := postgres.Open(t.Context(), connectionFile)
	qt.New(t).Assert(err, qt.IsNil)
	t.Cleanup(func() { _ = db.Close() })
	return db
}
