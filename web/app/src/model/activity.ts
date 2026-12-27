import { timestampDate, type Timestamp } from "@bufbuild/protobuf/wkt"
import type { Tone } from "@ptah/console-ui"

import { DecisionKind, type Decision } from "../gen/ptah/console/v1/decisions_pb"
import type { ObjectEvent } from "../gen/ptah/console/v1/diagnostics_pb"
import type { JournalEntry, RunFailure } from "../gen/ptah/console/v1/resources_pb"
import { decisionState } from "./decision"
import type { ResourceKind, ResourceView } from "./resource"

/** What an entry is about, as the type filter groups them. */
export type ActivityType =
  "plan" | "approval" | "apply" | "verification" | "acknowledgment" | "failure" | "event"

export const activityTypes: { value: ActivityType; label: string }[] = [
  { value: "plan", label: "Plans" },
  { value: "approval", label: "Approvals" },
  { value: "apply", label: "Applies and runs" },
  { value: "verification", label: "Verifications" },
  { value: "acknowledgment", label: "Acknowledgments" },
  { value: "failure", label: "Failures" },
  { value: "event", label: "Kubernetes Events" },
]

/** One thing that happened, from a journal entry or a decision. */
export interface ActivityEntry {
  key: string
  type: ActivityType
  at: Date
  kind: ResourceKind
  namespace: string
  name: string
  /**
   * The kind of object an event is about when it is not the schema or the
   * migration itself, such as PtahSchemaApproval; the entry names it and
   * links to no resource.
   */
  object?: string
  tone: Tone
  title: string
  /** The person who decided, as admission recorded it. */
  who?: string
  /** How long an Apply or a run took. */
  durationMs?: number
  /** What a reader opens the entry for, one fact a line. */
  details: string[]
}

function date(timestamp: Timestamp | undefined) {
  return timestamp ? timestampDate(timestamp) : undefined
}

/** How long something took, in the unit a reader takes in at a glance. */
export function duration(ms: number) {
  if (ms < 60_000) {
    return `${Math.max(1, Math.round(ms / 1000))} s`
  }
  const minutes = Math.round(ms / 60_000)
  return minutes < 120 ? `${minutes} min` : `${Math.round(minutes / 60)} h`
}

function plural(count: number, one: string, many = `${one}s`) {
  return `${count} ${count === 1 ? one : many}`
}

/** Where a migration run stopped, without the engine's message. */
function stoppedAt(entry: JournalEntry) {
  return entry.failure ? whereStopped(entry.failure) : undefined
}

/** Where a migration run stopped: the migration, the statement's position, the engine's code. */
export function whereStopped(failure: RunFailure) {
  const parts = [`migration ${failure.version}`]
  if (failure.statements > 0) {
    parts.push(`statement ${failure.statement} of ${failure.statements}`)
  }
  if (failure.sqlState) {
    parts.push(`SQLSTATE ${failure.sqlState}`)
  }
  if (failure.errorNumber) {
    parts.push(`error ${failure.errorNumber}`)
  }
  return parts.join(", ")
}

const runs: Record<string, { tone: Tone; title: (entry: JournalEntry) => string }> = {
  Succeeded: { tone: "ok", title: (e) => `Run applied ${plural(e.appliedVersions, "version")}` },
  UpToDate: { tone: "ok", title: () => "Run found nothing to apply" },
  Failed: { tone: "bad", title: (e) => `Run failed at ${stoppedAt(e) ?? "a migration"}` },
  Partial: {
    tone: "bad",
    title: (e) => `Run stopped part-way, at ${stoppedAt(e) ?? "a migration"}`,
  },
  Unknown: { tone: "unk", title: () => "Run outcome unknown" },
}

const verifications: Record<string, { tone: Tone; title: string }> = {
  InSync: { tone: "ok", title: "Verified in sync" },
  DriftRemains: { tone: "warn", title: "Drift remains after the Apply" },
  Superseded: { tone: "off", title: "Verification superseded by a newer spec or binding" },
  // A migration's first reading after a run: more to apply, or a history
  // nothing may run against. The run before it already counts as the
  // failure, so neither reading is counted again.
  Pending: { tone: "warn", title: "Read after the run: migrations still pending" },
  Blocked: { tone: "warn", title: "Read after the run: the history is blocked" },
  // A schema's proof a person gave up after its target moved.
  Unknown: { tone: "unk", title: "Proof given up: what the Apply did is unknown" },
}

