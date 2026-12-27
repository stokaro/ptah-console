import type { Timestamp } from "@bufbuild/protobuf/wkt"
import { timestampDate } from "@bufbuild/protobuf/wkt"
import { Menu } from "@base-ui/react/menu"
import { ConnectError } from "@connectrpc/connect"
import { useMutation } from "@connectrpc/connect-query"
import {
  Button,
  Card,
  copyWords,
  Pill,
  ScrollRegion,
  shortDigest,
  StatusGlyph,
  Terminal,
  useCopy,
} from "@ptah/console-ui"
import { useQueryClient } from "@tanstack/react-query"
import { Link } from "@tanstack/react-router"
import { useState, type ReactNode } from "react"

import { useOffer, useSession } from "../../api/resources"
import {
  DecisionOutcome,
  DecisionService,
  ResourceKind,
} from "../../gen/ptah/console/v1/decisions_pb"
import { ago } from "../../model/connection"
import { sourceComparison, type SourceBinding } from "../../model/source"
import { driftPhrase, driftReading } from "../../model/drift"
import { readState } from "../../model/readrequest"
import { useNow } from "../common"
import {
  SourceKind,
  type Condition,
  type Source,
  type SourcePolicy,
  type Target,
} from "../../gen/ptah/console/v1/resources_pb"
import {
  attentionTitle,
  attentionTone,
  conditionTone,
  type ResourceView,
} from "../../model/resource"
import { sourceChange } from "../../model/sourcechange"
import { SuspendDialog } from "../ReleaseDetail"
import { ChangeSourceDialog } from "./ChangeSourceDialog"

/** Facts about a resource, as a list of names and values. */
export function Facts({ rows }: { rows: [string, ReactNode][] }) {
  return (
    <dl className="m-0 grid grid-cols-[minmax(110px,auto)_minmax(0,1fr)] gap-x-4 gap-y-2 text-[13px]">
      {rows.map(([name, value]) => (
        <div key={name} className="contents">
          <dt className="text-mute">{name}</dt>
          <dd className="m-0 min-w-0 break-words">{value}</dd>
        </div>
      ))}
    </dl>
  )
}

/** An instant as an age, with the exact time on hover; a dash when there is none. */
export function When({ at, now }: { at?: Timestamp; now: Date }) {
  if (!at) {
    return <span className="text-mute">–</span>
  }
  const date = timestampDate(at)
  return (
    <time dateTime={date.toISOString()} title={date.toLocaleString()}>
      {relative(date, now)}
    </time>
  )
}

/** "12 min ago" for the past, "in 3 min" for a time still due. */
export function relative(date: Date, now: Date) {
  const seconds = Math.round((date.getTime() - now.getTime()) / 1000)
  const span = Math.abs(seconds)
  const unit =
    span < 60
      ? `${span} s`
      : span < 3600
        ? `${Math.floor(span / 60)} min`
        : span < 172_800
          ? `${Math.floor(span / 3600)} h`
          : `${Math.floor(span / 86_400)} d`
  return seconds > 0 ? `in ${unit}` : `${unit} ago`
}

/** A digest or other long value, in monospace, shortened, whole on hover. */
export function Mono({ value, short = false }: { value: string; short?: boolean }) {
  if (!value) {
    return <span className="text-mute">–</span>
  }
  return (
    <code className="font-mono text-xs break-all" title={value}>
      {short ? shortDigest(value) : value}
    </code>
  )
}

export interface DetailHeaderProps {
  resource: ResourceView
  kind: "PtahSchema" | "PtahMigration"
  /** Facts shown as chips under the title. */
  chips: string[]
  /** Links and buttons beside the copy actions, such as reviewing the plan. */
  actions?: ReactNode
}

/**
 * The top of a resource's page: where it is, what it is, and the actions the
 * console offers. Suspend, a read on request and a change of source are
 * offered only where RBAC says the request can pass, and a change of source
 * only for an OCI source; the server decides either way.
 */
