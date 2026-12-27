package decision_test

import (
	"testing"

	qt "github.com/frankban/quicktest"

	"github.com/stokaro/ptah-console/internal/decision"
	"github.com/stokaro/ptah-console/internal/kube"
)

var (
	alice = kube.Principal{Mode: kube.ModeHosted, AccountID: "a-1", Context: "this-cluster", Generation: 1}
	bob   = kube.Principal{Mode: kube.ModeHosted, AccountID: "a-2", Context: "this-cluster", Generation: 1}
	plan  = decision.Key{Action: "approve-schema-plan", Namespace: "application", TargetUID: "uid-schema", Payload: "uid-plan/sha256:aa"}
)

// Sending the same decision again names the same object, so a retry after a
// lost response finds the first instead of creating a second.
func TestTheSameDecisionNamesTheSameObject(t *testing.T) {
	t.Parallel()
	c := qt.New(t)

	first := decision.Identify(alice, plan, "ptah-console-")
	again := decision.Identify(alice, plan, "ptah-console-")
	otherPlan := plan
	otherPlan.Payload = "uid-plan/sha256:bb"
	different := decision.Identify(alice, otherPlan, "ptah-console-")

	c.Assert(again.Name, qt.Equals, first.Name)
	c.Assert(again.RequestID, qt.Equals, first.RequestID)
	c.Assert(different.Name, qt.Not(qt.Equals), first.Name)
	c.Assert(first.Name, qt.Matches, `ptah-console-[0-9a-f]{20}`)
}

func TestDifferentPeopleGetDifferentDecisionNames(t *testing.T) {
	t.Parallel()
	c := qt.New(t)
	mine := decision.Identify(alice, plan, "ptah-console-")
	theirs := decision.Identify(bob, plan, "ptah-console-")
	c.Assert(theirs.Name, qt.Not(qt.Equals), mine.Name)
	c.Assert(theirs.RequestID, qt.Not(qt.Equals), mine.RequestID)
}
