package scim_test

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"strconv"
	"strings"
	"testing"
	"time"

	qt "github.com/frankban/quicktest"

	"github.com/stokaro/ptah-console/internal/audit"
	"github.com/stokaro/ptah-console/internal/auth/accounts"
	"github.com/stokaro/ptah-console/internal/auth/session"
	"github.com/stokaro/ptah-console/internal/kube"
	"github.com/stokaro/ptah-console/internal/postgres"
	"github.com/stokaro/ptah-console/internal/scim"
)

const (
	usersPath   = "/scim/v2/Users"
	provisioner = "test-scim-provisioner-with-an-opaque-bearer"
)

func TestSCIMDeactivationRevokesOnlyTheApprovedBindingAcrossReplicas(t *testing.T) {
	t.Parallel()
	c := qt.New(t)
	db1 := database(t)
	db2 := database(t)
	installation := "scim-" + strconv.FormatInt(time.Now().UnixNano(), 10)
	first := replica(t, db1, installation)
	second := replica(t, db2, installation)
	config, binding := approvedConfig(installation)
	directory, err := scim.New(t.Context(), db1, config, 1, audit.Discard(), slog.New(slog.DiscardHandler))
	c.Assert(err, qt.IsNil)
	mux := http.NewServeMux()
	for pattern, handler := range directory.Pages() {
		mux.Handle(pattern, handler)
	}
	call := func(method, path, body string) *httptest.ResponseRecorder {
		t.Helper()
		return scimCall(t, mux, method, path, body, provisioner)
	}

	noMachineCredential := scimCall(t, mux, http.MethodGet, usersPath, "", "")
	c.Assert(noMachineCredential.Code, qt.Equals, http.StatusUnauthorized)
	unknown := call(http.MethodPost, usersPath, `{"externalId":"unapproved","userName":"other"}`)
	c.Assert(unknown.Code, qt.Equals, http.StatusNotFound)
	_, _, err = directory.Active(t.Context(), binding)
	c.Assert(err, qt.ErrorIs, sql.ErrNoRows)
	created := call(http.MethodPost, usersPath, `{"externalId":"alex-directory-id","userName":"supplied-name","roles":[{"value":"administrator"}]}`)
	c.Assert(created.Code, qt.Equals, http.StatusCreated, qt.Commentf("body: %s", created.Body))
	var stored struct {
		ID       string `json:"id"`
		Username string `json:"userName"`
		Active   bool   `json:"active"`
	}
	c.Assert(json.Unmarshal(created.Body.Bytes(), &stored), qt.IsNil)
	c.Assert(stored.ID, qt.Not(qt.Equals), "")
	c.Assert(stored.Username, qt.Equals, "alex")
	c.Assert(stored.Active, qt.IsTrue)
	c.Assert(created.Body.String(), qt.Not(qt.Contains), "administrator")
	userPath := usersPath + "/" + stored.ID
	c.Assert(created.Header().Get("Location"), qt.Equals, userPath)
	c.Assert(call(http.MethodGet, userPath, "").Code, qt.Equals, http.StatusOK)
	for _, row := range []struct {
		filter string
		total  int
	}{
		{filter: `externalId eq "alex-directory-id"`, total: 1},
		{filter: `externalId eq "unapproved"`, total: 0},
	} {
		listed := call(http.MethodGet, usersPath+"?filter="+url.QueryEscape(row.filter), "")
		c.Assert(listed.Code, qt.Equals, http.StatusOK)
		var result struct {
			Total     int               `json:"totalResults"`
			Resources []json.RawMessage `json:"Resources"`
		}
		c.Assert(json.Unmarshal(listed.Body.Bytes(), &result), qt.IsNil)
		c.Assert(result.Total, qt.Equals, row.total)
		c.Assert(result.Resources, qt.HasLen, row.total)
	}
	id, revision, err := directory.Active(t.Context(), binding)
	c.Assert(err, qt.IsNil)
	c.Assert(id, qt.Equals, stored.ID)
	base := kube.Principal{Mode: kube.ModeHosted, AccountID: binding.AccountID, Context: kube.HostedConnection, Generation: 1}
	federated := base
	federated.FederationID, federated.FederationRevision = id, revision
	token, onFirst, err := first.Create(federated)
	c.Assert(err, qt.IsNil)
	onSecond, err := second.Lookup(token, session.Background)
	c.Assert(err, qt.IsNil)
	otherToken, unrelated, err := first.Create(base)
	c.Assert(err, qt.IsNil)

	refused := call(http.MethodPatch, userPath, `{"Operations":[{"op":"replace","path":"roles","value":true}]}`)
	c.Assert(refused.Code, qt.Equals, http.StatusBadRequest)
	_, err = second.Lookup(token, session.Action)
	c.Assert(err, qt.IsNil)
	deactivated := call(http.MethodPatch, userPath, `{"Operations":[{"op":"replace","value":{"active":false}}]}`)
	c.Assert(deactivated.Code, qt.Equals, http.StatusOK, qt.Commentf("body: %s", deactivated.Body))
	waitForRevocation(t, onFirst, onSecond)
	_, err = second.Lookup(token, session.Action)
	c.Assert(err, qt.ErrorIs, session.ErrNoSession)
	_, _, err = first.Create(federated)
	c.Assert(err, qt.ErrorIs, session.ErrNoSession)
	_, err = second.Lookup(otherToken, session.Action)
	c.Assert(err, qt.IsNil)
	c.Assert(unrelated.Context().Err(), qt.IsNil)

	reactivated := call(http.MethodPatch, userPath, `{"Operations":[{"op":"replace","path":"active","value":true}]}`)
	c.Assert(reactivated.Code, qt.Equals, http.StatusOK, qt.Commentf("body: %s", reactivated.Body))
	_, err = first.Lookup(token, session.Background)
	c.Assert(err, qt.ErrorIs, session.ErrNoSession)
	_, newRevision, err := directory.Active(t.Context(), binding)
	c.Assert(err, qt.IsNil)
	c.Assert(newRevision > revision, qt.IsTrue)
	federated.FederationRevision = newRevision
	newToken, fresh, err := first.Create(federated)
	c.Assert(err, qt.IsNil)
	_, err = second.Lookup(newToken, session.Background)
	c.Assert(err, qt.IsNil)

	deleted := call(http.MethodDelete, userPath, "")
	c.Assert(deleted.Code, qt.Equals, http.StatusNoContent)
	waitForRevocation(t, fresh)
	c.Assert(call(http.MethodGet, userPath, "").Code, qt.Equals, http.StatusNotFound)
	_, _, err = directory.Active(t.Context(), binding)
	c.Assert(err, qt.ErrorIs, sql.ErrNoRows)
}

