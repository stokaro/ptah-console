package model_test

import (
	"regexp"
	"strings"
	"testing"
	"time"

	qt "github.com/frankban/quicktest"
	operatorv1alpha1 "github.com/stokaro/ptah-operator/api/v1alpha1"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	consolev1 "github.com/stokaro/ptah-console/internal/gen/ptah/console/v1"
	"github.com/stokaro/ptah-console/internal/model"
)

// The rows below are statuses built the way the operator's controllers write
// them at v0.2.9, or at v0.2.14 where a row says so, each named after the
// function that writes it. No reading the operator recorded holds a schema
// that a policy refused or a proof stopped on a moved target.

const (
	blockedKind  = consolev1.AttentionKind_ATTENTION_KIND_BLOCKED
	driftKind    = consolev1.AttentionKind_ATTENTION_KIND_DRIFT
	approvalKind = consolev1.AttentionKind_ATTENTION_KIND_WAITING_FOR_APPROVAL
	runKind      = consolev1.AttentionKind_ATTENTION_KIND_UNRESOLVED_RUN
	staleKind    = consolev1.AttentionKind_ATTENTION_KIND_STALE_STATUS
)

func setConditions(list *[]metav1.Condition, conditions ...metav1.Condition) {
	for _, condition := range conditions {
		apimeta.SetStatusCondition(list, condition)
	}
}

// heldByPolicy is a schema whose plan harvest published a destructive plan
// that spec.policy.allowDestructive refuses (setPlanPolicyStatus).
func heldByPolicy() *operatorv1alpha1.PtahSchema {
	schema := schemaWith(
		condition("ArtifactResolved", metav1.ConditionTrue, "DigestPinned"),
		condition("ArtifactVerified", metav1.ConditionTrue, "PolicySatisfied"),
		condition("DriftDetected", metav1.ConditionTrue, "ScopedChanges"),
		condition("InSync", metav1.ConditionFalse, "ScopedChanges"),
		condition("PlanReady", metav1.ConditionTrue, "Published"),
		condition("ApprovalRequired", metav1.ConditionFalse, "DestructiveChangesDisabled"),
		condition("Ready", metav1.ConditionFalse, "PolicyBlocked"),
	)
	schema.Status.Phase = operatorv1alpha1.PhaseBlocked
	schema.Status.Plan = &operatorv1alpha1.CurrentPlanStatus{
		Name: "storefront-plan", UID: "uid-plan", Fingerprint: "sha256:plan", Destructive: true, StatementCount: 1,
	}
	return schema
}

// readAgain is a schema as a claim of its interval read leaves it: the phase
// the operation runs in, status.observedGeneration made current, Ready
// rewritten, and on Resolve the source, the plan and convergence marked unknown
// until the read ends (claim and markSourceRefreshPending). Each condition it
// writes carries the current generation.
func readAgain(schema *operatorv1alpha1.PtahSchema, operation operatorv1alpha1.OperationType, phase operatorv1alpha1.ReconciliationPhase) *operatorv1alpha1.PtahSchema {
	schema.Status.Phase = phase
	schema.Status.ObservedGeneration = schema.Generation
	schema.Status.ActiveOperation = &operatorv1alpha1.ActiveOperationStatus{Type: operation, ID: "sha256:" + string(operation)}
	written := []metav1.Condition{condition("Ready", metav1.ConditionFalse, "OperationInProgress")}
	if operation == operatorv1alpha1.OperationResolve {
		written = append(written,
			condition("ArtifactResolved", metav1.ConditionUnknown, "Refreshing"),
			condition("PlanReady", metav1.ConditionUnknown, "SourceRefreshPending"),
			condition("InSync", metav1.ConditionUnknown, "SourceRefreshPending"),
		)
	}
	for i := range written {
		written[i].ObservedGeneration = schema.Generation
	}
	setConditions(&schema.Status.Conditions, written...)
	return schema
}

func blockedSchema(conditions ...metav1.Condition) *operatorv1alpha1.PtahSchema {
	schema := schemaWith(conditions...)
	schema.Status.Phase = operatorv1alpha1.PhaseBlocked
	return schema
}

