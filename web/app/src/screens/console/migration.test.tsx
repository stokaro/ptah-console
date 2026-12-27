import { create } from "@bufbuild/protobuf"
import { Code, ConnectError } from "@connectrpc/connect"
import { screen, within } from "@testing-library/react"
import userEvent from "@testing-library/user-event"
import { axe } from "jest-axe"
import { describe, expect, it } from "vitest"

import {
  AttentionKind,
  AttentionSchema,
  JournalSchema,
  MigrationHistorySchema,
  MigrationPlanSchema,
  MigrationRevisionSchema,
  MigrationRunSchema,
  StageState,
} from "../../gen/ptah/console/v1/resources_pb"
import { minutesAgo, renderConsole, syncedMigration } from "../../test/console"

const failed = syncedMigration((m) => {
  m.ref!.name = "journal"
  m.ref!.uid = "uid-journal"
  m.phase = "Failed"
  m.planName = "journal-p-1"
  m.planUid = "uid-journal-plan"
  m.stages[4].state = StageState.FAILED
  m.attention = [
    create(AttentionSchema, {
      kind: AttentionKind.FAILED,
      reason: "Migration 2 (Read Ledger) failed and committed nothing.",
      nextStep: "Fix the migration in the artifact, or the database, and the next read continues.",
      since: minutesAgo(3),
    }),
  ]
  m.history = {
    $typeName: "ptah.console.v1.MigrationHistory",
    observedAt: minutesAgo(2),
    currentVersion: 1n,
    checkpointVersion: 0n,
    appliedCount: 1,
    pendingCount: 2,
    dirty: true,
    modifiedVersions: [],
    outOfOrderVersions: [],
    revisions: [
      create(MigrationRevisionSchema, {
        version: 2n,
        description: "read ledger",
        state: "dirty",
        appliedAt: minutesAgo(3),
      }),
      create(MigrationRevisionSchema, {
        version: 1n,
        description: "create entries",
        checksum: "h1:3e1a9c2b0f4d17aa",
        state: "applied",
        appliedAt: minutesAgo(60),
        executionMillis: 12n,
      }),
    ],
  }
  m.lastRun = create(MigrationRunSchema, {
    outcome: "Failed",
    jobName: "journal-apply-1",
    jobUid: "uid-job",
    startedAt: minutesAgo(4),
    finishedAt: minutesAgo(3),
    appliedVersions: [1n],
    message:
      "Migration 2 (Read Ledger) failed and committed nothing; 1 migration before it is recorded applied",
  })
})

const journalPlan = create(MigrationPlanSchema, {
  namespace: "application",
  migration: "journal",
  name: "journal-p-1",
  uid: "uid-journal-plan",
  migrations: [
    { version: 2n, versionKey: "2", description: "read ledger", checksum: "h1:aa" },
    { version: 3n, versionKey: "3", description: "add totals", checksum: "h1:bb" },
  ],
})

