package model

import (
	"fmt"
	"strings"

	operatorv1alpha1 "github.com/stokaro/ptah-operator/api/v1alpha1"
	"google.golang.org/protobuf/types/known/timestamppb"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	consolev1 "github.com/stokaro/ptah-console/internal/gen/ptah/console/v1"
)

// Schema stage names.
const (
	StageResolve = "Resolve"
	StagePlan    = "Plan"
	StageApprove = "Approve"
	StageApply   = "Apply"
	StageVerify  = "Verify"
)

// Schema turns a PtahSchema into the console's message.
func Schema(schema *operatorv1alpha1.PtahSchema) *consolev1.Schema {
	status := schema.Status
	c := index(status.Conditions)
	spec := schema.Spec
	spec.Desired = displaySourceSpec(spec.Desired)
	out := &consolev1.Schema{
		Ref:                          objectRef(schema.ObjectMeta),
		Phase:                        string(status.Phase),
		StatusCurrent:                statusCurrent(schema.Generation, status.ObservedGeneration),
		Suspended:                    schema.Spec.Suspend,
		ApplyPolicy:                  string(schema.Spec.Policy.Apply),
		AllowDestructive:             schema.Spec.Policy.AllowDestructive,
		Conditions:                   toConditions(status.Conditions),
		Source:                       schemaSource(schema),
		Target:                       schemaTarget(schema),
		LastAttempt:                  timestamp(status.LastAttemptTime),
		LastSuccessfulReconciliation: timestamp(status.LastSuccessfulReconciliation),
		NextReconciliation:           timestamp(status.NextReconciliationTime),
		Gitops:                       gitOps(schema.ObjectMeta),
		SpecYaml:                     specYAML(spec),
		Journal:                      journal(status.Journal),
		ReadRequest:                  readRequest(schema.ObjectMeta, status.LastReadRequest),
	}
	if plan := status.Plan; plan != nil {
		out.CurrentPlan = &consolev1.SchemaPlanSummary{
			Name:             plan.Name,
			Uid:              string(plan.UID),
			Fingerprint:      plan.Fingerprint,
			ArtifactDigest:   plan.ArtifactDigest,
			Destructive:      plan.Destructive,
			PrivilegeChanges: privilegeChanges(plan.PrivilegeChanges),
			StatementCount:   plan.StatementCount,
			CreatedAt:        timestamp(&plan.CreatedAt),
		}
		if approval := plan.Approval; approval != nil {
			out.CurrentPlan.Approval = &consolev1.ConsumedApproval{
				Name: approval.Name, Uid: string(approval.UID),
				Approver: approval.Approver.Username, ApprovedAt: timestamp(&approval.ApprovedAt),
			}
		}
	}
	if applied := status.Applied; applied != nil {
		out.Applied = &consolev1.SchemaApplied{
			PlanName:        applied.PlanRef.Name,
			PlanUid:         string(applied.PlanRef.UID),
			PlanFingerprint: applied.PlanFingerprint,
			ArtifactDigest:  applied.ArtifactDigest,
			Source:          planSource(applied.Source),
			CompletedAt:     timestamp(&applied.CompletedAt),
		}
	}
	if operation := status.ActiveOperation; operation != nil {
		out.ActiveOperation = &consolev1.Operation{
			Type: string(operation.Type), Id: operation.ID, JobName: operation.JobName,
			JobUid: string(operation.JobUID), StartedAt: timestamp(&operation.StartedAt), Attempt: operation.Attempt,
			// The controller's own rule (mutationlifecycle.MayHaveDispatched):
			// a claim that began its dispatch or recorded a Job UID may have a Job.
			Dispatched: operation.DispatchStarted || operation.JobUID != "",
		}
	}
	if pending := status.PendingObservation; pending != nil {
		out.PendingObservation = &consolev1.PendingObservation{
			Outcome: string(pending.Outcome), ApplyJobName: pending.ApplyJobName,
			ApplyJobUid: string(pending.ApplyJobUID), ObserveAfter: timestamp(pending.ObserveAfter),
		}
	}
	out.ApprovalOpen = schemaApprovalOpen(status, c)
	out.Stages = schemaStages(schema, c)
	out.Attention = schemaAttention(schema, c)
	for _, attention := range out.Attention {
		// The plan, for a person deciding on it; where the schema stands,
		// for everything else.
		verb := "schema"
		if attention.GetKind() == consolev1.AttentionKind_ATTENTION_KIND_WAITING_FOR_APPROVAL && schema.Status.Plan != nil {
			verb = "plan"
		}
		attention.Command = ptahCommand(verb, schema.Name, schema.Namespace)
	}
	return out
}