// Every way the operator blocks a schema brings it to a person, with what
// holds it, and keeps it there while the operator reads the schema again.
func TestEachWayTheOperatorBlocksASchemaNeedsAPerson(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name   string
		schema *operatorv1alpha1.PtahSchema
		reason string
	}{
		{
			name:   "a destructive plan the policy refuses",
			schema: heldByPolicy(),
			reason: "The destructive-change policy blocks the plan.",
		},
		{
			name:   "the same schema while its source is resolved again",
			schema: readAgain(heldByPolicy(), operatorv1alpha1.OperationResolve, operatorv1alpha1.PhaseResolving),
			reason: "The destructive-change policy blocks the plan.",
		},
		{
			name:   "the same schema while its artifact is verified again",
			schema: readAgain(heldByPolicy(), operatorv1alpha1.OperationVerify, operatorv1alpha1.PhaseVerifying),
			reason: "The destructive-change policy blocks the plan.",
		},
		{
			name:   "the same schema while its database is observed again",
			schema: readAgain(heldByPolicy(), operatorv1alpha1.OperationObserve, operatorv1alpha1.PhaseObserving),
			reason: "The destructive-change policy blocks the plan.",
		},
		{
			// refuseProtectedTable
			name: "a plan that changes a protected table",
			schema: blockedSchema(
				condition("PlanReady", metav1.ConditionFalse, "ProtectedTable"),
				condition("InSync", metav1.ConditionFalse, "ProtectedTable"),
				condition("Ready", metav1.ConditionFalse, "ProtectedTable"),
			),
			reason: "The artifact changes a table spec.policy.protectedTables fences off.",
		},
		{
			// blockVerification
			name: "an artifact the verification policy refuses",
			schema: blockedSchema(
				condition("ArtifactVerified", metav1.ConditionFalse, "PolicyRefused"),
				condition("PlanReady", metav1.ConditionFalse, "ArtifactUnverified"),
				condition("InSync", metav1.ConditionFalse, "PolicyRefused"),
				condition("Ready", metav1.ConditionFalse, "PolicyRefused"),
			),
			reason: "The artifact did not pass verification.",
		},
		{
			// schemaRealmBlocked
			name: "a database another resource claims",
			schema: blockedSchema(
				condition("Suspended", metav1.ConditionFalse, "Active"),
				condition("ApprovalRequired", metav1.ConditionFalse, "RealmConflict"),
				condition("Applying", metav1.ConditionFalse, "RealmConflict"),
				condition("Ready", metav1.ConditionFalse, "RealmConflict"),
			),
			reason: "Ready RealmConflict",
		},
		{
			// schemaRealmBlocked
			name: "a realm that does not admit the namespace",
			schema: blockedSchema(
				condition("Suspended", metav1.ConditionFalse, "Active"),
				condition("ApprovalRequired", metav1.ConditionFalse, "RealmNotAuthorized"),
				condition("Applying", metav1.ConditionFalse, "RealmNotAuthorized"),
				condition("Ready", metav1.ConditionFalse, "RealmNotAuthorized"),
			),
			reason: "Ready RealmNotAuthorized",
		},
		{
			// reconcileEngineSupport
			name: "an engine the operator does not support",
			schema: blockedSchema(
				condition("EngineSupported", metav1.ConditionFalse, "UnsupportedEngine"),
				condition("PlanReady", metav1.ConditionFalse, "UnsupportedEngine"),
				condition("ApprovalRequired", metav1.ConditionFalse, "UnsupportedEngine"),
				condition("Ready", metav1.ConditionFalse, "UnsupportedEngine"),
			),
			reason: "Ready UnsupportedEngine",
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			c := qt.New(t)

			attention := model.Schema(test.schema).GetAttention()

			c.Assert(kinds(attention), qt.DeepEquals, []consolev1.AttentionKind{blockedKind})
			c.Assert(attention[0].GetReason(), qt.Equals, test.reason)
			c.Assert(attention[0].GetNextStep(), qt.Not(qt.Equals), "")
		})
	}
}

