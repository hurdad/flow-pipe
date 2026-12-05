package service

import (
	"context"
	"errors"
	"testing"

	"github.com/hurdad/flow-pipe/api/internal/model"
	flowpipev1 "github.com/hurdad/flow-pipe/gen/go/flowpipe/v1"
)

var errBoom = errors.New("boom")

// fakeStore records the arguments it was called with and returns canned values.
type fakeStore struct {
	err error

	gotName    string
	gotSpec    *flowpipev1.FlowSpec
	gotVersion uint64

	flow   *flowpipev1.Flow
	flows  []*flowpipev1.Flow
	status *flowpipev1.FlowStatus

	gotSchema        *model.SchemaDefinition
	gotSchemaID      string
	gotSchemaVersion uint32
	schema           *model.SchemaDefinition
	schemas          []*model.SchemaDefinition
}

func (f *fakeStore) CreateFlow(_ context.Context, s *flowpipev1.FlowSpec) (*flowpipev1.Flow, error) {
	f.gotSpec = s
	return f.flow, f.err
}

func (f *fakeStore) UpdateFlow(_ context.Context, name string, s *flowpipev1.FlowSpec) (*flowpipev1.Flow, error) {
	f.gotName, f.gotSpec = name, s
	return f.flow, f.err
}

func (f *fakeStore) GetFlow(_ context.Context, name string) (*flowpipev1.Flow, error) {
	f.gotName = name
	return f.flow, f.err
}

func (f *fakeStore) ListFlows(context.Context) ([]*flowpipev1.Flow, error) {
	return f.flows, f.err
}

func (f *fakeStore) DeleteFlow(_ context.Context, name string) error {
	f.gotName = name
	return f.err
}

func (f *fakeStore) GetFlowStatus(_ context.Context, name string) (*flowpipev1.FlowStatus, error) {
	f.gotName = name
	return f.status, f.err
}

func (f *fakeStore) RollbackFlow(_ context.Context, name string, v uint64) (*flowpipev1.Flow, error) {
	f.gotName, f.gotVersion = name, v
	return f.flow, f.err
}

func (f *fakeStore) CreateSchema(_ context.Context, s *model.SchemaDefinition) (*model.SchemaDefinition, error) {
	f.gotSchema = s
	return f.schema, f.err
}

func (f *fakeStore) GetSchema(_ context.Context, id string, v uint32) (*model.SchemaDefinition, error) {
	f.gotSchemaID, f.gotSchemaVersion = id, v
	return f.schema, f.err
}

func (f *fakeStore) ListSchemaVersions(_ context.Context, id string) ([]*model.SchemaDefinition, error) {
	f.gotSchemaID = id
	return f.schemas, f.err
}

func (f *fakeStore) DeleteSchema(_ context.Context, id string) error {
	f.gotSchemaID = id
	return f.err
}

func TestFlowServerDelegatesToStore(t *testing.T) {
	ctx := context.Background()
	want := &flowpipev1.Flow{Name: "f", Version: 3}
	st := &fakeStore{flow: want, status: &flowpipev1.FlowStatus{Message: "running"}}
	srv := NewFlowServer(st)

	spec := &flowpipev1.FlowSpec{Name: "f"}
	if got, err := srv.CreateFlow(ctx, &flowpipev1.CreateFlowRequest{Spec: spec}); err != nil || got != want || st.gotSpec != spec {
		t.Fatalf("CreateFlow = %v, %v (spec passed %v)", got, err, st.gotSpec)
	}
	// A request without a spec is still forwarded; validation is the store's job.
	if _, err := srv.CreateFlow(ctx, &flowpipev1.CreateFlowRequest{}); err != nil || st.gotSpec != nil {
		t.Fatalf("CreateFlow(no spec): err=%v spec=%v", err, st.gotSpec)
	}

	upd := &flowpipev1.FlowSpec{Version: 9}
	if got, err := srv.UpdateFlow(ctx, &flowpipev1.UpdateFlowRequest{Name: "f", Spec: upd}); err != nil || got != want || st.gotName != "f" || st.gotSpec != upd {
		t.Fatalf("UpdateFlow = %v, %v", got, err)
	}
	if _, err := srv.UpdateFlow(ctx, &flowpipev1.UpdateFlowRequest{Name: "g"}); err != nil || st.gotName != "g" {
		t.Fatalf("UpdateFlow(no spec): err=%v name=%q", err, st.gotName)
	}

	if got, err := srv.GetFlow(ctx, &flowpipev1.GetFlowRequest{Name: "f"}); err != nil || got != want {
		t.Fatalf("GetFlow = %v, %v", got, err)
	}

	if _, err := srv.DeleteFlow(ctx, &flowpipev1.DeleteFlowRequest{Name: "d"}); err != nil || st.gotName != "d" {
		t.Fatalf("DeleteFlow: err=%v name=%q", err, st.gotName)
	}

	if got, err := srv.GetFlowStatus(ctx, &flowpipev1.GetFlowStatusRequest{Name: "s"}); err != nil || got.GetMessage() != "running" || st.gotName != "s" {
		t.Fatalf("GetFlowStatus = %v, %v", got, err)
	}

	if got, err := srv.RollbackFlow(ctx, &flowpipev1.RollbackFlowRequest{Name: "r", Version: 2}); err != nil || got != want || st.gotName != "r" || st.gotVersion != 2 {
		t.Fatalf("RollbackFlow = %v, %v (name %q version %d)", got, err, st.gotName, st.gotVersion)
	}
}

