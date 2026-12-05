package store

import (
	"context"
	"errors"

	flowpipev1 "github.com/hurdad/flow-pipe/gen/go/flowpipe/v1"
)

// ErrFlowNotFound is returned by UpdateStatus when the flow was deleted, so
// that a status write racing a delete cannot resurrect the flow's keys.
var ErrFlowNotFound = errors.New("flow not found")

//
// Watch types (store-level, not etcd-level)
//

type WatchEventType string

const (
	WatchAdded   WatchEventType = "ADDED"
	WatchUpdated WatchEventType = "UPDATED"
	WatchDeleted WatchEventType = "DELETED"
)

// WatchEvent reports a change to a flow's active version. Flow only carries
// the name (Spec is nil): consumers re-read the store.
type WatchEvent struct {
	Type WatchEventType
	Flow *flowpipev1.Flow
}

// WatchStream is a long-lived stream of flow events.
//
// The Events channel is closed when the stream ends: on Stop, when the
// watch context is cancelled, or when the underlying watch fails (e.g. the
// requested revision was compacted). Err reports why a stream ended on its
// own; callers must then re-list and start a new watch, since events may
// have been missed.
type WatchStream interface {
	Events() <-chan WatchEvent
	Stop()
	// Err returns the error that ended the stream, or nil if it was
	// stopped/cancelled. Only meaningful once Events is closed.
	Err() error
}

//
// Store defines the controller's view of desired state.
//

type Store interface {
	// ListFlows returns all flows (used for controller sync) together with
	// the store revision the listing was read at. A flow whose spec cannot
	// be read is returned with a nil Spec.
	ListFlows(ctx context.Context) ([]*flowpipev1.Flow, int64, error)

	// WatchFlows watches for changes to flows (desired state), starting at
	// fromRevision (inclusive). fromRevision <= 0 watches from "now".
	// Passing ListFlows' revision + 1 guarantees no event is lost between
	// the listing and the start of the watch.
	WatchFlows(ctx context.Context, fromRevision int64) WatchStream

	// GetActiveFlow returns the active FlowSpec and its version.
	GetActiveFlow(
		ctx context.Context,
		name string,
	) (*flowpipev1.FlowSpec, uint64, error)

	// GetStatus returns the flow's stored status, or nil if none is stored.
	GetStatus(ctx context.Context, name string) (*flowpipev1.FlowStatus, error)

	// Ping reports whether the store is reachable (used for readiness).
	Ping(ctx context.Context) error

	// UpdateStatus updates the controller-owned flow status. It returns
	// ErrFlowNotFound (and writes nothing) if the flow no longer exists.
	UpdateStatus(
		ctx context.Context,
		name string,
		status *flowpipev1.FlowStatus,
	) error

	// Close releases underlying resources.
	Close() error
}