// A schema the policy held once and holds no longer is not blocked, however
// much of the refusal its status still carries.
func TestASchemaThePolicyNoLongerHoldsIsNotBlocked(t *testing.T) {
	t.Parallel()
	// The artifact stopped asking for the destructive change: the plan came
	// back with no changes, which clears the plan and leaves ApprovalRequired
	// as the refusal wrote it.
	converged := func() *operatorv1alpha1.PtahSchema {
		schema := heldByPolicy()
		schema.Status.Phase = operatorv1alpha1.PhaseInSync
		schema.Status.Plan = nil
		setConditions(&schema.Status.Conditions,
			condition("DriftDetected", metav1.ConditionFalse, "ScopedConverged"),
			condition("PlanReady", metav1.ConditionFalse, "NoChanges"),
			condition("InSync", metav1.ConditionTrue, "ScopedConverged"),
			condition("Ready", metav1.ConditionTrue, "InSync"),
		)
		return schema
	}
	// The person set spec.policy.allowDestructive. Until the plan harvest
	// decides again, ApprovalRequired still says what it said for the older
	// spec, and the plan stays while the digest does not move.
	allowing := func() *operatorv1alpha1.PtahSchema {
		schema := heldByPolicy()
		schema.Generation = 2
		schema.Spec.Policy.AllowDestructive = true
		return schema
	}
	// The plan published again under it waits for an approval.
	allowed := func() *operatorv1alpha1.PtahSchema {
		schema := heldByPolicy()
		schema.Spec.Policy.AllowDestructive = true
		schema.Status.Phase = operatorv1alpha1.PhaseAwaitingApproval
		setConditions(&schema.Status.Conditions,
			condition("ApprovalRequired", metav1.ConditionTrue, "PlanReady"),
			condition("Ready", metav1.ConditionFalse, "AwaitingApproval"),
		)
		return schema
	}
	// apply: Never records plans and applies none (setPlanPolicyStatus): the
	// phase is Blocked, and what a person sees is the drift it leaves.
	recordedOnly := func() *operatorv1alpha1.PtahSchema {
		schema := heldByPolicy()
		schema.Spec.Policy.Apply = operatorv1alpha1.ApplyPolicyNever
		schema.Status.Plan.Destructive = false
		setConditions(&schema.Status.Conditions,
			condition("ApprovalRequired", metav1.ConditionFalse, "ApplyDisabled"),
			condition("Ready", metav1.ConditionFalse, "ApplyDisabled"),
		)
		return schema
	}
	tests := []struct {
		name   string
		schema *operatorv1alpha1.PtahSchema
		want   []consolev1.AttentionKind
	}{
		{name: "converged after the refusal", schema: converged(), want: make([]consolev1.AttentionKind, 0)},
		{
			name:   "converged after the refusal, read again at its interval",
			schema: readAgain(converged(), operatorv1alpha1.OperationResolve, operatorv1alpha1.PhaseResolving),
			want:   make([]consolev1.AttentionKind, 0),
		},
		{name: "allowed, before the operator reads the change", schema: allowing(), want: []consolev1.AttentionKind{staleKind}},
		{
			name:   "allowed, while the source is resolved again",
			schema: readAgain(allowing(), operatorv1alpha1.OperationResolve, operatorv1alpha1.PhaseResolving),
			want:   make([]consolev1.AttentionKind, 0),
		},
		{
			name:   "allowed, while the database is observed again",
			schema: readAgain(allowing(), operatorv1alpha1.OperationObserve, operatorv1alpha1.PhaseObserving),
			want:   make([]consolev1.AttentionKind, 0),
		},
		{name: "allowed, waiting for an approval", schema: allowed(), want: []consolev1.AttentionKind{approvalKind}},
		{name: "a plan apply: Never only records", schema: recordedOnly(), want: []consolev1.AttentionKind{driftKind}},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			c := qt.New(t)

			got := kinds(model.Schema(test.schema).GetAttention())

			c.Assert(got, qt.DeepEquals, test.want)
		})
	}
}

// ApprovalRequired keeps the transition time of the False it replaced. On a
// schema whose earlier plan was applied that is the Satisfied the Apply wrote,
// days before the refusal, so the refusal is not dated by it.
func TestAPolicyRefusalIsNotDatedByApprovalRequired(t *testing.T) {
	t.Parallel()
	c := qt.New(t)
	schema := heldByPolicy()
	applied := metav1.NewTime(time.Date(2026, 11, 4, 12, 0, 0, 0, time.UTC))
	apimeta.FindStatusCondition(schema.Status.Conditions, "ApprovalRequired").LastTransitionTime = applied

	attention := model.Schema(schema).GetAttention()

	c.Assert(kinds(attention), qt.DeepEquals, []consolev1.AttentionKind{blockedKind})
	c.Assert(attention[0].GetSince(), qt.IsNil)
}