export function DetailHeader({ resource, kind, chips, actions }: DetailHeaderProps) {
  const session = useSession()
  const offer = useOffer()
  const [suspending, setSuspending] = useState(false)
  const [changingSource, setChangingSource] = useState(false)
  const [state, copy] = useCopy()
  const maySuspend =
    offer(
      resource.namespace,
      resource.kind === "schema" ? "suspendSchemas" : "suspendMigrations"
    ) === "allowed"
  // The same verbs as suspend: get and patch on the resource.
  const mayChangeSource = maySuspend && sourceChange(resource) !== undefined
  const command = `kubectl ptah ${resource.kind} ${resource.name} -n ${resource.namespace}`
  const queryClient = useQueryClient()
  const ask = useMutation(DecisionService.method.requestRead, {
    onSuccess: () => void queryClient.invalidateQueries(),
  })
  const refused =
    ask.data && ask.data.outcome !== DecisionOutcome.ADMITTED
      ? ask.data.message
      : ask.error
        ? ConnectError.from(ask.error).rawMessage
        : ""
  return (
    <section className="flex flex-col gap-3">
      <nav aria-label="Breadcrumb" className="text-xs text-mute">
        <Link to="/console/resources" className="text-mute">
          Resources
        </Link>{" "}
        › {resource.namespace} › {resource.name}
      </nav>
      <h1 className="m-0 flex flex-wrap items-center gap-3 font-display text-[26px] leading-[1.1] font-semibold tracking-[-0.025em]">
        <span>
          <span className="text-mute">{kind} /</span>{" "}
          <span className="font-mono">{resource.name}</span>
        </span>
        {resource.suspended ? <Pill tone="off">Suspended</Pill> : null}
        {!resource.statusCurrent ? <Pill tone="unk">Status is stale</Pill> : null}
      </h1>
      <ul aria-label="About" className="m-0 flex list-none flex-wrap gap-1.5 p-0">
        {chips.map((chip) => (
          <li key={chip}>
            <Pill>{chip}</Pill>
          </li>
        ))}
      </ul>
      <div className="flex flex-wrap items-center gap-2">
        {actions}
        <Link
          to={
            resource.kind === "schema"
              ? "/console/schemas/$namespace/$name/execution"
              : "/console/migrations/$namespace/$name/execution"
          }
          params={{ namespace: resource.namespace, name: resource.name }}
          className="inline-flex min-h-10 items-center rounded-[11px] border border-line bg-card px-3.5 text-[13.5px] font-medium text-fg"
        >
          Execution &amp; diagnosis
        </Link>
        <Link
          to={
            resource.kind === "schema"
              ? "/console/schemas/$namespace/$name/history"
              : "/console/migrations/$namespace/$name/history"
          }
          params={{ namespace: resource.namespace, name: resource.name }}
          className="inline-flex min-h-10 items-center rounded-[11px] border border-line bg-card px-3.5 text-[13.5px] font-medium text-fg"
        >
          Execution and history
        </Link>
        <ActionsMenu
          resource={resource}
          maySuspend={maySuspend}
          mayChangeSource={mayChangeSource}
          reading={ask.isPending}
          command={command}
          onSuspend={() => setSuspending(true)}
          onChangeSource={() => setChangingSource(true)}
          onRead={() =>
            ask.mutate({
              kind: resource.kind === "schema" ? ResourceKind.SCHEMA : ResourceKind.MIGRATION,
              namespace: resource.namespace,
              name: resource.name,
              uid: resource.ref.uid,
            })
          }
          onCopy={(text) => void copy(text)}
        />
        <span role="status" className="text-[12.5px] text-mute">
          {ask.isPending ? "Asking for a read…" : copyWords[state]}
        </span>
      </div>
      {refused ? (
        <span role="alert" className="text-[12.5px] text-red">
          {refused}
        </span>
      ) : null}
      <ReadAgainState resource={resource} />
      {suspending ? (
        <SuspendDialog
          resource={resource}
          context={session.data?.context}
          onClose={() => setSuspending(false)}
        />
      ) : null}
      {changingSource ? (
        <ChangeSourceDialog
          resource={resource}
          context={session.data?.context}
          onClose={() => setChangingSource(false)}
        />
      ) : null}
    </section>
  )
}