// The operator keeps at most 512 Unicode characters. A name at the limit
// could be a prefix of several people, so it is display text only. A listed
// decision still supplies the full identity for the person filter.
function journalPerson(value: string) {
  const atLimit = Array.from(value).length === 512
  return {
    who: atLimit ? undefined : value || undefined,
    details: atLimit ? ["The journal may have shortened this name."] : [],
  }
}

/**
 * A journal entry as the feed reads it. An acceptance or an acknowledgment a
 * listed decision already stands for returns nothing: the decision says who
 * and when.
 */
function fromJournal(
  resource: ResourceView,
  entry: JournalEntry,
  index: number,
  approvalUids: Set<string>,
  acknowledged: Set<string>
) {
  const at = date(entry.at)
  if (!at) {
    return undefined
  }
  const base = {
    key: `${resource.kind}/${resource.namespace}/${resource.name}/journal/${index}`,
    at,
    kind: resource.kind,
    namespace: resource.namespace,
    name: resource.name,
  }
  const started = date(entry.startedAt)
  const durationMs = started ? at.getTime() - started.getTime() : undefined
  const plan = entry.plan ? [`Plan ${entry.plan}`] : []
  const identity = [
    ...(entry.operationId
      ? [`${resource.kind === "migration" ? "Run" : "Apply"} ${entry.operationId}`]
      : []),
    ...(entry.planUid ? [`Plan UID ${entry.planUid}`] : []),
    ...(entry.approvalUid ? [`Approval UID ${entry.approvalUid}`] : []),
    ...(entry.jobName ? [`Job ${entry.jobName}`] : []),
    ...(entry.jobUid ? [`Job UID ${entry.jobUid}`] : []),
  ]
  switch (entry.type) {
    case "PlanPublished":
      return {
        ...base,
        type: "plan" as const,
        tone: (entry.destructive ? "warn" : "off") as Tone,
        title: entry.destructive ? "Destructive plan published" : "Plan published",
        details: [
          ...plan,
          plural(entry.statements, "statement"),
          ...(entry.replaced ? [`Replaced plan ${entry.replaced}`] : []),
        ],
      }
    case "ApprovalAccepted": {
      if (entry.approvalUid && approvalUids.has(entry.approvalUid)) {
        return undefined
      }
      const person = journalPerson(entry.approver)
      return {
        ...base,
        type: "approval" as const,
        tone: "ok" as Tone,
        title: entry.approver ? `Approval by ${entry.approver} accepted` : "Approval accepted",
        who: person.who,
        details: [
          ...plan,
          ...(entry.approval ? [`Approval ${entry.approval}`] : []),
          ...(entry.approvalUid
            ? [`Approval UID ${entry.approvalUid}`]
            : ["Approval identity was not recorded."]),
          ...person.details,
        ],
      }
    }
    case "ApplyFinished":
      return {
        ...base,
        type: "apply" as const,
        tone: (entry.outcome === "Succeeded" ? "ok" : "unk") as Tone,
        title: entry.outcome === "Succeeded" ? "Apply succeeded" : "Apply outcome unknown",
        durationMs,
        details: [
          ...plan,
          ...identity,
          ...(entry.outcome === "Succeeded"
            ? []
            : [
                "A read-only observation establishes what the Apply did; the plan is never run again blindly.",
              ]),
        ],
      }
    case "Verified": {
      const verdict = verifications[entry.outcome] ?? {
        tone: "unk" as Tone,
        title: `Verification outcome ${entry.outcome || "not recorded"}`,
      }
      return {
        ...base,
        type: "verification" as const,
        tone: verdict.tone,
        title: verdict.title,
        details: [...plan, ...identity],
      }
    }
    case "RunFinished": {
      const run = runs[entry.outcome] ?? runs.Unknown
      const unresolved = resource.migration?.unresolvedRun
      const needsAcknowledgment = Boolean(
        entry.operationId && unresolved?.operationId === entry.operationId
      )
      return {
        ...base,
        type: "apply" as const,
        tone: run.tone,
        title:
          needsAcknowledgment && entry.outcome === "Unknown"
            ? "Run outcome unknown · unresolved"
            : run.title(entry),
        durationMs,
        details: [
          plural(entry.appliedVersions, "version") + " applied",
          ...(entry.failure ? [`Stopped at ${stoppedAt(entry)}`] : []),
          ...plan,
          ...identity,
          ...(needsAcknowledgment
            ? [
                "Read the database's migration history, then acknowledge this run on the migration page.",
              ]
            : []),
        ],
      }
    }
    case "RunAcknowledged": {
      if (acknowledged.has(`${resource.namespace}/${entry.acknowledgment}`)) {
        return undefined
      }
      const person = journalPerson(entry.acknowledgedBy)
      return {
        ...base,
        type: "acknowledgment" as const,
        tone: "ok" as Tone,
        title: entry.acknowledgedBy
          ? `Run acknowledged by ${entry.acknowledgedBy}`
          : "Run acknowledged",
        who: person.who,
        details: [`Acknowledgment ${entry.acknowledgment}`, ...identity, ...person.details],
      }
    }
    case "OperationFailed": {
      const last = date(entry.lastAt)
      const times = entry.count > 1 ? `, ${entry.count} times in a row` : ""
      return {
        ...base,
        at: last ?? at,
        type: "failure" as const,
        tone: "bad" as Tone,
        title: `${entry.operation || "An operation"} failed: ${entry.reason}${times}`,
        details:
          entry.count > 1 && last
            ? [`First at ${at.toISOString()}, last at ${last.toISOString()}`]
            : [],
      }
    }
    default:
      return undefined
  }
}

