import { create } from "@bufbuild/protobuf"
import { screen, within } from "@testing-library/react"
import { axe } from "jest-axe"
import { describe, expect, it } from "vitest"

import {
  PlanSourceSchema,
  SchemaAppliedSchema,
  SourceKind,
  SourceSchema,
} from "../../gen/ptah/console/v1/resources_pb"
import { sourceComparison } from "../../model/source"
import { minutesAgo, renderConsole, storedPlan, waitingSchema } from "../../test/console"

const commit = "3f1c2b0a9d8e7f6a5b4c3d2e1f0a9b8c7d6e5f4a"
const content = "sha256:1111aaaa00000000000000000000000000000000000000000000000022220000"
const policyDigest = "sha256:5050bbbb00000000000000000000000000000000000000000000000033330000"

const gitSchema = waitingSchema((s) => {
  s.source = create(SourceSchema, {
    kind: SourceKind.GIT,
    requested: "https://git.example.com/acme/app.git",
    ref: "branch main",
    path: "db/schema.hcl",
    resolved: commit,
    contentDigest: content,
    policy: { name: "team-sources", uid: "uid-policy", digest: policyDigest },
    resolvedAt: minutesAgo(4),
  })
})

const configMapSchema = waitingSchema((s) => {
  s.source = create(SourceSchema, {
    kind: SourceKind.CONFIG_MAP,
    requested: "app-schema",
    resolved: "ptah-source-0a1b2c3d4e5f6a7b8c9d0e1f",
    configMapUid: "current-configmap-uid",
    configMapResourceVersion: "31",
    schemaFile: "schema.hcl",
    resolvedBinding: {
      kind: SourceKind.CONFIG_MAP,
      revision: "current-configmap-uid",
      contentDigest: content,
    },
    failure: {
      type: "ReconciliationFailed",
      message: "The ConfigMap cannot be read with this source policy.",
    },
    contentDigest: content,
  })
  s.applied = create(SchemaAppliedSchema, {
    planName: "applied-plan",
    source: {
      kind: SourceKind.CONFIG_MAP,
      revision: "previous-configmap-uid",
      contentDigest: content,
    },
  })
})

const pinned = "sha256:74c65b2a7497ceacb00e7fb087c38062e92c3f6399ce980247de0a826f7efad4"
const download = "sha256:9a9a9a9a00000000000000000000000000000000000000000000000044440000"

const httpsSchema = waitingSchema((s) => {
  s.source = create(SourceSchema, {
    kind: SourceKind.HTTPS,
    requested: "https://downloads.example/acme/schema.tar.gz",
    format: "TarGzip",
    path: "db/schema.sql",
    digest: pinned,
    resolved: download,
    contentDigest: content,
    resolvedAt: minutesAgo(4),
  })
})

const objectDigest = "sha256:7b7b7b7b00000000000000000000000000000000000000000000000055550000"
const servedVersion = "2fc0e2a7-2c55-42f2-91e4-c557404c3f41"

const s3Schema = (version = "") =>
  waitingSchema((s) => {
    s.source = create(SourceSchema, {
      kind: SourceKind.S3,
      requested: "s3://acme-releases/app/schema.sql",
      endpoint: "https://s3.example:9000",
      region: "eu-central-1",
      ref: version,
      format: "File",
      path: "schema.sql",
      digest: objectDigest,
      resolved: objectDigest,
      resolvedVersion: version || servedVersion,
      contentDigest: content,
      resolvedAt: minutesAgo(4),
    })
  })

