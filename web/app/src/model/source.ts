import { SourceKind, type PlanSource, type Source } from "../gen/ptah/console/v1/resources_pb"

export interface SourceBinding {
  artifactDigest: string
  source?: PlanSource
}

/** Compare the same fields, in the same order, as the operator's plan source check. */
export function sourceComparison(current: Source | undefined, recorded: SourceBinding) {
  const artifact = current?.kind === SourceKind.OCI ? current.digest : ""
  const resolved = current?.resolvedBinding
  const bound = recorded.source
  if ((!artifact && !resolved) || (!recorded.artifactDigest && !bound)) {
    return "The source binding is incomplete."
  }
  if (artifact !== recorded.artifactDigest) {
    return "The artifact digest differs from the current source."
  }
  if (resolved?.kind !== bound?.kind) {
    return "The source kind differs from the current source."
  }
  if (resolved?.revision !== bound?.revision) {
    return resolved?.contentDigest === bound?.contentDigest
      ? "The same content was read from a different source."
      : "The source revision and content differ."
  }
  if (resolved?.contentDigest !== bound?.contentDigest) {
    return "The content of the same source differs."
  }
  if (resolved?.policyUid !== bound?.policyUid || resolved?.policyDigest !== bound?.policyDigest) {
    return "The source policy differs from the one used to resolve the current source."
  }
  return "Matches the currently resolved source."
}
