package store

import (
	"context"
	"errors"
	"fmt"
	"path"
	"strconv"
	"strings"
	"sync"
	"time"

	flowpipev1 "github.com/hurdad/flow-pipe/gen/go/flowpipe/v1"
	clientv3 "go.etcd.io/etcd/client/v3"
	"google.golang.org/protobuf/proto"
)

// ============================================================
// Etcd-backed controller store
// ============================================================

type EtcdStore struct {
	cli *clientv3.Client
}

// Compile-time interface check
var _ Store = (*EtcdStore)(nil)

// NewEtcd creates a new etcd-backed store for the controller.
func NewEtcd(endpoints []string) (*EtcdStore, error) {
	cli, err := clientv3.New(clientv3.Config{
		Endpoints:   endpoints,
		DialTimeout: 5 * time.Second,
	})
	if err != nil {
		return nil, err
	}

	return &EtcdStore{cli: cli}, nil
}

func (s *EtcdStore) Close() error {
	return s.cli.Close()
}

// ============================================================
// Key layout (shared with API)
// ============================================================
//
// /flowpipe/flows/<name>/active
// /flowpipe/flows/<name>/versions/<version>/spec
// /flowpipe/flows/<name>/status
//

const rootPrefix = "/flowpipe/flows"

func flowPrefix(name string) string {
	return path.Join(rootPrefix, name)
}

func activeKey(name string) string {
	return path.Join(flowPrefix(name), "active")
}

func versionSpecKey(name string, version uint64) string {
	return path.Join(
		flowPrefix(name),
		"versions",
		strconv.FormatUint(version, 10),
		"spec",
	)
}

func statusKey(name string) string {
	return path.Join(flowPrefix(name), "status")
}

// buildWatchEvent converts an etcd event on a flow's active pointer into a
// controller WatchEvent. It only carries the flow name: the controller
// always re-reads the store when it reconciles, so fetching the spec here
// would only add a Get per event (and drop the event if that Get failed).
func buildWatchEvent(ev *clientv3.Event) (WatchEvent, bool) {
	var zero WatchEvent

	if ev == nil || ev.Kv == nil {
		return zero, false
	}

	name, ok := flowNameFromActiveKey(string(ev.Kv.Key))
	if !ok {
		// Only react to changes in desired state
		return zero, false
	}

	var eventType WatchEventType
	switch ev.Type {
	case clientv3.EventTypePut:
		if ev.IsCreate() {
			eventType = WatchAdded
		} else {
			eventType = WatchUpdated
		}
	case clientv3.EventTypeDelete:
		eventType = WatchDeleted
	default:
		return zero, false
	}

	return WatchEvent{
		Type: eventType,
		Flow: &flowpipev1.Flow{Name: name},
	}, true
}

// flowNameFromActiveKey returns <name> for a key of the form
// /flowpipe/flows/<name>/active.
func flowNameFromActiveKey(key string) (string, bool) {
	rest, ok := strings.CutPrefix(key, rootPrefix+"/")
	if !ok {
		return "", false
	}
	name, leaf, ok := strings.Cut(rest, "/")
	if !ok || name == "" || leaf != "active" {
		return "", false
	}
	return name, true
}

// ============================================================
// List flows (initial controller sync)
// ============================================================

// maxTxnOps bounds the operations per etcd transaction (etcd's default
// --max-txn-ops is 128).
const maxTxnOps = 128

