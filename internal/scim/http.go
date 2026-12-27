package scim

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"database/sql"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"time"
)

const (
	userSchema = "urn:ietf:params:scim:schemas:core:2.0:User"
	listSchema = "urn:ietf:params:scim:api:messages:2.0:ListResponse"
	errSchema  = "urn:ietf:params:scim:api:messages:2.0:Error"
)

type user struct {
	Schemas    []string `json:"schemas"`
	ID         string   `json:"id"`
	ExternalID string   `json:"externalId"`
	Username   string   `json:"userName"`
	Active     bool     `json:"active"`
}

func resource(entry approvedUser, active bool) user {
	return user{Schemas: []string{userSchema}, ID: entry.id, ExternalID: entry.externalID, Username: entry.username, Active: active}
}

// Pages are the authenticated endpoints of the configured provisioner.
func (d *Directory) Pages() map[string]http.Handler {
	return map[string]http.Handler{
		"GET /scim/v2/Users":         d.guard(d.list),
		"POST /scim/v2/Users":        d.guard(d.create),
		"GET /scim/v2/Users/{id}":    d.guard(d.get),
		"PATCH /scim/v2/Users/{id}":  d.guard(d.patch),
		"PUT /scim/v2/Users/{id}":    d.guard(d.replace),
		"DELETE /scim/v2/Users/{id}": d.guard(d.remove),
		"GET /scim/v2/ServiceProviderConfig": d.guard(func(w http.ResponseWriter, _ *http.Request) {
			respond(w, http.StatusOK, map[string]any{
				"schemas": []string{"urn:ietf:params:scim:schemas:core:2.0:ServiceProviderConfig"},
				"patch":   map[string]bool{"supported": true}, "bulk": map[string]bool{"supported": false},
				"filter": map[string]any{"supported": true, "maxResults": 100}, "sort": map[string]bool{"supported": false},
				"changePassword": map[string]bool{"supported": false}, "etag": map[string]bool{"supported": false},
				"authenticationSchemes": []map[string]string{{"type": "oauthbearertoken", "name": "Bearer token", "description": "Configured provisioner credential"}},
			})
		}),
	}
}

func (d *Directory) guard(next http.HandlerFunc) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		presented, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
		digest := sha256.Sum256([]byte(presented))
		if !ok || len(presented) < 32 || len(presented) > 256 || r.Header.Get("Origin") != "" ||
			subtle.ConstantTimeCompare(digest[:], d.verifier[:]) != 1 {
			w.Header().Set("WWW-Authenticate", "Bearer")
			problem(w, http.StatusUnauthorized, "", "provisioner credential refused")
			return
		}
		ctx, cancel := context.WithTimeout(r.Context(), 5*time.Second)
		defer cancel()
		next(w, r.WithContext(ctx))
	})
}

func (d *Directory) list(w http.ResponseWriter, r *http.Request) {
	query := r.URL.Query()
	filter := query.Get("filter")
	var field, value string
	if filter != "" {
		comparison, quoted, found := strings.Cut(filter, " eq ")
		parsed, err := strconv.Unquote(quoted)
		if !found || err != nil || (comparison != "externalId" && comparison != "userName") {
			problem(w, http.StatusBadRequest, "invalidFilter", "use externalId eq or userName eq with a quoted value")
			return
		}
		field, value = comparison, parsed
	}
	start, maximum, err := pagination(query)
	if err != nil {
		problem(w, http.StatusBadRequest, "invalidValue", err.Error())
		return
	}
	rows, err := d.db.QueryContext(r.Context(), `
		SELECT directory.id, directory.enabled
		FROM ptah_state.directory JOIN ptah_state.installations AS active ON active.id = directory.installation
		WHERE active.id = $1 AND active.generation = $2 AND directory.present
	`, d.installation, d.generation)
	if err != nil {
		d.failure(w, err)
		return
	}
	defer func() { _ = rows.Close() }()
	users := make([]user, 0)
	for rows.Next() {
		var id string
		var enabled bool
		if err := rows.Scan(&id, &enabled); err != nil {
			d.failure(w, err)
			return
		}
		entry, approved := d.approved[id]
		if approved && (field == "" || field == "externalId" && entry.externalID == value || field == "userName" && entry.username == value) {
			users = append(users, resource(entry, enabled))
		}
	}
	if err := rows.Err(); err != nil {
		d.failure(w, err)
		return
	}
	sort.Slice(users, func(i, j int) bool { return users[i].ID < users[j].ID })
	first := min(start-1, len(users))
	page := users[first:min(first+maximum, len(users))]
	respond(w, http.StatusOK, map[string]any{
		"schemas": []string{listSchema}, "totalResults": len(users), "startIndex": start, "itemsPerPage": len(page), "Resources": page,
	})
}

func pagination(query url.Values) (start, count int, err error) {
	start, count = 1, 100
	if raw := query.Get("startIndex"); raw != "" {
		parsed, err := strconv.Atoi(raw)
		if err != nil || parsed < 1 {
			return 0, 0, errors.New("startIndex must be a positive integer")
		}
		start = parsed
	}
	if raw := query.Get("count"); raw != "" {
		parsed, err := strconv.Atoi(raw)
		if err != nil || parsed < 0 {
			return 0, 0, errors.New("count must be a nonnegative integer")
		}
		count = min(parsed, count)
	}
	return start, count, nil
}

