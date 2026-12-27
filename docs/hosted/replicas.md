# Run multiple console replicas

The hosted console can share sessions across replicas through PostgreSQL.
This profile supports password sign-in, delegated OpenID Connect sign-in
and native OpenID Connect sign-in to directly reachable API servers. Use
one replica with in-memory sessions for a native transport-only connector.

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

## External agents

Set `state.peerTLSSecret` and `state.peerServerName` if agents are enabled.
The Secret contains `tls.crt`, `tls.key` and `ca.crt`. Issue the certificate
for the configured DNS name, with server and client authentication, from
a CA reserved for console replicas. Peers dial each other's Pod IP on
TCP 8445 and verify that certificate in both directions. Keep port 8445
inside the cluster. When you enable NetworkPolicy, the chart allows this
port between the console's Pods. Add the database and any identity
provider egress to `networkPolicy.extraEgress`.

The replica with an agent's channel owns a short database lease. The
other replicas relay live requests to that replica and check its current
ownership. Ownership changes fence the previous channel. PostgreSQL holds
the lease, not the agent's requests or results. When a channel is lost
after a decision was sent, read back its deterministic name in Kubernetes.
The console does not replay the decision.

There is a separate [audit writer and reader schema](audit.md) if you want
stored action history.