describe("Migration detail", () => {
  it("shows how far the history is, how the last run ended, and what would run next", async () => {
    const { container } = renderConsole("/console/migrations/application/journal", {
      migrations: [failed],
      migrationPlan: journalPlan,
    })

    expect(
      await screen.findByRole("heading", { name: /PtahMigration \/ journal/ })
    ).toBeInTheDocument()
    const run = screen.getByRole("region", { name: "Last run" })
    expect(run).toHaveTextContent("Failed")
    expect(run).toHaveTextContent("Migration 2 (Read Ledger) failed and committed nothing")
    expect(screen.getByRole("region", { name: "History" })).toHaveTextContent(
      "A failed or interrupted run left a row"
    )
    const timeline = await screen.findByRole("list", {
      name: "Migrations of journal, newest first",
    })
    expect(
      within(timeline)
        .getAllByRole("listitem")
        .map((row) => row.textContent)
    ).toEqual([
      "–3add totalsIn the plan, held: nothing applies while the history is dirtyheld",
      "×2read ledgerA failed or interrupted run left this row, 3 min agodirty",
      "✓1create entriesApplied, 1 h ago, ran 12 msapplied",
    ])
    expect(screen.getByRole("region", { name: "Supported actions" })).toHaveTextContent(
      "Retry, rollback and force are not offered"
    )
    expect(await axe(container)).toHaveNoViolations()
  })

  it("says where a failed run stopped, by migration, statement and SQLSTATE", async () => {
    const stopped = syncedMigration((m) => {
      m.ref!.name = "journal"
      m.lastRun = create(MigrationRunSchema, {
        outcome: "Failed",
        jobName: "ptah-m-apply-journal-1",
        startedAt: minutesAgo(5),
        finishedAt: minutesAgo(4),
        appliedVersions: [1n],
        message: "Migration 2 failed and committed nothing",
        failure: { version: 2n, statement: 1, statements: 3, sqlState: "23505" },
      })
    })
    renderConsole("/console/migrations/application/journal", { migrations: [stopped] })

    const run = await screen.findByRole("region", { name: "Last run" })
    expect(run).toHaveTextContent("Stopped atmigration 2, statement 1 of 3, SQLSTATE 23505")
  })

  it("names no place to stop for a run that recorded none", async () => {
    renderConsole("/console/migrations/application/journal", { migrations: [failed] })

    const run = await screen.findByRole("region", { name: "Last run" })
    expect(run).not.toHaveTextContent("Stopped at")
  })

  it("shows the run's identity and points an unknown outcome to acknowledgment", async () => {
    const migration = syncedMigration((m) => {
      m.lastRun = create(MigrationRunSchema, {
        outcome: "Unknown",
        operationId: "run-a",
        planName: "billing-plan",
        planUid: "plan-a",
        jobUid: "job-a",
        authorization: {
          kind: "Approval",
          approvalName: "approval-a",
          approvalUid: "uid-a",
          approver: "alice",
        },
      })
      m.unresolvedRun = {
        $typeName: "ptah.console.v1.UnresolvedRun",
        outcome: "Unknown",
        operationId: "run-a",
        jobName: "billing-run",
        jobUid: "job-a",
        planName: "billing-plan",
        planUid: "plan-a",
      }
    })
    renderConsole("/console/migrations/application/billing", { migrations: [migration] })

    const run = await screen.findByRole("region", { name: "Last run" })
    expect(run).toHaveTextContent("Outcome unknown")
    expect(run).toHaveTextContent("then acknowledge this run")
    expect(run).toHaveTextContent("The run did not report a database identity.")
    expect(run).toHaveTextContent("Plan UIDplan-a")
    expect(run).toHaveTextContent("Approval UIDuid-a")
  })

  it("offers to acknowledge an unresolved run, and only where it may", async () => {
    const user = userEvent.setup()
    const unresolved = syncedMigration((m) => {
      m.unresolvedRun = {
        $typeName: "ptah.console.v1.UnresolvedRun",
        outcome: "Unknown",
        operationId: "op-2",
        jobName: "billing-run-2",
        jobUid: "uid-job",
        planName: "",
        planUid: "",
        recordedAt: minutesAgo(5),
      }
    })
    renderConsole("/console/migrations/application/billing", { migrations: [unresolved] })

    await user.click(await screen.findByRole("button", { name: "Acknowledge this run…" }))

    expect(await screen.findByRole("alertdialog")).toHaveTextContent("Acknowledge run op-2?")
  })

  it("offers no acknowledgment in a read-only console, and says why", async () => {
    const unresolved = syncedMigration((m) => {
      m.unresolvedRun = {
        $typeName: "ptah.console.v1.UnresolvedRun",
        outcome: "Unknown",
        operationId: "op-2",
        jobName: "billing-run-2",
        jobUid: "uid-job",
        planName: "",
        planUid: "",
        recordedAt: minutesAgo(5),
      }
    })
    renderConsole("/console/migrations/application/billing", {
      migrations: [unresolved],
      readOnly: true,
    })

    expect(
      await screen.findByText("This console runs read-only: it sends no decision.")
    ).toBeInTheDocument()
    expect(screen.queryByRole("button", { name: "Acknowledge this run…" })).toBeNull()
  })

  it("says why the plan is not shown", async () => {
    renderConsole("/console/migrations/application/journal", {
      migrations: [failed],
      migrationPlan: new ConnectError(
        'cannot get resource "ptahmigrationplans"',
        Code.PermissionDenied
      ),
    })

    expect(
      await screen.findByText(/The plan is not shown: cannot get resource "ptahmigrationplans"/)
    ).toBeInTheDocument()
  })

  it("says when the operator lists no row of the history yet", async () => {
    renderConsole("/console/migrations/application/billing", {
      migrations: [
        syncedMigration((m) => {
          m.history = create(MigrationHistorySchema, {
            observedAt: minutesAgo(2),
            currentVersion: 4n,
            appliedCount: 4,
          })
        }),
      ],
    })

    expect(
      await screen.findByText(/The operator lists no migration of this history yet/)
    ).toBeInTheDocument()
    expect(screen.getByRole("button", { name: "↓ Jump to failed" })).toBeDisabled()
  })

  it("opens from the resource list", async () => {
    const user = userEvent.setup()
    renderConsole("/console/resources", { migrations: [failed], migrationPlan: journalPlan })

    await user.click(await screen.findByRole("link", { name: /journal/ }))

    expect(
      await screen.findByRole("heading", { name: /PtahMigration \/ journal/ })
    ).toBeInTheDocument()
  })
})