func (d *Directory) get(w http.ResponseWriter, r *http.Request) {
	entry, approved := d.approved[r.PathValue("id")]
	if !approved {
		d.failure(w, errNotFound)
		return
	}
	var enabled bool
	err := d.db.QueryRowContext(r.Context(), `
		SELECT directory.enabled
		FROM ptah_state.directory JOIN ptah_state.installations AS active ON active.id = directory.installation
		WHERE active.id = $1 AND active.generation = $2 AND directory.id = $3 AND directory.present
	`, d.installation, d.generation, entry.id).Scan(&enabled)
	if err != nil {
		d.failure(w, err)
		return
	}
	respond(w, http.StatusOK, resource(entry, enabled))
}

type userInput struct {
	ExternalID string `json:"externalId"`
	Username   string `json:"userName"`
	Active     *bool  `json:"active"`
}

func (d *Directory) create(w http.ResponseWriter, r *http.Request) {
	var input userInput
	if !decode(w, r, &input) {
		return
	}
	entry, approved := d.approved[d.externals[input.ExternalID]]
	if !approved || input.Username == "" {
		d.failure(w, errNotFound)
		return
	}
	enabled := input.Active == nil || *input.Active
	if err := d.change(r.Context(), entry, "create", enabled); err != nil {
		d.failure(w, err)
		return
	}
	w.Header().Set("Location", "/scim/v2/Users/"+entry.id)
	respond(w, http.StatusCreated, resource(entry, enabled))
}

func (d *Directory) patch(w http.ResponseWriter, r *http.Request) {
	var patch struct {
		Operations []struct {
			Op    string          `json:"op"`
			Path  string          `json:"path"`
			Value json.RawMessage `json:"value"`
		} `json:"Operations"`
	}
	if !decode(w, r, &patch) {
		return
	}
	if len(patch.Operations) != 1 || !strings.EqualFold(patch.Operations[0].Op, "replace") {
		problem(w, http.StatusBadRequest, "mutability", "the provisioner can only replace active")
		return
	}
	operation := patch.Operations[0]
	active := patchActive(operation.Path, operation.Value)
	if active == nil {
		problem(w, http.StatusBadRequest, "mutability", "the provisioner can only replace active with a boolean")
		return
	}
	d.update(w, r, "update", *active)
}

func patchActive(path string, value json.RawMessage) *bool {
	if path == "" {
		var attributes map[string]json.RawMessage
		if err := json.Unmarshal(value, &attributes); err != nil || len(attributes) != 1 {
			return nil
		}
		for name, raw := range attributes {
			path, value = name, raw
		}
	}
	var active *bool
	if !strings.EqualFold(path, "active") || json.Unmarshal(value, &active) != nil {
		return nil
	}
	return active
}

func (d *Directory) replace(w http.ResponseWriter, r *http.Request) {
	var input userInput
	if !decode(w, r, &input) {
		return
	}
	entry, approved := d.approved[r.PathValue("id")]
	if !approved {
		d.failure(w, errNotFound)
		return
	}
	if input.ExternalID != "" && input.ExternalID != entry.externalID {
		problem(w, http.StatusBadRequest, "mutability", "the approved externalId cannot change")
		return
	}
	if input.Active == nil {
		problem(w, http.StatusBadRequest, "invalidValue", "a replacement must specify active")
		return
	}
	d.update(w, r, "update", *input.Active)
}

func (d *Directory) remove(w http.ResponseWriter, r *http.Request) {
	d.update(w, r, "delete", false)
}

func (d *Directory) update(w http.ResponseWriter, r *http.Request, action string, active bool) {
	entry, approved := d.approved[r.PathValue("id")]
	if !approved {
		d.failure(w, errNotFound)
		return
	}
	if err := d.change(r.Context(), entry, action, active); err != nil {
		d.failure(w, err)
		return
	}
	if action == "delete" {
		w.WriteHeader(http.StatusNoContent)
		return
	}
	respond(w, http.StatusOK, resource(entry, active))
}

func decode(w http.ResponseWriter, r *http.Request, value any) bool {
	reader := http.MaxBytesReader(w, r.Body, 16<<10)
	decoder := json.NewDecoder(reader)
	var trailing json.RawMessage
	if err := decoder.Decode(value); err != nil || !errors.Is(decoder.Decode(&trailing), io.EOF) {
		problem(w, http.StatusBadRequest, "invalidSyntax", "invalid SCIM request body")
		return false
	}
	return true
}

func (d *Directory) failure(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, errNotFound), errors.Is(err, sql.ErrNoRows):
		problem(w, http.StatusNotFound, "", "no approved user matches")
	case errors.Is(err, errConflict):
		problem(w, http.StatusConflict, "uniqueness", "the user already exists")
	default:
		d.logger.Warn("SCIM directory operation failed")
		problem(w, http.StatusServiceUnavailable, "", "the identity directory is unavailable")
	}
}

func problem(w http.ResponseWriter, status int, kind, detail string) {
	message := map[string]any{"schemas": []string{errSchema}, "status": strconv.Itoa(status), "detail": detail}
	if kind != "" {
		message["scimType"] = kind
	}
	respond(w, status, message)
}

func respond(w http.ResponseWriter, status int, value any) {
	w.Header().Set("Content-Type", "application/scim+json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(value)
}