// ListFlows returns every flow with an active pointer and the etcd revision
// of the listing. Watching from that revision + 1 picks up every change
// made after the listing was taken.
//
// It scans keys only (version history is never read), then reads the
// active pointers and the active specs in batched transactions at the
// listing revision, so the result is one consistent snapshot. Any read
// error fails the listing (the caller re-lists later) rather than silently
// dropping flows. A flow whose active pointer or spec is unreadable
// (corrupt data) is still returned, with a nil Spec: the controller
// reconciles it, which reports the problem, instead of treating its
// runtime objects as orphans.
func (s *EtcdStore) ListFlows(ctx context.Context) ([]*flowpipev1.Flow, int64, error) {
	resp, err := s.cli.Get(
		ctx,
		rootPrefix+"/",
		clientv3.WithPrefix(),
		clientv3.WithKeysOnly(),
	)
	if err != nil {
		return nil, 0, err
	}
	rev := resp.Header.GetRevision()

	var names []string
	for _, kv := range resp.Kvs {
		if name, ok := flowNameFromActiveKey(string(kv.Key)); ok {
			names = append(names, name)
		}
	}

	activeKeys := make([]string, len(names))
	for i, name := range names {
		activeKeys[i] = activeKey(name)
	}
	actives, err := s.getAt(ctx, rev, activeKeys)
	if err != nil {
		return nil, 0, fmt.Errorf("read active pointers: %w", err)
	}

	flows := make([]*flowpipev1.Flow, 0, len(names))
	var specKeys []string
	specFlow := map[string]*flowpipev1.Flow{}
	for _, name := range names {
		raw, ok := actives[activeKey(name)]
		if !ok {
			continue // cannot happen at a fixed revision; be defensive
		}
		f := &flowpipev1.Flow{Name: name}
		flows = append(flows, f)
		version, err := strconv.ParseUint(string(raw), 10, 64)
		if err != nil {
			continue // corrupt pointer: reconcile reports it
		}
		key := versionSpecKey(name, version)
		specKeys = append(specKeys, key)
		specFlow[key] = f
	}

	specs, err := s.getAt(ctx, rev, specKeys)
	if err != nil {
		return nil, 0, fmt.Errorf("read active specs: %w", err)
	}
	for key, data := range specs {
		var spec flowpipev1.FlowSpec
		if err := proto.Unmarshal(data, &spec); err != nil {
			continue // corrupt spec: reconcile reports it
		}
		specFlow[key].Spec = &spec
	}

	return flows, rev, nil
}

// getAt reads keys at revision rev in transactions of at most maxTxnOps
// Gets and returns the values found by key.
func (s *EtcdStore) getAt(ctx context.Context, rev int64, keys []string) (map[string][]byte, error) {
	out := make(map[string][]byte, len(keys))
	for start := 0; start < len(keys); start += maxTxnOps {
		end := min(start+maxTxnOps, len(keys))
		ops := make([]clientv3.Op, 0, end-start)
		for _, key := range keys[start:end] {
			ops = append(ops, clientv3.OpGet(key, clientv3.WithRev(rev)))
		}
		resp, err := s.cli.Txn(ctx).Then(ops...).Commit()
		if err != nil {
			return nil, err
		}
		for _, r := range resp.Responses {
			for _, kv := range r.GetResponseRange().GetKvs() {
				out[string(kv.Key)] = kv.Value
			}
		}
	}
	return out, nil
}

// ============================================================
// Watch flows (desired state)
// ============================================================

type etcdWatchStream struct {
	ch     chan WatchEvent
	cancel context.CancelFunc

	mu  sync.Mutex
	err error
}

func (w *etcdWatchStream) Events() <-chan WatchEvent {
	return w.ch
}

func (w *etcdWatchStream) Stop() {
	w.cancel()
}

func (w *etcdWatchStream) Err() error {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.err
}

func (w *etcdWatchStream) setErr(err error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.err = err
}

// errWatchClosed reports a watch channel that closed without an error from
// etcd and without the caller cancelling it (e.g. the client was closed).
var errWatchClosed = errors.New("etcd watch channel closed")

