# Sign in with OpenID Connect

A hosted console can sign people in with an OpenID Connect provider. By
default each person acts in the hosting cluster with their own ID
token: the console passes it to the API server, the API server maps it to a
username and groups, and RBAC decides. The console impersonates nobody, and
its ServiceAccount gets no `impersonate` rule.

To reach external clusters through agents with the same sign-in, use
[delegated sign-in](#delegated-sign-in-through-agents).

## What the API server has to trust

The API server, not the console, decides who a token stands for. It has to
trust the provider's issuer with the console's client ID as an audience,
through its `--oidc-*` flags or its
[AuthenticationConfiguration](https://kubernetes.io/docs/reference/access-authn-authz/authentication/#using-authentication-configuration):

```yaml
apiVersion: apiserver.config.k8s.io/v1
kind: AuthenticationConfiguration
jwt:
  - issuer:
      url: https://login.example.com/realms/ops
      audiences: [ptah-console]
    claimMappings:
      username:
        claim: email
        prefix: "oidc:"
      groups:
        claim: groups
        prefix: "oidc:"
```

A cluster that trusts no issuer, or another audience, refuses every token the
console sends, and the sign-in page says so: no session is opened. So does a
token without the claims the mapping reads. The console asks for `openid`
alone unless `oidc.extraScopes` names more, and many providers put `email`
and `groups` into the ID token only when their scopes are asked for: with the
mapping above, ask for `email` and `groups`.

## The provider

Register the console as a client with the authorization code flow. Its
redirect URI is the console's public address followed by
`/auth/oidc/callback`, such as `https://console.example.com/auth/oidc/callback`.
The console sends a PKCE challenge (S256) with every sign-in, so a public
client without a secret works; a provider that lists its PKCE methods and
leaves S256 out is refused when the console starts.

Ask for `offline_access`, or whatever scope the provider gives a refresh token
under, to keep a session for longer than one ID token lives. Without a
refresh token the session ends when the ID token expires.

## The values

```yaml
installationID: prod
publicURL: https://console.example.com
namespaces: [storefront, billing]
oidc:
  enabled: true
  issuerURL: https://login.example.com/realms/ops
  clientID: ptah-console
  displayName: Example SSO
  extraScopes: [email, groups, offline_access]
  # Leave secretName empty for a public client.
  clientSecret:
    secretName: ptah-console-oidc
    key: client-secret
  # The users and groups as the API server names them, after its own prefix,
  # and the roles each gets in every namespace above.
  subjects:
    - kind: Group
      name: "oidc:ptah-approvers"
      roles: [viewer, approver]
    - kind: User
      name: "oidc:sam@example.com"
      roles: [plan-reader]
tls:
  secretName: ptah-console-tls
```

`accounts` and `passwords` stay empty. The roles are the ones
[Install a hosted console](../install/hosted.md) lists, except
`connection-admin`, which belongs to the registry. A subject whose name starts
with `system:` is refused: `system:authenticated` would give the roles to every
user the cluster knows. Bindings you write yourself work as well; the chart's
are a convenience.

Check a configuration before installing it:

```sh
ptah-console config validate --config configuration.yaml
```

## Signing in

The sign-in page offers the provider. The console sends the browser there
with a `state` bound to that browser by a cookie of its own and a `nonce` the
ID token has to carry; each attempt is kept on the server for ten minutes and
used once. When the browser comes back, the console checks the ID token's
signature, issuer, audience, expiry and nonce, and then asks the API server
whom the token stands for. Only then is a session opened.

While the session lasts the console renews the ID token before it expires,
and checks each new one as it checked the first, for the same subject. A
renewal that fails, a renewal for another subject, or a token the API server
starts refusing ends the session; nothing stands in for the person's token.
Signing out ends the console's session and not the provider's.

## When a sign-in does not work

The sign-in page names what went wrong:

| The page says | What to check |
| --- | --- |
| The API server does not accept the provider's token | The API server's trust: the issuer URL exactly as the tokens name it, and the client ID among its audiences. |
| The provider's answer did not check out | The console's `issuerURL`, `clientID` and the clock. |
| That sign-in was started in another window | The browser blocks cookies, or more than ten minutes passed at the provider. |
| The API server did not answer | The console's network path to the API server. |

## Delegated sign-in through agents

Set `oidc.delegated` to authenticate people with the provider and use
administrator-approved Console accounts for Kubernetes requests. The console
and its agents impersonate the accounts' exact usernames. Each target still
needs its own account allowlist and RBAC bindings. The provider needs the same
redirect URI and PKCE support described above.

Keep the accounts in the Helm values. Leave `passwords.secretName` and
`oidc.subjects` empty. For each person add a binding for the issuer and exact
`sub` claim, which the provider's administrator can supply:

```yaml
accounts:
  - id: alex
    login: alex@example.com
    roles: [viewer]
oidc:
  enabled: true
  delegated: true
  issuerURL: https://login.example.com/realms/ops
  clientID: ptah-console
  accountBindings:
    - issuer: https://login.example.com/realms/ops
      subject: "248289761001"
      accountID: alex
```

Changing the account's `login` label has no effect on a binding. Only an
exact issuer and subject match opens a session. The provider's username,
email and group claims have no effect on the account or its grants.

Add entries under `oidc.providers` to offer additional issuers on the
sign-in page. Give each a distinct `id`, `issuerURL` and the provider's
`clientID`. Register the console's public URL followed by
`/auth/oidc/callback/<id>` as that client's redirect URI. Each additional
provider supports `displayName`, `issuerCA`, `extraScopes` and an optional
`clientSecret` with `secretName` and `key`. An account binding names the
issuer that actually issued its subject.

The console discards the provider's tokens after sign-in. Delegated
sessions follow the Console session timeouts. To revoke access, remove
the binding and apply the configuration. The chart replaces the pod
when the configuration changes and the old sessions end. Disabling a
person at the provider prevents future logins. Remove their binding to
end their current Console session as well.

## Native sign-in to another API server

In the native profile, list additional API servers under `nativeTargets`.
Each entry names its `id`, `displayName`, HTTPS `apiServer`, certificate
`serverName` and PEM `caBundle`. Its `provider` has the same issuer, client
ID, optional scopes, CA and client secret settings as the primary provider.
Configure the target API server to trust that issuer and client ID. Give
each target its own client ID and register the console's public URL followed
by `/auth/oidc/callback/target/<id>`.

Select the target on the sign-in page. The console sends its ID token only
to the configured API server and checks the effective Kubernetes identity
with a SelfSubjectReview. Each browser session is scoped to one target.
Sign out before choosing another target. The configured namespace ceiling
applies to each target, and the target's own RBAC decides what the session
may see and do there.

The target rejects a token it no longer accepts. Signing out or changing
the target's trust in the console discards the console's copy. A stateless
JWT already issued by the provider may remain valid at the API server
until its expiry.

### A private API server

Use the separate `ptah-console-connector` program when the console cannot
dial the target. It opens outbound HTTPS to the console and transfers
end-to-end TLS to its fixed API address. The console uses the same server
name and API CA it uses for a direct connection.

Generate the credential on the target administrator's machine and keep
the enrollment file private.

```sh
umask 077
ptah-console-connector --issue-credential > connector-enrollment.json
jq -er .credential connector-enrollment.json > connector.credential
jq -er .credentialSHA256 connector-enrollment.json
```

Put the `credentialSHA256` output and a UTC `expiresAt` under that target's
`connector` configuration. Save the PEM for the console's HTTPS CA as
`console-ca.pem`. Install the connector's Secret in a dedicated namespace
on the target cluster.

```sh
kubectl create namespace ptah-console-connector
kubectl -n ptah-console-connector create secret generic production-connector \
  --from-file=credential=connector.credential \
  --from-file=console-ca.pem=console-ca.pem
```

Apply this Deployment on the target cluster. Set the console URL, target
ID and fixed TCP destination to match your installation. The deployment
needs no Role or RoleBinding and leaves the Kubernetes service account
token unmounted.

```yaml
apiVersion: apps/v1
kind: Deployment
metadata:
  name: production-connector
  namespace: ptah-console-connector
spec:
  replicas: 1
  strategy:
    type: Recreate
  selector:
    matchLabels:
      app: production-connector
  template:
    metadata:
      labels:
        app: production-connector
    spec:
      automountServiceAccountToken: false
      securityContext:
        runAsNonRoot: true
        seccompProfile:
          type: RuntimeDefault
      containers:
        - name: connector
          image: ghcr.io/stokaro/ptah-console:0.5.0
          command: ["/ptah-console-connector"]
          args:
            - --console=https://console.example.com
            - --console-ca=/etc/connector/console-ca.pem
            - --target=prod-eu-1
            - --api=kubernetes.default.svc:443
            - --credential=/etc/connector/credential
          securityContext:
            allowPrivilegeEscalation: false
            readOnlyRootFilesystem: true
            capabilities:
              drop: ["ALL"]
          volumeMounts:
            - name: connector
              mountPath: /etc/connector
              readOnly: true
      volumes:
        - name: connector
          secret:
            secretName: production-connector
```

Allow it to reach the console, DNS and the configured API server. An
ingress or proxy in front of the console must allow WebSocket upgrades and
a long-lived channel. All streams for a target use the connector's one
outbound channel. With [multiple console replicas](replicas.md), the other
replicas relay streams to the channel owner over mutually authenticated
TLS. A connector reconnects if the channel owner stops. A stream that
ended during a request is handled as a lost Kubernetes connection.

Rotate by generating a new credential, applying the new verifier and expiry
to the console, and replacing the connector's mounted credential. To
revoke it, remove the target entry and apply the configuration. A shared
installation needs a new generation for either change. Expired credentials
and fenced channels close their outstanding streams.