function fromDecision(decision: Decision): ActivityEntry | undefined {
  const at = date(decision.decidedAt)
  if (!at || !decision.ref) {
    return undefined
  }
  const acknowledgment = decision.kind === DecisionKind.RUN_ACKNOWLEDGMENT
  const state = decisionState(decision.state)
  const who = decision.decidedBy || undefined
  return {
    key: `decision/${decision.ref.namespace}/${decision.ref.name}`,
    type: acknowledgment ? "acknowledgment" : "approval",
    at,
    kind: decision.kind === DecisionKind.SCHEMA_APPROVAL ? "schema" : "migration",
    namespace: decision.ref.namespace,
    name: decision.ownerName,
    tone: state.tone,
    title: acknowledgment
      ? `Run acknowledged by ${who ?? "someone"}`
      : `Plan approved by ${who ?? "someone"}`,
    who,
    details: [
      acknowledgment ? `Run ${decision.operationId}` : `Plan ${decision.planName}`,
      `${acknowledgment ? "Acknowledgment" : "Approval"} ${decision.ref.name}, ${state.label}`,
      ...(decision.stateReason ? [decision.stateReason] : []),
    ],
  }
}

/**
 * Everything the readable resources' journals and the listed decisions say
 * happened, newest first. Nothing is made up: an event no journal kept and no
 * decision records is not here.
 */
const resourceKinds: Record<string, ResourceKind> = {
  PtahSchema: "schema",
  PtahMigration: "migration",
}

/**
 * An event Kubernetes keeps about one of the operator's objects. Its time is
 * when it last happened, and one the API server folded counts as many times
 * as it says.
 */
function fromEvent(event: ObjectEvent, index: number): ActivityEntry | undefined {
  const at = date(event.event?.lastSeen ?? event.event?.firstSeen)
  if (!at || !event.event) {
    return undefined
  }
  const own = resourceKinds[event.kind]
  const count = event.event.count
  return {
    key: `event/${event.namespace}/${event.uid}/${index}`,
    type: "event",
    at,
    kind: own ?? (event.kind.startsWith("PtahMigration") ? "migration" : "schema"),
    namespace: event.namespace,
    name: event.name,
    object: own ? undefined : event.kind,
    tone: event.event.type === "Warning" ? "warn" : "off",
    title: count > 1 ? `${event.event.reason} ×${count}` : event.event.reason,
    details: [
      event.event.message,
      ...(event.event.reporter ? [`Reported by ${event.event.reporter}`] : []),
    ].filter(Boolean),
  }
}

export function activity(
  resources: ResourceView[],
  decisions: Decision[],
  events: ObjectEvent[] = []
): ActivityEntry[] {
  const entries: ActivityEntry[] = []
  const approvalUids = new Set<string>()
  const acknowledged = new Set<string>()
  for (const decision of decisions) {
    const read = fromDecision(decision)
    if (read && decision.ref) {
      entries.push(read)
      if (read.type === "acknowledgment") {
        acknowledged.add(`${decision.ref.namespace}/${decision.ref.name}`)
      } else if (decision.ref.uid) {
        approvalUids.add(decision.ref.uid)
      }
    }
  }
  for (const resource of resources) {
    const journal = resource.schema?.journal ?? resource.migration?.journal
    journal?.entries.forEach((entry, index) => {
      const read = fromJournal(resource, entry, index, approvalUids, acknowledged)
      if (read) {
        entries.push(read)
      }
    })
  }
  events.forEach((event, index) => {
    const read = fromEvent(event, index)
    if (read) {
      entries.push(read)
    }
  })
  return entries.sort((a, b) => b.at.getTime() - a.at.getTime() || a.key.localeCompare(b.key))
}

