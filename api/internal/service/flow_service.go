package service

import (
	"context"
	"errors"
	"log/slog"

	"github.com/hurdad/flow-pipe/api/internal/store"
	flowpipev1 "github.com/hurdad/flow-pipe/gen/go/flowpipe/v1"
	"github.com/hurdad/flow-pipe/pkg/flow/normalize"
	"github.com/hurdad/flow-pipe/pkg/flow/validate"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/emptypb"
)

type FlowServer struct {
	flowpipev1.UnimplementedFlowServiceServer
	store store.Store
}

func NewFlowServer(store store.Store) *FlowServer {
	return &FlowServer{store: store}
}

// normalizedSpec runs the same normalize+validate pipeline as flowctl, so
// specs sent straight to the API (gRPC or HTTP) get the same checks,
// including the flow name rule that keeps etcd keys inside the flow's
// keyspace. It returns the normalized copy, which is what gets stored: the
// stored spec is then exactly the one that was validated (defaults applied,
// canonical order), and the request's spec is never mutated.
func normalizedSpec(spec *flowpipev1.FlowSpec) (*flowpipev1.FlowSpec, error) {
	if spec == nil {
		return nil, invalidArgument(errors.New("spec is required"))
	}
	normalized := normalize.Normalize(spec)
	if err := validate.Validate(normalized); err != nil {
		return nil, invalidArgument(err)
	}
	return normalized, nil
}

// List page sizes: 0 selects the default, larger requests are capped.
const (
	defaultPageSize = 100
	maxPageSize     = 1000
)

// pageSize applies the list page-size default and cap.
func pageSize(requested uint32) int {
	switch {
	case requested == 0:
		return defaultPageSize
	case requested > maxPageSize:
		return maxPageSize
	}
	return int(requested)
}

// validateName checks a flow name taken from a request path or field.
func validateName(name string) error {
	if err := validate.FlowName(name); err != nil {
		return invalidArgument(err)
	}
	return nil
}

func (s *FlowServer) CreateFlow(ctx context.Context, r *flowpipev1.CreateFlowRequest) (*flowpipev1.Flow, error) {
	slog.DebugContext(ctx, "create flow request", slog.String("flow_name", r.GetSpec().GetName()))
	spec, err := normalizedSpec(r.GetSpec())
	if err != nil {
		return nil, err
	}
	// An existing flow is AlreadyExists: versions are added with UpdateFlow.
	flow, err := s.store.CreateFlow(ctx, spec)
	return flow, toStatus(ctx, err)
}

func (s *FlowServer) UpdateFlow(ctx context.Context, r *flowpipev1.UpdateFlowRequest) (*flowpipev1.Flow, error) {
	slog.DebugContext(ctx, "update flow request", slog.String("flow_name", r.GetName()), slog.Uint64("expected_version", r.GetExpectedVersion()))
	if err := validateName(r.GetName()); err != nil {
		return nil, err
	}
	if r.GetSpec() == nil {
		return nil, invalidArgument(errors.New("spec is required"))
	}
	// The store forces the spec name to the request name; validate (and
	// store) exactly that.
	named := proto.Clone(r.GetSpec()).(*flowpipev1.FlowSpec)
	named.Name = r.GetName()
	spec, err := normalizedSpec(named)
	if err != nil {
		return nil, err
	}
	// expected_version is checked by the store inside its compare-and-swap.
	flow, err := s.store.UpdateFlow(ctx, r.GetName(), spec, r.ExpectedVersion)
	return flow, toStatus(ctx, err)
}

func (s *FlowServer) GetFlow(ctx context.Context, r *flowpipev1.GetFlowRequest) (*flowpipev1.Flow, error) {
	slog.DebugContext(ctx, "get flow request", slog.String("flow_name", r.GetName()))
	if err := validateName(r.GetName()); err != nil {
		return nil, err
	}
	flow, err := s.store.GetFlow(ctx, r.GetName())
	return flow, toStatus(ctx, err)
}

func (s *FlowServer) ListFlows(ctx context.Context, r *flowpipev1.ListFlowsRequest) (*flowpipev1.ListFlowsResponse, error) {
	slog.DebugContext(ctx, "list flows request", slog.Uint64("page_size", uint64(r.GetPageSize())))
	flows, next, err := s.store.ListFlows(ctx, pageSize(r.GetPageSize()), r.GetPageToken())
	if err != nil {
		return nil, toStatus(ctx, err)
	}
	summaries := make([]*flowpipev1.FlowSummary, 0, len(flows))
	for _, flow := range flows {
		if flow == nil {
			continue
		}
		summaries = append(summaries, &flowpipev1.FlowSummary{
			Name:   flow.GetName(),
			Status: flow.GetStatus(),
		})
	}
	return &flowpipev1.ListFlowsResponse{Flows: summaries, NextPageToken: next}, nil
}

// ListFlowVersions lists a flow's stored versions, newest first, marking the
// active one: the valid rollback targets.
func (s *FlowServer) ListFlowVersions(ctx context.Context, r *flowpipev1.ListFlowVersionsRequest) (*flowpipev1.ListFlowVersionsResponse, error) {
	slog.DebugContext(ctx, "list flow versions request", slog.String("flow_name", r.GetName()))
	if err := validateName(r.GetName()); err != nil {
		return nil, err
	}
	versions, err := s.store.ListFlowVersions(ctx, r.GetName())
	if err != nil {
		return nil, toStatus(ctx, err)
	}
	return &flowpipev1.ListFlowVersionsResponse{Versions: versions}, nil
}

func (s *FlowServer) DeleteFlow(ctx context.Context, r *flowpipev1.DeleteFlowRequest) (*emptypb.Empty, error) {
	slog.DebugContext(ctx, "delete flow request", slog.String("flow_name", r.GetName()))
	// Critical: an empty or ".." name would turn the store's prefix delete
	// into a delete of every flow.
	if err := validateName(r.GetName()); err != nil {
		return nil, err
	}
	if err := s.store.DeleteFlow(ctx, r.GetName()); err != nil {
		return nil, toStatus(ctx, err)
	}
	return &emptypb.Empty{}, nil
}

func (s *FlowServer) GetFlowStatus(ctx context.Context, r *flowpipev1.GetFlowStatusRequest) (*flowpipev1.FlowStatus, error) {
	slog.DebugContext(ctx, "get flow status request", slog.String("flow_name", r.GetName()))
	if err := validateName(r.GetName()); err != nil {
		return nil, err
	}
	st, err := s.store.GetFlowStatus(ctx, r.GetName())
	return st, toStatus(ctx, err)
}

func (s *FlowServer) RollbackFlow(ctx context.Context, r *flowpipev1.RollbackFlowRequest) (*flowpipev1.Flow, error) {
	slog.DebugContext(ctx, "rollback flow request", slog.String("flow_name", r.GetName()), slog.Uint64("version", r.GetVersion()))
	if err := validateName(r.GetName()); err != nil {
		return nil, err
	}
	if r.GetVersion() == 0 {
		return nil, invalidArgument(errors.New("version must be >= 1"))
	}
	flow, err := s.store.RollbackFlow(ctx, r.GetName(), r.GetVersion())
	return flow, toStatus(ctx, err)
}
