package store

import (
	"context"
	"fmt"
	"path"
	"strconv"
	"strings"
	"time"

	flowpipev1 "github.com/hurdad/flow-pipe/gen/go/flowpipe/v1"
	clientv3 "go.etcd.io/etcd/client/v3"
	"google.golang.org/protobuf/proto"
)

// ============================================================
// Etcd-backed Store
// ============================================================

type EtcdStore struct {
	cli *clientv3.Client
}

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
// Key layout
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

// Test hooks, nil in production: run between the read and the CAS txn of
// createNewVersion / RollbackFlow so tests can force a lost race.
var createRaceHook, rollbackRaceHook func()

// versionsPrefix is the prefix under which every version spec of a flow lives.
func versionsPrefix(name string) string {
	return path.Join(flowPrefix(name), "versions") + "/"
}

// parseVersionSpecKey extracts the version number from a version spec key of
// the given flow; ok is false for any other key.
func parseVersionSpecKey(name, key string) (uint64, bool) {
	rest, found := strings.CutPrefix(key, versionsPrefix(name))
	if !found {
		return 0, false
	}
	num, found := strings.CutSuffix(rest, "/spec")
	if !found {
		return 0, false
	}
	v, err := strconv.ParseUint(num, 10, 64)
	return v, err == nil
}

// ============================================================
// CreateFlow (version starts at 1)
// ============================================================

func (s *EtcdStore) CreateFlow(
	ctx context.Context,
	spec *flowpipev1.FlowSpec,
) (*flowpipev1.Flow, error) {

	if spec == nil || spec.Name == "" {
		return nil, fmt.Errorf("flow name is required")
	}
	if err := checkKeySegment("flow", spec.Name); err != nil {
		return nil, err
	}

	// Creating a flow that already exists adds a new version (historic
	// behaviour, kept for compatibility).
	return s.createNewVersion(ctx, spec.Name, spec, false)
}

// ============================================================
// UpdateFlow (creates new version)
// ============================================================

func (s *EtcdStore) UpdateFlow(
	ctx context.Context,
	name string,
	spec *flowpipev1.FlowSpec,
) (*flowpipev1.Flow, error) {

	if spec == nil {
		return nil, fmt.Errorf("spec is nil")
	}
	if err := checkKeySegment("flow", name); err != nil {
		return nil, err
	}
	spec.Name = name

	// Update never creates a flow: a missing flow is ErrNotFound.
	return s.createNewVersion(ctx, name, spec, true)
}

// ============================================================
// Shared version-creation logic (CAS-safe)
// ============================================================

func (s *EtcdStore) createNewVersion(
	ctx context.Context,
	name string,
	spec *flowpipev1.FlowSpec,
	mustExist bool,
) (*flowpipev1.Flow, error) {

	resp, err := s.cli.Get(ctx, activeKey(name))
	if err != nil {
		return nil, err
	}

	// A missing key has ModRevision 0, so this compare also covers "the flow
	// still does not exist" for a first version.
	var activeModRev int64
	var activeVersion uint64
	if len(resp.Kvs) > 0 {
		activeModRev = resp.Kvs[0].ModRevision
		activeVersion, err = strconv.ParseUint(string(resp.Kvs[0].Value), 10, 64)
		if err != nil {
			return nil, fmt.Errorf("invalid active version")
		}
	} else if mustExist {
		return nil, fmt.Errorf("flow %q %w", name, ErrNotFound)
	}

	// The next version is one past the highest version ever written, not
	// past the active one: after a rollback the active version is older than
	// the newest, and active+1 would overwrite an existing immutable version.
	versions, err := s.cli.Get(ctx, versionsPrefix(name), clientv3.WithPrefix(), clientv3.WithKeysOnly())
	if err != nil {
		return nil, err
	}
	maxVersion := activeVersion
	for _, kv := range versions.Kvs {
		if v, ok := parseVersionSpecKey(name, string(kv.Key)); ok && v > maxVersion {
			maxVersion = v
		}
	}
	nextVersion := maxVersion + 1

	spec.Version = nextVersion

	specBytes, err := proto.Marshal(spec)
	if err != nil {
		return nil, err
	}

	if createRaceHook != nil {
		createRaceHook()
	}

	specKey := versionSpecKey(name, nextVersion)
	res, err := s.cli.Txn(ctx).If(
		// Nobody moved (or deleted) the active pointer since we read it...
		clientv3.Compare(clientv3.ModRevision(activeKey(name)), "=", activeModRev),
		// ...and versions are immutable: never overwrite an existing one.
		clientv3.Compare(clientv3.CreateRevision(specKey), "=", 0),
	).Then(
		clientv3.OpPut(specKey, string(specBytes)),
		clientv3.OpPut(activeKey(name), strconv.FormatUint(nextVersion, 10)),
	).Commit()
	if err != nil {
		return nil, err
	}
	if !res.Succeeded {
		return nil, fmt.Errorf("flow %q %w", name, ErrConflict)
	}

	return &flowpipev1.Flow{
		Name:    name,
		Version: nextVersion,
		Spec:    spec,
		Status:  nil,
	}, nil
}

