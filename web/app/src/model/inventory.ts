import type { DriftFinding, Target } from "../gen/ptah/console/v1/resources_pb"

import { worseSeverity } from "./drift"

/** One kind of object as the last observation counted it on both sides. */
interface InventoryKind {
  /** The drift category stem or the namespaced feature kind. */
  kind: string
  label: string
  desired: number
  observed: number
  notes: { category: string; count: number; phrase: string }[]
  /** The most severe of all its findings, or empty when the kind has none. */
  severity: string
}

export type KindRow = InventoryKind &
  (
    | { feature: true }
    | {
        feature?: false
        onlyDesired: number
        onlyObserved: number
        modified: number
        /** The objects both sides hold, when the counts agree with the findings. */
        matched?: number
      }
  )

// The findings a kind owns: its stem and one of these.
const ownSuffixes = ["_added", "_removed", "_modified"] as const

// The categories Ptah v0.16.0 counts beside a kind's own, which describe
// objects of that kind without moving its counts (migration/safety's
// objectKinds): a change to a pair both sides hold, or a part of a removal the
// kind counts already. Each phrase follows a count. A category missing here
// is listed on its own, so a new one Ptah adds is shown, not lost.
const describing: Record<string, { kind: string; phrase: string }> = {
  indexes_renamed: { kind: "indexes", phrase: "renamed" },
  index_visibility_changed: { kind: "indexes", phrase: "with visibility changed" },
  unique_protections_removed: { kind: "indexes", phrase: "removed that enforced uniqueness" },
  constraints_validated: { kind: "constraints", phrase: "to validate" },
  grant_options_added: { kind: "grants", phrase: "gaining the grant option" },
  grant_options_removed: { kind: "grants", phrase: "losing the grant option" },
  vector_dimension_changed: { kind: "columns", phrase: "with a changed vector dimension" },
  rls_force_added: { kind: "tables", phrase: "with FORCE row level security turned on" },
  rls_force_removed: { kind: "tables", phrase: "with FORCE row level security turned off" },
}

const labels: Record<string, string> = {
  rls_policies: "RLS policies",
  rls_enabled_tables: "Tables with RLS on",
  enum_values: "Enum values",
  role_memberships: "Role memberships",
  materialized_views: "Materialized views",
  "ptah.run/pgextension/extension-change": "PostgreSQL extensions",
  "ptah.run/pgpolicy/policy-change": "PostgreSQL row security policies",
  "ptah.run/pgpolicy/table-state-change": "PostgreSQL table security settings",
  "ptah.run/pgdefaultprivilege/default-privilege": "PostgreSQL default privileges",
}

const featurePhrases: Record<string, (count: number) => string> = {
  feature_changes: (count) => (count === 1 ? "change" : "changes"),
  feature_access_narrowed: () => "with narrower access",
  feature_access_unchanged: () => "with unchanged access",
  feature_access_unknown: () => "with unknown access impact",
  feature_access_widened: () => "with wider access",
}

function featureFinding(category: string) {
  const delimiter = category.indexOf(":")
  const type = category.slice(0, delimiter)
  const kind = category.slice(delimiter + 1)
  const phrase = Object.hasOwn(featurePhrases, type) ? featurePhrases[type] : undefined
  return delimiter > 0 && kind.includes("/") && phrase ? { kind, phrase } : undefined
}

/** A kind's name in words, such as "RLS policies". */
export function kindLabel(kind: string) {
  const words = labels[kind] ?? kind.slice(kind.lastIndexOf("/") + 1).replace(/[-_]/g, " ")
  return words.charAt(0).toUpperCase() + words.slice(1)
}

/**
 * The kinds the last observation compared, in the order the operator
 * published them, each joined to the drift findings it owns.
 */