func TestFlowServerListFlowsSummarises(t *testing.T) {
	st := &fakeStore{flows: []*flowpipev1.Flow{
		{Name: "a", Status: &flowpipev1.FlowStatus{State: flowpipev1.FlowState_FLOW_STATE_RUNNING}},
		nil, // skipped
		{Name: "b"},
	}}
	resp, err := NewFlowServer(st).ListFlows(context.Background(), &flowpipev1.ListFlowsRequest{})
	if err != nil {
		t.Fatalf("ListFlows: %v", err)
	}
	if len(resp.Flows) != 2 {
		t.Fatalf("expected 2 summaries, got %d", len(resp.Flows))
	}
	if resp.Flows[0].Name != "a" || resp.Flows[0].Status.GetState() != flowpipev1.FlowState_FLOW_STATE_RUNNING || resp.Flows[1].Name != "b" {
		t.Fatalf("unexpected summaries: %v", resp.Flows)
	}
}

func TestFlowServerPropagatesErrors(t *testing.T) {
	ctx := context.Background()
	srv := NewFlowServer(&fakeStore{err: errBoom})

	if _, err := srv.ListFlows(ctx, &flowpipev1.ListFlowsRequest{}); !errors.Is(err, errBoom) {
		t.Errorf("ListFlows: %v", err)
	}
	if _, err := srv.DeleteFlow(ctx, &flowpipev1.DeleteFlowRequest{Name: "x"}); !errors.Is(err, errBoom) {
		t.Errorf("DeleteFlow: %v", err)
	}
	if _, err := srv.GetFlow(ctx, &flowpipev1.GetFlowRequest{Name: "x"}); !errors.Is(err, errBoom) {
		t.Errorf("GetFlow: %v", err)
	}
}

func TestSchemaRegistryServer(t *testing.T) {
	ctx := context.Background()
	stored := &model.SchemaDefinition{
		SchemaID:  "orders",
		Version:   2,
		Format:    flowpipev1.InMemorySchemaFormat_IN_MEMORY_SCHEMA_FORMAT_JSON,
		RawSchema: []byte(`{}`),
	}
	st := &fakeStore{schema: stored, schemas: []*model.SchemaDefinition{stored, nil}}
	srv := NewSchemaRegistryServer(st)

	in := &flowpipev1.SchemaDefinition{
		SchemaId:  "orders",
		Format:    flowpipev1.InMemorySchemaFormat_IN_MEMORY_SCHEMA_FORMAT_JSON,
		RawSchema: []byte(`{}`),
	}
	created, err := srv.CreateSchema(ctx, &flowpipev1.CreateSchemaRequest{Schema: in})
	if err != nil {
		t.Fatalf("CreateSchema: %v", err)
	}
	if st.gotSchema.SchemaID != "orders" || string(st.gotSchema.RawSchema) != "{}" || st.gotSchema.Format != in.Format {
		t.Fatalf("CreateSchema passed %+v to the store", st.gotSchema)
	}
	if created.GetSchemaId() != "orders" || created.GetVersion() != 2 {
		t.Fatalf("CreateSchema returned %v", created)
	}

	// A request without a schema reaches the store as nil.
	if _, err := srv.CreateSchema(ctx, &flowpipev1.CreateSchemaRequest{}); err != nil || st.gotSchema != nil {
		t.Fatalf("CreateSchema(nil): err=%v schema=%v", err, st.gotSchema)
	}

	got, err := srv.GetSchema(ctx, &flowpipev1.GetSchemaRequest{SchemaId: "orders", Version: 2})
	if err != nil || got.GetVersion() != 2 || st.gotSchemaID != "orders" || st.gotSchemaVersion != 2 {
		t.Fatalf("GetSchema = %v, %v", got, err)
	}

	list, err := srv.ListSchemaVersions(ctx, &flowpipev1.ListSchemaVersionsRequest{SchemaId: "orders"})
	if err != nil || len(list.Schemas) != 2 || list.Schemas[0].GetSchemaId() != "orders" || list.Schemas[1] != nil {
		t.Fatalf("ListSchemaVersions = %v, %v", list, err)
	}

	if _, err := srv.DeleteSchema(ctx, &flowpipev1.DeleteSchemaRequest{SchemaId: "orders"}); err != nil {
		t.Fatalf("DeleteSchema: %v", err)
	}

	// Empty list maps to nil.
	st.schemas = nil
	list, err = srv.ListSchemaVersions(ctx, &flowpipev1.ListSchemaVersionsRequest{SchemaId: "none"})
	if err != nil || list.Schemas != nil {
		t.Fatalf("ListSchemaVersions(empty) = %v, %v", list, err)
	}
}

func TestSchemaRegistryServerPropagatesErrors(t *testing.T) {
	ctx := context.Background()
	srv := NewSchemaRegistryServer(&fakeStore{err: errBoom})

	if _, err := srv.CreateSchema(ctx, &flowpipev1.CreateSchemaRequest{}); !errors.Is(err, errBoom) {
		t.Errorf("CreateSchema: %v", err)
	}
	if _, err := srv.GetSchema(ctx, &flowpipev1.GetSchemaRequest{SchemaId: "x"}); !errors.Is(err, errBoom) {
		t.Errorf("GetSchema: %v", err)
	}
	if _, err := srv.ListSchemaVersions(ctx, &flowpipev1.ListSchemaVersionsRequest{SchemaId: "x"}); !errors.Is(err, errBoom) {
		t.Errorf("ListSchemaVersions: %v", err)
	}
	if _, err := srv.DeleteSchema(ctx, &flowpipev1.DeleteSchemaRequest{SchemaId: "x"}); !errors.Is(err, errBoom) {
		t.Errorf("DeleteSchema: %v", err)
	}
}
