// Package decision names decisions consistently across console replicas.
// An attempted decision can be read back from Kubernetes by its name.
package decision

import (
	"crypto/sha256"
	"encoding/hex"
	"strconv"
	"strings"

	"github.com/stokaro/ptah-console/internal/kube"
)

// Key is what a decision is about.
type Key struct {
	// Action names the decision, such as "approve-schema-plan".
	Action    string
	Namespace string
	// TargetUID is the object the decision concerns.
	TargetUID string
	// Payload is the exact thing decided: a plan UID and fingerprint, or an
	// operation ID.
	Payload string
}

// Entry identifies one decision.
type Entry struct {
	RequestID string
	// Name is the Kubernetes object's name.
	Name string
}

// Identify derives the same name when the same person acts on the same plan.
func Identify(principal kube.Principal, key Key, prefix string) Entry {
	sum := sha256.Sum256([]byte(strings.Join([]string{
		string(principal.Mode), principal.AccountID, principal.Context, strconv.FormatUint(principal.Generation, 10),
		key.Action, key.Namespace, key.TargetUID, key.Payload,
	}, "\x00")))
	id := hex.EncodeToString(sum[:])
	return Entry{RequestID: id[:32], Name: prefix + id[:20]}
}