// urlFrom names where a target reads its connection URL from: a Secret key,
// or an object a SecretProviderClass writes. The console reads neither.
func urlFrom(out *consolev1.Target, spec operatorv1alpha1.DatabaseTargetSpec) *consolev1.Target {
	if from := spec.URLFrom; from != nil {
		out.SecretName, out.SecretKey = from.Name, from.Key
	}
	if class := spec.URLFromSecretProviderClass; class != nil {
		out.SecretProviderClass = &consolev1.SecretProviderClassObject{Name: class.Name, ObjectName: class.ObjectName}
	}
	return out
}

// urlHolder is what holds a target's connection URL, in words: as the
// subject of a sentence, and as the place a URL is put back in. That is the
// URL Secret, or the store behind the target's SecretProviderClass.
func urlHolder(spec operatorv1alpha1.DatabaseTargetSpec) (subject, place string) {
	if class := spec.URLFromSecretProviderClass; class != nil {
		store := "the store behind SecretProviderClass " + class.Name
		return store, store
	}
	return "the URL Secret", "the Secret"
}

func schemaTarget(schema *operatorv1alpha1.PtahSchema) *consolev1.Target {
	target := schema.Status.Target
	out := urlFrom(&consolev1.Target{
		Engine:               string(schema.Spec.Target.Engine),
		LastObservedAt:       timestamp(target.LastObservedAt),
		HighestDriftSeverity: target.HighestDriftSeverity,
		DriftFindingCount:    target.DriftFindingCount,
	}, schema.Spec.Target)
	if realm := schema.Spec.Target.RealmRef; realm != nil {
		out.Realm = realm.Name
	}
	for _, finding := range target.DriftFindings {
		out.DriftFindings = append(out.DriftFindings, &consolev1.DriftFinding{
			Category: finding.Category, Count: finding.Count, Severity: finding.Severity,
		})
	}
	for _, kind := range target.Inventory {
		out.Inventory = append(out.Inventory, &consolev1.ObjectCount{
			Kind: kind.Kind, Desired: kind.Desired, Observed: kind.Observed,
		})
	}
	return out
}

func privilegeChanges(changes []operatorv1alpha1.PrivilegeChange) []string {
	out := make([]string, 0, len(changes))
	for _, change := range changes {
		out = append(out, string(change))
	}
	return out
}

func firstOf(values ...string) string {
	for _, value := range values {
		if value != "" {
			return value
		}
	}
	return ""
}

// planBlockers are the reasons, on PlanReady, that hold a schema until a
// person changes something; the others clear on their own.
var planBlockers = map[string]string{
	"ProtectedTable":     "The artifact changes a table spec.policy.protectedTables fences off.",
	"ArtifactUnverified": "The artifact did not pass verification.",
}

func schemaStages(schema *operatorv1alpha1.PtahSchema, c conditions) []*consolev1.Stage {
	status := schema.Status
	inSync := c.is(operatorv1alpha1.ConditionInSync, metav1.ConditionTrue)
	return []*consolev1.Stage{
		schemaResolve(schema, c),
		schemaPlan(status, c, inSync),
		schemaApprove(status, c, inSync, destructivePlanHeld(schema, c)),
		schemaApply(status, c, inSync, outcomeUnknown(schema, c)),
		schemaVerify(status, c, inSync, proofTargetMoved(schema, c), schema.Spec.Target),
	}
}