describe("A source with no verification policy", () => {
  it("shows the repository, ref, path and commit of a Git source and the policy it was read under", async () => {
    const { container } = renderConsole("/console/schemas/application/storefront", {
      schemas: [gitSchema],
    })

    const source = await screen.findByRole("region", { name: "Source" })
    expect(source).toHaveTextContent("https://git.example.com/acme/app.git")
    expect(source).toHaveTextContent("branch main")
    expect(source).toHaveTextContent("db/schema.hcl")
    expect(source).toHaveTextContent(commit)
    expect(source).toHaveTextContent(content)
    expect(source).toHaveTextContent("team-sources")
    expect(within(source).getByTitle(policyDigest)).toBeInTheDocument()
    // A Git source has no signature to verify, and saying it was not
    // verified would read as a gate it failed.
    expect(source).not.toHaveTextContent("Not verified")
    expect(screen.queryByRole("region", { name: "Artifact" })).toBeNull()
    expect(await axe(container)).toHaveNoViolations()
  })

  it("shows the ConfigMap and the snapshot it was copied into, and no policy", async () => {
    renderConsole("/console/schemas/application/storefront", { schemas: [configMapSchema] })

    const source = await screen.findByRole("region", { name: "Source" })
    expect(source).toHaveTextContent("app-schema")
    expect(source).toHaveTextContent("ptah-source-0a1b2c3d4e5f6a7b8c9d0e1f")
    expect(source).toHaveTextContent("Source policyNone")
    expect(source).toHaveTextContent("ConfigMap UIDcurrent-configmap-uid")
    expect(source).toHaveTextContent("Resource version31")
    expect(source).toHaveTextContent("Schema fileschema.hcl")
    expect(source).toHaveTextContent("Last applied planapplied-plan")
    expect(source).toHaveTextContent("The same content was read from a different source.")
    expect(source).toHaveTextContent(
      "Source failureThe ConfigMap cannot be read with this source policy."
    )
    expect(source).not.toHaveTextContent("Repository")
  })

  it("shows the URL, format and path of an HTTPS source, the digest it is pinned to and the one read", async () => {
    const { container } = renderConsole("/console/schemas/application/storefront", {
      schemas: [httpsSchema],
    })

    const source = await screen.findByRole("region", { name: "Source" })
    expect(source).toHaveTextContent("URLhttps://downloads.example/acme/schema.tar.gz")
    expect(source).toHaveTextContent("FormatTarGzip")
    expect(source).toHaveTextContent("Pathdb/schema.sql")
    expect(source).toHaveTextContent(`Pinned to${pinned}`)
    expect(source).toHaveTextContent(`Download${download}`)
    expect(source).toHaveTextContent(`Content${content}`)
    expect(source).toHaveTextContent("Source policyNone")
    // The operator verifies a download against its digest, not a
    // signature, so the card names no verification it never makes.
    expect(source).not.toHaveTextContent("Not verified")
    expect(source).not.toHaveTextContent("Snapshot")
    expect(screen.queryByRole("region", { name: "Artifact" })).toBeNull()
    expect(await axe(container)).toHaveNoViolations()
  })

  it("shows the object, endpoint and region of an S3 source, the digest it is pinned to and the version read", async () => {
    const { container } = renderConsole("/console/schemas/application/storefront", {
      schemas: [s3Schema()],
    })

    const source = await screen.findByRole("region", { name: "Source" })
    expect(source).toHaveTextContent("Objects3://acme-releases/app/schema.sql")
    expect(source).toHaveTextContent("Endpointhttps://s3.example:9000")
    expect(source).toHaveTextContent("Regioneu-central-1")
    // The spec names no version: the resolution read the current one, and
    // the version the server served is the one every operation reads.
    expect(source).toHaveTextContent("Versioncurrent")
    expect(source).toHaveTextContent(`Version read${servedVersion}`)
    expect(source).toHaveTextContent("FormatFile")
    expect(source).toHaveTextContent("Pathschema.sql")
    expect(source).toHaveTextContent(`Pinned to${objectDigest}`)
    expect(source).toHaveTextContent(`Download${objectDigest}`)
    expect(source).toHaveTextContent(`Content${content}`)
    expect(source).toHaveTextContent("Source policyNone")
    expect(source).not.toHaveTextContent("Not verified")
    expect(source).not.toHaveTextContent("URL")
    expect(source).not.toHaveTextContent("Snapshot")
    expect(screen.queryByRole("region", { name: "Artifact" })).toBeNull()
    expect(await axe(container)).toHaveNoViolations()
  })

  it("shows the version an S3 source names", async () => {
    renderConsole("/console/schemas/application/storefront", {
      schemas: [s3Schema("3HL4kqtJlcpXroDTDmJ.rmSpXd3dIbrHY")],
    })

    const source = await screen.findByRole("region", { name: "Source" })
    expect(source).toHaveTextContent("Version3HL4kqtJlcpXroDTDmJ.rmSpXd3dIbrHY")
    expect(source).not.toHaveTextContent("Versioncurrent")
  })

  it("names an S3 plan's source as S3", async () => {
    renderConsole("/approve/application/schema/storefront", {
      schemas: [s3Schema()],
      plan: storedPlan((plan) => {
        plan.contractVersion = 2
        plan.artifactDigest = ""
        plan.source = create(PlanSourceSchema, {
          kind: SourceKind.S3,
          revision: "sha256:2b82",
          contentDigest: content,
        })
      }),
    })

    const bound = await screen.findByRole("region", { name: "Bound to" })
    expect(bound).toHaveTextContent("SourceS3, content")
    expect(bound).not.toHaveTextContent("An unknown source")
    expect(bound).not.toHaveTextContent("Artifact")
  })

  it("names an HTTPS plan's source as HTTPS", async () => {
    renderConsole("/approve/application/schema/storefront", {
      schemas: [httpsSchema],
      plan: storedPlan((plan) => {
        plan.contractVersion = 2
        plan.artifactDigest = ""
        plan.source = create(PlanSourceSchema, {
          kind: SourceKind.HTTPS,
          revision: "sha256:42b3",
          contentDigest: content,
        })
      }),
    })

    const bound = await screen.findByRole("region", { name: "Bound to" })
    expect(bound).toHaveTextContent("SourceHTTPS, content")
    expect(bound).not.toHaveTextContent("ConfigMap")
    expect(bound).not.toHaveTextContent("Source policy")
  })

  it("binds a plan to the source's content and policy in place of an artifact", async () => {
    renderConsole("/approve/application/schema/storefront", {
      schemas: [gitSchema],
      plan: storedPlan((plan) => {
        plan.contractVersion = 2
        plan.artifactDigest = ""
        plan.source = create(PlanSourceSchema, {
          kind: SourceKind.GIT,
          revision: "sha256:7070",
          contentDigest: content,
          policyUid: "uid-policy",
          policyDigest,
        })
      }),
    })

    const bound = await screen.findByRole("region", { name: "Bound to" })
    expect(bound).toHaveTextContent("Git, content")
    expect(bound).toHaveTextContent("Source policy")
    expect(bound).toHaveTextContent("Plan contract2")
    expect(bound).not.toHaveTextContent("Artifact")
  })
})