func (s *EtcdStore) WatchFlows(ctx context.Context, fromRevision int64) WatchStream {
	ctx, cancel := context.WithCancel(ctx)

	out := make(chan WatchEvent, 16)
	stream := &etcdWatchStream{
		ch:     out,
		cancel: cancel,
	}

	opts := []clientv3.OpOption{clientv3.WithPrefix()}
	if fromRevision > 0 {
		opts = append(opts, clientv3.WithRev(fromRevision))
	}

	// WithRequireLeader makes a member that lost its leader close the watch
	// instead of silently delivering nothing.
	watchCh := s.cli.Watch(
		clientv3.WithRequireLeader(ctx),
		rootPrefix+"/",
		opts...,
	)

	go func() {
		defer close(out)
		// Cancelling also releases the etcd watcher if we exit early.
		defer cancel()

		for wr := range watchCh {
			// Err covers compaction (CompactRevision != 0), server-side
			// cancellation and leader loss. The caller must re-list.
			if err := wr.Err(); err != nil {
				stream.setErr(err)
				return
			}
			if wr.Canceled {
				stream.setErr(fmt.Errorf("etcd watch canceled"))
				return
			}
			for _, ev := range wr.Events {
				event, ok := buildWatchEvent(ev)
				if !ok {
					continue
				}

				// Never block forever on a consumer that went away.
				select {
				case out <- event:
				case <-ctx.Done():
					return
				}
			}
		}

		if ctx.Err() == nil {
			stream.setErr(errWatchClosed)
		}
	}()

	return stream
}

// ============================================================
// Get active flow spec
// ============================================================

func (s *EtcdStore) GetActiveFlow(
	ctx context.Context,
	name string,
) (*flowpipev1.FlowSpec, uint64, error) {

	activeResp, err := s.cli.Get(ctx, activeKey(name))
	if err != nil {
		return nil, 0, err
	}
	if len(activeResp.Kvs) == 0 {
		return nil, 0, nil
	}

	version, err := strconv.ParseUint(string(activeResp.Kvs[0].Value), 10, 64)
	if err != nil {
		return nil, 0, fmt.Errorf("invalid active version")
	}

	specResp, err := s.cli.Get(ctx, versionSpecKey(name, version))
	if err != nil {
		return nil, 0, err
	}
	if len(specResp.Kvs) == 0 {
		return nil, version, nil
	}

	var spec flowpipev1.FlowSpec
	if err := proto.Unmarshal(specResp.Kvs[0].Value, &spec); err != nil {
		return nil, 0, err
	}

	return &spec, version, nil
}

// ============================================================
// Read flow status
// ============================================================

// GetStatus returns the stored status of a flow, or nil if none is stored.
func (s *EtcdStore) GetStatus(ctx context.Context, name string) (*flowpipev1.FlowStatus, error) {
	resp, err := s.cli.Get(ctx, statusKey(name))
	if err != nil {
		return nil, err
	}
	if len(resp.Kvs) == 0 {
		return nil, nil
	}
	var status flowpipev1.FlowStatus
	if err := proto.Unmarshal(resp.Kvs[0].Value, &status); err != nil {
		return nil, err
	}
	return &status, nil
}

// Ping checks that etcd answers a linearizable read (it needs a quorum).
func (s *EtcdStore) Ping(ctx context.Context) error {
	_, err := s.cli.Get(ctx, rootPrefix, clientv3.WithCountOnly())
	return err
}

// ============================================================
// Update flow status (controller-owned)
// ============================================================

func (s *EtcdStore) UpdateStatus(
	ctx context.Context,
	name string,
	status *flowpipev1.FlowStatus,
) error {

	if status == nil {
		return fmt.Errorf("status is nil")
	}

	data, err := proto.Marshal(status)
	if err != nil {
		return err
	}

	// Only write the status while the flow's active pointer exists, so a
	// reconcile racing a delete cannot recreate /status for a deleted flow.
	resp, err := s.cli.Txn(ctx).
		If(clientv3.Compare(clientv3.CreateRevision(activeKey(name)), ">", 0)).
		Then(clientv3.OpPut(statusKey(name), string(data))).
		Commit()
	if err != nil {
		return err
	}
	if !resp.Succeeded {
		return ErrFlowNotFound
	}
	return nil
}