func schemaResolve(schema *operatorv1alpha1.PtahSchema, c conditions) *consolev1.Stage {
	status := schema.Status
	if source := schemaSource(schema); unverifiedSource(source) {
		// A ConfigMap, Git, HTTPS or S3 source has no verification policy: once
		// its files are read, Resolve is done.
		switch {
		case c.is(operatorv1alpha1.ConditionArtifactResolved, metav1.ConditionFalse):
			return stage(StageResolve, consolev1.StageState_STAGE_STATE_FAILED, c.message(operatorv1alpha1.ConditionArtifactResolved))
		case c.is(operatorv1alpha1.ConditionArtifactResolved, metav1.ConditionTrue) && source.GetResolved() != "":
			return stage(StageResolve, consolev1.StageState_STAGE_STATE_DONE, resolvedDetail(source))
		case status.Phase == operatorv1alpha1.PhaseResolving || c.is(operatorv1alpha1.ConditionArtifactResolved, metav1.ConditionUnknown):
			return stage(StageResolve, consolev1.StageState_STAGE_STATE_ACTIVE, "")
		default:
			return stage(StageResolve, consolev1.StageState_STAGE_STATE_WAITING, "")
		}
	}
	switch {
	case c.is(operatorv1alpha1.ConditionArtifactResolved, metav1.ConditionFalse):
		return stage(StageResolve, consolev1.StageState_STAGE_STATE_FAILED, c.message(operatorv1alpha1.ConditionArtifactResolved))
	case c.is(operatorv1alpha1.ConditionArtifactVerified, metav1.ConditionFalse) &&
		c.reason(operatorv1alpha1.ConditionArtifactVerified) != "Pending":
		return stage(StageResolve, consolev1.StageState_STAGE_STATE_FAILED, c.message(operatorv1alpha1.ConditionArtifactVerified))
	case c.is(operatorv1alpha1.ConditionArtifactResolved, metav1.ConditionTrue) &&
		c.is(operatorv1alpha1.ConditionArtifactVerified, metav1.ConditionTrue):
		return stage(StageResolve, consolev1.StageState_STAGE_STATE_DONE, status.Source.ResolvedReference)
	case status.Phase == operatorv1alpha1.PhaseResolving || status.Phase == operatorv1alpha1.PhaseVerifying ||
		c.is(operatorv1alpha1.ConditionArtifactResolved, metav1.ConditionUnknown):
		return stage(StageResolve, consolev1.StageState_STAGE_STATE_ACTIVE, "")
	default:
		return stage(StageResolve, consolev1.StageState_STAGE_STATE_WAITING, "")
	}
}

func schemaPlan(status operatorv1alpha1.PtahSchemaStatus, c conditions, inSync bool) *consolev1.Stage {
	reason := c.reason(operatorv1alpha1.ConditionPlanReady)
	switch {
	case inSync:
		return stage(StagePlan, consolev1.StageState_STAGE_STATE_DONE, "nothing left to change")
	case c.is(operatorv1alpha1.ConditionPlanReady, metav1.ConditionTrue) && status.Plan != nil:
		return stage(StagePlan, consolev1.StageState_STAGE_STATE_DONE, statements(status.Plan.StatementCount))
	case c.is(operatorv1alpha1.ConditionPlanReady, metav1.ConditionFalse) && planBlockers[reason] != "":
		return stage(StagePlan, consolev1.StageState_STAGE_STATE_FAILED, planBlockers[reason])
	case status.Phase == operatorv1alpha1.PhaseObserving || status.Phase == operatorv1alpha1.PhasePlanning:
		return stage(StagePlan, consolev1.StageState_STAGE_STATE_ACTIVE, "")
	default:
		return stage(StagePlan, consolev1.StageState_STAGE_STATE_WAITING, "")
	}
}

func statements(count int32) string {
	if count == 1 {
		return "1 statement"
	}
	return fmt.Sprintf("%d statements", count)
}