func TestAPolicyRefusalIsDatedByTheLatestPublicationOfItsPlan(t *testing.T) {
	t.Parallel()
	c := qt.New(t)
	schema := heldByPolicy()
	earlier := metav1.NewTime(time.Date(2026, 11, 4, 12, 0, 0, 0, time.UTC))
	published := metav1.NewTime(earlier.Add(time.Hour))
	later := metav1.NewTime(published.Add(time.Minute))
	schema.Status.Journal = &operatorv1alpha1.LifecycleJournal{Entries: []operatorv1alpha1.JournalEntry{
		{Type: operatorv1alpha1.JournalPlanPublished, At: earlier, Plan: schema.Status.Plan.Name},
		{Type: operatorv1alpha1.JournalPlanPublished, At: published, Plan: schema.Status.Plan.Name},
		{Type: operatorv1alpha1.JournalPlanPublished, At: later, Plan: "another-plan"},
	}}

	attention := model.Schema(schema).GetAttention()

	c.Assert(kinds(attention), qt.DeepEquals, []consolev1.AttentionKind{blockedKind})
	c.Assert(attention[0].GetSince().AsTime(), qt.Equals, published.Time)
}

// blockedMigration is a migration with Blocked true for a reason, as every
// site that blocks one writes it: Ready and Progressing false for the same
// reason (migrationBlocked, migrationRealmBlocked and the history harvest).
func blockedMigration(reason, message string) *operatorv1alpha1.PtahMigration {
	blocked := condition("Blocked", metav1.ConditionTrue, reason)
	blocked.Message = message
	migration := migrationWith(operatorv1alpha1.PtahMigrationStatus{
		Phase: operatorv1alpha1.MigrationPhaseBlocked,
		Conditions: []metav1.Condition{
			blocked,
			condition("Ready", metav1.ConditionFalse, reason),
			condition("Progressing", metav1.ConditionFalse, reason),
		},
	})
	return migration
}

// Every reason the operator blocks a migration for brings it to a person. A
// run nobody accounted for is said once, as the run a person settles.
func TestEachWayTheOperatorBlocksAMigrationNeedsAPerson(t *testing.T) {
	t.Parallel()
	differentDatabase := blockedMigration("ApplyOutcomeUnknown",
		"Nothing is pending here, but this is a different database from the one the Unknown run addressed, so it does not say what that run did")
	differentDatabase.Status.UnresolvedRun = &operatorv1alpha1.UnresolvedMigrationRunStatus{
		OperationID: "op-1", Outcome: operatorv1alpha1.MigrationRunOutcomeUnknown,
	}
	tests := []struct {
		name      string
		migration *operatorv1alpha1.PtahMigration
		kind      consolev1.AttentionKind
		reason    string
	}{
		{
			name:      "a dirty revision row",
			migration: blockedMigration("HistoryDirty", "Revision 3 is recorded dirty"),
			kind:      blockedKind, reason: "A failed or interrupted run left a revision row behind.",
		},
		{
			name:      "an applied migration that no longer matches its file",
			migration: blockedMigration("HistoryModified", "1 applied migration no longer matches its file"),
			kind:      blockedKind, reason: "An applied migration no longer matches the file that recorded it.",
		},
		{
			name:      "a migration below the applied version",
			migration: blockedMigration("HistoryOutOfOrder", "1 migration sorts below applied version 4"),
			kind:      blockedKind, reason: "The artifact carries a migration below a version the database already applied.",
		},
		{
			name:      "a database ahead of the artifact",
			migration: blockedMigration("HistoryAhead", "The database is at version 5 and this artifact ends at version 4"),
			kind:      blockedKind, reason: "The database records a migration the artifact does not carry.",
		},
		{
			// migrationRealmBlocked, taken again at every pass while the
			// refusal holds.
			name:      "a database another resource claims",
			migration: blockedMigration("RealmConflict", "Database is also claimed by PtahSchema application/storefront"),
			kind:      blockedKind, reason: "Database is also claimed by PtahSchema application/storefront",
		},
		{
			name:      "a realm that does not admit the namespace",
			migration: blockedMigration("RealmNotAuthorized", "PtahRealm shop does not admit namespace application"),
			kind:      blockedKind, reason: "PtahRealm shop does not admit namespace application",
		},
		{
			name:      "an engine the operator does not support",
			migration: blockedMigration("UnsupportedEngine", `Database engine "Oracle" is not supported by this operator`),
			kind:      blockedKind, reason: `Database engine "Oracle" is not supported by this operator`,
		},
		{
			// reconcileUnresolvedRunCopy, when the annotation cannot be decoded:
			// there is no run in the status for a person to acknowledge.
			name: "a run recorded where the operator cannot read it",
			migration: blockedMigration("ApplyOutcomeUnknown",
				"The operator.ptah.run/unresolved-run annotation records a run nobody accounted for, and this manager cannot read it"),
			kind: blockedKind,
			reason: "The operator.ptah.run/unresolved-run annotation records a run nobody accounted for, " +
				"and this manager cannot read it",
		},
		{
			name:      "a run nobody accounted for, read against another database",
			migration: differentDatabase,
			kind:      runKind, reason: "Run op-1 ended without proof of what it applied.",
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			c := qt.New(t)

			attention := model.Migration(test.migration).GetAttention()

			c.Assert(kinds(attention), qt.DeepEquals, []consolev1.AttentionKind{test.kind})
			c.Assert(attention[0].GetReason(), qt.Equals, test.reason)
			c.Assert(attention[0].GetNextStep(), qt.Not(qt.Equals), "")
		})
	}
}

