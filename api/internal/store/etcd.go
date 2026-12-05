package store

import (
	"context"
	"fmt"
	"log/slog"
	"path"
	"sort"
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

	// maxFlowVersions caps the versions kept per flow; 0 keeps every version.
	maxFlowVersions int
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

// SetMaxFlowVersions sets how many versions are kept per flow (0 =
// unlimited). After each successful create/update the oldest versions beyond
// the limit are pruned; the active version is never pruned.
func (s *EtcdStore) SetMaxFlowVersions(n int) {
	s.maxFlowVersions = max(n, 0)
}

func (s *EtcdStore) Close() error {
	return s.cli.Close()
}

// healthKey is read (never written) by Ping.
const healthKey = "/flowpipe/health"

// Ping reports whether etcd can serve a linearizable read, which needs a
// quorum with a leader: a reachable member without one is not healthy.
func (s *EtcdStore) Ping(ctx context.Context) error {
	_, err := s.cli.Get(ctx, healthKey, clientv3.WithCountOnly())
	return err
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
// createNewVersion / RollbackFlow / DeleteSchema so tests can force a lost
// race.
var createRaceHook, rollbackRaceHook, deleteSchemaRaceHook func()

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

// flowNameFromActiveKey returns the flow name of a /flowpipe/flows/<name>/active
// key; ok is false for any other key.
func flowNameFromActiveKey(key string) (string, bool) {
	rest, found := strings.CutPrefix(key, rootPrefix+"/")
	if !found {
		return "", false
	}
	name, found := strings.CutSuffix(rest, "/active")
	if !found || name == "" || strings.Contains(name, "/") {
		return "", false
	}
	return name, true
}

// maxTxnBatch bounds the operations (or comparisons) of one transaction;
// etcd rejects transactions above --max-txn-ops (default 128).
const maxTxnBatch = 100

// maxSchemaRefs bounds the distinct registry schemas one flow may reference:
// each becomes a comparison in the version-create transaction.
const maxSchemaRefs = 64

// ============================================================
// CreateFlow (version starts at 1)
// ============================================================

// CreateFlow stores the first version of a new flow. A flow that already
// exists is ErrAlreadyExists: use UpdateFlow to add a version.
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

	return s.createNewVersion(ctx, spec.Name, spec, false, nil)
}

// ============================================================
// UpdateFlow (creates new version)
// ============================================================

// UpdateFlow stores spec as a new version of an existing flow and makes it
// active. When expectedVersion is non-nil the update only succeeds while it
// is still the active version (ErrConflict otherwise).
func (s *EtcdStore) UpdateFlow(
	ctx context.Context,
	name string,
	spec *flowpipev1.FlowSpec,
	expectedVersion *uint64,
) (*flowpipev1.Flow, error) {

	if spec == nil {
		return nil, fmt.Errorf("spec is nil")
	}
	if err := checkKeySegment("flow", name); err != nil {
		return nil, err
	}
	spec.Name = name

	// Update never creates a flow: a missing flow is ErrNotFound.
	return s.createNewVersion(ctx, name, spec, true, expectedVersion)
}

// schemaRef is a registry schema a flow's queue depends on.
type schemaRef struct {
	queue    string
	schemaID string
	version  uint32 // 0 = the schema's active version
	key      string // etcd key that must exist
}

// schemaRefs returns the registry schemas spec references, one per distinct
// key. Queues whose schema names an external registry (registry_url) are not
// checked: this registry is not authoritative for them.
func schemaRefs(spec *flowpipev1.FlowSpec) []schemaRef {
	var refs []schemaRef
	seen := map[string]bool{}
	for _, q := range spec.GetQueues() {
		sc := q.GetSchema()
		if sc == nil || sc.GetSchemaId() == "" || sc.GetRegistryUrl() != "" {
			continue
		}
		ref := schemaRef{queue: q.GetName(), schemaID: sc.GetSchemaId(), version: sc.GetVersion()}
		if ref.version == 0 {
			ref.key = schemaActiveKey(ref.schemaID)
		} else {
			ref.key = schemaVersionKey(ref.schemaID, ref.version)
		}
		if !seen[ref.key] {
			seen[ref.key] = true
			refs = append(refs, ref)
		}
	}
	return refs
}

func (r schemaRef) String() string {
	if r.version == 0 {
		return fmt.Sprintf("queue %q references schema %q, which is not in the schema registry", r.queue, r.schemaID)
	}
	return fmt.Sprintf("queue %q references schema %q version %d, which is not in the schema registry", r.queue, r.schemaID, r.version)
}

// ============================================================
// Shared version-creation logic (CAS-safe)
// ============================================================

func (s *EtcdStore) createNewVersion(
	ctx context.Context,
	name string,
	spec *flowpipev1.FlowSpec,
	isUpdate bool,
	expectedVersion *uint64,
) (*flowpipev1.Flow, error) {

	refs := schemaRefs(spec)
	if len(refs) > maxSchemaRefs {
		return nil, fmt.Errorf("%w: flow references %d registry schemas, more than the maximum of %d", ErrInvalidArgument, len(refs), maxSchemaRefs)
	}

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
		if !isUpdate {
			return nil, fmt.Errorf("flow %q %w (use update to add a version)", name, ErrAlreadyExists)
		}
	} else if isUpdate {
		return nil, fmt.Errorf("flow %q %w", name, ErrNotFound)
	}
	if expectedVersion != nil && *expectedVersion != activeVersion {
		return nil, versionMismatch(name, activeVersion, *expectedVersion)
	}

	// The next version is one past the highest version ever written, not
	// past the active one: after a rollback the active version is older than
	// the newest, and active+1 would overwrite an existing immutable version.
	versions, err := s.cli.Get(ctx, versionsPrefix(name), clientv3.WithPrefix(), clientv3.WithKeysOnly())
	if err != nil {
		return nil, err
	}
	existing := make([]uint64, 0, len(versions.Kvs)+1)
	maxVersion := activeVersion
	for _, kv := range versions.Kvs {
		if v, ok := parseVersionSpecKey(name, string(kv.Key)); ok {
			existing = append(existing, v)
			maxVersion = max(maxVersion, v)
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
	cmps := []clientv3.Cmp{
		// Nobody moved (or deleted) the active pointer since we read it,
		// which also makes the expected_version check above atomic...
		clientv3.Compare(clientv3.ModRevision(activeKey(name)), "=", activeModRev),
		// ...and versions are immutable: never overwrite an existing one.
		clientv3.Compare(clientv3.CreateRevision(specKey), "=", 0),
	}
	// Every referenced schema still exists when the version is written, so a
	// concurrent DeleteSchema cannot slip in between check and write.
	elseOps := []clientv3.Op{clientv3.OpGet(activeKey(name))}
	for _, r := range refs {
		cmps = append(cmps, clientv3.Compare(clientv3.CreateRevision(r.key), ">", 0))
		elseOps = append(elseOps, clientv3.OpGet(r.key, clientv3.WithCountOnly()))
	}
	res, err := s.cli.Txn(ctx).If(cmps...).Then(
		clientv3.OpPut(specKey, string(specBytes)),
		clientv3.OpPut(activeKey(name), strconv.FormatUint(nextVersion, 10)),
	).Else(elseOps...).Commit()
	if err != nil {
		return nil, err
	}
	if !res.Succeeded {
		// A missing schema is the caller's to fix, so report it first.
		for i, r := range refs {
			if res.Responses[i+1].GetResponseRange().GetCount() == 0 {
				return nil, fmt.Errorf("%w: %s", ErrFailedPrecondition, r)
			}
		}
		if !isUpdate && len(res.Responses[0].GetResponseRange().GetKvs()) > 0 {
			return nil, fmt.Errorf("flow %q %w (created concurrently)", name, ErrAlreadyExists)
		}
		return nil, fmt.Errorf("flow %q %w", name, ErrConflict)
	}

	s.pruneVersions(ctx, name, nextVersion, append(existing, nextVersion))

	return &flowpipev1.Flow{
		Name:    name,
		Version: nextVersion,
		Spec:    spec,
		Status:  nil,
	}, nil
}

// versionMismatch is the ErrConflict for a failed expected_version check.
func versionMismatch(name string, active, expected uint64) error {
	return fmt.Errorf("flow %q active version is %d, not the expected %d: %w", name, active, expected, ErrConflict)
}

// pruneVersions deletes the oldest versions of a flow beyond
// maxFlowVersions, right after active (the newest) was written. It never
// deletes active, and only deletes while active is still the active version,
// so a concurrent rollback to an old version cannot have its target removed.
// Failures are logged, not returned: the new version is already committed and
// the next create/update prunes again.
func (s *EtcdStore) pruneVersions(ctx context.Context, name string, active uint64, versions []uint64) {
	if s.maxFlowVersions <= 0 || len(versions) <= s.maxFlowVersions {
		return
	}
	sort.Slice(versions, func(i, j int) bool { return versions[i] < versions[j] })
	excess := len(versions) - s.maxFlowVersions
	var doomed []uint64
	for _, v := range versions {
		if len(doomed) == excess {
			break
		}
		if v != active {
			doomed = append(doomed, v)
		}
	}
	for start := 0; start < len(doomed); start += maxTxnBatch {
		batch := doomed[start:min(start+maxTxnBatch, len(doomed))]
		ops := make([]clientv3.Op, 0, len(batch))
		for _, v := range batch {
			ops = append(ops, clientv3.OpDelete(versionSpecKey(name, v)))
		}
		res, err := s.cli.Txn(ctx).If(
			clientv3.Compare(clientv3.Value(activeKey(name)), "=", strconv.FormatUint(active, 10)),
		).Then(ops...).Commit()
		if err != nil || !res.Succeeded {
			slog.WarnContext(ctx, "flow version pruning skipped",
				slog.String("flow_name", name), slog.Any("error", err))
			return
		}
	}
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

	return &flowpipev1.Flow{
		Name:    name,
		Version: version,
		Spec:    &spec,
		Status:  s.optionalStatus(ctx, name),
	}, nil
}

// ============================================================
// ListFlows
// ============================================================

// listFlowsBatch is the number of flows read per transaction. Each flow costs
// two Get ops and etcd rejects transactions above --max-txn-ops (default 128).
const listFlowsBatch = 50

// listKeysBatch is the number of keys read per range request while scanning
// for flows.
const listKeysBatch = 1000

// DefaultPageSize is used when a list request does not set a page size.
const DefaultPageSize = 100

// ListFlows returns up to pageSize flows (name, active version, status) in
// key order, starting after pageToken, and the token for the next page ("" on
// the last page). Spec is left nil: callers only need summaries, and decoding
// every spec does not scale. Flows with an unusable active pointer are
// skipped.
func (s *EtcdStore) ListFlows(
	ctx context.Context,
	pageSize int,
	pageToken string,
) ([]*flowpipev1.Flow, string, error) {

	if pageSize <= 0 {
		pageSize = DefaultPageSize
	}
	start := rootPrefix + "/"
	if pageToken != "" {
		after, err := decodePageToken(pageToken, flowTokenKind)
		if err == nil {
			err = checkKeySegment("flow", after)
		}
		if err != nil {
			return nil, "", fmt.Errorf("%w: invalid page token", ErrInvalidArgument)
		}
		// '0' is the byte after '/': start past every key of `after`.
		start = flowPrefix(after) + "0"
	}
	end := clientv3.GetPrefixRangeEnd(rootPrefix + "/")

	// One extra flow tells whether another page exists.
	want := pageSize + 1
	out := []*flowpipev1.Flow{}
	var rev int64
	for len(out) < want {
		opts := []clientv3.OpOption{clientv3.WithRange(end), clientv3.WithKeysOnly(), clientv3.WithLimit(listKeysBatch)}
		if rev != 0 {
			// Keep later key batches consistent with the first one.
			opts = append(opts, clientv3.WithRev(rev))
		}
		keys, err := s.cli.Get(ctx, start, opts...)
		if err != nil {
			return nil, "", err
		}
		if rev == 0 {
			rev = keys.Header.Revision
		}

		var names []string
		for _, kv := range keys.Kvs {
			if name, ok := flowNameFromActiveKey(string(kv.Key)); ok {
				names = append(names, name)
			}
		}
		flows, err := s.flowSummaries(ctx, names, rev, want-len(out))
		if err != nil {
			return nil, "", err
		}
		out = append(out, flows...)

		if !keys.More || len(keys.Kvs) == 0 {
			break
		}
		start = string(keys.Kvs[len(keys.Kvs)-1].Key) + "\x00"
	}

	if len(out) > pageSize {
		out = out[:pageSize]
		return out, encodePageToken(flowTokenKind, out[pageSize-1].Name), nil
	}
	return out, "", nil
}

// flowSummaries reads the active version and status of the named flows at
// revision rev, in batches that respect etcd's txn op limit, and returns at
// most limit usable ones.
func (s *EtcdStore) flowSummaries(ctx context.Context, names []string, rev int64, limit int) ([]*flowpipev1.Flow, error) {
	out := []*flowpipev1.Flow{}
	for start := 0; start < len(names) && len(out) < limit; start += listFlowsBatch {
		batch := names[start:min(start+listFlowsBatch, len(names))]
		ops := make([]clientv3.Op, 0, 2*len(batch))
		for _, name := range batch {
			ops = append(ops,
				clientv3.OpGet(activeKey(name), clientv3.WithRev(rev)),
				clientv3.OpGet(statusKey(name), clientv3.WithRev(rev)),
			)
		}
		res, err := s.cli.Txn(ctx).Then(ops...).Commit()
		if err != nil {
			return nil, err
		}

		// Flows whose active pointer parses; their spec keys are checked next.
		var cands []*flowpipev1.Flow
		var specOps []clientv3.Op
		for i, name := range batch {
			active := res.Responses[2*i].GetResponseRange().GetKvs()
			if len(active) == 0 {
				continue
			}
			version, err := strconv.ParseUint(string(active[0].Value), 10, 64)
			if err != nil {
				continue // unreadable flow: skip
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
			cands = append(cands, &flowpipev1.Flow{Name: name, Version: version, Status: status})
			specOps = append(specOps, clientv3.OpGet(versionSpecKey(name, version), clientv3.WithCountOnly(), clientv3.WithRev(rev)))
		}
		if len(specOps) == 0 {
			continue
		}
		specRes, err := s.cli.Txn(ctx).Then(specOps...).Commit()
		if err != nil {
			return nil, err
		}
		for i, flow := range cands {
			if specRes.Responses[i].GetResponseRange().GetCount() == 0 {
				continue // dangling active pointer: skip
			}
			if len(out) < limit {
				out = append(out, flow)
			}
		}
	}
	return out, nil
}

// ============================================================
// ListFlowVersions
// ============================================================

// ListFlowVersions returns every stored version of a flow, newest first, with
// the active one marked.
func (s *EtcdStore) ListFlowVersions(
	ctx context.Context,
	name string,
) ([]*flowpipev1.FlowVersionSummary, error) {

	if err := checkKeySegment("flow", name); err != nil {
		return nil, err
	}

	// One txn: the active pointer and version list are mutually consistent.
	res, err := s.cli.Txn(ctx).Then(
		clientv3.OpGet(activeKey(name)),
		clientv3.OpGet(versionsPrefix(name), clientv3.WithPrefix(), clientv3.WithKeysOnly()),
	).Commit()
	if err != nil {
		return nil, err
	}
	activeKvs := res.Responses[0].GetResponseRange().GetKvs()
	if len(activeKvs) == 0 {
		return nil, fmt.Errorf("flow %q %w", name, ErrNotFound)
	}
	active, err := strconv.ParseUint(string(activeKvs[0].Value), 10, 64)
	if err != nil {
		return nil, fmt.Errorf("invalid active version")
	}

	var versions []uint64
	for _, kv := range res.Responses[1].GetResponseRange().GetKvs() {
		if v, ok := parseVersionSpecKey(name, string(kv.Key)); ok {
			versions = append(versions, v)
		}
	}
	sort.Slice(versions, func(i, j int) bool { return versions[i] > versions[j] })

	out := make([]*flowpipev1.FlowVersionSummary, 0, len(versions))
	for _, v := range versions {
		out = append(out, &flowpipev1.FlowVersionSummary{Version: v, Active: v == active})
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

// GetFlowStatus returns the controller-written status of a flow. A flow that
// does not exist is ErrNotFound; a flow the controller has not reported on
// yet has an empty status. Read and decode errors are returned.
func (s *EtcdStore) GetFlowStatus(
	ctx context.Context,
	name string,
) (*flowpipev1.FlowStatus, error) {

	if err := checkKeySegment("flow", name); err != nil {
		return nil, err
	}

	res, err := s.cli.Txn(ctx).Then(
		clientv3.OpGet(activeKey(name), clientv3.WithCountOnly()),
		clientv3.OpGet(statusKey(name)),
	).Commit()
	if err != nil {
		return nil, err
	}
	if res.Responses[0].GetResponseRange().GetCount() == 0 {
		return nil, fmt.Errorf("flow %q %w", name, ErrNotFound)
	}
	kvs := res.Responses[1].GetResponseRange().GetKvs()
	if len(kvs) == 0 {
		return &flowpipev1.FlowStatus{}, nil
	}

	var status flowpipev1.FlowStatus
	if err := proto.Unmarshal(kvs[0].Value, &status); err != nil {
		return nil, fmt.Errorf("decode status of flow %q: %w", name, err)
	}

	return &status, nil
}

// optionalStatus returns a flow's status for embedding in a Flow, or nil when
// there is none or it cannot be read: the spec is what the caller asked for.
func (s *EtcdStore) optionalStatus(ctx context.Context, name string) *flowpipev1.FlowStatus {
	resp, err := s.cli.Get(ctx, statusKey(name))
	if err != nil || len(resp.Kvs) == 0 {
		return nil
	}
	var status flowpipev1.FlowStatus
	if proto.Unmarshal(resp.Kvs[0].Value, &status) != nil {
		return nil
	}
	return &status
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

	return &flowpipev1.Flow{
		Name:    name,
		Version: version,
		Spec:    &spec,
		Status:  s.optionalStatus(ctx, name),
	}, nil
}

// ============================================================
// Active specs (schema reference checks)
// ============================================================

// activeSpecs calls fn with the active spec of every flow, read at revision
// rev. Flows whose active pointer or spec is unusable are skipped.
func (s *EtcdStore) activeSpecs(ctx context.Context, rev int64, fn func(*flowpipev1.FlowSpec)) error {
	start := rootPrefix + "/"
	end := clientv3.GetPrefixRangeEnd(start)
	for {
		keys, err := s.cli.Get(ctx, start, clientv3.WithRange(end), clientv3.WithKeysOnly(),
			clientv3.WithLimit(listKeysBatch), clientv3.WithRev(rev))
		if err != nil {
			return err
		}
		var names []string
		for _, kv := range keys.Kvs {
			if name, ok := flowNameFromActiveKey(string(kv.Key)); ok {
				names = append(names, name)
			}
		}
		for i := 0; i < len(names); i += maxTxnBatch {
			batch := names[i:min(i+maxTxnBatch, len(names))]
			ops := make([]clientv3.Op, 0, len(batch))
			for _, name := range batch {
				ops = append(ops, clientv3.OpGet(activeKey(name), clientv3.WithRev(rev)))
			}
			res, err := s.cli.Txn(ctx).Then(ops...).Commit()
			if err != nil {
				return err
			}
			specOps := make([]clientv3.Op, 0, len(batch))
			for j, name := range batch {
				kvs := res.Responses[j].GetResponseRange().GetKvs()
				if len(kvs) == 0 {
					continue
				}
				v, err := strconv.ParseUint(string(kvs[0].Value), 10, 64)
				if err != nil {
					continue
				}
				specOps = append(specOps, clientv3.OpGet(versionSpecKey(name, v), clientv3.WithRev(rev)))
			}
			if len(specOps) == 0 {
				continue
			}
			specRes, err := s.cli.Txn(ctx).Then(specOps...).Commit()
			if err != nil {
				return err
			}
			for _, r := range specRes.Responses {
				kvs := r.GetResponseRange().GetKvs()
				if len(kvs) == 0 {
					continue
				}
				var spec flowpipev1.FlowSpec
				if proto.Unmarshal(kvs[0].Value, &spec) == nil {
					fn(&spec)
				}
			}
		}
		if !keys.More || len(keys.Kvs) == 0 {
			return nil
		}
		start = string(keys.Kvs[len(keys.Kvs)-1].Key) + "\x00"
	}
}