/** Why the resource needs a person, each with the step the operator supports next. */
export function AttentionCard({ resource }: { resource: ResourceView }) {
  if (resource.attention.length === 0) {
    return null
  }
  return (
    <Card title="Needs attention">
      <ul className="m-0 flex list-none flex-col gap-3 p-0">
        {resource.attention.map((attention) => (
          <li key={attention.kind} className="grid grid-cols-[24px_minmax(0,1fr)] gap-2.5">
            <StatusGlyph tone={attentionTone(attention.kind)} size={24} />
            <span className="flex flex-col gap-1 text-sm">
              <b className="font-semibold">{attentionTitle(attention.kind)}</b>
              <span>{attention.reason}</span>
              {attention.nextStep ? (
                <span className="text-fg2">Next: {attention.nextStep}</span>
              ) : null}
              {attention.command ? (
                <code className="font-mono text-xs text-fg2">{attention.command}</code>
              ) : null}
            </span>
          </li>
        ))}
      </ul>
    </Card>
  )
}

/** Every condition the operator reports, as it last wrote it. */
export function ConditionsCard({ conditions, now }: { conditions: Condition[]; now: Date }) {
  return (
    <Card title="Conditions">
      {conditions.length === 0 ? (
        <span className="text-sm text-fg2">The operator has reported no condition yet.</span>
      ) : (
        <ScrollRegion label="Conditions">
          <table className="w-full border-collapse text-left text-[13px]">
            <caption className="sr-only">Conditions</caption>
            <thead>
              <tr className="border-b border-line font-mono text-[10.5px] tracking-[0.14em] text-mute uppercase">
                <th scope="col" className="py-2 pr-3 font-medium">
                  Condition
                </th>
                <th scope="col" className="px-3 py-2 font-medium">
                  Status
                </th>
                <th scope="col" className="px-3 py-2 font-medium">
                  Reason
                </th>
                <th scope="col" className="px-3 py-2 font-medium">
                  Message
                </th>
                <th scope="col" className="py-2 pl-3 text-right font-medium">
                  Changed
                </th>
              </tr>
            </thead>
            <tbody>
              {conditions.map((condition) => (
                <tr key={condition.type} className="border-b border-line align-top last:border-b-0">
                  <th scope="row" className="py-2 pr-3 text-left font-mono font-medium">
                    {condition.type}
                  </th>
                  <td className="px-3 py-2">
                    <span className="inline-flex items-center gap-1.5">
                      <StatusGlyph tone={conditionTone(condition)} size={20} />
                      {condition.status}
                    </span>
                  </td>
                  <td className="px-3 py-2 font-mono text-xs">{condition.reason}</td>
                  <td className="max-w-[420px] px-3 py-2 text-fg2">{condition.message}</td>
                  <td className="py-2 pl-3 text-right font-mono text-xs whitespace-nowrap text-mute">
                    <When at={condition.lastTransition} now={now} />
                  </td>
                </tr>
              ))}
            </tbody>
          </table>
        </ScrollRegion>
      )}
    </Card>
  )
}

/**
 * The source as requested and as resolved. An OCI artifact also says whether
 * its signature was verified; a ConfigMap, a Git repository, an HTTPS
 * download or an S3 object has no verification policy, and says which files
 * were read and under which source policy instead. A download or an object
 * also names the digest the spec pins it to beside the digest of the one the
 * last resolution read.
 */
