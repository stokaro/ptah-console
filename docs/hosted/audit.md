# Action audit

The console and its agents write an audit event as a JSON line on standard
error. Configure your cluster's log collector to parse the application log
and forward records whose `msg` is `audit` to your audit destination. Keep
the source deployment and namespace as collector metadata. Use a protected
destination with a reader role for the audit team and a 90-day retention
policy.

An event records its time, the account and effective identity when known,
the cluster context, the action and its outcome. It can also name the object,
plan fingerprint, decision request ID and Kubernetes audit ID. The console
uses fixed explanations in audit records. Detailed API server refusals go
to the requester because they can quote submitted values. Keep `unknown`
outcomes as they are recorded. The operator's admission record can establish
the outcome when the console lost its response.

For writes through an external agent, the console records the operation,
account, connection and outcome. The agent's own log carries the object
details and Kubernetes audit ID when available. The console records
`unavailable` if dispatch was blocked and `unknown` if it cannot establish
what happened after dispatch.

## PostgreSQL history

Run [audit.sql](audit.sql) once as the database administrator in a dedicated
database for this console installation. Give the login used by the console
membership in `ptah_audit_writer`. Give the people who read the history
separate logins with membership in `ptah_audit_reader`. The console checks
that its login can append events. It refuses database credentials with read,
update or delete privileges on the history table.

Set `audit.historySecret` to the name of a Secret in the console's namespace.
Its `connection` key holds a PostgreSQL URL with `sslmode=verify-full`. If
the database uses a private CA, include its PEM in the Secret and set
`sslrootcert=/etc/ptah-console/audit/ca.pem` in the URL. Outside Helm, pass the
path to the connection file as `--audit-database-file`.

The database administrator can change the default 90 days with
`UPDATE ptah_audit.retention SET days = 180 WHERE singleton;`. The console
checks retention hourly, beginning at startup. The independent log
destination's retention is configured in the destination.

Read recent history as an audit reader:

```sql
SELECT occurred_at, installation, event
FROM ptah_audit.events
ORDER BY occurred_at DESC, id DESC
LIMIT 100;
```

The console continues writing the local audit stream if PostgreSQL becomes
unavailable. The operations that already ran keep their recorded outcomes.
Use the collector to recover a missing history interval. The database and
collector administrators control their own copies, including backups.
