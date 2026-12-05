package store

import (
	"context"
	"strings"
	"testing"
	"time"

	flowpipev1 "github.com/hurdad/flow-pipe/gen/go/flowpipe/v1"
	clientv3 "go.etcd.io/etcd/client/v3"
	"google.golang.org/protobuf/proto"
)

// newTestStore starts an embedded etcd server and returns a store backed by it.
func newTestStore(t *testing.T) *EtcdStore {
	t.Helper()

	clientURL, peerURL := newEtcdURLs(t)
	etcd := startEmbeddedEtcd(t, clientURL, peerURL)
	t.Cleanup(etcd.Close)

	st, err := NewEtcd([]string{clientURL.String()})
	if err != nil {
		t.Fatalf("NewEtcd: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })
	return st
}

// newClosedStore returns a store whose client has already been closed, so every
// etcd call fails. Used to exercise error paths without a broken server.
func newClosedStore(t *testing.T) *EtcdStore {
	t.Helper()

	cli, err := clientv3.New(clientv3.Config{
		Endpoints:   []string{"127.0.0.1:1"},
		DialTimeout: time.Second,
	})
	if err != nil {
		t.Fatalf("create etcd client: %v", err)
	}
	_ = cli.Close()
	return &EtcdStore{cli: cli}
}

func spec(name string, queues ...string) *flowpipev1.FlowSpec {
	s := &flowpipev1.FlowSpec{Name: name}
	for _, q := range queues {
		s.Queues = append(s.Queues, &flowpipev1.QueueSpec{Name: q})
	}
	return s
}

func TestFlowLifecycle(t *testing.T) {
	st := newTestStore(t)
	ctx := context.Background()

	created, err := st.CreateFlow(ctx, spec("orders", "q1"))
	if err != nil {
		t.Fatalf("CreateFlow: %v", err)
	}
	if created.Version != 1 || created.Spec.GetVersion() != 1 || created.Name != "orders" {
		t.Fatalf("unexpected created flow: %+v", created)
	}

	updated, err := st.UpdateFlow(ctx, "orders", spec("ignored", "q1", "q2"), nil)
	if err != nil {
		t.Fatalf("UpdateFlow: %v", err)
	}
	if updated.Version != 2 {
		t.Fatalf("expected version 2, got %d", updated.Version)
	}
	if updated.Spec.GetName() != "orders" {
		t.Fatalf("UpdateFlow must force the spec name to the path name, got %q", updated.Spec.GetName())
	}

	got, err := st.GetFlow(ctx, "orders")
	if err != nil {
		t.Fatalf("GetFlow: %v", err)
	}
	if got.Version != 2 || len(got.Spec.GetQueues()) != 2 {
		t.Fatalf("GetFlow returned %+v", got)
	}
	if got.Status != nil {
		t.Fatalf("expected no status before the controller writes one, got %+v", got.Status)
	}

	// The controller owns the status key; write one directly and read it back.
	statusBytes, err := proto.Marshal(&flowpipev1.FlowStatus{
		State:   flowpipev1.FlowState_FLOW_STATE_RUNNING,
		Message: "ok",
	})
	if err != nil {
		t.Fatalf("marshal status: %v", err)
	}
	if _, err := st.cli.Put(ctx, statusKey("orders"), string(statusBytes)); err != nil {
		t.Fatalf("put status: %v", err)
	}
	status, err := st.GetFlowStatus(ctx, "orders")
	if err != nil || status.GetState() != flowpipev1.FlowState_FLOW_STATE_RUNNING || status.GetMessage() != "ok" {
		t.Fatalf("GetFlowStatus = %+v, %v", status, err)
	}

	rolled, err := st.RollbackFlow(ctx, "orders", 1)
	if err != nil {
		t.Fatalf("RollbackFlow: %v", err)
	}
	if rolled.Version != 1 || len(rolled.Spec.GetQueues()) != 1 || rolled.Status.GetMessage() != "ok" {
		t.Fatalf("RollbackFlow returned %+v", rolled)
	}

	if _, err := st.RollbackFlow(ctx, "orders", 99); err == nil || !strings.Contains(err.Error(), "does not exist") {
		t.Fatalf("expected missing-version error, got %v", err)
	}

	// A second flow whose name has the first as a prefix must not be touched
	// by deleting the first.
	if _, err := st.CreateFlow(ctx, spec("orders-archive", "q")); err != nil {
		t.Fatalf("CreateFlow orders-archive: %v", err)
	}

	flows, _, err := st.ListFlows(ctx, 0, "")
	if err != nil {
		t.Fatalf("ListFlows: %v", err)
	}
	if len(flows) != 2 {
		t.Fatalf("expected 2 flows, got %d", len(flows))
	}

	if err := st.DeleteFlow(ctx, "orders"); err != nil {
		t.Fatalf("DeleteFlow: %v", err)
	}
	if _, err := st.GetFlow(ctx, "orders"); err == nil || !strings.Contains(err.Error(), "not found") {
		t.Fatalf("expected not found after delete, got %v", err)
	}
	if _, err := st.GetFlow(ctx, "orders-archive"); err != nil {
		t.Fatalf("deleting %q removed %q too: %v", "orders", "orders-archive", err)
	}
}

func TestCreateFlowValidation(t *testing.T) {
	st := newClosedStore(t)
	ctx := context.Background()

	if _, err := st.CreateFlow(ctx, nil); err == nil {
		t.Fatal("expected error for nil spec")
	}
	if _, err := st.CreateFlow(ctx, &flowpipev1.FlowSpec{}); err == nil {
		t.Fatal("expected error for empty name")
	}
	if _, err := st.UpdateFlow(ctx, "x", nil, nil); err == nil {
		t.Fatal("expected error for nil update spec")
	}
}

func TestFlowCorruptData(t *testing.T) {
	st := newTestStore(t)
	ctx := context.Background()

	// Non-numeric active version.
	if _, err := st.cli.Put(ctx, activeKey("bad"), "not-a-number"); err != nil {
		t.Fatalf("put: %v", err)
	}
	if _, err := st.CreateFlow(ctx, spec("bad")); err == nil || !strings.Contains(err.Error(), "invalid active version") {
		t.Fatalf("CreateFlow: expected invalid active version, got %v", err)
	}
	if _, err := st.GetFlow(ctx, "bad"); err == nil || !strings.Contains(err.Error(), "invalid active version") {
		t.Fatalf("GetFlow: expected invalid active version, got %v", err)
	}

	// Active version points at a spec that does not exist.
	if _, err := st.cli.Put(ctx, activeKey("dangling"), "3"); err != nil {
		t.Fatalf("put: %v", err)
	}
	if _, err := st.GetFlow(ctx, "dangling"); err == nil || !strings.Contains(err.Error(), "spec missing") {
		t.Fatalf("expected spec missing, got %v", err)
	}

	// Spec bytes that are not a FlowSpec.
	if _, err := st.cli.Put(ctx, activeKey("garbled"), "1"); err != nil {
		t.Fatalf("put: %v", err)
	}
	if _, err := st.cli.Put(ctx, versionSpecKey("garbled", 1), "\xff\xff\xff"); err != nil {
		t.Fatalf("put: %v", err)
	}
	if _, err := st.GetFlow(ctx, "garbled"); err == nil {
		t.Fatal("expected unmarshal error for garbled spec")
	}

	// Status bytes that are not a FlowStatus.
	if _, err := st.cli.Put(ctx, statusKey("garbled"), "\xff\xff\xff"); err != nil {
		t.Fatalf("put: %v", err)
	}
	if _, err := st.GetFlowStatus(ctx, "garbled"); err == nil {
		t.Fatal("expected unmarshal error for garbled status")
	}

	// ListFlows skips flows whose active pointer is unusable rather than
	// failing. It no longer decodes specs, so "garbled" (valid pointer,
	// undecodable spec and status) is listed, with no status.
	if _, err := st.CreateFlow(ctx, spec("good")); err != nil {
		t.Fatalf("CreateFlow good: %v", err)
	}
	flows, _, err := st.ListFlows(ctx, 0, "")
	if err != nil {
		t.Fatalf("ListFlows: %v", err)
	}
	if len(flows) != 2 || flows[0].Name != "garbled" || flows[0].Status != nil || flows[1].Name != "good" {
		t.Fatalf("expected garbled and good, got %v", flows)
	}
}

func TestFlowStoreErrorsFromEtcd(t *testing.T) {
	st := newClosedStore(t)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	if _, err := st.CreateFlow(ctx, spec("x")); err == nil {
		t.Error("CreateFlow: expected error")
	}
	if _, err := st.GetFlow(ctx, "x"); err == nil {
		t.Error("GetFlow: expected error")
	}
	if _, _, err := st.ListFlows(ctx, 0, ""); err == nil {
		t.Error("ListFlows: expected error")
	}
	if err := st.DeleteFlow(ctx, "x"); err == nil {
		t.Error("DeleteFlow: expected error")
	}
	if _, err := st.RollbackFlow(ctx, "x", 1); err == nil {
		t.Error("RollbackFlow: expected error")
	}
	// Read failures are reported, not mistaken for "no status yet".
	if status, err := st.GetFlowStatus(ctx, "x"); status != nil || err == nil {
		t.Errorf("GetFlowStatus: expected an error, got (%v, %v)", status, err)
	}
	if _, err := st.ListFlowVersions(ctx, "x"); err == nil {
		t.Error("ListFlowVersions: expected error")
	}
	if err := st.Ping(ctx); err == nil {
		t.Error("Ping: expected error")
	}
}

func TestKeyLayout(t *testing.T) {
	// The controller reads these keys; the layout is part of the contract.
	cases := map[string]string{
		flowPrefix("f"):          "/flowpipe/flows/f",
		activeKey("f"):           "/flowpipe/flows/f/active",
		statusKey("f"):           "/flowpipe/flows/f/status",
		versionSpecKey("f", 7):   "/flowpipe/flows/f/versions/7/spec",
		versionsPrefix("f"):      "/flowpipe/flows/f/versions/",
		schemaActiveKey("s"):     "/flowpipe/schemas/s/active",
		schemaVersionKey("s", 3): "/flowpipe/schemas/s/versions/3",
	}
	for got, want := range cases {
		if got != want {
			t.Errorf("got %q, want %q", got, want)
		}
	}
}