func schemaApprove(status operatorv1alpha1.PtahSchemaStatus, c conditions, inSync, held bool) *consolev1.Stage {
	reason := c.reason(operatorv1alpha1.ConditionApprovalRequired)
	switch {
	case held:
		return stage(StageApprove, consolev1.StageState_STAGE_STATE_WAITING, destructivePlanHold)
	case status.Plan != nil && status.Plan.Approval != nil:
		return stage(StageApprove, consolev1.StageState_STAGE_STATE_DONE, "approved by "+status.Plan.Approval.Approver.Username)
	case c.is(operatorv1alpha1.ConditionApprovalRequired, metav1.ConditionTrue):
		return stage(StageApprove, consolev1.StageState_STAGE_STATE_WAITING, c.message(operatorv1alpha1.ConditionApprovalRequired))
	case reason == "NotRequired":
		return stage(StageApprove, consolev1.StageState_STAGE_STATE_NOT_APPLICABLE, "the policy needs no approval for this plan")
	case reason == "ApplyDisabled":
		return stage(StageApprove, consolev1.StageState_STAGE_STATE_NOT_APPLICABLE, "apply: Never records plans without applying them")
	case inSync, reason == "Satisfied", reason == "CurrentPlan":
		return stage(StageApprove, consolev1.StageState_STAGE_STATE_DONE, "")
	default:
		return stage(StageApprove, consolev1.StageState_STAGE_STATE_WAITING, "")
	}
}

func schemaApply(status operatorv1alpha1.PtahSchemaStatus, c conditions, inSync, unknown bool) *consolev1.Stage {
	reason := c.reason(operatorv1alpha1.ConditionApplying)
	switch {
	case unknown:
		return stage(StageApply, consolev1.StageState_STAGE_STATE_UNKNOWN, "the operator does not know whether the SQL committed")
	case c.is(operatorv1alpha1.ConditionApplying, metav1.ConditionTrue):
		return stage(StageApply, consolev1.StageState_STAGE_STATE_ACTIVE, "")
	case reason == "JobCompleted":
		return stage(StageApply, consolev1.StageState_STAGE_STATE_DONE, "the Job exited; the operator is checking the database")
	case reason == "ApplyDisabled" || c.reason(operatorv1alpha1.ConditionApprovalRequired) == "ApplyDisabled":
		return stage(StageApply, consolev1.StageState_STAGE_STATE_NOT_APPLICABLE, "apply: Never")
	case inSync && status.Applied != nil:
		return stage(StageApply, consolev1.StageState_STAGE_STATE_DONE, "")
	case inSync:
		return stage(StageApply, consolev1.StageState_STAGE_STATE_NOT_APPLICABLE, "nothing to apply")
	case c.is(operatorv1alpha1.ConditionReconciliationFailed, metav1.ConditionTrue) && status.Plan != nil && status.Plan.Approval != nil:
		return stage(StageApply, consolev1.StageState_STAGE_STATE_FAILED, c.message(operatorv1alpha1.ConditionReconciliationFailed))
	default:
		return stage(StageApply, consolev1.StageState_STAGE_STATE_WAITING, "")
	}
}

func schemaVerify(status operatorv1alpha1.PtahSchemaStatus, c conditions, inSync, targetMoved bool,
	target operatorv1alpha1.DatabaseTargetSpec,
) *consolev1.Stage {
	switch {
	case inSync:
		return stage(StageVerify, consolev1.StageState_STAGE_STATE_DONE, "a fresh read shows no differences")
	case targetMoved:
		holder, _ := urlHolder(target)
		return stage(StageVerify, consolev1.StageState_STAGE_STATE_WAITING,
			holder+" names another database than the one the Apply was planned for")
	case status.Phase == operatorv1alpha1.PhaseVerifyingConvergence ||
		c.reason(operatorv1alpha1.ConditionReady) == "VerifyingConvergence":
		return stage(StageVerify, consolev1.StageState_STAGE_STATE_ACTIVE, "")
	default:
		return stage(StageVerify, consolev1.StageState_STAGE_STATE_WAITING, "")
	}
}

