package store

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"

	flowpipev1 "github.com/hurdad/flow-pipe/gen/go/flowpipe/v1"
	"google.golang.org/protobuf/proto"
)

// Rolling back and then updating must not overwrite an existing version:
// the next version is past the highest one ever written, not active+1.
func TestRollbackThenUpdateKeepsHistory(t *testing.T) {
	st := newTestStore(t)
	ctx := context.Background()

	if _, err := st.CreateFlow(ctx, spec("orders", "v1")); err != nil {
		t.Fatalf("CreateFlow: %v", err)
	}
	if _, err := st.UpdateFlow(ctx, "orders", spec("orders", "v2"), nil); err != nil {
		t.Fatalf("UpdateFlow: %v", err)
	}
	if _, err := st.RollbackFlow(ctx, "orders", 1); err != nil {
		t.Fatalf("RollbackFlow: %v", err)
	}
	v3, err := st.UpdateFlow(ctx, "orders", spec("orders", "v3"), nil)
	if err != nil {
		t.Fatalf("UpdateFlow after rollback: %v", err)
	}
	if v3.Version != 3 {
		t.Fatalf("expected version 3 after rollback+update, got %d", v3.Version)
	}

	// Version 2 is intact and can still be rolled back to.
	v2, err := st.RollbackFlow(ctx, "orders", 2)
	if err != nil {
		t.Fatalf("RollbackFlow to 2: %v", err)
	}
	if v2.Version != 2 || v2.Spec.GetQueues()[0].GetName() != "v2" {
		t.Fatalf("version 2 was overwritten: %+v", v2)
	}
	got, err := st.GetFlow(ctx, "orders")
	if err != nil || got.Version != 2 {
		t.Fatalf("GetFlow after rollback = %+v, %v", got, err)
	}
}

// The version-create txn refuses to overwrite an existing spec key even if it
// is not visible to the max-version scan (e.g. written by a racing writer).
func TestCreateVersionNeverOverwritesSpec(t *testing.T) {
	st := newTestStore(t)
	ctx := context.Background()

	if _, err := st.CreateFlow(ctx, spec("f", "q")); err != nil {
		t.Fatalf("CreateFlow: %v", err)
	}
	// Simulate a concurrent writer: version 2 appears, active unchanged.
	// The scan sees it, so the next version must be 3.
	if _, err := st.cli.Put(ctx, versionSpecKey("f", 2), "x"); err != nil {
		t.Fatalf("put: %v", err)
	}
	updated, err := st.UpdateFlow(ctx, "f", spec("f", "q"), nil)
	if err != nil || updated.Version != 3 {
		t.Fatalf("UpdateFlow = %+v, %v; want version 3", updated, err)
	}
	resp, err := st.cli.Get(ctx, versionSpecKey("f", 2))
	if err != nil || string(resp.Kvs[0].Value) != "x" {
		t.Fatalf("version 2 overwritten: %v %v", resp, err)
	}
}

func TestUpdateMissingFlowIsNotFound(t *testing.T) {
	st := newTestStore(t)
	ctx := context.Background()

	if _, err := st.UpdateFlow(ctx, "nope", spec("nope"), nil); !errors.Is(err, ErrNotFound) {
		t.Fatalf("UpdateFlow on a missing flow: got %v, want ErrNotFound", err)
	}
	if _, err := st.GetFlow(ctx, "nope"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("GetFlow: got %v, want ErrNotFound", err)
	}
	if _, err := st.RollbackFlow(ctx, "nope", 1); !errors.Is(err, ErrNotFound) {
		t.Fatalf("RollbackFlow: got %v, want ErrNotFound", err)
	}
	if _, err := st.CreateFlow(ctx, spec("yes")); err != nil {
		t.Fatalf("CreateFlow: %v", err)
	}
	if _, err := st.RollbackFlow(ctx, "yes", 7); !errors.Is(err, ErrNotFound) || !strings.Contains(err.Error(), "does not exist") {
		t.Fatalf("RollbackFlow to a missing version: got %v", err)
	}
}

// Rollback must fail cleanly when the active pointer moves (or the flow is
// deleted) between its read and its write. The race is forced with a test
// hook that runs between the store's read and its transaction.
func TestRollbackCompareFailures(t *testing.T) {
	st := newTestStore(t)
	ctx := context.Background()

	if _, err := st.CreateFlow(ctx, spec("f", "q")); err != nil {
		t.Fatalf("CreateFlow: %v", err)
	}
	if _, err := st.UpdateFlow(ctx, "f", spec("f", "q"), nil); err != nil {
		t.Fatalf("UpdateFlow: %v", err)
	}

	cases := []struct {
		name   string
		mutate func()
		want   error
		substr string
	}{
		{"pointer moved", func() {
			_, _ = st.cli.Put(ctx, activeKey("f"), "2")
		}, ErrConflict, "modified concurrently"},
		{"flow deleted", func() {
			_ = st.DeleteFlow(ctx, "f")
		}, ErrNotFound, "deleted concurrently"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rollbackRaceHook = tc.mutate
			defer func() { rollbackRaceHook = nil }()
			_, err := st.RollbackFlow(ctx, "f", 1)
			if !errors.Is(err, tc.want) || !strings.Contains(err.Error(), tc.substr) {
				t.Fatalf("got %v, want %v (%q)", err, tc.want, tc.substr)
			}
		})
	}
}