// The operator recorded both engines blocked on an Apply whose Job went
// missing: the run is said once, as the run a person settles.
func TestAMigrationBlockedOnAnUnresolvedRunSaysTheRunOnce(t *testing.T) {
	t.Parallel()
	var readings map[string]operatorv1alpha1.PtahMigration
	reading(t, "uncertain-migration-retained-claim.json", &readings)
	qt.New(t).Assert(readings, qt.HasLen, 2)
	for engine, migration := range readings {
		t.Run(engine, func(t *testing.T) {
			t.Parallel()
			c := qt.New(t)
			asWritten(&migration.ObjectMeta, migration.Status.ObservedGeneration)
			c.Assert(apimeta.IsStatusConditionTrue(migration.Status.Conditions, "Blocked"), qt.IsTrue)

			attention := model.Migration(&migration).GetAttention()

			c.Assert(kinds(attention), qt.DeepEquals, []consolev1.AttentionKind{runKind})
		})
	}
}

// realmRefusalLifted is a migration the realm refused, as the claim of the
// pass after the refusal lifted leaves it: Progressing rewritten and Blocked
// as the refusal wrote it (claimMigration).
func realmRefusalLifted() *operatorv1alpha1.PtahMigration {
	migration := blockedMigration("RealmConflict", "Database is also claimed by PtahSchema application/storefront")
	migration.Status.Phase = operatorv1alpha1.MigrationPhaseResolving
	migration.Status.ActiveOperation = &operatorv1alpha1.MigrationOperationStatus{
		Type: operatorv1alpha1.MigrationOperationResolve, ID: "sha256:resolve",
	}
	setConditions(&migration.Status.Conditions, condition("Progressing", metav1.ConditionTrue, "OperationInProgress"))
	return migration
}

// When the claim after a lifted refusal fails, nothing writes Blocked again
// before a history read, and the refusal is not what holds the migration
// (migrationOperationFailure).
func TestARefusalThatLiftedIsNotSaidAfterTheNextClaimFails(t *testing.T) {
	t.Parallel()
	c := qt.New(t)
	migration := realmRefusalLifted()
	migration.Status.Phase = operatorv1alpha1.MigrationPhaseFailed
	migration.Status.ActiveOperation = nil
	setConditions(&migration.Status.Conditions,
		condition("Ready", metav1.ConditionFalse, "OperationFailed"),
		condition("Progressing", metav1.ConditionFalse, "OperationFailed"),
	)
	c.Assert(apimeta.IsStatusConditionTrue(migration.Status.Conditions, "Blocked"), qt.IsTrue)

	got := kinds(model.Migration(migration).GetAttention())

	c.Assert(contains(got, blockedKind), qt.IsFalse, qt.Commentf("attention: %v", got))
}