export function inventoryRows(target: Target | undefined): KindRow[] {
  const findings = new Map((target?.driftFindings ?? []).map((f) => [f.category, f]))
  return (target?.inventory ?? []).map((entry) => {
    if (entry.kind.includes("/")) {
      const notes = []
      let severity = ""
      for (const finding of target?.driftFindings ?? []) {
        const feature = featureFinding(finding.category)
        if (feature?.kind === entry.kind) {
          notes.push({
            category: finding.category,
            count: finding.count,
            phrase: feature.phrase(finding.count),
          })
          severity = worseSeverity(severity, finding.severity)
        }
      }
      return {
        kind: entry.kind,
        label: kindLabel(entry.kind),
        desired: entry.desired,
        observed: entry.observed,
        feature: true,
        notes,
        severity,
      }
    }
    const [added, removed, changed] = ownSuffixes.map((suffix) =>
      findings.get(`${entry.kind}${suffix}`)
    )
    const described = (target?.driftFindings ?? []).filter(
      (finding) => describing[finding.category]?.kind === entry.kind
    )
    const onlyDesired = added?.count ?? 0
    const onlyObserved = removed?.count ?? 0
    const fromDesired = entry.desired - onlyDesired
    const fromObserved = entry.observed - onlyObserved
    return {
      kind: entry.kind,
      label: kindLabel(entry.kind),
      desired: entry.desired,
      observed: entry.observed,
      onlyDesired,
      onlyObserved,
      modified: changed?.count ?? 0,
      notes: described.map((finding) => ({
        category: finding.category,
        count: finding.count,
        phrase: describing[finding.category].phrase,
      })),
      severity: [added, removed, changed, ...described].reduce(
        (worst, finding) => (finding ? worseSeverity(worst, finding.severity) : worst),
        ""
      ),
      matched: fromDesired === fromObserved && fromDesired >= 0 ? fromDesired : undefined,
    }
  })
}

/**
 * The findings that belong to no kind of the inventory, in the operator's
 * order, including comments, reference data rows and uncounted feature kinds.
 */
export function otherFindings(target: Target | undefined): DriftFinding[] {
  const kinds = new Set((target?.inventory ?? []).map((entry) => entry.kind))
  return (target?.driftFindings ?? []).filter(
    (finding) =>
      !kinds.has(describing[finding.category]?.kind ?? "") &&
      !kinds.has(featureFinding(finding.category)?.kind ?? "") &&
      !ownSuffixes.some(
        (suffix) =>
          finding.category.endsWith(suffix) && kinds.has(finding.category.slice(0, -suffix.length))
      )
  )
}

/** Whether a kind has a finding of its own or one about its objects, or counts that disagree. */
export function differs(row: KindRow): boolean {
  if (row.feature) {
    return row.notes.length > 0
  }
  return (
    row.matched === undefined ||
    row.onlyDesired + row.onlyObserved + row.modified > 0 ||
    row.notes.length > 0
  )
}

/**
 * How many of the objects a kind declares the database holds, changed or
 * not: a share from 0 to 1 to draw, and a whole percentage rounded down, so
 * that 100% means every one.
 */
export function coverage(row: KindRow): { share: number; percent: number } | undefined {
  if (row.feature || row.matched === undefined || row.desired === 0) {
    return undefined
  }
  return {
    share: row.matched / row.desired,
    percent: Math.floor((row.matched * 100) / row.desired),
  }
}

/** Counts for built-in kinds and for kinds counted by feature owners. */
export function inventoryTotals(rows: KindRow[]) {
  const objects = { desired: 0, observed: 0 }
  const features = { desired: 0, observed: 0 }
  for (const row of rows) {
    const total = row.feature ? features : objects
    total.desired += row.desired
    total.observed += row.observed
  }
  return { objects, features }
}

/** The kinds a coverage profile can draw: those that declare something and whose coverage is known. */
export function profileRows(rows: KindRow[]) {
  return rows.flatMap((row) => {
    const covered = coverage(row)
    return row.feature || covered === undefined ? [] : [{ row, ...covered }]
  })
}

/**
 * The corners of a radar polygon: one value from 0 to 1 per axis, the first
 * axis straight up and the rest clockwise, around a center at radius 1.
 * Values outside the range are held to it.
 */
export function radarCorners(values: number[]): { x: number; y: number }[] {
  return values.map((value, index) => {
    const angle = (2 * Math.PI * index) / values.length - Math.PI / 2
    const r = Math.min(1, Math.max(0, value))
    return { x: r * Math.cos(angle), y: r * Math.sin(angle) }
  })
}
