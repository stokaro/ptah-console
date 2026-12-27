# Run multiple console replicas

The hosted console can share sessions across replicas through PostgreSQL.
This profile supports password sign-in, delegated OpenID Connect sign-in,
and native OpenID Connect sign-in to API servers reached directly or through
a transport-only connector.

Run [state.sql](state.sql) as the database administrator in a dedicated
database for this installation. Give the console login membership in the
`ptah_state_runtime` role. Create a Secret with the login's PostgreSQL URL
under `connection`, using `sslmode=verify-full`. Include the database CA if
needed and set `sslrootcert=/etc/ptah-console/state/ca.pem` in the URL. Put
a 32-byte random key encoded as 64 hex characters under `key`. Use the same
Secret on every replica. The console keeps session token digests and
encrypts OIDC attempts and native credentials with that key.

```yaml
replicaCount: 2
state:
  secretName: ptah-console-state
  generation: 1
```

Increase `state.generation` when you change the configuration, passwords or
encryption key. Applying a lower generation is refused. Reapplying an
earlier configuration requires a new generation and signs everyone out.
Avoid restoring production state from an old database snapshot without
advancing the generation and replacing the session key.

Every new request checks the shared store. Replicas also check the sessions
with work in flight every 250 milliseconds and end revoked streams. The
end of a request in flight cannot undo an operation the Kubernetes API
server already accepted. Requests requiring the session store fail closed
when it is unavailable.

## External agents and private API servers

Set `state.peerTLSSecret` and `state.peerServerName` if you use agents or
transport-only connectors.
The Secret contains `tls.crt`, `tls.key` and `ca.crt`. Issue the certificate
for the configured DNS name, with server and client authentication, from
a CA reserved for console replicas. Peers dial each other's Pod IP on
TCP 8445 and verify that certificate in both directions. Keep port 8445
inside the cluster. When you enable NetworkPolicy, the chart allows this
port between the console's Pods. Add the database and any identity
provider egress to `networkPolicy.extraEgress`.

The replica with an agent's channel owns a short database lease. Other
replicas relay live requests to that replica and check its current
ownership. Ownership changes fence the previous channel. An enrollment's
pending channel also has a lease, which the console checks before activation.
PostgreSQL holds the lease metadata. After a channel is lost during a
decision, read back the decision's deterministic name in Kubernetes.

A connector's channel has its own lease. A replica can open an opaque byte
stream through the connector's current owner. The replica using the
Kubernetes API verifies that server's certificate over the stream. When a
connector moves to a new owner, the previous owner closes its streams and
later dials can use the new owner.

There is a separate [audit writer and reader schema](audit.md) if you want
stored action history.
