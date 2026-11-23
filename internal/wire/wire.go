// Package wire holds the JSON DTOs the hub, its clients and its workers
// exchange (DESIGN §5), the result file (§3.2), the state vocabularies they
// carry, and the time-sortable IDs of §2.3. It is a leaf: it imports only
// manifest.
package wire

import "time"

// HTTP headers (§5.1, §5.5).
const (
	HeaderSession       = "X-Ciproxy-Session"        // current session epoch, on every lease route
	HeaderAttempt       = "X-Ciproxy-Attempt"        // attempt whose log bytes a response carries
	HeaderNextOffset    = "X-Ciproxy-Next-Offset"    // public log offset to ask for next
	HeaderComplete      = "X-Ciproxy-Complete"       // "true" once the attempt's log is complete
	HeaderLatestAttempt = "X-Ciproxy-Latest-Attempt" // the leg's latest attempt ID
)

// Fixed numbers of the protocol (§5.1, §5.2).
const (
	MaxHold     = 25 * time.Second // the server never holds a response longer
	SyncHold    = 10 * time.Second // a worker sync is held at most this long
	LeaseTTL    = 45 * time.Second // lease_ttl_s sent to workers: their self-fence deadline
	LeaseExpiry = 60 * time.Second // hub-side lease expiry after receive (or claim) time
)

// ErrorCode is the machine-readable code of an error body.
type ErrorCode string

const (
	CodeNeedFull     ErrorCode = "need_full"    // 409 on bundle upload: retry once with no --not
	CodeWrongCommit  ErrorCode = "wrong_commit" // 422 on bundle upload: the bundle does not resolve to the run's commit
	CodeStale        ErrorCode = "stale"        // 409: another session, a dead boot, or an attempt no longer live
	CodeWrongOffset  ErrorCode = "wrong_offset" // 409 on log append: RawOffset carries the acknowledged offset
	CodeInvalid      ErrorCode = "invalid"      // 400: malformed request
	CodeUnauthorized ErrorCode = "unauthorized" // 401: missing or wrong token
	CodeForbidden    ErrorCode = "forbidden"    // 403: a worker token outside its own provider
	CodeNotFound     ErrorCode = "not_found"    // 404
	CodeTooLarge     ErrorCode = "too_large"    // 413: bundle or artifact over its cap
	CodeInternal     ErrorCode = "internal"     // 500
	CodeUnavailable  ErrorCode = "unavailable"  // 503: the hub is stopping; retry the request
)

// ErrorBody is the body of every non-2xx answer.
type ErrorBody struct {
	Code    ErrorCode `json:"code"`
	Message string    `json:"message,omitempty"`
	// BootID is the stored boot ID, on the 409 for a hello from an older boot (§5.2).
	BootID string `json:"boot_id,omitempty"`
	// RawOffset is the acknowledged raw log offset, on a 409 wrong_offset (§5.5).
	RawOffset *int64 `json:"raw_offset,omitempty"`
}