export function ArtifactCard({
  source,
  now,
  prior,
}: {
  source?: Source
  now: Date
  prior?: SourceBinding & { label: string; planName?: string }
}) {
  const provenance: [string, ReactNode][] = []
  if (source?.failure?.message) {
    provenance.push(["Source failure", source.failure.message])
  }
  if (prior) {
    const digest = prior.source?.contentDigest || prior.artifactDigest
    provenance.push([
      prior.label,
      <span key="prior" className="flex flex-col gap-1">
        {prior.planName ? <Mono value={prior.planName} /> : null}
        {digest ? <Mono value={digest} /> : null}
        {sourceComparison(source, prior)}
      </span>,
    ])
  }
  if (
    source?.kind === SourceKind.GIT ||
    source?.kind === SourceKind.CONFIG_MAP ||
    source?.kind === SourceKind.HTTPS ||
    source?.kind === SourceKind.S3
  ) {
    return (
      <Card title="Source">
        <Facts
          rows={[
            ...selectionFacts(source),
            ["Content", <Mono key="d" value={source.contentDigest} />],
            ["Source policy", <SourcePolicyFact key="p" policy={source.policy} />],
            ["Resolved at", <When key="a" at={source.resolvedAt} now={now} />],
            ...provenance,
          ]}
        />
      </Card>
    )
  }
  return (
    <Card title="Artifact">
      <Facts
        rows={[
          ["Requested", <Mono key="r" value={source?.requested ?? ""} />],
          ["Resolved", <Mono key="s" value={source?.resolved ?? ""} />],
          ["Digest", <Mono key="d" value={source?.digest ?? ""} />],
          [
            "Verified",
            source?.verified ? (
              <span key="v" className="inline-flex items-center gap-1.5">
                <StatusGlyph tone="ok" size={20} /> Yes, <When at={source.verifiedAt} now={now} />
              </span>
            ) : (
              <span key="v" className="inline-flex items-center gap-1.5">
                <StatusGlyph tone="off" size={20} /> Not verified
              </span>
            ),
          ],
          ["Resolved at", <When key="a" at={source?.resolvedAt} now={now} />],
          ...provenance,
        ]}
      />
    </Card>
  )
}

/** What a source without verification names, and what it resolved to. */
function selectionFacts(source: Source): [string, ReactNode][] {
  switch (source.kind) {
    case SourceKind.GIT:
      return [
        ["Repository", <Mono key="r" value={source.requested} />],
        ["Ref", <Mono key="f" value={source.ref} />],
        ["Path", <Mono key="p" value={source.path} />],
        ["Commit", <Mono key="c" value={source.resolved} />],
      ]
    case SourceKind.HTTPS:
      return [
        ["URL", <Mono key="r" value={source.requested} />],
        ["Format", <Mono key="f" value={source.format} />],
        ["Path", <Mono key="p" value={source.path} />],
        ["Pinned to", <Mono key="g" value={source.digest} />],
        ["Download", <Mono key="s" value={source.resolved} />],
      ]
    case SourceKind.S3:
      // Without a version in the spec, a resolution reads the current one
      // and every later operation reads the version the server served it.
      return [
        ["Object", <Mono key="r" value={source.requested} />],
        ["Endpoint", <Mono key="e" value={source.endpoint} />],
        ["Region", <Mono key="n" value={source.region} />],
        [
          "Version",
          source.ref ? (
            <Mono key="v" value={source.ref} />
          ) : (
            <span key="v" className="text-mute">
              current
            </span>
          ),
        ],
        ["Format", <Mono key="f" value={source.format} />],
        ["Path", <Mono key="p" value={source.path} />],
        ["Pinned to", <Mono key="g" value={source.digest} />],
        ["Download", <Mono key="s" value={source.resolved} />],
        ["Version read", <Mono key="b" value={source.resolvedVersion} />],
      ]
    default:
      return [
        ["ConfigMap", <Mono key="r" value={source.requested} />],
        ["Snapshot", <Mono key="s" value={source.resolved} />],
        ...(source.configMapUid
          ? ([["ConfigMap UID", <Mono key="u" value={source.configMapUid} />]] as [
              string,
              ReactNode,
            ][])
          : []),
        ...(source.configMapResourceVersion
          ? ([["Resource version", source.configMapResourceVersion]] as [string, ReactNode][])
          : []),
        ...(source.schemaFile
          ? ([["Schema file", <Mono key="f" value={source.schemaFile} />]] as [string, ReactNode][])
          : []),
      ]
  }
}