func TestMigrationClaimFailureNeedsAttention(t *testing.T) {
	t.Parallel()
	const refused = "Git source refused: the repository could not be read"
	failure := consolev1.AttentionKind_ATTENTION_KIND_FAILED
	tests := []struct {
		name       string
		reason     string
		generation int64
		kinds      []consolev1.AttentionKind
		messages   []string
	}{
		{name: "refused Git source", reason: "OperationFailed", generation: 1, kinds: []consolev1.AttentionKind{failure}, messages: []string{refused}},
		{name: "another reason", reason: "NoPendingMigrations", generation: 1},
		{name: "an older spec", reason: "OperationFailed", generation: 0},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			c := qt.New(t)
			migration := realmRefusalLifted()
			migration.Status.Phase = operatorv1alpha1.MigrationPhaseFailed
			migration.Status.ActiveOperation = nil
			progressing := condition("Progressing", metav1.ConditionFalse, test.reason)
			progressing.ObservedGeneration = test.generation
			progressing.Message = refused
			setConditions(&migration.Status.Conditions, condition("Ready", metav1.ConditionFalse, "OperationFailed"), progressing)

			attention := model.Migration(migration).GetAttention()
			var messages []string
			for _, item := range attention {
				messages = append(messages, item.GetReason())
			}
			c.Assert(kinds(attention), qt.DeepEquals, append(make([]consolev1.AttentionKind, 0, len(test.kinds)), test.kinds...))
			c.Assert(messages, qt.DeepEquals, test.messages)
		})
	}
}

// A migration that was blocked and is not any more is not blocked, whatever
// its journal remembers.
func TestAMigrationNoLongerBlockedIsNotBlocked(t *testing.T) {
	t.Parallel()
	ended := metav1.NewTime(time.Date(2026, 10, 20, 9, 0, 0, 0, time.UTC))
	acknowledged := metav1.NewTime(ended.Add(10 * time.Minute))
	read := metav1.NewTime(acknowledged.Add(time.Minute))
	partialRun := &operatorv1alpha1.MigrationRunStatus{
		Outcome: operatorv1alpha1.MigrationRunOutcomePartial, Message: "committed some of its statements",
		StartedAt: metav1.NewTime(ended.Add(-time.Minute)), FinishedAt: &ended,
	}
	journal := &operatorv1alpha1.LifecycleJournal{
		CoveredSince: metav1.NewTime(ended.Add(-time.Hour)),
		Entries: []operatorv1alpha1.JournalEntry{
			{Type: operatorv1alpha1.JournalRunFinished, At: ended, Outcome: operatorv1alpha1.JournalPartial},
			{Type: operatorv1alpha1.JournalRunAcknowledged, At: acknowledged},
		},
	}
	resolved := &operatorv1alpha1.ResolvedMigrationRunStatus{
		OperationID: "op-1", Outcome: operatorv1alpha1.MigrationRunOutcomePartial,
		Resolution: operatorv1alpha1.MigrationRunResolvedByAcknowledgment, ResolvedAt: acknowledged,
	}
	tests := []struct {
		name      string
		migration *operatorv1alpha1.PtahMigration
	}{
		{name: "a realm refusal that lifted, as the next claim leaves it", migration: realmRefusalLifted()},
		{
			// The acknowledgment, and the read of the history it starts.
			name: "a history read again after an acknowledged run",
			migration: migrationWith(operatorv1alpha1.PtahMigrationStatus{
				Phase:           operatorv1alpha1.MigrationPhaseResolving,
				ActiveOperation: &operatorv1alpha1.MigrationOperationStatus{Type: operatorv1alpha1.MigrationOperationResolve, ID: "sha256:resolve"},
				LastRun:         partialRun,
				ResolvedRun:     resolved,
				Journal:         journal,
				Conditions: []metav1.Condition{
					condition("Blocked", metav1.ConditionFalse, "RunAcknowledged"),
					condition("Ready", metav1.ConditionFalse, "ApplyOutcomeUnknown"),
					condition("Progressing", metav1.ConditionTrue, "OperationInProgress"),
				},
			}),
		},
		{
			// The history harvest that found the history matching.
			name: "a history that matches the artifact again",
			migration: migrationWith(operatorv1alpha1.PtahMigrationStatus{
				Phase:       operatorv1alpha1.MigrationPhaseInSync,
				History:     &operatorv1alpha1.MigrationHistoryStatus{ObservedAt: read, CurrentVersion: 3},
				LastRun:     partialRun,
				ResolvedRun: resolved,
				Journal:     journal,
				Conditions: []metav1.Condition{
					condition("Blocked", metav1.ConditionFalse, "HistoryMatched"),
					condition("Ready", metav1.ConditionTrue, "HistoryMatched"),
					condition("Progressing", metav1.ConditionFalse, "HistoryMatched"),
				},
			}),
		},
		{
			name: "a migration with no Blocked condition at all",
			migration: migrationWith(operatorv1alpha1.PtahMigrationStatus{
				Phase:   operatorv1alpha1.MigrationPhaseInSync,
				History: &operatorv1alpha1.MigrationHistoryStatus{ObservedAt: read, CurrentVersion: 3},
				Journal: journal,
				Conditions: []metav1.Condition{
					condition("Ready", metav1.ConditionTrue, "HistoryMatched"),
				},
			}),
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			c := qt.New(t)

			got := kinds(model.Migration(test.migration).GetAttention())

			c.Assert(got, qt.DeepEquals, make([]consolev1.AttentionKind, 0))
		})
	}
}

