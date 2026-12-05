package store

import (
	"context"

	"github.com/hurdad/flow-pipe/api/internal/model"
	flowpipev1 "github.com/hurdad/flow-pipe/gen/go/flowpipe/v1"
)

type APIStore interface {
	CreateFlow(ctx context.Context, spec *flowpipev1.FlowSpec) (*flowpipev1.Flow, error)
	// UpdateFlow adds a version; expectedVersion (optional) must be the
	// active version.
	UpdateFlow(ctx context.Context, name string, spec *flowpipev1.FlowSpec, expectedVersion *uint64) (*flowpipev1.Flow, error)
	GetFlow(ctx context.Context, name string) (*flowpipev1.Flow, error)
	// ListFlows returns one page of flow summaries and the next page token.
	ListFlows(ctx context.Context, pageSize int, pageToken string) ([]*flowpipev1.Flow, string, error)
	ListFlowVersions(ctx context.Context, name string) ([]*flowpipev1.FlowVersionSummary, error)
	DeleteFlow(ctx context.Context, name string) error
	GetFlowStatus(ctx context.Context, name string) (*flowpipev1.FlowStatus, error)
	RollbackFlow(ctx context.Context, name string, version uint64) (*flowpipev1.Flow, error)
}

type SchemaRegistryStore interface {
	CreateSchema(ctx context.Context, schema *model.SchemaDefinition) (*model.SchemaDefinition, error)
	GetSchema(ctx context.Context, schemaID string, version uint32) (*model.SchemaDefinition, error)
	// ListSchemaVersions returns one page of versions and the next page token.
	ListSchemaVersions(ctx context.Context, schemaID string, pageSize int, pageToken string) ([]*model.SchemaDefinition, string, error)
	DeleteSchema(ctx context.Context, schemaID string) error
}

// HealthChecker reports whether the backing store is reachable.
type HealthChecker interface {
	Ping(ctx context.Context) error
}

type Store interface {
	SchemaRegistryStore
	APIStore
	HealthChecker
}