// ============================================================
// GetFlow
// ============================================================

func (s *EtcdStore) GetFlow(
	ctx context.Context,
	name string,
) (*flowpipev1.Flow, error) {

	if err := checkKeySegment("flow", name); err != nil {
		return nil, err
	}

	activeResp, err := s.cli.Get(ctx, activeKey(name))
	if err != nil {
		return nil, err
	}
	if len(activeResp.Kvs) == 0 {
		return nil, fmt.Errorf("flow %q %w", name, ErrNotFound)
	}

	version, err := strconv.ParseUint(string(activeResp.Kvs[0].Value), 10, 64)
	if err != nil {
		return nil, fmt.Errorf("invalid active version")
	}

	specResp, err := s.cli.Get(ctx, versionSpecKey(name, version))
	if err != nil {
		return nil, err
	}
	if len(specResp.Kvs) == 0 {
		return nil, fmt.Errorf("spec missing for %q version %d", name, version)
	}

	var spec flowpipev1.FlowSpec
	if err := proto.Unmarshal(specResp.Kvs[0].Value, &spec); err != nil {
		return nil, err
	}

	status, _ := s.GetFlowStatus(ctx, name)

	return &flowpipev1.Flow{
		Name:    name,
		Version: version,
		Spec:    &spec,
		Status:  status,
	}, nil
}

// ============================================================
// ListFlows
// ============================================================

// listFlowsBatch is the number of flows read per transaction. Each flow costs
// two Get ops and etcd rejects transactions above --max-txn-ops (default 128).
const listFlowsBatch = 50

// ListFlows returns every flow with its name, active version and status. Spec
// is left nil: callers only need summaries, and decoding every spec (let alone
// every historic version, as a plain prefix read would) does not scale.
func (s *EtcdStore) ListFlows(
	ctx context.Context,
) ([]*flowpipev1.Flow, error) {

	// Keys only: finds every flow and every stored version without
	// transferring any spec bytes.
	keys, err := s.cli.Get(ctx, rootPrefix+"/", clientv3.WithPrefix(), clientv3.WithKeysOnly())
	if err != nil {
		return nil, err
	}

	names := []string{}
	specKeys := map[string]struct{}{}
	for _, kv := range keys.Kvs {
		key := string(kv.Key)
		switch {
		case strings.HasSuffix(key, "/spec"):
			specKeys[key] = struct{}{}
		case strings.HasSuffix(key, "/active"):
			name := strings.TrimSuffix(strings.TrimPrefix(key, rootPrefix+"/"), "/active")
			if !strings.Contains(name, "/") {
				names = append(names, name)
			}
		}
	}

	out := []*flowpipev1.Flow{}
	for start := 0; start < len(names); start += listFlowsBatch {
		batch := names[start:min(start+listFlowsBatch, len(names))]
		ops := make([]clientv3.Op, 0, 2*len(batch))
		for _, name := range batch {
			// Read at the revision of the key listing for a consistent view.
			ops = append(ops,
				clientv3.OpGet(activeKey(name), clientv3.WithRev(keys.Header.Revision)),
				clientv3.OpGet(statusKey(name), clientv3.WithRev(keys.Header.Revision)),
			)
		}
		res, err := s.cli.Txn(ctx).Then(ops...).Commit()
		if err != nil {
			return nil, err
		}

		for i, name := range batch {
			active := res.Responses[2*i].GetResponseRange().GetKvs()
			if len(active) == 0 {
				continue
			}
			version, err := strconv.ParseUint(string(active[0].Value), 10, 64)
			if err != nil {
				continue // unreadable flow: skip, as before
			}
			if _, ok := specKeys[versionSpecKey(name, version)]; !ok {
				continue // dangling active pointer: skip, as before
			}

			// Status is optional and controller-owned; an undecodable one is
			// reported as absent, matching GetFlow.
			var status *flowpipev1.FlowStatus
			if kvs := res.Responses[2*i+1].GetResponseRange().GetKvs(); len(kvs) > 0 {
				st := &flowpipev1.FlowStatus{}
				if proto.Unmarshal(kvs[0].Value, st) == nil {
					status = st
				}
			}

			out = append(out, &flowpipev1.Flow{Name: name, Version: version, Status: status})
		}
	}

	return out, nil
}