func TestUpdateConflict(t *testing.T) {
	st := newTestStore(t)
	ctx := context.Background()

	if _, err := st.CreateFlow(ctx, spec("f", "q")); err != nil {
		t.Fatalf("CreateFlow: %v", err)
	}
	createRaceHook = func() { _, _ = st.cli.Put(ctx, activeKey("f"), "1") }
	defer func() { createRaceHook = nil }()
	if _, err := st.UpdateFlow(ctx, "f", spec("f", "q"), nil); !errors.Is(err, ErrConflict) {
		t.Fatalf("UpdateFlow with a racing writer: got %v, want ErrConflict", err)
	}
}

func TestStoreRejectsUnsafeNames(t *testing.T) {
	st := newTestStore(t)
	ctx := context.Background()

	if _, err := st.CreateFlow(ctx, spec("keep", "q")); err != nil {
		t.Fatalf("CreateFlow: %v", err)
	}
	if _, err := st.CreateSchema(ctx, jsonSchema("keep")); err != nil {
		t.Fatalf("CreateSchema: %v", err)
	}

	for _, name := range []string{"", ".", "..", "../schemas/keep", "a/b"} {
		checks := map[string]error{
			"DeleteFlow":   st.DeleteFlow(ctx, name),
			"DeleteSchema": st.DeleteSchema(ctx, name),
		}
		_, checks["GetFlow"] = st.GetFlow(ctx, name)
		_, checks["UpdateFlow"] = st.UpdateFlow(ctx, name, spec(name), nil)
		_, checks["GetFlowStatus"] = st.GetFlowStatus(ctx, name)
		_, checks["RollbackFlow"] = st.RollbackFlow(ctx, name, 1)
		_, checks["GetSchema"] = st.GetSchema(ctx, name, 1)
		_, _, checks["ListSchemaVersions"] = st.ListSchemaVersions(ctx, name, 0, "")
		_, checks["ListFlowVersions"] = st.ListFlowVersions(ctx, name)
		_, checks["CreateSchema"] = st.CreateSchema(ctx, jsonSchema(name))
		if name != "" {
			_, checks["CreateFlow"] = st.CreateFlow(ctx, spec(name))
		}
		for op, err := range checks {
			if err == nil {
				t.Errorf("%s(%q): expected an error", op, name)
			} else if name != "" && !errors.Is(err, ErrInvalidName) {
				t.Errorf("%s(%q): got %v, want ErrInvalidName", op, name, err)
			}
		}
	}

	// Nothing was deleted.
	if _, err := st.GetFlow(ctx, "keep"); err != nil {
		t.Fatalf("flow wiped: %v", err)
	}
	if _, err := st.GetSchema(ctx, "keep", 0); err != nil {
		t.Fatalf("schema wiped: %v", err)
	}
}

func TestListFlowsSummaries(t *testing.T) {
	st := newTestStore(t)
	ctx := context.Background()

	// More flows than one batch, to exercise batching.
	n := listFlowsBatch + 3
	for i := 0; i < n; i++ {
		name := fmt.Sprintf("flow-%03d", i)
		if _, err := st.CreateFlow(ctx, spec(name, "q")); err != nil {
			t.Fatalf("CreateFlow %s: %v", name, err)
		}
	}
	if _, err := st.UpdateFlow(ctx, "flow-000", spec("flow-000", "q", "r"), nil); err != nil {
		t.Fatalf("UpdateFlow: %v", err)
	}
	statusBytes, _ := proto.Marshal(&flowpipev1.FlowStatus{State: flowpipev1.FlowState_FLOW_STATE_RUNNING})
	if _, err := st.cli.Put(ctx, statusKey("flow-001"), string(statusBytes)); err != nil {
		t.Fatalf("put status: %v", err)
	}

	flows, _, err := st.ListFlows(ctx, 0, "")
	if err != nil {
		t.Fatalf("ListFlows: %v", err)
	}
	if len(flows) != n {
		t.Fatalf("expected %d flows, got %d", n, len(flows))
	}
	if flows[0].Name != "flow-000" || flows[0].Version != 2 {
		t.Fatalf("flow-000 = %+v", flows[0])
	}
	if flows[1].Status.GetState() != flowpipev1.FlowState_FLOW_STATE_RUNNING {
		t.Fatalf("flow-001 status = %+v", flows[1].Status)
	}
	if flows[2].Status != nil {
		t.Fatalf("flow-002 status = %+v", flows[2].Status)
	}
}

func TestParseVersionSpecKey(t *testing.T) {
	if v, ok := parseVersionSpecKey("f", versionSpecKey("f", 12)); !ok || v != 12 {
		t.Fatalf("got %d %v", v, ok)
	}
	for _, key := range []string{activeKey("f"), versionSpecKey("g", 1), versionsPrefix("f") + "x/spec", versionsPrefix("f") + "3"} {
		if _, ok := parseVersionSpecKey("f", key); ok {
			t.Errorf("parseVersionSpecKey(%q) should not match", key)
		}
	}
}
