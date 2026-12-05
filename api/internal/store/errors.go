package store

import (
	"errors"
	"fmt"
	"strings"
)

// Sentinel errors returned (wrapped) by the store so callers can map them to
// transport status codes with errors.Is instead of matching message text.
var (
	// ErrNotFound: the flow, schema or version does not exist.
	ErrNotFound = errors.New("not found")
	// ErrConflict: a compare-and-swap lost a race with a concurrent writer.
	ErrConflict = errors.New("modified concurrently")
	// ErrInvalidName: a flow name or schema id is unsafe to use in a key.
	ErrInvalidName = errors.New("invalid name")
	// ErrAlreadyExists: CreateFlow on a flow that already exists.
	ErrAlreadyExists = errors.New("already exists")
	// ErrFailedPrecondition: the request is valid but the stored state does
	// not allow it (a flow references a schema missing from the registry, or
	// a schema still referenced by a flow is being deleted).
	ErrFailedPrecondition = errors.New("failed precondition")
	// ErrInvalidArgument: a malformed request argument (e.g. page token).
	ErrInvalidArgument = errors.New("invalid argument")
)

// checkKeySegment is a last line of defence against names that would escape
// their keyspace once passed through path.Join: "" or "." resolve to the
// parent prefix and ".." to the grandparent (so a prefix delete would wipe
// every flow or schema), and '/' would reach into another flow's keys. The
// service layer enforces the stricter rules in pkg/flow/validate.
func checkKeySegment(kind, name string) error {
	if name == "" || name == "." || name == ".." || strings.Contains(name, "/") {
		return fmt.Errorf("%w: %s %q", ErrInvalidName, kind, name)
	}
	return nil
}
