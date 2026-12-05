package store

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"

	flowpipev1 "github.com/hurdad/flow-pipe/gen/go/flowpipe/v1"
	clientv3 "go.etcd.io/etcd/client/v3"
	"google.golang.org/protobuf/proto"
)

// withSchema returns spec with queue q referencing a registry schema.
func withSchema(spec *flowpipev1.FlowSpec, schemaID string, version uint32, registryURL string) *flowpipev1.FlowSpec {
	sc := &flowpipev1.QueueSchema{SchemaId: schemaID}
	if version != 0 {
		sc.Version = proto.Uint32(version)
	}
	if registryURL != "" {
		sc.RegistryUrl = proto.String(registryURL)
	}
	spec.Queues = append(spec.Queues, &flowpipev1.QueueSpec{Name: fmt.Sprintf("q-%s-%d", schemaID, version), Schema: sc})
	return spec
}

func TestCreateExistingFlowIsAlreadyExists(t *testing.T) {
	st := newTestStore(t)
	ctx := context.Background()

	if _, err := st.CreateFlow(ctx, spec("f", "q")); err != nil {
		t.Fatalf("CreateFlow: %v", err)
	}
	if _, err := st.CreateFlow(ctx, spec("f", "q2")); !errors.Is(err, ErrAlreadyExists) {
		t.Fatalf("second CreateFlow: got %v, want ErrAlreadyExists", err)
	}
	got, err := st.GetFlow(ctx, "f")
	if err != nil || got.Version != 1 {
		t.Fatalf("a rejected create must not add a version: %+v, %v", got, err)
	}

	// Losing a create race to another creator is also AlreadyExists.
	createRaceHook = func() { _, _ = st.cli.Put(ctx, activeKey("g"), "1") }
	defer func() { createRaceHook = nil }()
	if _, err := st.CreateFlow(ctx, spec("g", "q")); !errors.Is(err, ErrAlreadyExists) {
		t.Fatalf("racing create: got %v, want ErrAlreadyExists", err)
	}
}

func TestUpdateExpectedVersion(t *testing.T) {
	st := newTestStore(t)
	ctx := context.Background()

	if _, err := st.CreateFlow(ctx, spec("f", "q")); err != nil {
		t.Fatalf("CreateFlow: %v", err)
	}
	one, two := uint64(1), uint64(2)
	if _, err := st.UpdateFlow(ctx, "f", spec("f", "q"), &two); !errors.Is(err, ErrConflict) || !strings.Contains(err.Error(), "active version is 1, not the expected 2") {
		t.Fatalf("stale expected_version: got %v", err)
	}
	updated, err := st.UpdateFlow(ctx, "f", spec("f", "q"), &one)
	if err != nil || updated.Version != 2 {
		t.Fatalf("matching expected_version: %+v, %v", updated, err)
	}
	// After a rollback the active version, not the newest, is what counts.
	if _, err := st.RollbackFlow(ctx, "f", 1); err != nil {
		t.Fatalf("RollbackFlow: %v", err)
	}
	if _, err := st.UpdateFlow(ctx, "f", spec("f", "q"), &two); !errors.Is(err, ErrConflict) {
		t.Fatalf("expected_version after rollback: got %v", err)
	}
	if v3, err := st.UpdateFlow(ctx, "f", spec("f", "q"), &one); err != nil || v3.Version != 3 {
		t.Fatalf("update after rollback: %+v, %v", v3, err)
	}
}