describe("A plan compared with the last source resolution", () => {
  const binding = create(PlanSourceSchema, {
    kind: SourceKind.CONFIG_MAP,
    revision: "uid-a",
    contentDigest: content,
    policyUid: "policy-uid",
    policyDigest,
  })
  const current = create(SourceSchema, { kind: SourceKind.CONFIG_MAP, resolvedBinding: binding })

  it.each([
    [{}, "Matches the currently resolved source."],
    [{ revision: "uid-b" }, "The same content was read from a different source."],
    [{ contentDigest: "another" }, "The content of the same source differs."],
    [
      { policyUid: "new-policy", policyDigest: "new-digest" },
      "The source policy differs from the one used to resolve the current source.",
    ],
    [
      { revision: "uid-b", contentDigest: "another", policyDigest: "new-digest" },
      "The source revision and content differ.",
    ],
  ])("describes a plan with binding changes %o", (change, message) => {
    expect(
      sourceComparison(current, { artifactDigest: "", source: { ...binding, ...change } })
    ).toBe(message)
  })

  it("compares OCI artifacts by digest and reports missing bindings", () => {
    const oci = create(SourceSchema, { kind: SourceKind.OCI, digest: pinned })
    expect(sourceComparison(oci, { artifactDigest: pinned })).toBe(
      "Matches the currently resolved source."
    )
    expect(sourceComparison(oci, { artifactDigest: download })).toBe(
      "The artifact digest differs from the current source."
    )
    expect(sourceComparison(undefined, { artifactDigest: pinned })).toBe(
      "The source binding is incomplete."
    )
  })
})
