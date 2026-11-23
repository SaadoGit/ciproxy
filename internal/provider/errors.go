package provider

import (
	"errors"
	"time"
)

// ErrClass classifies an adapter error; it drives the cooldown table of §4.4.
type ErrClass string

const (
	ClassRateLimit ErrClass = "rate_limit" // 429, or 403 with exhausted rate-limit headers
	ClassAuth      ErrClass = "auth"       // 401 / 403
	ClassTransient ErrClass = "transient"  // 5xx, network, reconcile window elapsed
	ClassQuota     ErrClass = "quota"      // provider reports exhaustion
	ClassInvalid   ErrClass = "invalid"    // 4xx configuration error (missing stub, unknown workflow)
)

// Error is the error an adapter returns for a classified vendor failure.
type Error struct {
	Class      ErrClass
	Definite   bool // the vendor certainly did not accept the request (4xx, refused connection). Zero value = ambiguous
	RetryAfter time.Duration
	Err        error
}

// Error formats the class and the wrapped error only, so it never carries a
// credential the adapter did not already keep out of Err (I8).
func (e *Error) Error() string {
	if e.Err == nil {
		return "provider: " + string(e.Class)
	}
	return "provider: " + string(e.Class) + ": " + e.Err.Error()
}

// Unwrap returns the wrapped error.
func (e *Error) Unwrap() error { return e.Err }

var (
	// ErrUnsupported: the adapter cannot do this (Cancel on xcode-cloud,
	// Reconcile that cannot isolate one build ⇒ attempt unknown).
	ErrUnsupported = errors.New("provider: unsupported")
	// ErrNotFound: the vendor has no such build.
	ErrNotFound = errors.New("provider: not found")
)
