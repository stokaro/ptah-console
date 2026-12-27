BEGIN;

CREATE ROLE ptah_audit_writer NOLOGIN;
CREATE ROLE ptah_audit_reader NOLOGIN;

CREATE SCHEMA ptah_audit;
REVOKE ALL ON SCHEMA ptah_audit FROM PUBLIC;
GRANT USAGE ON SCHEMA ptah_audit TO ptah_audit_writer, ptah_audit_reader;

CREATE TABLE ptah_audit.retention (
    singleton boolean PRIMARY KEY DEFAULT true CHECK (singleton),
    days integer NOT NULL CHECK (days BETWEEN 1 AND 3650)
);
INSERT INTO ptah_audit.retention (days) VALUES (90);

CREATE TABLE ptah_audit.events (
    id bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    installation text NOT NULL,
    occurred_at timestamptz NOT NULL DEFAULT clock_timestamp(),
    event jsonb NOT NULL CHECK (jsonb_typeof(event) = 'object')
);
CREATE INDEX ptah_audit_event_time ON ptah_audit.events (occurred_at);
REVOKE ALL ON ptah_audit.events FROM PUBLIC;
GRANT INSERT (installation, event) ON ptah_audit.events TO ptah_audit_writer;
GRANT SELECT ON ptah_audit.events TO ptah_audit_reader;

CREATE FUNCTION ptah_audit.prune() RETURNS void
LANGUAGE sql SECURITY DEFINER
SET search_path = pg_catalog, pg_temp
AS $$
    DELETE FROM ptah_audit.events
    WHERE occurred_at < clock_timestamp() - pg_catalog.make_interval(
        days => (SELECT days FROM ptah_audit.retention WHERE singleton)
    );
$$;
REVOKE EXECUTE ON FUNCTION ptah_audit.prune() FROM PUBLIC;
GRANT EXECUTE ON FUNCTION ptah_audit.prune() TO ptah_audit_writer;

COMMIT;
