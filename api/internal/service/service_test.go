package service

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"

	"go.etcd.io/etcd/api/v3/v3rpc/rpctypes"
	clientv3 "go.etcd.io/etcd/client/v3"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/hurdad/flow-pipe/api/internal/model"
	"github.com/hurdad/flow-pipe/api/internal/store"
	flowpipev1 "github.com/hurdad/flow-pipe/gen/go/flowpipe/v1"
	"github.com/hurdad/flow-pipe/pkg/flow/validate"
)

var errBoom = errors.New("boom")

// fakeStore records the arguments it was called with and returns canned values.
type fakeStore struct {
	err error

	gotName     string
	gotSpec     *flowpipev1.FlowSpec
	gotVersion  uint64
	gotExpected *uint64
	gotPageSize int
	gotToken    string
	nextToken   string
	versions    []*flowpipev1.FlowVersionSummary
	pingErr     error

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

func (f *fakeStore) UpdateFlow(_ context.Context, name string, s *flowpipev1.FlowSpec, expected *uint64) (*flowpipev1.Flow, error) {
	f.gotName, f.gotSpec, f.gotExpected = name, s, expected
	return f.flow, f.err
}

func (f *fakeStore) GetFlow(_ context.Context, name string) (*flowpipev1.Flow, error) {
	f.gotName = name
	return f.flow, f.err
}

func (f *fakeStore) ListFlows(_ context.Context, pageSize int, token string) ([]*flowpipev1.Flow, string, error) {
	f.gotPageSize, f.gotToken = pageSize, token
	return f.flows, f.nextToken, f.err
}

func (f *fakeStore) ListFlowVersions(_ context.Context, name string) ([]*flowpipev1.FlowVersionSummary, error) {
	f.gotName = name
	return f.versions, f.err
}

func (f *fakeStore) Ping(context.Context) error {
	return f.pingErr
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

func (f *fakeStore) ListSchemaVersions(_ context.Context, id string, pageSize int, token string) ([]*model.SchemaDefinition, string, error) {
	f.gotSchemaID, f.gotPageSize, f.gotToken = id, pageSize, token
	return f.schemas, f.nextToken, f.err
}

func (f *fakeStore) DeleteSchema(_ context.Context, id string) error {
	f.gotSchemaID = id
	return f.err
}

// validSpec returns a minimal spec that passes normalize+validate.
func validSpec(name string) *flowpipev1.FlowSpec {
	return &flowpipev1.FlowSpec{
		Name:   name,
		Stages: []*flowpipev1.StageSpec{{Name: "s", Type: "noop", Threads: 1}},
	}
}

func TestFlowServerDelegatesToStore(t *testing.T) {
	ctx := context.Background()
	want := &flowpipev1.Flow{Name: "f", Version: 3}
	st := &fakeStore{flow: want, status: &flowpipev1.FlowStatus{Message: "running"}}
	srv := NewFlowServer(st)

	spec := validSpec("f")
	if got, err := srv.CreateFlow(ctx, &flowpipev1.CreateFlowRequest{Spec: spec}); err != nil || got != want || st.gotSpec.GetName() != "f" || st.gotSpec == spec {
		t.Fatalf("CreateFlow = %v, %v (spec passed %v)", got, err, st.gotSpec)
	}

	// The update spec name is irrelevant: the request name wins.
	upd := validSpec("ignored")
	upd.Version = 9
	if got, err := srv.UpdateFlow(ctx, &flowpipev1.UpdateFlowRequest{Name: "f", Spec: upd}); err != nil || got != want || st.gotName != "f" || st.gotSpec.GetName() != "f" || st.gotExpected != nil {
		t.Fatalf("UpdateFlow = %v, %v", got, err)
	}
	if upd.GetName() != "ignored" {
		t.Fatalf("UpdateFlow validation must not mutate the request spec, name is %q", upd.GetName())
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

// Every RPC that takes a flow name must reject unsafe names before the store
// sees them: ".." used to resolve to the etcd root and DeleteFlow wiped
// every flow and schema.
func TestFlowServerRejectsInvalidNames(t *testing.T) {
	ctx := context.Background()
	st := &fakeStore{}
	srv := NewFlowServer(st)

	for _, name := range []string{"", ".", "..", "../schemas/x", "a/b", "Orders", "a_b"} {
		calls := map[string]error{}
		_, calls["Create"] = srv.CreateFlow(ctx, &flowpipev1.CreateFlowRequest{Spec: validSpec(name)})
		_, calls["Update"] = srv.UpdateFlow(ctx, &flowpipev1.UpdateFlowRequest{Name: name, Spec: validSpec("ok")})
		_, calls["Get"] = srv.GetFlow(ctx, &flowpipev1.GetFlowRequest{Name: name})
		_, calls["Delete"] = srv.DeleteFlow(ctx, &flowpipev1.DeleteFlowRequest{Name: name})
		_, calls["Status"] = srv.GetFlowStatus(ctx, &flowpipev1.GetFlowStatusRequest{Name: name})
		_, calls["Rollback"] = srv.RollbackFlow(ctx, &flowpipev1.RollbackFlowRequest{Name: name, Version: 1})
		for rpc, err := range calls {
			if status.Code(err) != codes.InvalidArgument {
				t.Errorf("%s(%q): got %v, want InvalidArgument", rpc, name, err)
			}
		}
	}
	if st.gotName != "" || st.gotSpec != nil {
		t.Fatalf("invalid requests reached the store: name=%q spec=%v", st.gotName, st.gotSpec)
	}
}

func TestFlowServerValidatesSpec(t *testing.T) {
	ctx := context.Background()
	st := &fakeStore{}
	srv := NewFlowServer(st)

	noStages := &flowpipev1.FlowSpec{Name: "f"}
	badQueue := validSpec("f")
	missing := "missing"
	badQueue.Stages[0].InputQueue = &missing

	cases := map[string]error{}
	_, cases["create nil spec"] = srv.CreateFlow(ctx, &flowpipev1.CreateFlowRequest{})
	_, cases["create no stages"] = srv.CreateFlow(ctx, &flowpipev1.CreateFlowRequest{Spec: noStages})
	_, cases["create unknown queue"] = srv.CreateFlow(ctx, &flowpipev1.CreateFlowRequest{Spec: badQueue})
	_, cases["update nil spec"] = srv.UpdateFlow(ctx, &flowpipev1.UpdateFlowRequest{Name: "f"})
	_, cases["update no stages"] = srv.UpdateFlow(ctx, &flowpipev1.UpdateFlowRequest{Name: "f", Spec: noStages})
	_, cases["rollback version 0"] = srv.RollbackFlow(ctx, &flowpipev1.RollbackFlowRequest{Name: "f"})
	for label, err := range cases {
		if status.Code(err) != codes.InvalidArgument {
			t.Errorf("%s: got %v, want InvalidArgument", label, err)
		}
	}
	if st.gotSpec != nil || st.gotName != "" {
		t.Fatal("invalid specs reached the store")
	}
}

func TestErrorMapping(t *testing.T) {
	ctx := context.Background()
	cases := []struct {
		err     error
		want    codes.Code
		message string // expected message; "" = the error's own text
	}{
		{fmt.Errorf("flow %q %w", "x", store.ErrNotFound), codes.NotFound, ""},
		{fmt.Errorf("flow %q %w", "x", store.ErrConflict), codes.Aborted, ""},
		{fmt.Errorf("flow %q %w", "x", store.ErrAlreadyExists), codes.AlreadyExists, ""},
		{fmt.Errorf("%w: schema missing", store.ErrFailedPrecondition), codes.FailedPrecondition, ""},
		{fmt.Errorf("%w: flow %q", store.ErrInvalidName, ".."), codes.InvalidArgument, ""},
		{fmt.Errorf("%w: invalid page token", store.ErrInvalidArgument), codes.InvalidArgument, ""},
		{&validate.Error{Field: "name", Message: "bad"}, codes.InvalidArgument, ""},
		{fmt.Errorf("get: %w", context.DeadlineExceeded), codes.DeadlineExceeded, "request deadline exceeded"},
		{context.Canceled, codes.Canceled, "request canceled"},
		{clientv3.ErrNoAvailableEndpoints, codes.Unavailable, "storage unavailable"},
		// etcd server errors as the client returns them.
		{rpctypes.ErrNoLeader, codes.Unavailable, "storage unavailable"},
		{rpctypes.ErrTimeout, codes.Unavailable, "storage unavailable"},
		{status.Error(codes.Unavailable, "dial tcp 10.0.0.1:2379: connection refused"), codes.Unavailable, "storage unavailable"},
		{status.Error(codes.DeadlineExceeded, "etcd deadline"), codes.DeadlineExceeded, "request deadline exceeded"},
		{status.Error(codes.Canceled, "etcd canceled"), codes.Canceled, "request canceled"},
		// Anything else is Internal with a generic message: no leaking of
		// etcd details (e.g. its own InvalidArgument for an oversized txn).
		{rpctypes.ErrTooManyOps, codes.Internal, "internal error"},
		{status.Error(codes.PermissionDenied, "etcd auth"), codes.Internal, "internal error"},
		{errBoom, codes.Internal, "internal error"},
	}
	for _, tc := range cases {
		got := toStatus(ctx, tc.err)
		st, _ := status.FromError(got)
		want := tc.message
		if want == "" {
			want = tc.err.Error()
		}
		if st.Code() != tc.want || st.Message() != want {
			t.Errorf("toStatus(%v) = %v %q, want %v %q", tc.err, st.Code(), st.Message(), tc.want, want)
		}
	}
	if toStatus(ctx, nil) != nil {
		t.Error("toStatus(nil) != nil")
	}

	// End to end through the service.
	srv := NewFlowServer(&fakeStore{err: fmt.Errorf("flow %q %w", "x", store.ErrNotFound)})
	if _, err := srv.UpdateFlow(ctx, &flowpipev1.UpdateFlowRequest{Name: "x", Spec: validSpec("x")}); status.Code(err) != codes.NotFound {
		t.Errorf("UpdateFlow on a missing flow: got %v, want NotFound", err)
	}
	srv = NewFlowServer(&fakeStore{err: fmt.Errorf("flow %q %w", "x", store.ErrConflict)})
	if _, err := srv.RollbackFlow(ctx, &flowpipev1.RollbackFlowRequest{Name: "x", Version: 1}); status.Code(err) != codes.Aborted {
		t.Errorf("RollbackFlow conflict: got %v, want Aborted", err)
	}
}

func TestFlowServerListFlowsSummarises(t *testing.T) {
	st := &fakeStore{flows: []*flowpipev1.Flow{
		{Name: "a", Status: &flowpipev1.FlowStatus{State: flowpipev1.FlowState_FLOW_STATE_RUNNING}},
		nil, // skipped
		{Name: "b"},
	}}
	st.nextToken = "next"
	resp, err := NewFlowServer(st).ListFlows(context.Background(), &flowpipev1.ListFlowsRequest{PageToken: "tok"})
	if err != nil {
		t.Fatalf("ListFlows: %v", err)
	}
	if resp.NextPageToken != "next" || st.gotToken != "tok" || st.gotPageSize != defaultPageSize {
		t.Fatalf("pagination: next=%q token=%q size=%d", resp.NextPageToken, st.gotToken, st.gotPageSize)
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

	// Unknown store errors surface as Internal without their detail.
	calls := map[string]error{}
	_, calls["ListFlows"] = srv.ListFlows(ctx, &flowpipev1.ListFlowsRequest{})
	_, calls["DeleteFlow"] = srv.DeleteFlow(ctx, &flowpipev1.DeleteFlowRequest{Name: "x"})
	_, calls["GetFlow"] = srv.GetFlow(ctx, &flowpipev1.GetFlowRequest{Name: "x"})
	_, calls["ListFlowVersions"] = srv.ListFlowVersions(ctx, &flowpipev1.ListFlowVersionsRequest{Name: "x"})
	_, calls["GetFlowStatus"] = srv.GetFlowStatus(ctx, &flowpipev1.GetFlowStatusRequest{Name: "x"})
	for rpc, err := range calls {
		if status.Code(err) != codes.Internal || strings.Contains(err.Error(), "boom") {
			t.Errorf("%s: %v", rpc, err)
		}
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

	// A request without a schema is rejected before reaching the store.
	st.gotSchema = nil
	if _, err := srv.CreateSchema(ctx, &flowpipev1.CreateSchemaRequest{}); status.Code(err) != codes.InvalidArgument || st.gotSchema != nil {
		t.Fatalf("CreateSchema(nil): err=%v schema=%v", err, st.gotSchema)
	}

	got, err := srv.GetSchema(ctx, &flowpipev1.GetSchemaRequest{SchemaId: "orders", Version: 2})
	if err != nil || got.GetVersion() != 2 || st.gotSchemaID != "orders" || st.gotSchemaVersion != 2 {
		t.Fatalf("GetSchema = %v, %v", got, err)
	}

	st.nextToken = "more"
	list, err := srv.ListSchemaVersions(ctx, &flowpipev1.ListSchemaVersionsRequest{SchemaId: "orders", PageSize: 5000, PageToken: "t"})
	if err != nil || len(list.Schemas) != 2 || list.Schemas[0].GetSchemaId() != "orders" || list.Schemas[1] != nil {
		t.Fatalf("ListSchemaVersions = %v, %v", list, err)
	}
	if list.NextPageToken != "more" || st.gotPageSize != maxPageSize || st.gotToken != "t" {
		t.Fatalf("pagination: next=%q size=%d token=%q", list.NextPageToken, st.gotPageSize, st.gotToken)
	}
	st.nextToken = ""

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

	in := &flowpipev1.SchemaDefinition{SchemaId: "x", Format: flowpipev1.InMemorySchemaFormat_IN_MEMORY_SCHEMA_FORMAT_JSON, RawSchema: []byte(`{}`)}
	calls := map[string]error{}
	_, calls["CreateSchema"] = srv.CreateSchema(ctx, &flowpipev1.CreateSchemaRequest{Schema: in})
	_, calls["GetSchema"] = srv.GetSchema(ctx, &flowpipev1.GetSchemaRequest{SchemaId: "x"})
	_, calls["ListSchemaVersions"] = srv.ListSchemaVersions(ctx, &flowpipev1.ListSchemaVersionsRequest{SchemaId: "x"})
	_, calls["DeleteSchema"] = srv.DeleteSchema(ctx, &flowpipev1.DeleteSchemaRequest{SchemaId: "x"})
	for rpc, err := range calls {
		if status.Code(err) != codes.Internal || strings.Contains(err.Error(), "boom") {
			t.Errorf("%s: %v", rpc, err)
		}
	}
}

func TestSchemaRegistryServerRejectsInvalidRequests(t *testing.T) {
	ctx := context.Background()
	st := &fakeStore{}
	srv := NewSchemaRegistryServer(st)
	json := flowpipev1.InMemorySchemaFormat_IN_MEMORY_SCHEMA_FORMAT_JSON

	for _, id := range []string{"", ".", "..", "../flows/x", "a/b"} {
		calls := map[string]error{}
		_, calls["Create"] = srv.CreateSchema(ctx, &flowpipev1.CreateSchemaRequest{Schema: &flowpipev1.SchemaDefinition{SchemaId: id, Format: json, RawSchema: []byte("{}")}})
		_, calls["Get"] = srv.GetSchema(ctx, &flowpipev1.GetSchemaRequest{SchemaId: id})
		_, calls["List"] = srv.ListSchemaVersions(ctx, &flowpipev1.ListSchemaVersionsRequest{SchemaId: id})
		_, calls["Delete"] = srv.DeleteSchema(ctx, &flowpipev1.DeleteSchemaRequest{SchemaId: id})
		for rpc, err := range calls {
			if status.Code(err) != codes.InvalidArgument {
				t.Errorf("%s(%q): got %v, want InvalidArgument", rpc, id, err)
			}
		}
	}

	if _, err := srv.CreateSchema(ctx, &flowpipev1.CreateSchemaRequest{Schema: &flowpipev1.SchemaDefinition{SchemaId: "s", RawSchema: []byte("{}")}}); status.Code(err) != codes.InvalidArgument {
		t.Errorf("missing format: %v", err)
	}
	if _, err := srv.CreateSchema(ctx, &flowpipev1.CreateSchemaRequest{Schema: &flowpipev1.SchemaDefinition{SchemaId: "s", Format: json}}); status.Code(err) != codes.InvalidArgument {
		t.Errorf("missing payload: %v", err)
	}
	if st.gotSchema != nil || st.gotSchemaID != "" {
		t.Fatal("invalid requests reached the store")
	}

	// Ids used by the sample flows stay valid.
	if _, err := srv.GetSchema(ctx, &flowpipev1.GetSchemaRequest{SchemaId: "trade_normalized"}); err != nil {
		t.Errorf("GetSchema(trade_normalized): %v", err)
	}
}

// The stored spec is the normalized one that was validated, not the raw
// request (which must not be mutated).
func TestFlowServerStoresNormalizedSpec(t *testing.T) {
	ctx := context.Background()
	st := &fakeStore{flow: &flowpipev1.Flow{Name: "f"}}
	srv := NewFlowServer(st)

	q := "q"
	raw := &flowpipev1.FlowSpec{
		Name:   "f",
		Queues: []*flowpipev1.QueueSpec{{Name: q}}, // capacity defaulted by normalize
		Stages: []*flowpipev1.StageSpec{
			{Name: "z-src", Type: "noop", Threads: 1, OutputQueue: &q},
			{Name: "a-sink", Type: "noop", Threads: 1, InputQueue: &q},
		},
	}
	check := func(label string) {
		t.Helper()
		if st.gotSpec.GetQueues()[0].GetCapacity() != 128 || st.gotSpec.GetStages()[0].GetName() != "a-sink" {
			t.Fatalf("%s stored a non-normalized spec: %v", label, st.gotSpec)
		}
		if raw.Queues[0].Capacity != 0 || raw.Stages[0].Name != "z-src" {
			t.Fatalf("%s mutated the request spec: %v", label, raw)
		}
	}

	if _, err := srv.CreateFlow(ctx, &flowpipev1.CreateFlowRequest{Spec: raw}); err != nil {
		t.Fatalf("CreateFlow: %v", err)
	}
	check("CreateFlow")

	expected := uint64(4)
	if _, err := srv.UpdateFlow(ctx, &flowpipev1.UpdateFlowRequest{Name: "f", Spec: raw, ExpectedVersion: &expected}); err != nil {
		t.Fatalf("UpdateFlow: %v", err)
	}
	check("UpdateFlow")
	if st.gotExpected == nil || *st.gotExpected != 4 {
		t.Fatalf("expected_version not passed to the store: %v", st.gotExpected)
	}
}

func TestFlowServerListFlowVersions(t *testing.T) {
	ctx := context.Background()
	versions := []*flowpipev1.FlowVersionSummary{{Version: 2}, {Version: 1, Active: true}}
	st := &fakeStore{versions: versions}
	srv := NewFlowServer(st)

	resp, err := srv.ListFlowVersions(ctx, &flowpipev1.ListFlowVersionsRequest{Name: "f"})
	if err != nil || len(resp.Versions) != 2 || !resp.Versions[1].Active || st.gotName != "f" {
		t.Fatalf("ListFlowVersions = %v, %v", resp, err)
	}
	if _, err := srv.ListFlowVersions(ctx, &flowpipev1.ListFlowVersionsRequest{Name: ".."}); status.Code(err) != codes.InvalidArgument {
		t.Fatalf("invalid name: %v", err)
	}
	st.err = fmt.Errorf("flow %q %w", "g", store.ErrNotFound)
	if _, err := srv.ListFlowVersions(ctx, &flowpipev1.ListFlowVersionsRequest{Name: "g"}); status.Code(err) != codes.NotFound {
		t.Fatalf("missing flow: %v", err)
	}
}

func TestPageSize(t *testing.T) {
	cases := map[uint32]int{0: defaultPageSize, 1: 1, 100: 100, 1000: 1000, 1001: maxPageSize, 1 << 31: maxPageSize}
	for in, want := range cases {
		if got := pageSize(in); got != want {
			t.Errorf("pageSize(%d) = %d, want %d", in, got, want)
		}
	}
}
