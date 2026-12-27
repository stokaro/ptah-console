# Federate Console accounts

Use [delegated OpenID Connect](oidc.md#delegated-sign-in-through-agents) to
sign people in through one or more identity providers. Each binding names a
specific issuer, subject and Console account that an administrator approved.

## Synchronize access through SCIM

Configure [shared PostgreSQL sessions](replicas.md) even when you run one
replica. Add `externalID` to each approved binding managed by the
provisioner. It is the SCIM user's `externalId`, which can differ from their
OIDC subject.

Generate a random bearer credential for the provider's SCIM client. Store
the credential with the provider and put its SHA-256 digest in the Console
configuration:

```yaml
scim:
  issuer: https://login.example.com/realms/ops
  credentialSHA256: "<64 hex characters>"
```

Set the provider's SCIM base URL to the console's HTTPS origin followed by
`/scim/v2`. Use `externalId` to find an approved directory entry. The Users
endpoint supports exact `externalId` and `userName` filters. A provisioner
can create an approved entry, replace its `active` state, or delete it.
Send an explicit `active` value when replacing a user. An active entry
allows the person to sign in to their approved Console account.

Deactivate or delete an entry to end its active sessions across the
replicas. Reactivation allows a fresh sign-in. Account IDs, bindings,
connection grants and Kubernetes RBAC remain under administrator control.
When an administrator changes the issuer, subject, account or external ID,
the replacement binding needs its own SCIM activation.

## Limit access across connections

Set `policy` to restrict the operations available to Console accounts. In
this example, Alex can list namespaces and schemas in the hosting cluster.
The account still needs the Kubernetes permissions for those reads.

```yaml
policy:
  rules:
    - accounts: [alex]
      connection: in-cluster
      methods: [ScopeService/ListNamespaces, SchemaService/ListSchemas]
```

Use the immutable connection UID for an external cluster. Grant the
registry methods on `in-cluster`. Session and build information remain
available. Once configured, every cluster and registry operation needs an
exact matching rule for the account, connection and method.
