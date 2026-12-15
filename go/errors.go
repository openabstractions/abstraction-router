package router

import "errors"

// Refusal codes are stable protocol identifiers. Error text remains diagnostic.
const (
	CodeInternal         = "internal"
	CodeInvalidRequest   = "invalid_request"
	CodeCallerRefused    = "caller_refused"
	CodeUnknownOperation = "unknown_operation"
	// CodeUnavailable answers a fresh request whose call deadline ended
	// before the survey did; the previous snapshot stays readable.
	CodeUnavailable = "unavailable"
)

// RemoteError is a service refusal. Code is empty for a legacy text-only reply.
// Unknown codes are retained; callers must treat them as refusals too.
type RemoteError struct {
	Code    string
	Message string
}

func (e *RemoteError) Error() string {
	if e.Message != "" {
		return e.Message
	}
	return "router: " + e.Code
}

// Err reports refusal even when a newer server sends a code without prose.
func (r Response) Err() error {
	if r.Error == "" && r.Code == "" {
		return nil
	}
	return &RemoteError{Code: r.Code, Message: r.Error}
}

// ErrListNotReady answers a model list read when no server of the roster has
// answered by the reader's deadline. Its text names the servers still
// answering.
var ErrListNotReady = errors.New("router: the model list is not ready yet")