func TestFlowSchemaReferences(t *testing.T) {
	st := newTestStore(t)
	ctx := context.Background()

	// Missing schema (active or a specific version) is FailedPrecondition.
	if _, err := st.CreateFlow(ctx, withSchema(spec("f"), "orders", 0, "")); !errors.Is(err, ErrFailedPrecondition) ||
		!strings.Contains(err.Error(), `references schema "orders", which is not in the schema registry`) {
		t.Fatalf("missing schema: got %v", err)
	}
	if _, err := st.CreateSchema(ctx, jsonSchema("orders")); err != nil {
		t.Fatalf("CreateSchema: %v", err)
	}
	if _, err := st.CreateFlow(ctx, withSchema(spec("f"), "orders", 2, "")); !errors.Is(err, ErrFailedPrecondition) ||
		!strings.Contains(err.Error(), `schema "orders" version 2`) {
		t.Fatalf("missing schema version: got %v", err)
	}
	if _, err := st.GetFlow(ctx, "f"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("rejected create stored a flow: %v", err)
	}

	// Existing schema and version: accepted. External registries are not
	// checked.
	created, err := st.CreateFlow(ctx, withSchema(withSchema(spec("f"), "orders", 1, ""), "elsewhere", 0, "http://registry:8080"))
	if err != nil || created.Version != 1 {
		t.Fatalf("CreateFlow with schemas: %+v, %v", created, err)
	}

	// Update is checked the same way.
	if _, err := st.UpdateFlow(ctx, "f", withSchema(spec("f"), "nope", 0, ""), nil); !errors.Is(err, ErrFailedPrecondition) {
		t.Fatalf("update with missing schema: %v", err)
	}

	// A schema deleted between the store's read and its write is caught by
	// the transaction itself.
	if _, err := st.CreateSchema(ctx, jsonSchema("doomed")); err != nil {
		t.Fatalf("CreateSchema: %v", err)
	}
	createRaceHook = func() { _, _ = st.cli.Delete(ctx, schemaPrefix("doomed")+"/", clientv3.WithPrefix()) }
	_, err = st.CreateFlow(ctx, withSchema(spec("g"), "doomed", 0, ""))
	createRaceHook = nil
	if !errors.Is(err, ErrFailedPrecondition) {
		t.Fatalf("schema deleted concurrently: got %v", err)
	}

	// Too many distinct references are rejected up front.
	big := spec("big")
	for i := 0; i <= maxSchemaRefs; i++ {
		withSchema(big, fmt.Sprintf("s%d", i), 0, "")
	}
	if _, err := st.CreateFlow(ctx, big); !errors.Is(err, ErrInvalidArgument) {
		t.Fatalf("too many schema refs: got %v", err)
	}
}

func TestDeleteSchemaInUse(t *testing.T) {
	st := newTestStore(t)
	ctx := context.Background()

	for _, id := range []string{"orders", "orders-v2", "free"} {
		if _, err := st.CreateSchema(ctx, jsonSchema(id)); err != nil {
			t.Fatalf("CreateSchema %s: %v", id, err)
		}
	}
	if _, err := st.CreateFlow(ctx, withSchema(spec("a"), "orders", 1, "")); err != nil {
		t.Fatalf("CreateFlow a: %v", err)
	}
	if _, err := st.CreateFlow(ctx, withSchema(spec("b"), "orders", 0, "")); err != nil {
		t.Fatalf("CreateFlow b: %v", err)
	}
	// A flow naming the id in an external registry does not hold it.
	if _, err := st.CreateFlow(ctx, withSchema(spec("c"), "free", 0, "http://elsewhere")); err != nil {
		t.Fatalf("CreateFlow c: %v", err)
	}

	err := st.DeleteSchema(ctx, "orders")
	if !errors.Is(err, ErrFailedPrecondition) || !strings.Contains(err.Error(), "referenced by flow(s) a, b") {
		t.Fatalf("DeleteSchema in use: got %v", err)
	}
	if err := st.DeleteSchema(ctx, "orders-v2"); err != nil {
		t.Fatalf("DeleteSchema of an unreferenced schema with a prefix-sharing id: %v", err)
	}
	if err := st.DeleteSchema(ctx, "free"); err != nil {
		t.Fatalf("DeleteSchema referenced only externally: %v", err)
	}

	// Only active versions count: b's old version still references the
	// schema, but its active one no longer does.
	if _, err := st.UpdateFlow(ctx, "b", spec("b", "q"), nil); err != nil {
		t.Fatalf("UpdateFlow b: %v", err)
	}
	if err := st.DeleteSchema(ctx, "orders"); !errors.Is(err, ErrFailedPrecondition) || !strings.HasSuffix(err.Error(), "referenced by flow(s) a") {
		t.Fatalf("still referenced by a: %v", err)
	}
	if err := st.DeleteFlow(ctx, "a"); err != nil {
		t.Fatalf("DeleteFlow a: %v", err)
	}

	// A flow change during the check forces a retry; the retry succeeds.
	calls := 0
	deleteSchemaRaceHook = func() {
		calls++
		if calls == 1 {
			_, _ = st.cli.Put(ctx, statusKey("b"), "x")
		}
	}
	defer func() { deleteSchemaRaceHook = nil }()
	if err := st.DeleteSchema(ctx, "orders"); err != nil || calls != 2 {
		t.Fatalf("DeleteSchema after a raced check: err=%v attempts=%d", err, calls)
	}
	if _, err := st.GetSchema(ctx, "orders", 0); !errors.Is(err, ErrNotFound) {
		t.Fatalf("schema not deleted: %v", err)
	}

	// Flows that never stop changing: give up with ErrConflict.
	if _, err := st.CreateSchema(ctx, jsonSchema("busy")); err != nil {
		t.Fatalf("CreateSchema: %v", err)
	}
	deleteSchemaRaceHook = func() { _, _ = st.cli.Put(ctx, statusKey("b"), "y") }
	if err := st.DeleteSchema(ctx, "busy"); !errors.Is(err, ErrConflict) {
		t.Fatalf("DeleteSchema with constant churn: got %v, want ErrConflict", err)
	}
}