// outcomeUnknown is an Apply whose outcome nobody established. The operator
// records it as a pending observation with outcome OutcomeUnknown, in the same
// write as Applying False OutcomeUnknown and ReconciliationFailed True
// ApplyOutcomeUnknown, and removes it in the write that consumes the proof's
// Plan. Its unresolved-Apply alert counts a schema by the same record. The
// Applying condition is no evidence once the record is gone: nothing rewrites
// it before the next Apply, so it goes on saying OutcomeUnknown after the read
// that settled the outcome.
//
// A schema being deleted is read by nobody. The operator waits until the
// Apply's Pod has stopped, drops the record without a read and leaves the
// failure standing, so on such a schema the failure still says what the record
// said.
func outcomeUnknown(schema *operatorv1alpha1.PtahSchema, c conditions) bool {
	if pending := schema.Status.PendingObservation; pending != nil && pending.Outcome == operatorv1alpha1.PendingObservationOutcomeUnknown {
		return true
	}
	return schema.DeletionTimestamp != nil &&
		c.is(operatorv1alpha1.ConditionReconciliationFailed, metav1.ConditionTrue) &&
		c.reason(operatorv1alpha1.ConditionReconciliationFailed) == string(operatorv1alpha1.ReasonApplyOutcomeUnknown)
}

// proofTargetMoved is a schema whose proof of its last Apply stopped because
// the URL Secret now names another database than the one that Apply was
// planned for (blockProofOnMovedTarget in the operator). The operator records
// ReconciliationFailed True TargetIdentityChanged with the proof still owed,
// and goes on reading each failureRetryInterval, but every read is refused
// before it connects: only the first URL back in the Secret, or a person
// settling the proof, ends it. Waiting for the read, which an unknown outcome
// or a failure asks for, ends nothing. A schema being deleted gives the proof
// up once the Apply's Pods stop, so it is not stopped here.
func proofTargetMoved(schema *operatorv1alpha1.PtahSchema, c conditions) bool {
	return schema.DeletionTimestamp == nil && schema.Status.PendingObservation != nil &&
		c.is(operatorv1alpha1.ConditionReconciliationFailed, metav1.ConditionTrue) &&
		c.reason(operatorv1alpha1.ConditionReconciliationFailed) == string(operatorv1alpha1.ReasonTargetIdentityChanged)
}

const destructivePlanHold = "The destructive-change policy blocks the plan."

// destructivePlanHeld says whether the destructive-change policy holds the
// published plan. PtahSchema publishes no Blocked condition, so this reads the
// refusal where the operator writes it and decides it (policyHolds in its
// internal/approve): ApprovalRequired False for DestructiveChangesDisabled,
// written by setPlanPolicyStatus with the plan and with Ready False
// PolicyBlocked. Ready is rewritten by the claim of the schema's next interval
// read; ApprovalRequired is not, so the refusal holds while the phase moves on.
//
// The plan has to be there: a plan that comes back with no changes clears it
// and leaves ApprovalRequired as the refusal wrote it. The operator also clears
// the plan when it observes the database again and publishes it from the plan
// step that follows; for that step the status reads exactly like a converged
// schema being read again, and no refusal is read.
//
// The condition has to describe the current spec. A spec edit, such as
// setting spec.policy.allowDestructive, is claimed by a Resolve that makes
// status.observedGeneration current and keeps the plan when the digest did
// not move, while ApprovalRequired keeps its older generation until the plan
// harvest decides again. Until then the refusal is not read, even if the edit
// left it in force.
func destructivePlanHeld(schema *operatorv1alpha1.PtahSchema, c conditions) bool {
	held := c[operatorv1alpha1.ConditionApprovalRequired]
	return schema.Status.Plan != nil && held.Status == metav1.ConditionFalse &&
		held.Reason == string(operatorv1alpha1.ReasonDestructiveChangesDisabled) &&
		held.ObservedGeneration == schema.Generation
}

// schemaApprovalOpen says whether the operator's admission admits an approval
// of the current plan now, by the checks it makes on the schema's status: a
// published plan nobody approved yet, the AwaitingApproval phase, no operation
// running, and approval required. A schema waiting for approval leaves the
// phase while the operator reads it again at its interval, its plan still
// current, and admission refuses an approval until the read ends.
func schemaApprovalOpen(status operatorv1alpha1.PtahSchemaStatus, c conditions) bool {
	return status.Plan != nil && status.Plan.Approval == nil &&
		status.Phase == operatorv1alpha1.PhaseAwaitingApproval &&
		status.ActiveOperation == nil &&
		c.is(operatorv1alpha1.ConditionApprovalRequired, metav1.ConditionTrue)
}