func TestSCIMActivationDoesNotTransferToAReplacementSubject(t *testing.T) {
	t.Parallel()
	c := qt.New(t)
	db := database(t)
	installation := "scim-binding-" + strconv.FormatInt(time.Now().UnixNano(), 10)
	_, err := session.NewPostgresStore(t.Context(), db, installation, 1, "original configuration", session.Options{})
	c.Assert(err, qt.IsNil)
	config, binding := approvedConfig(installation)
	logger := slog.New(slog.DiscardHandler)
	old, err := scim.New(t.Context(), db, config, 1, audit.Discard(), logger)
	c.Assert(err, qt.IsNil)
	create := `{"externalId":"alex-directory-id","userName":"alex"}`
	created := scimCall(t, old.Pages()["POST "+usersPath], http.MethodPost, usersPath, create, provisioner)
	c.Assert(created.Code, qt.Equals, http.StatusCreated)
	oldID, _, err := old.Active(t.Context(), binding)
	c.Assert(err, qt.IsNil)

	binding.Subject = "replacement-subject"
	config.OIDC.AccountBindings[0] = binding
	_, err = session.NewPostgresStore(t.Context(), db, installation, 2, "replacement configuration", session.Options{})
	c.Assert(err, qt.IsNil)
	replacement, err := scim.New(t.Context(), db, config, 2, audit.Discard(), logger)
	c.Assert(err, qt.IsNil)
	_, _, err = replacement.Active(t.Context(), binding)
	c.Assert(err, qt.ErrorIs, sql.ErrNoRows)
	created = scimCall(t, replacement.Pages()["POST "+usersPath], http.MethodPost, usersPath, create, provisioner)
	c.Assert(created.Code, qt.Equals, http.StatusCreated)
	newID, _, err := replacement.Active(t.Context(), binding)
	c.Assert(err, qt.IsNil)
	c.Assert(newID, qt.Not(qt.Equals), oldID)
}

func approvedConfig(installation string) (*accounts.Config, accounts.OIDCAccountBinding) {
	binding := accounts.OIDCAccountBinding{
		Issuer: "https://identity.example.test", Subject: "alex-subject", AccountID: "alex", ExternalID: "alex-directory-id",
	}
	verifier := sha256.Sum256([]byte(provisioner))
	return &accounts.Config{
		InstallationID: installation,
		Accounts:       []accounts.Account{{ID: binding.AccountID, Login: "alex"}},
		OIDC:           &accounts.OIDC{Delegated: true, IssuerURL: binding.Issuer, AccountBindings: []accounts.OIDCAccountBinding{binding}},
		SCIM:           &accounts.SCIM{Issuer: binding.Issuer, CredentialSHA256: hex.EncodeToString(verifier[:])},
	}, binding
}

func database(t *testing.T) *sql.DB {
	t.Helper()
	path := os.Getenv("PTAH_TEST_SESSION_DATABASE_FILE")
	if path == "" {
		t.Skip("set PTAH_TEST_SESSION_DATABASE_FILE for the PostgreSQL SCIM integration test")
	}
	db, err := postgres.Open(t.Context(), path)
	qt.New(t).Assert(err, qt.IsNil)
	t.Cleanup(func() { _ = db.Close() })
	return db
}

func replica(t *testing.T, db *sql.DB, installation string) *session.PostgresStore {
	t.Helper()
	store, err := session.NewPostgresStore(t.Context(), db, installation, 1, "same configuration", session.Options{})
	qt.New(t).Assert(err, qt.IsNil)
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() {
		defer close(done)
		store.Run(ctx, time.Hour)
	}()
	t.Cleanup(func() {
		cancel()
		<-done
	})
	return store
}

func scimCall(t *testing.T, handler http.Handler, method, path, body, bearer string) *httptest.ResponseRecorder {
	t.Helper()
	request := httptest.NewRequestWithContext(t.Context(), method, path, strings.NewReader(body))
	if bearer != "" {
		request.Header.Set("Authorization", "Bearer "+bearer)
	}
	request.Header.Set("Content-Type", "application/scim+json")
	recorder := httptest.NewRecorder()
	handler.ServeHTTP(recorder, request)
	return recorder
}

func waitForRevocation(t *testing.T, sessions ...*session.Session) {
	t.Helper()
	wait := time.NewTimer(4 * time.Second)
	defer wait.Stop()
	for _, current := range sessions {
		select {
		case <-current.Context().Done():
		case <-wait.C:
			t.Fatal("the replica retained an active session after SCIM revoked it")
		}
	}
}