func TestListFlowVersions(t *testing.T) {
	st := newTestStore(t)
	ctx := context.Background()

	if _, err := st.ListFlowVersions(ctx, "f"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("missing flow: %v", err)
	}
	if _, err := st.CreateFlow(ctx, spec("f", "q")); err != nil {
		t.Fatalf("CreateFlow: %v", err)
	}
	for i := 0; i < 10; i++ { // versions 2..11: numeric, not string, order
		if _, err := st.UpdateFlow(ctx, "f", spec("f", "q"), nil); err != nil {
			t.Fatalf("UpdateFlow: %v", err)
		}
	}
	if _, err := st.RollbackFlow(ctx, "f", 2); err != nil {
		t.Fatalf("RollbackFlow: %v", err)
	}
	versions, err := st.ListFlowVersions(ctx, "f")
	if err != nil || len(versions) != 11 {
		t.Fatalf("ListFlowVersions = %v, %v", versions, err)
	}
	for i, v := range versions {
		if v.Version != uint64(11-i) || v.Active != (v.Version == 2) {
			t.Fatalf("versions[%d] = %+v (want newest first, 2 active)", i, v)
		}
	}

	if _, err := st.cli.Put(ctx, activeKey("bad"), "x"); err != nil {
		t.Fatal(err)
	}
	if _, err := st.ListFlowVersions(ctx, "bad"); err == nil || !strings.Contains(err.Error(), "invalid active version") {
		t.Fatalf("corrupt active pointer: %v", err)
	}
}

func TestGetFlowStatusNotFoundAndEmpty(t *testing.T) {
	st := newTestStore(t)
	ctx := context.Background()

	if _, err := st.GetFlowStatus(ctx, "nope"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("missing flow: got %v, want ErrNotFound", err)
	}
	// A status left behind without a flow does not make it exist.
	if _, err := st.cli.Put(ctx, statusKey("orphan"), ""); err != nil {
		t.Fatal(err)
	}
	if _, err := st.GetFlowStatus(ctx, "orphan"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("orphan status: got %v, want ErrNotFound", err)
	}
	if _, err := st.CreateFlow(ctx, spec("f", "q")); err != nil {
		t.Fatalf("CreateFlow: %v", err)
	}
	status, err := st.GetFlowStatus(ctx, "f")
	if err != nil || status == nil || status.GetState() != flowpipev1.FlowState_FLOW_STATE_UNSPECIFIED {
		t.Fatalf("no status yet: got %v, %v; want an empty status", status, err)
	}
	if err := st.Ping(ctx); err != nil {
		t.Fatalf("Ping: %v", err)
	}
}

