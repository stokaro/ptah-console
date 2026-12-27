package route

import (
	"strings"

	"connectrpc.com/connect/v2"
	"google.golang.org/protobuf/proto"

	"github.com/stokaro/ptah-console/internal/audit"
	consolev1 "github.com/stokaro/ptah-console/internal/gen/ptah/console/v1"
	"github.com/stokaro/ptah-console/internal/kube"
)

func forwardedWrite(principal kube.Principal, connection, method string) audit.Event {
	return audit.Event{
		Action: strings.TrimPrefix(method, "/ptah.console.v1."), AccountID: principal.AccountID,
		Context: connection, Outcome: audit.Unknown, Reason: "the agent did not confirm the operation's outcome",
	}
}

func dryRun(request proto.Message) bool {
	draft, ok := request.(interface{ GetDryRun() bool })
	return ok && draft.GetDryRun()
}

// answerOutcome records only the status from a mutation response. The
// agent's own log carries any Kubernetes audit ID and object identifiers.
func answerOutcome(response proto.Message) string {
	var outcome consolev1.DecisionOutcome
	switch answer := response.(type) {
	case interface {
		GetOutcome() consolev1.DecisionOutcome
	}:
		outcome = answer.GetOutcome()
	case interface {
		GetResult() *consolev1.DecisionResult
	}:
		outcome = answer.GetResult().GetOutcome()
	case interface {
		GetResult() *consolev1.CreateResult
	}:
		outcome = answer.GetResult().GetOutcome()
	}
	switch outcome {
	case consolev1.DecisionOutcome_DECISION_OUTCOME_ADMITTED:
		return audit.Admitted
	case consolev1.DecisionOutcome_DECISION_OUTCOME_CHANGED:
		return audit.PlanChanged
	case consolev1.DecisionOutcome_DECISION_OUTCOME_FORBIDDEN:
		return audit.Forbidden
	case consolev1.DecisionOutcome_DECISION_OUTCOME_REFUSED:
		return audit.Refused
	default:
		return audit.Unknown
	}
}

// failureOutcome distinguishes explicit refusals from responses that do
// not establish whether the write reached the API server.
func failureOutcome(err error) string {
	switch connect.CodeOf(err) {
	case connect.CodePermissionDenied:
		return audit.Forbidden
	case connect.CodeInvalidArgument, connect.CodeNotFound, connect.CodeFailedPrecondition, connect.CodeUnauthenticated:
		return audit.Refused
	case connect.CodeResourceExhausted, connect.CodeUnimplemented:
		return audit.Unavailable
	default:
		return audit.Unknown
	}
}