/** Where a target's connection URL comes from, by name only. */
function AddressFrom({ target }: { target?: Target }) {
  const store = target?.secretProviderClass
  if (store?.name) {
    return (
      <span>
        SecretProviderClass <code className="font-mono text-xs">{store.name}</code>, object{" "}
        <code className="font-mono text-xs">{store.objectName}</code>
      </span>
    )
  }
  if (target?.secretName) {
    return (
      <span>
        Secret <code className="font-mono text-xs">{target.secretName}</code>, key{" "}
        <code className="font-mono text-xs">{target.secretKey}</code>
      </span>
    )
  }
  return <span className="text-mute">–</span>
}

/**
 * The source policy a source names, and the digest of the one its last
 * resolution was checked against. A policy named and not read yet has no
 * digest.
 */
function SourcePolicyFact({ policy }: { policy?: SourcePolicy }) {
  if (!policy) {
    return <span className="text-mute">None</span>
  }
  return (
    <span className="inline-flex flex-wrap items-center gap-1.5">
      {policy.name || <span className="text-mute">no longer named</span>}
      {policy.digest ? (
        <Mono value={policy.digest} short />
      ) : (
        <span className="text-mute">not read yet</span>
      )}
    </span>
  )
}

/**
 * The database by reference: its engine and where its address comes from, the
 * Secret and key or the SecretProviderClass and the object it writes, never
 * the address. Drift is what the last read of it found.
 */
export function TargetCard({ target, now }: { target?: Target; now: Date }) {
  const findings = target?.driftFindings ?? []
  const reading = driftReading(target)
  return (
    <Card title="Target">
      <Facts
        rows={[
          ["Engine", target?.engine || <span className="text-mute">–</span>],
          ["Address from", <AddressFrom key="a" target={target} />],
          ["Realm", target?.realm || <span className="text-mute">none</span>],
          ["Last read", <When key="o" at={target?.lastObservedAt} now={now} />],
        ]}
      />
      {reading.state === "unread" ? null : (
        <div className="flex flex-col gap-2">
          <span className={reading.state === "none" ? "text-sm text-fg2" : "text-sm"}>
            The last read found {driftPhrase(reading)}.
          </span>
          {findings.length > 0 ? (
            <table className="w-full border-collapse text-left text-[13px]">
              <caption className="sr-only">Drift by category</caption>
              <thead>
                <tr className="border-b border-line font-mono text-[10.5px] tracking-[0.14em] text-mute uppercase">
                  <th scope="col" className="py-1.5 pr-3 font-medium">
                    Category
                  </th>
                  <th scope="col" className="px-3 py-1.5 font-medium">
                    Severity
                  </th>
                  <th scope="col" className="py-1.5 pl-3 text-right font-medium">
                    Count
                  </th>
                </tr>
              </thead>
              <tbody>
                {findings.map((finding) => (
                  <tr
                    key={`${finding.category}/${finding.severity}`}
                    className="border-b border-line last:border-b-0"
                  >
                    <th scope="row" className="py-1.5 pr-3 text-left font-mono font-medium">
                      {finding.category}
                    </th>
                    <td className="px-3 py-1.5">{finding.severity}</td>
                    <td className="py-1.5 pl-3 text-right font-mono">{finding.count}</td>
                  </tr>
                ))}
              </tbody>
            </table>
          ) : null}
        </div>
      )}
    </Card>
  )
}

/**
 * The spec as the API server stores it, read-only. "Copy as patch" copies a
 * kubectl command that sets these fields back; the console sends nothing.
 */