func TestListFlowsPagination(t *testing.T) {
	st := newTestStore(t)
	ctx := context.Background()

	// Names where one is a prefix of another ("a" / "a-b"): key order is
	// not name order, but every flow must appear exactly once.
	names := []string{"a", "a-b", "a-c", "b", "b0", "c", "flow-1", "flow-10", "flow-2"}
	for _, n := range names {
		if _, err := st.CreateFlow(ctx, spec(n, "q")); err != nil {
			t.Fatalf("CreateFlow %s: %v", n, err)
		}
		// Extra versions put more keys between flows.
		if _, err := st.UpdateFlow(ctx, n, spec(n, "q"), nil); err != nil {
			t.Fatalf("UpdateFlow %s: %v", n, err)
		}
	}
	// Skipped entries (unusable pointer, dangling version) must not end
	// pagination early or be counted.
	if _, err := st.cli.Put(ctx, activeKey("a-bad"), "nope"); err != nil {
		t.Fatal(err)
	}
	if _, err := st.cli.Put(ctx, activeKey("b-dangling"), "9"); err != nil {
		t.Fatal(err)
	}

	for _, size := range []int{1, 2, 4, len(names), len(names) + 5} {
		seen := map[string]int{}
		token := ""
		pages := 0
		for {
			flows, next, err := st.ListFlows(ctx, size, token)
			if err != nil {
				t.Fatalf("size %d: ListFlows: %v", size, err)
			}
			if len(flows) > size {
				t.Fatalf("size %d: page of %d", size, len(flows))
			}
			for _, f := range flows {
				seen[f.Name]++
				if f.Version != 2 {
					t.Fatalf("flow %s version %d", f.Name, f.Version)
				}
			}
			pages++
			if next == "" {
				break
			}
			if len(flows) != size {
				t.Fatalf("size %d: short page %d with a next token", size, len(flows))
			}
			token = next
		}
		if len(seen) != len(names) {
			t.Fatalf("size %d: saw %v", size, seen)
		}
		for n, c := range seen {
			if c != 1 {
				t.Fatalf("size %d: %s listed %d times", size, n, c)
			}
		}
		if want := (len(names) + size - 1) / size; pages != want {
			t.Fatalf("size %d: %d pages, want %d", size, pages, want)
		}
	}

	// Default page size.
	if flows, next, err := st.ListFlows(ctx, 0, ""); err != nil || len(flows) != len(names) || next != "" {
		t.Fatalf("default page: %d flows, next %q, %v", len(flows), next, err)
	}

	for _, bad := range []string{"!!!", encodePageToken(schemaTokenKind, "1"), encodePageToken(flowTokenKind, ".."), encodePageToken(flowTokenKind, "")} {
		if _, _, err := st.ListFlows(ctx, 1, bad); !errors.Is(err, ErrInvalidArgument) {
			t.Fatalf("token %q: got %v, want ErrInvalidArgument", bad, err)
		}
	}
}

// Many flows with many versions each: several key batches per page.
func TestListFlowsAcrossKeyBatches(t *testing.T) {
	st := newTestStore(t)
	ctx := context.Background()

	const flows = 30
	for i := 0; i < flows; i++ {
		name := fmt.Sprintf("f%02d", i)
		if _, err := st.CreateFlow(ctx, spec(name, "q")); err != nil {
			t.Fatal(err)
		}
		// 40 version keys per flow: 30 flows = ~1200 keys > listKeysBatch.
		ops := make([]clientv3.Op, 0, 40)
		for v := uint64(2); v < 42; v++ {
			ops = append(ops, clientv3.OpPut(versionSpecKey(name, v), "x"))
		}
		if _, err := st.cli.Txn(ctx).Then(ops...).Commit(); err != nil {
			t.Fatal(err)
		}
	}
	got, next, err := st.ListFlows(ctx, 1000, "")
	if err != nil || len(got) != flows || next != "" {
		t.Fatalf("ListFlows = %d flows, %q, %v", len(got), next, err)
	}
	page, next, err := st.ListFlows(ctx, 25, "")
	if err != nil || len(page) != 25 || next == "" {
		t.Fatalf("first page = %d, %q, %v", len(page), next, err)
	}
	rest, next, err := st.ListFlows(ctx, 25, next)
	if err != nil || len(rest) != 5 || next != "" || rest[0].Name != "f25" {
		t.Fatalf("second page = %v, %q, %v", rest, next, err)
	}
}