// stoppedOnAMovedTarget is a schema whose proof read named another target
// than the plan of its last Apply, as the operator's blockProofOnMovedTarget
// leaves it at v0.2.14: the failed read retried with the failure named, phase
// Blocked, Ready pointing at ReconciliationFailed, and the proof still owed.
func stoppedOnAMovedTarget(outcome operatorv1alpha1.PendingObservationOutcome) *operatorv1alpha1.PtahSchema {
	applying := "JobCompleted"
	if outcome == operatorv1alpha1.PendingObservationOutcomeUnknown {
		applying = "OutcomeUnknown"
	}
	failed := condition("ReconciliationFailed", metav1.ConditionTrue, "TargetIdentityChanged")
	failed.Message = "the URL Secret now holds another target than the plan this Apply ran from: another login, host, port, " +
		"database or URL parameter, so no read can say what the Apply did; put the first URL back and the proof finishes, " +
		"or give the proof up, which reads the database under the new URL and, under apply: Always, applies the next plan " +
		"with no approval unless it is destructive or changes privileges: kubectl annotate ptahschema storefront -n application " +
		"operator.ptah.run/settled-apply=apply-1/sha256:" + strings.Repeat("6", 64) + " --overwrite"
	schema := pendingProof(outcome, schemaWith(
		condition("Applying", metav1.ConditionFalse, applying),
		failed,
		condition("Ready", metav1.ConditionFalse, "TargetIdentityChanged"),
	))
	schema.Name, schema.Namespace = "storefront", "application"
	schema.Status.Phase = operatorv1alpha1.PhaseBlocked
	schema.Status.PendingObservation.ApplyOperationID = "apply-1"
	schema.Status.ActiveOperation = &operatorv1alpha1.ActiveOperationStatus{Type: operatorv1alpha1.OperationObserve, ID: "observe-1", Attempt: 2}
	return schema
}

// A proof stopped on a moved target ends only when the first URL is back or a
// person settles it. Its reads go on at the retry interval and are refused
// before they connect, so the console must not say a retry or a read will
// end it, which is what it said for any failure or unknown outcome.
func TestASchemaStoppedOnAMovedTargetWaitsForAPerson(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name    string
		outcome operatorv1alpha1.PendingObservationOutcome
		apply   consolev1.StageState
	}{
		{name: "after an Apply that succeeded", outcome: operatorv1alpha1.PendingObservationApplySucceeded, apply: done},
		{name: "after an Apply whose outcome is unknown", outcome: operatorv1alpha1.PendingObservationOutcomeUnknown, apply: unknown},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			c := qt.New(t)

			out := model.Schema(stoppedOnAMovedTarget(test.outcome))

			c.Assert(kinds(out.GetAttention()), qt.DeepEquals, []consolev1.AttentionKind{blockedKind})
			attention := out.GetAttention()[0]
			c.Assert(attention.GetReason(), qt.Contains, "another database than the one the last Apply was planned for")
			c.Assert(attention.GetNextStep(), qt.Contains, "Put the first URL back in the Secret")
			c.Assert(attention.GetNextStep(), qt.Contains, "kubectl ptah settle schema/storefront -n application")
			c.Assert(attention.GetNextStep(), qt.Not(qt.Contains), "failureRetryInterval")
			c.Assert(states(out.GetStages())[3], qt.Equals, test.apply)
			verify := out.GetStages()[4]
			c.Assert(verify.GetState(), qt.Equals, waiting)
			c.Assert(verify.GetDetail(), qt.Contains, "the URL Secret names another database")
		})
	}
}