export function SpecCard({ resource, spec }: { resource: ResourceView; spec: string }) {
  const [state, copy] = useCopy()
  const resourceType = resource.kind === "schema" ? "ptahschema" : "ptahmigration"
  const patch = `kubectl -n ${resource.namespace} patch ${resourceType} ${resource.name} --type merge --patch-file /dev/stdin <<'YAML'
spec:
${spec
  .trimEnd()
  .split("\n")
  .map((line) => `  ${line}`)
  .join("\n")}
YAML`
  return (
    <Card title="Spec">
      <span className="text-[13px] text-fg2">
        Read-only. The console writes nothing from it: change the spec where it is managed, or run
        the copied command yourself. A merge patch sets the fields shown and leaves a field added
        since in place.
      </span>
      {spec ? (
        <>
          <Terminal label={`Spec of ${resource.name}`} text={spec} />
          <div className="flex flex-wrap items-center gap-2">
            <Button onClick={() => void copy(spec)}>Copy YAML</Button>
            <Button onClick={() => void copy(patch)}>Copy as patch</Button>
            <span role="status" className="text-[12.5px] text-mute">
              {copyWords[state]}
            </span>
          </div>
        </>
      ) : (
        <span className="text-sm text-mute">The spec could not be shown.</span>
      )}
    </Card>
  )
}

/**
 * What a person may do to the resource from its page: suspend or resume it,
 * ask for a read and change an OCI source where RBAC lets this identity patch
 * it, and copy its link or the kubectl command that shows the same state. A
 * read on request sets the operator's read-requested-at annotation and
 * nothing else; the operator answers once no operation is running.
 */
function ActionsMenu({
  resource,
  maySuspend,
  mayChangeSource,
  reading,
  command,
  onSuspend,
  onChangeSource,
  onRead,
  onCopy,
}: {
  resource: ResourceView
  maySuspend: boolean
  mayChangeSource: boolean
  reading: boolean
  command: string
  onSuspend: () => void
  onChangeSource: () => void
  onRead: () => void
  onCopy: (text: string) => void
}) {
  const item =
    "flex cursor-pointer flex-col gap-0.5 rounded-[10px] px-2.5 py-2 text-sm text-fg outline-none data-disabled:cursor-not-allowed data-disabled:opacity-45 data-highlighted:bg-hover"
  return (
    <Menu.Root>
      <Menu.Trigger className="inline-flex min-h-10 cursor-pointer items-center gap-1.5 rounded-[11px] border border-line bg-card px-3.5 text-[13.5px] font-medium text-fg focus-visible:outline-2 focus-visible:outline-pri">
        Actions
        <span aria-hidden="true" className="text-mute">
          ▾
        </span>
      </Menu.Trigger>
      <Menu.Portal>
        <Menu.Positioner sideOffset={6} align="end" className="z-40">
          <Menu.Popup className="flex min-w-[260px] flex-col rounded-[14px] border border-line bg-card p-1 shadow-card">
            {maySuspend ? (
              <Menu.Item onClick={onSuspend} className={item}>
                {resource.suspended ? "Resume…" : "Suspend…"}
              </Menu.Item>
            ) : null}
            {maySuspend ? (
              <Menu.Item onClick={onRead} disabled={reading} className={item}>
                Read again now
              </Menu.Item>
            ) : null}
            {mayChangeSource ? (
              <Menu.Item onClick={onChangeSource} className={item}>
                Change source…
              </Menu.Item>
            ) : null}
            <Menu.Item onClick={() => onCopy(window.location.href)} className={item}>
              Copy link
            </Menu.Item>
            <Menu.Item onClick={() => onCopy(command)} title={command} className={item}>
              Copy kubectl command
            </Menu.Item>
          </Menu.Popup>
        </Menu.Positioner>
      </Menu.Portal>
    </Menu.Root>
  )
}

/** Where the last request to read now stands, as the operator recorded it. */
function ReadAgainState({ resource }: { resource: ResourceView }) {
  const now = useNow(5_000)
  const state = readState(resource)
  if (!state) {
    return null
  }
  const when = state.requested ? ago(state.requested, now) : "earlier"
  return (
    <p className="m-0 flex items-center gap-2 text-[13px] text-fg2">
      <StatusGlyph tone={state.answered ? "ok" : "run"} size={20} />
      {state.answered
        ? `A read was asked ${when}, and the operator started it.`
        : resource.suspended
          ? `A read was asked ${when}. The resource is suspended, so the operator answers once it is resumed.`
          : `A read was asked ${when}. The operator starts it once no operation is running.`}
    </p>
  )
}