/** The period the journals of the readable resources cover. */
export interface Coverage {
  /** From when every journal read is complete: the latest coveredSince. */
  complete?: Date
  /** The earliest any journal reaches back to. */
  reaches?: Date
  /** Resources whose operator keeps no journal. */
  withoutJournal: number
}

export function coverage(resources: ResourceView[]): Coverage {
  let complete: Date | undefined
  let reaches: Date | undefined
  let withoutJournal = 0
  for (const resource of resources) {
    const journal = resource.schema?.journal ?? resource.migration?.journal
    const since = date(journal?.coveredSince)
    if (!since) {
      withoutJournal++
      continue
    }
    if (!complete || since > complete) {
      complete = since
    }
    if (!reaches || since < reaches) {
      reaches = since
    }
  }
  return { complete, reaches, withoutJournal }
}

export type ActivityPeriod = "hour" | "day" | "week" | "all"

export const activityPeriods: { value: ActivityPeriod; label: string; ms?: number }[] = [
  { value: "hour", label: "Last hour", ms: 3_600_000 },
  { value: "day", label: "Last 24 hours", ms: 86_400_000 },
  { value: "week", label: "Last 7 days", ms: 7 * 86_400_000 },
  { value: "all", label: "Everything kept" },
]

export interface ActivityFilter {
  type?: ActivityType
  period?: ActivityPeriod
  who?: string
}

export function filterActivity(entries: ActivityEntry[], filter: ActivityFilter, now: Date) {
  const span = activityPeriods.find((period) => period.value === filter.period)?.ms
  return entries.filter(
    (entry) =>
      (!filter.type || entry.type === filter.type) &&
      (!span || now.getTime() - entry.at.getTime() <= span) &&
      (!filter.who || entry.who === filter.who)
  )
}

/** The people who decided something in the feed, for the who filter. */
export function deciders(entries: ActivityEntry[]) {
  return [...new Set(entries.flatMap((entry) => (entry.who ? [entry.who] : [])))].sort()
}

/** One day of plans and executions, for the chart. */
export interface DayCount {
  /** Midnight, UTC, that starts the day. */
  day: Date
  plans: number
  succeeded: number
  failed: number
  unknown: number
}

const dayMs = 86_400_000

/**
 * Plans published and Applies and runs that ended, per UTC day, over at most
 * the last days days and never before the journals are complete: a day the
 * journals do not cover in full is left out rather than drawn short.
 */
export function perDay(entries: ActivityEntry[], complete: Date | undefined, now: Date, days = 7) {
  if (!complete) {
    return []
  }
  const today = Math.floor(now.getTime() / dayMs) * dayMs
  const firstCovered = Math.ceil(complete.getTime() / dayMs) * dayMs
  // Today counts from midnight, or from when the journals became complete if
  // that was today; the page says which.
  const first = Math.min(today, Math.max(today - (days - 1) * dayMs, firstCovered))
  const counts: DayCount[] = []
  for (let day = first; day <= today; day += dayMs) {
    counts.push({ day: new Date(day), plans: 0, succeeded: 0, failed: 0, unknown: 0 })
  }
  for (const entry of entries) {
    const index = Math.floor((entry.at.getTime() - first) / dayMs)
    const bucket = counts[index]
    if (!bucket || entry.at.getTime() < first) {
      continue
    }
    if (entry.type === "plan") {
      bucket.plans++
    } else if (entry.type === "apply") {
      if (entry.tone === "ok") {
        bucket.succeeded++
      } else if (entry.tone === "unk") {
        bucket.unknown++
      } else {
        bucket.failed++
      }
    }
  }
  return counts
}

/** What moved in a period, for the overview's tiles. */
export interface Movement {
  /** The start of the period counted: the last 24 hours, or since the journals are complete. */
  since: Date
  failures: number
  executions: number
  verified: number
}

export function movement(entries: ActivityEntry[], complete: Date | undefined, now: Date) {
  if (!complete) {
    return undefined
  }
  const since = new Date(Math.max(now.getTime() - dayMs, complete.getTime()))
  const recent = entries.filter((entry) => entry.at >= since)
  return {
    since,
    failures: recent.filter((entry) => entry.type === "failure" || entry.tone === "bad").length,
    executions: recent.filter((entry) => entry.type === "apply").length,
    verified: recent.filter((entry) => entry.type === "verification" && entry.tone === "ok").length,
  } satisfies Movement
}