// A target whose URL comes from a SecretProviderClass has no Secret to put
// the first URL back in: the store behind the class holds it, and the stop
// says so.
func TestAMovedTargetReadFromASecretProviderClassNamesTheStore(t *testing.T) {
	t.Parallel()
	c := qt.New(t)
	schema := stoppedOnAMovedTarget(operatorv1alpha1.PendingObservationApplySucceeded)
	schema.Spec.Target.URLFromSecretProviderClass = &operatorv1alpha1.SecretProviderClassObjectSelector{
		Name: "storefront-vault", ObjectName: "url",
	}

	out := model.Schema(schema)

	c.Assert(kinds(out.GetAttention()), qt.DeepEquals, []consolev1.AttentionKind{blockedKind})
	attention := out.GetAttention()[0]
	c.Assert(attention.GetReason(), qt.Equals, "The store behind SecretProviderClass storefront-vault now names another database "+
		"than the one the last Apply was planned for, so no read can say what that Apply did.")
	c.Assert(attention.GetNextStep(), qt.Matches,
		regexp.QuoteMeta("Put the first URL back in the store behind SecretProviderClass storefront-vault and the next read finishes the proof.")+".*")
	c.Assert(attention.GetReason()+attention.GetNextStep(), qt.Not(qt.Contains), "Secret ")
	c.Assert(out.GetStages()[4].GetDetail(), qt.Equals,
		"the store behind SecretProviderClass storefront-vault names another database than the one the Apply was planned for")
}

// The stop is read from the failure's reason with the proof still owed. A
// failed proof read with another reason, the same reason once nothing is owed,
// and a schema being deleted, which gives the proof up, are not that stop.
func TestOnlyAMovedTargetStopsTheProofForAPerson(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name   string
		schema func() *operatorv1alpha1.PtahSchema
		want   []consolev1.AttentionKind
	}{
		{
			name: "a proof read that failed",
			schema: func() *operatorv1alpha1.PtahSchema {
				schema := stoppedOnAMovedTarget(operatorv1alpha1.PendingObservationApplySucceeded)
				failed := condition("ReconciliationFailed", metav1.ConditionTrue, "OperationFailed")
				setConditions(&schema.Status.Conditions, failed, condition("Ready", metav1.ConditionFalse, "OperationFailed"))
				schema.Status.Phase = operatorv1alpha1.PhaseFailed
				return schema
			},
			want: []consolev1.AttentionKind{consolev1.AttentionKind_ATTENTION_KIND_FAILED},
		},
		{
			name: "the reason with no proof owed",
			schema: func() *operatorv1alpha1.PtahSchema {
				schema := stoppedOnAMovedTarget(operatorv1alpha1.PendingObservationApplySucceeded)
				schema.Status.PendingObservation = nil
				return schema
			},
			want: []consolev1.AttentionKind{consolev1.AttentionKind_ATTENTION_KIND_FAILED},
		},
		{
			name: "a schema being deleted after an unknown outcome",
			schema: func() *operatorv1alpha1.PtahSchema {
				schema := stoppedOnAMovedTarget(operatorv1alpha1.PendingObservationOutcomeUnknown)
				schema.DeletionTimestamp = &metav1.Time{Time: time.Date(2026, 11, 15, 9, 0, 0, 0, time.UTC)}
				return schema
			},
			want: []consolev1.AttentionKind{consolev1.AttentionKind_ATTENTION_KIND_OUTCOME_UNKNOWN},
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			c := qt.New(t)

			out := model.Schema(test.schema())

			c.Assert(kinds(out.GetAttention()), qt.DeepEquals, test.want)
			c.Assert(out.GetStages()[4].GetDetail(), qt.Equals, "")
		})
	}
}

func TestApproveStageExplainsTheDestructivePolicyHold(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name       string
		generation int64
		detail     string
	}{
		{name: "current policy", generation: 1, detail: "The destructive-change policy blocks the plan."},
		{name: "older policy", generation: 2},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			c := qt.New(t)
			schema := heldByPolicy()
			schema.Generation = test.generation
			readAgain(schema, operatorv1alpha1.OperationResolve, operatorv1alpha1.PhaseResolving)

			out := model.Schema(schema)
			approve := out.GetStages()[2]

			c.Assert(approve.GetName(), qt.Equals, "Approve")
			c.Assert(approve.GetDetail(), qt.Equals, test.detail)
		})
	}
}