func TestListSchemaVersionsPagination(t *testing.T) {
	st := newTestStore(t)
	ctx := context.Background()

	for i := 0; i < 12; i++ {
		if _, err := st.CreateSchema(ctx, jsonSchema("orders")); err != nil {
			t.Fatalf("CreateSchema: %v", err)
		}
	}
	var got []uint32
	token := ""
	for {
		page, next, err := st.ListSchemaVersions(ctx, "orders", 5, token)
		if err != nil {
			t.Fatalf("ListSchemaVersions: %v", err)
		}
		for _, s := range page {
			got = append(got, s.Version)
		}
		if next == "" {
			break
		}
		token = next
	}
	if len(got) != 12 {
		t.Fatalf("got %v", got)
	}
	for i, v := range got {
		if v != uint32(i+1) {
			t.Fatalf("versions not in numeric order: %v", got)
		}
	}
	if all, next, err := st.ListSchemaVersions(ctx, "orders", 0, ""); err != nil || len(all) != 12 || next != "" {
		t.Fatalf("default page: %d, %q, %v", len(all), next, err)
	}
	if none, next, err := st.ListSchemaVersions(ctx, "unknown", 0, ""); err != nil || len(none) != 0 || next != "" {
		t.Fatalf("unknown schema: %v, %q, %v", none, next, err)
	}
	for _, bad := range []string{"%%", encodePageToken(flowTokenKind, "f"), encodePageToken(schemaTokenKind, "x")} {
		if _, _, err := st.ListSchemaVersions(ctx, "orders", 1, bad); !errors.Is(err, ErrInvalidArgument) {
			t.Fatalf("token %q: got %v", bad, err)
		}
	}
}

func TestVersionRetention(t *testing.T) {
	st := newTestStore(t)
	st.SetMaxFlowVersions(3)
	ctx := context.Background()

	versionsOf := func(name string) []uint64 {
		t.Helper()
		vs, err := st.ListFlowVersions(ctx, name)
		if err != nil {
			t.Fatalf("ListFlowVersions: %v", err)
		}
		out := make([]uint64, 0, len(vs))
		for _, v := range vs {
			out = append(out, v.Version)
		}
		return out
	}

	if _, err := st.CreateFlow(ctx, spec("f", "q")); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 4; i++ {
		if _, err := st.UpdateFlow(ctx, "f", spec("f", "q"), nil); err != nil {
			t.Fatal(err)
		}
	}
	if got := fmt.Sprint(versionsOf("f")); got != "[5 4 3]" {
		t.Fatalf("after 5 versions with max 3: %s", got)
	}

	// Roll back to the oldest kept version, then update: the next version
	// still follows the newest, and the old target (no longer active) is
	// the one pruned.
	if _, err := st.RollbackFlow(ctx, "f", 3); err != nil {
		t.Fatal(err)
	}
	v6, err := st.UpdateFlow(ctx, "f", spec("f", "q"), nil)
	if err != nil || v6.Version != 6 {
		t.Fatalf("update after rollback: %+v, %v", v6, err)
	}
	if got := fmt.Sprint(versionsOf("f")); got != "[6 5 4]" {
		t.Fatalf("after rollback+update: %s", got)
	}

	// A concurrent rollback during pruning cancels it (the pointer moved).
	st.pruneVersions(ctx, "f", 99, []uint64{4, 5, 6, 99})
	if got := fmt.Sprint(versionsOf("f")); got != "[6 5 4]" {
		t.Fatalf("prune with a moved pointer deleted versions: %s", got)
	}

	// 0 = unlimited; negative is treated as 0.
	st.SetMaxFlowVersions(-1)
	for i := 0; i < 3; i++ {
		if _, err := st.UpdateFlow(ctx, "f", spec("f", "q"), nil); err != nil {
			t.Fatal(err)
		}
	}
	if got := len(versionsOf("f")); got != 6 {
		t.Fatalf("unlimited retention kept %d versions", got)
	}

	// Max 1 keeps just the active version.
	st.SetMaxFlowVersions(1)
	if _, err := st.UpdateFlow(ctx, "f", spec("f", "q"), nil); err != nil {
		t.Fatal(err)
	}
	if got := fmt.Sprint(versionsOf("f")); got != "[10]" {
		t.Fatalf("max 1: %s", got)
	}
}

func TestPageTokenRoundTrip(t *testing.T) {
	tok := encodePageToken(flowTokenKind, "orders")
	if got, err := decodePageToken(tok, flowTokenKind); err != nil || got != "orders" {
		t.Fatalf("round trip: %q, %v", got, err)
	}
	if _, err := decodePageToken(tok, schemaTokenKind); err == nil {
		t.Fatal("kind mismatch accepted")
	}
}

func TestFlowNameFromActiveKey(t *testing.T) {
	if n, ok := flowNameFromActiveKey(activeKey("f")); !ok || n != "f" {
		t.Fatalf("got %q %v", n, ok)
	}
	for _, k := range []string{statusKey("f"), "/other/f/active", rootPrefix + "//active", rootPrefix + "/a/b/active"} {
		if _, ok := flowNameFromActiveKey(k); ok {
			t.Errorf("%q matched", k)
		}
	}
}
