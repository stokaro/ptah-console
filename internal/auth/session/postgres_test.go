package session_test

import (
	"context"
	"os"
	"strconv"
	"testing"
	"time"

	qt "github.com/frankban/quicktest"

	"github.com/stokaro/ptah-console/internal/auth/session"
	"github.com/stokaro/ptah-console/internal/kube"
	"github.com/stokaro/ptah-console/internal/postgres"
)

func TestPostgresSessionIsRevokedOnBothReplicas(t *testing.T) {
	t.Parallel()
	path := postgresTestDatabase(t)
	c := qt.New(t)
	db1, err := postgres.Open(t.Context(), path)
	c.Assert(err, qt.IsNil)
	t.Cleanup(func() { _ = db1.Close() })
	db2, err := postgres.Open(t.Context(), path)
	c.Assert(err, qt.IsNil)
	t.Cleanup(func() { _ = db2.Close() })
	installation := "test-" + strconv.FormatInt(time.Now().UnixNano(), 10)
	first, err := session.NewPostgresStore(t.Context(), db1, installation, 1, "same-revision", session.Options{MaxSessions: 1})
	c.Assert(err, qt.IsNil)
	second, err := session.NewPostgresStore(t.Context(), db2, installation, 1, "same-revision", session.Options{MaxSessions: 1})
	c.Assert(err, qt.IsNil)
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() {
		defer close(done)
		second.Run(ctx, time.Hour)
	}()
	t.Cleanup(func() {
		cancel()
		<-done
	})
	principal := kube.Principal{Mode: kube.ModeHosted, AccountID: "alex", Context: kube.HostedConnection, Generation: 1}
	token, original, err := first.Create(principal)
	c.Assert(err, qt.IsNil)
	onSecond, err := second.Lookup(token, session.Background)
	c.Assert(err, qt.IsNil)
	c.Assert(onSecond.Principal(), qt.Equals, principal)
	_, _, err = second.Create(principal)
	c.Assert(err, qt.ErrorIs, session.ErrFull)
	c.Assert(first.End(token), qt.IsNil)
	c.Assert(original.Context().Err(), qt.ErrorIs, context.Canceled)
	select {
	case <-onSecond.Context().Done():
	case <-time.After(4 * time.Second):
		t.Fatal("the remote session did not end after revocation")
	}
	_, err = second.Lookup(token, session.Action)
	c.Assert(err, qt.ErrorIs, session.ErrNoSession)

	token, _, err = first.Create(principal)
	c.Assert(err, qt.IsNil)
	_, err = session.NewPostgresStore(t.Context(), db2, installation, 1, "other-revision", session.Options{})
	c.Assert(err, qt.ErrorMatches, "session: advance the generation to activate a changed configuration")
	_, err = session.NewPostgresStore(t.Context(), db2, installation, 2, "other-revision", session.Options{})
	c.Assert(err, qt.IsNil)
	_, err = second.Lookup(token, session.Action)
	c.Assert(err, qt.ErrorIs, session.ErrNoSession)
	_, err = session.NewPostgresStore(t.Context(), db1, installation, 1, "same-revision", session.Options{})
	c.Assert(err, qt.ErrorMatches, "session: advance the generation to activate a changed configuration")
}

func postgresTestDatabase(t *testing.T) string {
	t.Helper()
	path := os.Getenv("PTAH_TEST_SESSION_DATABASE_FILE")
	if path == "" {
		t.Skip("set PTAH_TEST_SESSION_DATABASE_FILE for the PostgreSQL integration test")
	}
	return path
}
