#!/usr/bin/env bash
# Exercise shared sessions, native tokens, audit and peer routing with a
# disposable PostgreSQL server that verifies TLS in the same way as production.
set -euo pipefail

: "${DOCKER_CONTEXT:?set DOCKER_CONTEXT to the Docker context for the test}"
db_docker=(docker --context "$DOCKER_CONTEXT")
work="$(mktemp -d "${PTAH_POSTGRES_TEST_ROOT:-${RUNNER_TEMP:-/tmp}}/ptah-postgres.XXXXXX")"
name="ptah-console-postgres-$RANDOM-$$"
started=0
cleanup() {
  if [[ "$started" == 1 ]]; then
    "${db_docker[@]}" stop "$name" >/dev/null || true
  fi
  rm -rf "$work"
}
trap cleanup EXIT

umask 077
openssl rand -hex 24 > "$work/admin-password"
openssl req -x509 -newkey rsa:2048 -nodes -days 1 -subj /CN=localhost \
  -addext subjectAltName=DNS:localhost,IP:127.0.0.1 \
  -keyout "$work/server.key" -out "$work/server.crt" >/dev/null 2>&1

"${db_docker[@]}" run -d --rm --name "$name" -p 127.0.0.1::5432 \
  --mount "type=bind,src=$work,dst=/materials,readonly" \
  -e POSTGRES_PASSWORD_FILE=/materials/admin-password \
  postgres:18-alpine@sha256:8b91ad9fee480dd9c050dd82285299bd6922db2a7cf19afb00fdb936ec561ce5 >/dev/null
started=1

psql() {
  "${db_docker[@]}" exec -i "$name" psql -q -U postgres -v ON_ERROR_STOP=1 "$@"
}
ready=0
for _ in {1..60}; do
  if "${db_docker[@]}" exec "$name" pg_isready -h 127.0.0.1 -U postgres >/dev/null; then
    ready=1
    break
  fi
  sleep 1
done
[[ "$ready" == 1 ]]
"${db_docker[@]}" exec --user root "$name" sh -ec '
  cp /materials/server.crt /materials/server.key "$PGDATA/"
  chown postgres:postgres "$PGDATA/server.crt" "$PGDATA/server.key"
  chmod 600 "$PGDATA/server.key"
'
psql -c "ALTER SYSTEM SET ssl = on" -c "SELECT pg_reload_conf()" >/dev/null
psql < docs/hosted/state.sql
psql < docs/hosted/audit.sql

port="$("${db_docker[@]}" port "$name" 5432/tcp)"
port="${port##*:}"
make_login() {
  local user="$1" role="$2" password
  password="$(openssl rand -hex 24)"
  {
    printf "CREATE ROLE %s LOGIN PASSWORD '%s';\n" "$user" "$password"
    printf "GRANT %s TO %s;\n" "$role" "$user"
  } | psql
  printf 'postgresql://%s:%s@localhost:%s/postgres?sslmode=verify-full&sslrootcert=%s/server.crt\n' \
    "$user" "$password" "$port" "$work" > "$work/$user"
}
make_login state_test ptah_state_runtime
make_login writer_test ptah_audit_writer
make_login reader_test ptah_audit_reader

export PTAH_TEST_SESSION_DATABASE_FILE="$work/state_test"
export PTAH_TEST_AUDIT_WRITER_FILE="$work/writer_test"
export PTAH_TEST_AUDIT_READER_FILE="$work/reader_test"

go test -race -count=1 -v ./internal/auth/session ./internal/hosted ./internal/scim ./internal/audit
if [[ -n "${KUBEBUILDER_ASSETS:-}" ]]; then
  PTAH_CONSOLE_REQUIRE_ENVTEST=1 go test -race -count=1 -v ./test/envtest/agentlink
fi
