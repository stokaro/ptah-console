BEGIN;

CREATE ROLE ptah_state_runtime NOLOGIN;
CREATE SCHEMA ptah_state;
REVOKE ALL ON SCHEMA ptah_state FROM PUBLIC;
GRANT USAGE ON SCHEMA ptah_state TO ptah_state_runtime;

CREATE TABLE ptah_state.installations (
    id text PRIMARY KEY,
    generation bigint NOT NULL CHECK (generation > 0),
    revision text NOT NULL
);
CREATE TABLE ptah_state.sessions (
    installation text NOT NULL REFERENCES ptah_state.installations (id),
    generation bigint NOT NULL,
    token_digest bytea NOT NULL CHECK (octet_length(token_digest) = 32),
    principal jsonb NOT NULL,
    started_at timestamptz NOT NULL DEFAULT now(),
    idle_until timestamptz NOT NULL,
    expires_at timestamptz NOT NULL,
    PRIMARY KEY (installation, generation, token_digest)
);
CREATE TABLE ptah_state.oidc_attempts (
    installation text NOT NULL REFERENCES ptah_state.installations (id),
    generation bigint NOT NULL,
    state_digest bytea NOT NULL CHECK (octet_length(state_digest) = 32),
    provider text NOT NULL,
    payload bytea NOT NULL,
    expires_at timestamptz NOT NULL,
    PRIMARY KEY (installation, generation, state_digest)
);
CREATE TABLE ptah_state.directory (
    installation text NOT NULL REFERENCES ptah_state.installations (id),
    id text NOT NULL,
    external_id text NOT NULL,
    enabled boolean NOT NULL,
    present boolean NOT NULL,
    revision bigint NOT NULL DEFAULT 1,
    PRIMARY KEY (installation, id)
);
CREATE VIEW ptah_state.valid_sessions AS
SELECT session.*
FROM ptah_state.sessions AS session
JOIN ptah_state.installations AS active
    ON active.id = session.installation AND active.generation = session.generation
WHERE session.idle_until > now() AND session.expires_at > now()
  AND (NOT (session.principal ? 'federationID') OR EXISTS (
    SELECT 1 FROM ptah_state.directory AS user_entry
    WHERE user_entry.installation = session.installation
      AND user_entry.id = session.principal->>'federationID'
      AND user_entry.revision = (session.principal->>'federationRevision')::bigint
      AND user_entry.present AND user_entry.enabled
  ));
CREATE TABLE ptah_state.channel_owners (
    installation text NOT NULL REFERENCES ptah_state.installations (id),
    generation bigint NOT NULL,
    connection text NOT NULL,
    channel_generation bigint NOT NULL,
    address text NOT NULL,
    epoch text NOT NULL,
    expires_at timestamptz NOT NULL,
    PRIMARY KEY (installation, connection)
);
CREATE TABLE ptah_state.native_credentials (
    installation text NOT NULL,
    generation bigint NOT NULL,
    token_digest bytea NOT NULL,
    target text NOT NULL,
    sign_in text NOT NULL,
    payload bytea NOT NULL,
    PRIMARY KEY (installation, generation, target, sign_in),
    FOREIGN KEY (installation, generation, token_digest) REFERENCES ptah_state.sessions ON DELETE CASCADE
);

GRANT SELECT, INSERT, UPDATE ON ptah_state.installations TO ptah_state_runtime;
GRANT SELECT, INSERT, UPDATE, DELETE ON ptah_state.sessions TO ptah_state_runtime;
GRANT SELECT, INSERT, DELETE ON ptah_state.oidc_attempts TO ptah_state_runtime;
GRANT SELECT, INSERT, UPDATE ON ptah_state.directory TO ptah_state_runtime;
GRANT SELECT ON ptah_state.valid_sessions TO ptah_state_runtime;
GRANT SELECT, INSERT, UPDATE, DELETE ON ptah_state.channel_owners TO ptah_state_runtime;
GRANT SELECT, INSERT, UPDATE ON ptah_state.native_credentials TO ptah_state_runtime;

COMMIT;
