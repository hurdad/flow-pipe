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

// validateSpec runs the same normalize+validate pipeline as flowctl, so specs
// sent straight to the API (gRPC or HTTP) get the same checks, including the
// flow name rule that keeps etcd keys inside the flow's keyspace. The spec is
// stored as sent; normalization here only feeds validation.
func validateSpec(spec *flowpipev1.FlowSpec) error {
	if spec == nil {
		return invalidArgument(errors.New("spec is required"))
	}
	if err := validate.Validate(normalize.Normalize(spec)); err != nil {
		return invalidArgument(err)
	}
	return nil
}

// validateName checks a flow name taken from a request path or field.
func validateName(name string) error {
	if err := validate.FlowName(name); err != nil {
		return invalidArgument(err)
	}
	return nil
}

func (s *FlowServer) CreateFlow(ctx context.Context, r *flowpipev1.CreateFlowRequest) (*flowpipev1.Flow, error) {
	spec := r.GetSpec()
	slog.DebugContext(ctx, "create flow request", slog.String("flow_name", spec.GetName()))
	if err := validateSpec(spec); err != nil {
		return nil, err
	}
	flow, err := s.store.CreateFlow(ctx, spec)
	return flow, toStatus(err)
}

func (s *FlowServer) UpdateFlow(ctx context.Context, r *flowpipev1.UpdateFlowRequest) (*flowpipev1.Flow, error) {
	spec := r.GetSpec()
	slog.DebugContext(ctx, "update flow request", slog.String("flow_name", r.GetName()), slog.Uint64("spec_version", spec.GetVersion()))
	if err := validateName(r.GetName()); err != nil {
		return nil, err
	}
	if spec == nil {
		return nil, invalidArgument(errors.New("spec is required"))
	}
	// The store forces the spec name to the request name; validate what will
	// actually be stored.
	check := proto.Clone(spec).(*flowpipev1.FlowSpec)
	check.Name = r.GetName()
	if err := validateSpec(check); err != nil {
		return nil, err
	}
	flow, err := s.store.UpdateFlow(ctx, r.GetName(), spec)
	return flow, toStatus(err)
}

func (s *FlowServer) GetFlow(ctx context.Context, r *flowpipev1.GetFlowRequest) (*flowpipev1.Flow, error) {
	slog.DebugContext(ctx, "get flow request", slog.String("flow_name", r.GetName()))
	if err := validateName(r.GetName()); err != nil {
		return nil, err
	}
	flow, err := s.store.GetFlow(ctx, r.GetName())
	return flow, toStatus(err)
}

func (s *FlowServer) ListFlows(ctx context.Context, _ *flowpipev1.ListFlowsRequest) (*flowpipev1.ListFlowsResponse, error) {
	slog.DebugContext(ctx, "list flows request")
	flows, err := s.store.ListFlows(ctx)
	if err != nil {
		return nil, toStatus(err)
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
	return &flowpipev1.ListFlowsResponse{Flows: summaries}, nil
}

func (s *FlowServer) DeleteFlow(ctx context.Context, r *flowpipev1.DeleteFlowRequest) (*emptypb.Empty, error) {
	slog.DebugContext(ctx, "delete flow request", slog.String("flow_name", r.GetName()))
	// Critical: an empty or ".." name would turn the store's prefix delete
	// into a delete of every flow.
	if err := validateName(r.GetName()); err != nil {
		return nil, err
	}
	if err := s.store.DeleteFlow(ctx, r.GetName()); err != nil {
		return nil, toStatus(err)
	}
	return &emptypb.Empty{}, nil
}

func (s *FlowServer) GetFlowStatus(ctx context.Context, r *flowpipev1.GetFlowStatusRequest) (*flowpipev1.FlowStatus, error) {
	slog.DebugContext(ctx, "get flow status request", slog.String("flow_name", r.GetName()))
	if err := validateName(r.GetName()); err != nil {
		return nil, err
	}
	st, err := s.store.GetFlowStatus(ctx, r.GetName())
	return st, toStatus(err)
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
	return flow, toStatus(err)
}