func schemaAttention(schema *operatorv1alpha1.PtahSchema, c conditions) []*consolev1.Attention {
	status := schema.Status
	current := statusCurrent(schema.Generation, status.ObservedGeneration)
	var out []*consolev1.Attention
	add := func(kind consolev1.AttentionKind, reason, next, condition string) {
		out = append(out, &consolev1.Attention{Kind: kind, Reason: reason, NextStep: next, Since: c.since(condition)})
	}
	if failure := schemaFailure(schema, c); failure != nil {
		out = append(out, failure)
	}
	if c.is(operatorv1alpha1.ConditionApprovalRequired, metav1.ConditionTrue) {
		next := "Review the plan and approve it. Nothing changes in the database until someone does."
		switch {
		case status.Plan == nil:
			// Each interval the operator refreshes the source and plans
			// again; until it publishes the plan there is nothing to approve.
			next = "The operator is planning again. The plan can be approved once it is published; nothing changes in the database until then."
		case status.Phase != operatorv1alpha1.PhaseAwaitingApproval || status.ActiveOperation != nil:
			// The read each interval starts: admission refuses an approval
			// until it ends.
			next = "The operator is reading the schema again, as it does each interval. The plan can be approved when the read ends, unless the read replaces it."
		}
		add(consolev1.AttentionKind_ATTENTION_KIND_WAITING_FOR_APPROVAL,
			c.message(operatorv1alpha1.ConditionApprovalRequired), next,
			operatorv1alpha1.ConditionApprovalRequired)
	}
	switch reason := c.reason(operatorv1alpha1.ConditionPlanReady); {
	case destructivePlanHeld(schema, c):
		out = append(out, &consolev1.Attention{
			Kind:     consolev1.AttentionKind_ATTENTION_KIND_BLOCKED,
			Reason:   destructivePlanHold,
			NextStep: schemaBlockedNext(string(operatorv1alpha1.ReasonDestructiveChangesDisabled)),
			Since:    planPublishedAt(status),
		})
	case c.is(operatorv1alpha1.ConditionPlanReady, metav1.ConditionFalse) && planBlockers[reason] != "":
		add(consolev1.AttentionKind_ATTENTION_KIND_BLOCKED, planBlockers[reason], schemaBlockedNext(reason), operatorv1alpha1.ConditionPlanReady)
	}
	switch reason := c.reason(operatorv1alpha1.ConditionReady); reason {
	case "RealmConflict", "RealmNotAuthorized", "UnsupportedEngine":
		add(consolev1.AttentionKind_ATTENTION_KIND_BLOCKED, c.message(operatorv1alpha1.ConditionReady), schemaBlockedNext(reason), operatorv1alpha1.ConditionReady)
	}
	if c.is(operatorv1alpha1.ConditionSuspended, metav1.ConditionTrue) || schema.Spec.Suspend {
		add(consolev1.AttentionKind_ATTENTION_KIND_SUSPENDED,
			"Reconciliation is suspended; no new database operation starts.",
			"Resume it to let the operator continue.", operatorv1alpha1.ConditionSuspended)
	}
	held := c[operatorv1alpha1.ConditionApprovalRequired]
	if len(out) == 0 && status.Plan != nil && held.Status == metav1.ConditionFalse &&
		held.Reason == string(operatorv1alpha1.ReasonApplyDisabled) && held.ObservedGeneration == schema.Generation {
		out = append(out, &consolev1.Attention{
			Kind:     consolev1.AttentionKind_ATTENTION_KIND_DRIFT,
			Reason:   "The database differs from the artifact, and apply: Never only records the plan.",
			NextStep: "Read the plan, then change the policy or the database.",
			Since:    timestamp(&status.Plan.CreatedAt),
		})
	}
	if !current {
		add(consolev1.AttentionKind_ATTENTION_KIND_STALE_STATUS,
			"The status describes an older version of the spec.",
			"Wait for the operator to reconcile the latest change.", operatorv1alpha1.ConditionReady)
	}
	return out
}