// ============================================================
// DeleteFlow
// ============================================================

func (s *EtcdStore) DeleteFlow(
	ctx context.Context,
	name string,
) error {

	// Without this check "" / "." / ".." resolve to (a parent of) rootPrefix
	// and the prefix delete below would wipe every flow (and schema).
	if err := checkKeySegment("flow", name); err != nil {
		return err
	}

	// Trailing slash: without it the prefix delete would also remove every
	// flow whose name starts with this one ("orders" -> "orders-archive").
	_, err := s.cli.Delete(ctx, flowPrefix(name)+"/", clientv3.WithPrefix())
	return err
}

// ============================================================
// GetFlowStatus (optional, controller-owned)
// ============================================================

func (s *EtcdStore) GetFlowStatus(
	ctx context.Context,
	name string,
) (*flowpipev1.FlowStatus, error) {

	if err := checkKeySegment("flow", name); err != nil {
		return nil, err
	}

	resp, err := s.cli.Get(ctx, statusKey(name))
	if err != nil || len(resp.Kvs) == 0 {
		return nil, nil
	}

	var status flowpipev1.FlowStatus
	if err := proto.Unmarshal(resp.Kvs[0].Value, &status); err != nil {
		return nil, err
	}

	return &status, nil
}

// ============================================================
// RollbackFlow (sets active version)
// ============================================================

func (s *EtcdStore) RollbackFlow(
	ctx context.Context,
	name string,
	version uint64,
) (*flowpipev1.Flow, error) {

	if err := checkKeySegment("flow", name); err != nil {
		return nil, err
	}

	activeResp, err := s.cli.Get(ctx, activeKey(name))
	if err != nil {
		return nil, err
	}
	if len(activeResp.Kvs) == 0 {
		return nil, fmt.Errorf("flow %q %w", name, ErrNotFound)
	}

	if rollbackRaceHook != nil {
		rollbackRaceHook()
	}

	specKey := versionSpecKey(name, version)
	res, err := s.cli.Txn(ctx).If(
		// The active pointer is unchanged (and the flow not deleted) since we
		// read it, so a concurrent update or delete is not silently undone...
		clientv3.Compare(clientv3.ModRevision(activeKey(name)), "=", activeResp.Kvs[0].ModRevision),
		// ...and the target version exists.
		clientv3.Compare(clientv3.CreateRevision(specKey), ">", 0),
	).Then(
		clientv3.OpPut(activeKey(name), strconv.FormatUint(version, 10)),
		clientv3.OpGet(specKey),
	).Else(
		// Read both keys atomically to explain the failure.
		clientv3.OpGet(activeKey(name)),
		clientv3.OpGet(specKey),
	).Commit()
	if err != nil {
		return nil, err
	}
	if !res.Succeeded {
		switch {
		case len(res.Responses[0].GetResponseRange().GetKvs()) == 0:
			return nil, fmt.Errorf("flow %q %w (deleted concurrently)", name, ErrNotFound)
		case len(res.Responses[1].GetResponseRange().GetKvs()) == 0:
			return nil, fmt.Errorf("flow %q version %d does not exist: %w", name, version, ErrNotFound)
		default:
			return nil, fmt.Errorf("flow %q %w", name, ErrConflict)
		}
	}

	var spec flowpipev1.FlowSpec
	if err := proto.Unmarshal(res.Responses[1].GetResponseRange().GetKvs()[0].Value, &spec); err != nil {
		return nil, err
	}
	status, _ := s.GetFlowStatus(ctx, name)

	return &flowpipev1.Flow{
		Name:    name,
		Version: version,
		Spec:    &spec,
		Status:  status,
	}, nil
}
