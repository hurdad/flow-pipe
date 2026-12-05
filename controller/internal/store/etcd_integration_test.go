package store

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/url"
	"sort"
	"testing"
	"time"

	flowpipev1 "github.com/hurdad/flow-pipe/gen/go/flowpipe/v1"
	"go.etcd.io/etcd/api/v3/v3rpc/rpctypes"
	clientv3 "go.etcd.io/etcd/client/v3"
	"go.etcd.io/etcd/server/v3/embed"
	"google.golang.org/protobuf/proto"
)

func newTestStore(t *testing.T) (*EtcdStore, *clientv3.Client) {
	t.Helper()

	clientURL := url.URL{Scheme: "http", Host: net.JoinHostPort("127.0.0.1", freePort(t))}
	peerURL := url.URL{Scheme: "http", Host: net.JoinHostPort("127.0.0.1", freePort(t))}

	cfg := embed.NewConfig()
	cfg.Dir = t.TempDir()
	cfg.LogLevel = "error"
	cfg.ListenClientUrls = []url.URL{clientURL}
	cfg.AdvertiseClientUrls = []url.URL{clientURL}
	cfg.ListenPeerUrls = []url.URL{peerURL}
	cfg.AdvertisePeerUrls = []url.URL{peerURL}
	cfg.InitialCluster = fmt.Sprintf("%s=%s", cfg.Name, peerURL.String())

	etcd, err := embed.StartEtcd(cfg)
	if err != nil {
		t.Fatalf("start embedded etcd: %v", err)
	}
	t.Cleanup(etcd.Close)
	select {
	case <-etcd.Server.ReadyNotify():
	case <-time.After(10 * time.Second):
		t.Fatal("embedded etcd not ready")
	}

	st, err := NewEtcd([]string{clientURL.String()})
	if err != nil {
		t.Fatalf("NewEtcd: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	raw, err := clientv3.New(clientv3.Config{Endpoints: []string{clientURL.String()}, DialTimeout: 5 * time.Second})
	if err != nil {
		t.Fatalf("raw client: %v", err)
	}
	t.Cleanup(func() { _ = raw.Close() })
	return st, raw
}

func freePort(t *testing.T) string {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	defer l.Close()
	_, port, _ := net.SplitHostPort(l.Addr().String())
	return port
}

func put(t *testing.T, cli *clientv3.Client, key, value string) {
	t.Helper()
	if _, err := cli.Put(context.Background(), key, value); err != nil {
		t.Fatalf("put %s: %v", key, err)
	}
}

func putSpec(t *testing.T, cli *clientv3.Client, name string, version uint64, spec *flowpipev1.FlowSpec) {
	t.Helper()
	data, err := proto.Marshal(spec)
	if err != nil {
		t.Fatal(err)
	}
	put(t, cli, versionSpecKey(name, version), string(data))
}

func TestEtcdStoreListAndGet(t *testing.T) {
	st, raw := newTestStore(t)
	ctx := context.Background()

	// good: active -> v2 with a spec
	putSpec(t, raw, "alpha", 1, &flowpipev1.FlowSpec{Name: "alpha", Version: 1})
	putSpec(t, raw, "alpha", 2, &flowpipev1.FlowSpec{Name: "alpha", Version: 2})
	put(t, raw, activeKey("alpha"), "2")
	put(t, raw, statusKey("alpha"), "ignored: not an active key")

	putSpec(t, raw, "beta", 1, &flowpipev1.FlowSpec{Name: "beta", Version: 1})
	put(t, raw, activeKey("beta"), "1")

	// skipped by ListFlows: unparseable version, missing spec, corrupt spec
	put(t, raw, activeKey("badversion"), "not-a-number")
	put(t, raw, activeKey("nospec"), "7")
	put(t, raw, activeKey("corrupt"), "1")
	put(t, raw, versionSpecKey("corrupt", 1), "\xff\xff\xff")

	last, err := raw.Get(ctx, "any-key")
	if err != nil {
		t.Fatal(err)
	}
	flows, rev, err := st.ListFlows(ctx)
	if err != nil {
		t.Fatalf("ListFlows: %v", err)
	}
	if rev != last.Header.Revision {
		t.Fatalf("ListFlows revision: got %d want %d", rev, last.Header.Revision)
	}
	var names []string
	for _, f := range flows {
		names = append(names, f.Name)
	}
	sort.Strings(names)
	if fmt.Sprint(names) != "[alpha beta]" {
		t.Fatalf("ListFlows names: %v", names)
	}
	for _, f := range flows {
		if f.Name == "alpha" && f.Spec.GetVersion() != 2 {
			t.Fatalf("alpha should resolve the active version 2, got %d", f.Spec.GetVersion())
		}
	}

	spec, version, err := st.GetActiveFlow(ctx, "alpha")
	if err != nil || version != 2 || spec.GetVersion() != 2 {
		t.Fatalf("GetActiveFlow alpha: spec=%v version=%d err=%v", spec, version, err)
	}

	// No active pointer: deleted / not yet written.
	spec, version, err = st.GetActiveFlow(ctx, "missing")
	if err != nil || spec != nil || version != 0 {
		t.Fatalf("missing: spec=%v version=%d err=%v", spec, version, err)
	}

	// Active pointer without the spec it names.
	spec, version, err = st.GetActiveFlow(ctx, "nospec")
	if err != nil || spec != nil || version != 7 {
		t.Fatalf("nospec: spec=%v version=%d err=%v", spec, version, err)
	}

	if _, _, err = st.GetActiveFlow(ctx, "badversion"); err == nil {
		t.Fatal("badversion: expected error")
	}
	if _, _, err = st.GetActiveFlow(ctx, "corrupt"); err == nil {
		t.Fatal("corrupt: expected unmarshal error")
	}
}

func TestEtcdStoreUpdateStatus(t *testing.T) {
	st, raw := newTestStore(t)
	ctx := context.Background()

	if err := st.UpdateStatus(ctx, "alpha", nil); err == nil {
		t.Fatal("nil status must be rejected")
	}

	want := &flowpipev1.FlowStatus{State: flowpipev1.FlowState_FLOW_STATE_DEPLOYING, Message: "ok", ActiveVersion: 3}

	// No active pointer (flow deleted): nothing is written.
	if err := st.UpdateStatus(ctx, "alpha", want); !errors.Is(err, ErrFlowNotFound) {
		t.Fatalf("UpdateStatus on deleted flow: got %v, want ErrFlowNotFound", err)
	}
	if resp, err := raw.Get(ctx, statusKey("alpha")); err != nil || len(resp.Kvs) != 0 {
		t.Fatalf("status must not be recreated for a deleted flow: %v %v", resp, err)
	}

	put(t, raw, activeKey("alpha"), "3")
	if err := st.UpdateStatus(ctx, "alpha", want); err != nil {
		t.Fatalf("UpdateStatus: %v", err)
	}

	resp, err := raw.Get(ctx, statusKey("alpha"))
	if err != nil || len(resp.Kvs) != 1 {
		t.Fatalf("read status: %v %v", resp, err)
	}
	var got flowpipev1.FlowStatus
	if err := proto.Unmarshal(resp.Kvs[0].Value, &got); err != nil {
		t.Fatal(err)
	}
	if !proto.Equal(&got, want) {
		t.Fatalf("status round trip: got %v want %v", &got, want)
	}
}

func TestEtcdStoreWatchFlows(t *testing.T) {
	st, raw := newTestStore(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	w := st.WatchFlows(ctx, 0)

	next := func() WatchEvent {
		t.Helper()
		select {
		case ev, ok := <-w.Events():
			if !ok {
				t.Fatal("watch closed early")
			}
			return ev
		case <-time.After(10 * time.Second):
			t.Fatal("timed out waiting for watch event")
		}
		return WatchEvent{}
	}

	putSpec(t, raw, "gamma", 1, &flowpipev1.FlowSpec{Name: "gamma", Version: 1})
	put(t, raw, activeKey("gamma"), "1")
	if ev := next(); ev.Type != WatchAdded || ev.Flow.Name != "gamma" || ev.Flow.Spec.GetVersion() != 1 {
		t.Fatalf("add: %+v", ev)
	}

	putSpec(t, raw, "gamma", 2, &flowpipev1.FlowSpec{Name: "gamma", Version: 2})
	put(t, raw, activeKey("gamma"), "2")
	if ev := next(); ev.Type != WatchUpdated || ev.Flow.Spec.GetVersion() != 2 {
		t.Fatalf("update: %+v", ev)
	}

	// Active pointer with an unparseable version: fetch fails, event dropped.
	put(t, raw, activeKey("broken"), "nope")

	if _, err := raw.Delete(context.Background(), activeKey("gamma")); err != nil {
		t.Fatal(err)
	}
	if ev := next(); ev.Type != WatchDeleted || ev.Flow.Name != "gamma" || ev.Flow.Spec != nil {
		t.Fatalf("delete: %+v", ev)
	}

	w.Stop()
	deadline := time.After(10 * time.Second)
	for {
		select {
		case _, ok := <-w.Events():
			if !ok {
				if err := w.Err(); err != nil {
					t.Fatalf("Stop must not report an error, got %v", err)
				}
				return
			}
		case <-deadline:
			t.Fatal("events channel not closed after Stop")
		}
	}
}

// drainUntilClosed reads w until its events channel closes.
func drainUntilClosed(t *testing.T, w WatchStream) {
	t.Helper()
	deadline := time.After(10 * time.Second)
	for {
		select {
		case _, ok := <-w.Events():
			if !ok {
				return
			}
		case <-deadline:
			t.Fatal("events channel not closed")
		}
	}
}

func TestEtcdStoreWatchFromRevisionReplaysMissedEvents(t *testing.T) {
	st, raw := newTestStore(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	_, rev, err := st.ListFlows(ctx)
	if err != nil {
		t.Fatal(err)
	}

	// Written after the listing but before the watch starts: must not be lost.
	putSpec(t, raw, "late", 1, &flowpipev1.FlowSpec{Name: "late", Version: 1})
	put(t, raw, activeKey("late"), "1")

	w := st.WatchFlows(ctx, rev+1)
	defer w.Stop()
	select {
	case ev := <-w.Events():
		if ev.Type != WatchAdded || ev.Flow.Name != "late" {
			t.Fatalf("replayed event: %+v", ev)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("event between list and watch was lost")
	}
}

func TestEtcdStoreWatchCompactedRevision(t *testing.T) {
	st, raw := newTestStore(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	put(t, raw, "/other/a", "1")
	put(t, raw, "/other/b", "2")
	resp, err := raw.Put(ctx, "/other/c", "3")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := raw.Compact(ctx, resp.Header.Revision); err != nil {
		t.Fatalf("compact: %v", err)
	}

	// Watching from a compacted revision ends the stream with an error.
	w := st.WatchFlows(ctx, 1)
	drainUntilClosed(t, w)
	if !errors.Is(w.Err(), rpctypes.ErrCompacted) {
		t.Fatalf("expected compaction error, got %v", w.Err())
	}
}

func TestEtcdStoreWatchReportsClosedClient(t *testing.T) {
	st, _ := newTestStore(t)
	w := st.WatchFlows(context.Background(), 0)
	_ = st.Close()
	drainUntilClosed(t, w)
	if w.Err() == nil {
		t.Fatal("expected an error when the client closes under the watch")
	}
}

func TestEtcdStoreWatchStopUnblocksSlowConsumer(t *testing.T) {
	st, raw := newTestStore(t)
	w := st.WatchFlows(context.Background(), 0)

	// Fill the buffered channel and more without reading it.
	for i := 0; i < 40; i++ {
		name := fmt.Sprintf("f%d", i)
		putSpec(t, raw, name, 1, &flowpipev1.FlowSpec{Name: name, Version: 1})
		put(t, raw, activeKey(name), "1")
	}
	time.Sleep(200 * time.Millisecond)

	// The forwarder must exit (and close the channel) even though nobody reads.
	w.Stop()
	drainUntilClosed(t, w)
}

func TestEtcdStoreErrorsAfterClose(t *testing.T) {
	st, _ := newTestStore(t)
	if err := st.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()

	if _, _, err := st.ListFlows(ctx); err == nil {
		t.Fatal("ListFlows after Close: expected error")
	}
	if _, _, err := st.GetActiveFlow(ctx, "x"); err == nil {
		t.Fatal("GetActiveFlow after Close: expected error")
	}
	if err := st.UpdateStatus(ctx, "x", &flowpipev1.FlowStatus{}); err == nil {
		t.Fatal("UpdateStatus after Close: expected error")
	}
}
