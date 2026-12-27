package oidc

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"sync"
	"time"
)

// Bounds on the sign-ins in flight.
const (
	// AttemptLifetime is how long a person has at the provider before the
	// attempt is forgotten.
	AttemptLifetime = 10 * time.Minute
	// MaxAttempts bounds the attempts kept at once, so a flood of sign-in
	// starts cannot grow the table without bound.
	MaxAttempts = 1024
)

// Errors a caller tells apart.
var (
	// ErrUnknownAttempt is a state this console did not start, or one it
	// already finished or forgot.
	ErrUnknownAttempt = errors.New("oidc: no sign-in is waiting under this state")
	// ErrTooManyAttempts is a full table.
	ErrTooManyAttempts = errors.New("oidc: too many sign-ins are in progress")
)

// attempt is one sign-in waiting for the provider: what the callback has to
// see again.
type attempt struct {
	nonce    string
	verifier string
	started  time.Time
	previous [sha256.Size]byte
}

type attemptStore interface {
	save(context.Context, string, attempt) error
	take(context.Context, string) (attempt, error)
}

// attempts holds the sign-ins in flight, each under its state, each used
// once.
type attempts struct {
	now func() time.Time

	mu      sync.Mutex
	byState map[string]attempt
}

func newAttempts(now func() time.Time) *attempts {
	return &attempts{now: now, byState: make(map[string]attempt)}
}

// save keeps an attempt until its callback or expiry.
func (a *attempts) save(_ context.Context, state string, kept attempt) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.sweepLocked()
	if len(a.byState) >= MaxAttempts {
		return ErrTooManyAttempts
	}
	a.byState[state] = kept
	return nil
}

// take returns the attempt under state and forgets it, so a callback that
// comes twice finishes once.
func (a *attempts) take(_ context.Context, state string) (attempt, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	kept, ok := a.byState[state]
	delete(a.byState, state)
	if !ok || a.now().Sub(kept.started) > AttemptLifetime {
		return attempt{}, ErrUnknownAttempt
	}
	return kept, nil
}

func (a *attempts) sweepLocked() {
	now := a.now()
	for state, kept := range a.byState {
		if now.Sub(kept.started) > AttemptLifetime {
			delete(a.byState, state)
		}
	}
}

// random is 256 bits from the system's generator, URL-safe.
func random() (string, error) {
	buffer := make([]byte, 32)
	if _, err := rand.Read(buffer); err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(buffer), nil
}