describe("Migration runs", () => {
  const journaled = syncedMigration((m) => {
    m.history = {
      $typeName: "ptah.console.v1.MigrationHistory",
      observedAt: minutesAgo(2),
      currentVersion: 15n,
      checkpointVersion: 10n,
      appliedCount: 15,
      pendingCount: 2,
      dirty: false,
      modifiedVersions: [],
      outOfOrderVersions: [],
      revisions: [],
    }
    m.journal = create(JournalSchema, {
      coveredSince: minutesAgo(600),
      entries: [
        {
          type: "RunFinished",
          startedAt: minutesAgo(300),
          at: minutesAgo(299),
          outcome: "Succeeded",
          appliedVersions: 3,
        },
        {
          type: "RunFinished",
          startedAt: minutesAgo(120),
          at: minutesAgo(117),
          outcome: "Failed",
          failure: { version: 16n, statement: 2, statements: 3, sqlState: "23505" },
        },
      ],
    })
  })

  it("puts the history's numbers first and lists the runs the journal keeps", async () => {
    const { container } = renderConsole("/console/migrations/application/billing", {
      migrations: [journaled],
    })

    const glance = await screen.findByRole("list", { name: "At a glance" })
    expect(glance).toHaveTextContent("Current version15checkpoint 10")
    expect(glance).toHaveTextContent("Pending2waiting in the artifact")
    expect(glance).toHaveTextContent("Runs kept21 failed since")
    const runs = within(screen.getByRole("list", { name: "Runs, newest first" }))
      .getAllByRole("listitem")
      .map((item) => item.textContent)
    expect(runs).toHaveLength(2)
    expect(runs[0]).toContain("Run failed at migration 16, statement 2 of 3, SQLSTATE 23505")
    expect(runs[0]).toContain("took 3 min")
    expect(runs[1]).toContain("Run applied 3 versions")
    expect(screen.getByRole("table", { name: "How long each run took" })).toHaveTextContent(
      "Run applied 3 versions1 min"
    )
    expect(await axe(container)).toHaveNoViolations()
  })

  it("narrows the runs to those that failed", async () => {
    const user = userEvent.setup()
    renderConsole("/console/migrations/application/billing", { migrations: [journaled] })

    await user.click(await screen.findByRole("button", { name: "Failed 1" }))

    expect(
      within(screen.getByRole("list", { name: "Runs, newest first" })).getAllByRole("listitem")
    ).toHaveLength(1)
    await user.click(screen.getByRole("button", { name: "Outcome unknown 0" }))
    expect(screen.getByText("No run matches.")).toBeVisible()
  })

  it("says the earlier runs are not known when the operator keeps no journal", async () => {
    renderConsole("/console/migrations/application/billing", { migrations: [syncedMigration()] })

    expect(await screen.findByText(/The operator keeps no journal of this migration/)).toBeVisible()
    expect(await screen.findByRole("list", { name: "At a glance" })).toHaveTextContent(
      "Runs kept–the operator keeps no journal"
    )
  })
})
