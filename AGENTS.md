# AGENTS.md

Repository-local guidance for coding agents working in `ptah-console`. It is
equally the rulebook for people.

## What this is

An optional web console for [Ptah Operator](https://github.com/stokaro/ptah-operator).
It shows what the operator is doing with `PtahSchema` and `PtahMigration`
resources, why something is blocked, and which action is valid next, and it
lets a person approve the exact plan they reviewed under their own Kubernetes
identity.

The work is tracked in stokaro/ptah-operator#587. The architecture and
security contract is stokaro/ptah-operator#588; read it before changing how
the console authenticates, reaches the API server, or acts.

One Go binary, `ptah-console`, serves the API and the embedded web app. It
runs in two modes: `local`, against the user's own kubeconfig on a loopback
listener, and `hosted`, beside the operator with personal Console accounts
and exact Kubernetes impersonation.

Read versions out of `go.mod` and `web/package.json` rather than out of prose
here.

## PR and issue writing

- Write PR and issue titles in plain American English. Name the concrete
  problem or intended result using familiar words. Follow the repository's
  title convention, but do not make readers decode internal component
  names, unexplained acronyms, or abstract architecture terms to understand
  the purpose. Do not add tool signatures or generated-with footers.
- Start every PR with the template's `Summary`, before `Goal and motivation`.
  In a short paragraph, usually two to four sentences, explain who or what
  is affected, what is wrong, missing, or unnecessarily difficult, and why
  it matters.
  Assume the reader knows what the project does but has not followed this
  work. Keep architecture and implementation details in later sections.
- Start every issue with the same kind of plain-English introduction,
  including issues created through a CLI or API. With an issue form, put
  this explanation in the first description field. Follow it with the
  evidence, reproduction steps, expected behavior, constraints, or proposal
  relevant to that issue.
- For maintenance, documentation, and internal changes, explain the
  concrete problem for contributors or maintainers. Do not invent an
  effect on end users, an incident, or a benefit that the evidence does
  not establish.
- Before publishing, read the title and opening without the rest of the
  description. They must explain the problem and why it matters without
  requiring the reader to inspect code, follow links, or reconstruct the
  investigation. Explain unfamiliar terms where they first appear.
- When updating a PR or issue, read its current title and description
  first. Keep the title and introduction accurate as the scope changes.

## Pull request descriptions

### Purpose and scope

- Read and follow `.github/pull_request_template.md`, including when
  creating or updating a PR through a CLI or API. Keep its headings and
  remove drafting comments and unused optional content.
- Establish the problem, motivation, goal, and observable conditions for
  success from the request, issue, discussion, and supporting evidence.
  Do not invent user impact, urgency, performance gains, or security
  benefits. Ask for clarification when missing information materially
  changes the goal, scope, acceptable risk, or completion criteria.
- Use `Summary` for the plain-English problem and its consequence,
  `Goal and motivation` for the intended improvement and its supported
  rationale, and `Expected outcome` for observable success conditions,
  scope, and limitations. Add information in each section instead of
  retelling the same explanation.
- For a bug fix, explain the established cause. Distinguish observations,
  conclusions drawn from code, and hypotheses.
- Distinguish delivered outcomes from proposals and deferred work, and
  expected benefits from measured results. Explain non-obvious decisions
  and include implementation details when they help assess correctness,
  risk, or use. Avoid file inventories, commit histories, and repeated
  summaries.
- Keep the essential explanation in the PR. Link issues that define its
  scope, required companion changes, and relevant remaining work.
  Use closing keywords only when the PR fully resolves an issue.

### Evidence and maintenance

- Connect validation to the expected outcomes and material risks. Report
  the observed results and which success conditions remain unverified.
  Do not present lint, compilation, skipped checks, or planned work as
  proof of behavior they do not verify.
- State the engines, versions, platforms, or component combinations
  actually exercised when they affect the claim. Provide manual steps
  only where they add useful verification.
- Before publishing, inspect the complete diff from the actual base
  branch to the current head.
- After substantive changes, revise the description for the complete
  current PR. Update the goal, outcomes, scope, risks, dependencies, and
  validation claims; replace stale text instead of appending a development
  diary.
- Keep the description proportional to the change. Put essential results,
  material risks, and remaining uncertainty in the main text. Link or
  collapse lengthy supporting evidence.
- Follow all repository-specific testing, documentation, safety, and
  compatibility requirements alongside this description standard.

The shared wording of these sections and the PR template is maintained in
[`stokaro/ptah`](https://github.com/stokaro/ptah). Keep copies aligned across
Ptah repositories; put repository-specific additions in a separate section.

## Console-specific PR details

For UI changes, describe the affected workflow and user roles. Include a
screenshot, recording, or preview when it helps review the visible result.
For authentication, API, or Operator contract changes, explain the affected
identity or permission boundary and any required Operator version or
companion change. Put these details in the applicable template sections.

Distinguish browser checks, server tests, envtest, and an exercised Operator
workflow in the verification evidence. A server test alone does not prove
the browser interaction, and envtest does not run the Operator controller.
The boundary and proof requirements below still apply.

## Boundaries

These hold in every mode and every change. A change that needs to cross one is
a change to #588 first.

- The console is a typed Kubernetes client. It is not a reconciler, a SQL
  executor, a generic Kubernetes proxy or a certificate authority. The
  operator and the API server decide; the console asks and reports.
- Every user request runs through a client bound to that user's identity:
  their kubeconfig in local mode, an impersonated personal identity in hosted
  mode. There is no client without an identity for user operations, and no
  fallback to the console's own ServiceAccount, another context, or another
  user.
- The identity comes only from the verified session and the server's own
  configuration. `Impersonate-*`, `X-Remote-*` and actor fields from a request
  are ignored.
- The console never reads Secrets, `PtahResultRecord` objects or arbitrary
  ConfigMaps, and never writes status, Leases, workloads or RBAC. Plan SQL is
  read only through the operator's `pkg/planread`, which applies the store's
  integrity checks. Its display reader can show the known statements with
  unread field paths. Display reads cannot be used for approval.
- An approval names the exact owner and plan UIDs and the fingerprint the
  person reviewed. The console re-reads before sending and never approves
  "whatever is current". The server refuses a plan it could not read and verify
  as that person, whatever the page sends. Admission stamps who approved.
- A capability check (`SelfSubjectAccessReview`) is a hint for the UI. The real
  request decides. Unknown is shown as unavailable.
- Cluster data is untrusted text: SQL, annotations, Events and logs render as
  text, never as HTML or terminal control sequences.
- No retry, rollback, force or cancel action exists unless the operator has a
  supported semantic for it.

## Building and testing

```bash
make web-install    # npm ci in web/
make build          # the web app, then the binary that embeds it, into bin/
make build-go       # the binary without the web app; no Node needed
make test           # Go unit tests, with the race detector
make check          # gofmt, go mod tidy, vet, build-go, test: the Verify job
make lint           # golangci-lint, qtlint, nolintguard, teststyle
make vulncheck      # govulncheck
make web-check      # ESLint, Prettier, tsc, Vitest, size budgets
make embed-smoke    # the binary carries the app and every file index.html loads
make generate       # Go and TypeScript from proto/; needs make web-install
make contract       # buf lint, buf breaking against origin/main, stale generated code
make test-envtest   # test/envtest against a real kube-apiserver and etcd
make verify         # everything CI runs, apart from Lighthouse
make e2e-up         # the acceptance environment on kind, through the operator's lab
make e2e            # the acceptance rows against it, recorded, then hack/e2e/verify.sh
make e2e-film       # the rows' recordings joined into one film, waits cut out
make e2e-down       # remove the lab and every container it created
```

`make test-envtest` runs the packages under `test/envtest`, one control plane
per package, at the Kubernetes release the operator pins. No controller runs
there, the operator's included: what those suites prove is the API server's
verdict (authentication, RBAC, the operator's CRD schemas), not what the
operator does with an object. Without `KUBEBUILDER_ASSETS` a plain `go test`
skips them and says so; the target sets `PTAH_CONSOLE_REQUIRE_ENVTEST=1`, so a
missing control plane fails there.

The acceptance environment is the operator's own demonstration lab, at the
operator commit `go.mod` requires, with the personas and fixtures in
`hack/e2e`. Each person has a client certificate the cluster issued through
the CSR API, bound to the operator's example roles; `hack/e2e/personas.sh`
refuses to continue when an identity has a grant its rows assume it lacks, or
lacks one they assume it has. The rows in `web/e2e/acceptance.spec.ts` run in
order, one `ptah-console local` per person, and `web/e2e/console.spec.ts`
continues from the state they leave with the full console's later pages and
actions: creating a resource, reading on request, suspend and resume, the
plan review, a change of source, Execution & diagnosis, Activity. The rows in
`web/e2e/hosted.spec.ts` follow them: `hack/e2e/hosted.sh` builds the
console's image on the lab's Docker context, loads it into kind, installs
`charts/ptah-console` with an author and an approver account, and serves it
on this machine through a port-forward. `web/e2e/oidc.spec.ts` comes next:
`hack/e2e/oidc.sh` starts a Dex in the lab, makes each API server trust it
through an AuthenticationConfiguration, installs the chart again with
`oidc` on, and a person signs in at Dex and approves with their own ID token.
The row restarts the lab's API servers one at a time; they go on accepting
every other identity as before, so no other row depends on where it runs. `hack/e2e/verify.sh` checks what the rows decided against the
cluster rather than the page, one part per row file, for the files
`E2E_ROWS` names or all of them. The lab runs kind
on a Docker context (`remote-dev-container` unless `DOCKER_CONTEXT` names
another) and never on a local daemon; the Acceptance workflow runs it on a
GitHub runner, which is where cluster work belongs.

A row never types a password into the page. A Playwright trace keeps every
call's arguments, every input's value in its DOM snapshots and every request
body, and the HTML report keeps each step's arguments. `sendPassword` in
`web/e2e/lab.ts` fills the field with a placeholder and sends the form's
request again from the test runner with the password in it. Before the
Acceptance workflow uploads the recordings, `hack/e2e/secretscan` looks in
them for every fact named `*_PASSWORD`. The runner also records the lab's
launch tokens, session cookies and rotated agent credentials outside the
artifact paths. `secretscan` redacts these inside the traces and HTML report,
then scans the upload paths for every recorded credential and refuses the
upload if any remain. The agent command is masked in the acceptance video.

The browser and the server speak Connect. `proto/ptah/console/v1` is the
contract; `internal/gen` and `web/app/src/gen` are generated from it and
committed, and `make contract` refuses generated code that differs from what
the generators write and a change `buf breaking` calls incompatible. The
server uses connect-go v2: a handler returns a `*connect.Error` for anything
the browser should read, because any other error reaches it as a bare code.

The web app lives in `web/`: an npm workspace with the app in `web/app` and
the shared components in `web/packages/ui` (`@ptah/console-ui`), which imports
nothing proprietary so the Platform can reuse it. `web/` is also a Go module of
its own, so Go tools run from the root never walk `node_modules`; name its
package explicitly (`cd web && go test .`). The frontend lint setup is
denisvmedia/inventario's. Node is pinned in `web/package.json` (`volta` and
`engines`).

The Go lint setup is stokaro/ptah's: change `.golangci.yml` the way you would
there, and give every `//nolint` and `#nosec` a reason. Each later step adds
its targets here as it lands.

## What a proof owes

- **Assert the condition, never the phase it passes through.** A resource that
  waits still resolves and re-reads, so it leaves a phase for part of every
  cycle while the condition stays true.
- **A filter has to be shown to refuse something.** Every classifier, matcher
  and allowlist has a test with input it accepts and close input it must
  refuse. A test that passed over an empty collection proved nothing; count
  what was examined and fail on zero.
- **A fixed clock makes a comparison between two instants vacuous.** Under a
  fake clock, date the fixture's side distinctly before asserting one instant
  follows another.
- **A row that skips is not a row that passes.** Read what the suite actually
  skips with `go test -v`.
- **Show a new check failing once.** Break the code it guards and see it fail
  before the change is called done.

Tests use the standard `testing` package with quicktest imported as `qt`. Test
packages are black-box (`package x_test`) unless a test needs an unexported
detail.

## Language

American English in code, comments, documentation, issues, pull requests and
program output. Plain international English: short sentences, concrete nouns,
active voice. Say what changed and why, once.

Cut the preamble: a clause that labels a statement instead of making one gives
the reader nothing. Do not open a passage by counting what follows.

No AI attribution anywhere in git or on the forge: no co-author trailer, no
generated-with footer, no session or transcript reference.