// planPublishedAt dates a policy hold from its plan's publication. Ready
// and ApprovalRequired can already be False when the operator sets the hold.
func planPublishedAt(status operatorv1alpha1.PtahSchemaStatus) *timestamppb.Timestamp {
	if status.Plan == nil || status.Journal == nil {
		return nil
	}
	var latest metav1.Time
	for _, entry := range status.Journal.Entries {
		if entry.Type == operatorv1alpha1.JournalPlanPublished && entry.Plan == status.Plan.Name && entry.At.After(latest.Time) {
			latest = entry.At
		}
	}
	return timestamp(&latest)
}

// schemaFailure is what the last operation left for a person, or nil when it left nothing.
func schemaFailure(schema *operatorv1alpha1.PtahSchema, c conditions) *consolev1.Attention {
	attention := func(kind consolev1.AttentionKind, reason, next string) *consolev1.Attention {
		condition := operatorv1alpha1.ConditionReconciliationFailed
		if kind == consolev1.AttentionKind_ATTENTION_KIND_OUTCOME_UNKNOWN {
			condition = operatorv1alpha1.ConditionApplying
			if !c.is(condition, metav1.ConditionFalse) || c.reason(condition) != "OutcomeUnknown" {
				return &consolev1.Attention{Kind: kind, Reason: reason, NextStep: next}
			}
		}
		return &consolev1.Attention{Kind: kind, Reason: reason, NextStep: next, Since: c.since(condition)}
	}
	switch {
	case outcomeUnknown(schema, c) && schema.DeletionTimestamp != nil:
		return attention(consolev1.AttentionKind_ATTENTION_KIND_OUTCOME_UNKNOWN,
			"An Apply ended without proof of whether it changed the database. The resource is being deleted, so nothing will establish what it did.",
			"The operator does not read the database again for a resource it is deleting. Read the database to learn what the Apply changed; there is nothing to retry from the console.")
	case proofTargetMoved(schema, c):
		holder, place := urlHolder(schema.Spec.Target)
		return attention(consolev1.AttentionKind_ATTENTION_KIND_BLOCKED,
			strings.ToUpper(holder[:1])+holder[1:]+" now names another database than the one the last Apply was planned for, so no read can say what that Apply did.",
			fmt.Sprintf("Put the first URL back in %s and the next read finishes the proof. If the move was the point, "+
				"give the proof up with kubectl ptah settle schema/%s -n %s: the next plan then binds the new database, and "+
				"under apply: Always it applies without an approval unless it is destructive or changes privileges.",
				place, schema.Name, schema.Namespace))
	case outcomeUnknown(schema, c):
		return attention(consolev1.AttentionKind_ATTENTION_KIND_OUTCOME_UNKNOWN,
			"An Apply ended without proof of whether it changed the database.",
			"The operator reads the database again before anything else runs. Wait for that read; there is nothing to retry from the console.")
	case c.is(operatorv1alpha1.ConditionReconciliationFailed, metav1.ConditionTrue):
		return attention(consolev1.AttentionKind_ATTENTION_KIND_FAILED,
			c.message(operatorv1alpha1.ConditionReconciliationFailed),
			"The operator tries again after spec.execution.failureRetryInterval. The operation's Job and its log say what failed.")
	default:
		return nil
	}
}

func schemaBlockedNext(reason string) string {
	switch reason {
	case "ProtectedTable":
		return "Take the table out of spec.policy.protectedTables, or express the change as a versioned migration."
	case "DestructiveChangesDisabled":
		return "Set spec.policy.allowDestructive if dropping the data is intended, or change the artifact."
	case "ArtifactUnverified":
		return "Publish an artifact the verification policy accepts, or correct the policy."
	default:
		return targetBlockedNext(reason)
	}
}

// targetBlockedNext is the way out of a block on the database target, which a
// schema and a migration name with the same spec.target.
func targetBlockedNext(reason string) string {
	switch reason {
	case "RealmConflict":
		return "Give the database one owner, or set spec.target.sharedRealm and a PtahRealm that admits every claimant."
	case "RealmNotAuthorized":
		return "Ask a realm administrator to admit this namespace in the PtahRealm, or name another realm."
	case "UnsupportedEngine":
		return "Set spec.target.engine to PostgreSQL or MySQL."
	default:
		return ""
	}
}
