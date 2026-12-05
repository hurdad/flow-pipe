package store

import (
	"context"
	"encoding/json"
	"fmt"
	"path"
	"sort"
	"strconv"
	"strings"

	"github.com/hurdad/flow-pipe/api/internal/model"
	flowpipev1 "github.com/hurdad/flow-pipe/gen/go/flowpipe/v1"
	clientv3 "go.etcd.io/etcd/client/v3"
)

// ============================================================
// Schema registry key layout
// ============================================================
//
// /flowpipe/schemas/<schema_id>/active
// /flowpipe/schemas/<schema_id>/versions/<version>
//

const schemaRootPrefix = "/flowpipe/schemas"

func schemaPrefix(schemaID string) string {
	return path.Join(schemaRootPrefix, schemaID)
}

func schemaActiveKey(schemaID string) string {
	return path.Join(schemaPrefix(schemaID), "active")
}

func schemaVersionKey(schemaID string, version uint32) string {
	return path.Join(
		schemaPrefix(schemaID),
		"versions",
		strconv.FormatUint(uint64(version), 10),
	)
}

func schemaVersionsPrefix(schemaID string) string {
	return path.Join(schemaPrefix(schemaID), "versions") + "/"
}

// ============================================================
// CreateSchema (version starts at 1)
// ============================================================

func (s *EtcdStore) CreateSchema(
	ctx context.Context,
	schema *model.SchemaDefinition,
) (*model.SchemaDefinition, error) {
	if schema == nil {
		return nil, fmt.Errorf("schema is nil")
	}
	if schema.SchemaID == "" {
		return nil, fmt.Errorf("schema id is required")
	}
	if err := checkKeySegment("schema", schema.SchemaID); err != nil {
		return nil, err
	}
	if schema.Format == flowpipev1.InMemorySchemaFormat_IN_MEMORY_SCHEMA_FORMAT_UNSPECIFIED {
		return nil, fmt.Errorf("schema format is required")
	}
	if len(schema.RawSchema) == 0 {
		return nil, fmt.Errorf("schema payload is required")
	}

	return s.createSchemaVersion(ctx, schema.SchemaID, schema)
}

// ============================================================
// Shared version-creation logic (CAS-safe)
// ============================================================

func (s *EtcdStore) createSchemaVersion(
	ctx context.Context,
	schemaID string,
	schema *model.SchemaDefinition,
) (*model.SchemaDefinition, error) {
	resp, err := s.cli.Get(ctx, schemaActiveKey(schemaID))
	if err != nil {
		return nil, err
	}

	var (
		prevVersion uint64
		nextVersion uint64 = 1
	)

	if len(resp.Kvs) > 0 {
		prevVersion, err = strconv.ParseUint(string(resp.Kvs[0].Value), 10, 64)
		if err != nil {
			return nil, fmt.Errorf("invalid active schema version")
		}
		nextVersion = prevVersion + 1
	}

	schema.Version = uint32(nextVersion)

	payload, err := json.Marshal(schema)
	if err != nil {
		return nil, err
	}

	txn := s.cli.Txn(ctx)

	if len(resp.Kvs) == 0 {
		txn = txn.If(
			clientv3.Compare(
				clientv3.CreateRevision(schemaActiveKey(schemaID)),
				"=",
				0,
			),
		)
	} else {
		txn = txn.If(
			clientv3.Compare(
				clientv3.Value(schemaActiveKey(schemaID)),
				"=",
				string(resp.Kvs[0].Value),
			),
		)
	}

	txn = txn.Then(
		clientv3.OpPut(schemaVersionKey(schemaID, uint32(nextVersion)), string(payload)),
		clientv3.OpPut(schemaActiveKey(schemaID), strconv.FormatUint(nextVersion, 10)),
	)

	res, err := txn.Commit()
	if err != nil {
		return nil, err
	}
	if !res.Succeeded {
		return nil, fmt.Errorf("schema %q %w", schemaID, ErrConflict)
	}

	return schema, nil
}

// ============================================================
// GetSchema
// ============================================================

func (s *EtcdStore) GetSchema(
	ctx context.Context,
	schemaID string,
	version uint32,
) (*model.SchemaDefinition, error) {
	if schemaID == "" {
		return nil, fmt.Errorf("schema id is required")
	}
	if err := checkKeySegment("schema", schemaID); err != nil {
		return nil, err
	}

	if version == 0 {
		activeResp, err := s.cli.Get(ctx, schemaActiveKey(schemaID))
		if err != nil {
			return nil, err
		}
		if len(activeResp.Kvs) == 0 {
			return nil, fmt.Errorf("schema %q %w", schemaID, ErrNotFound)
		}
		activeVersion, err := strconv.ParseUint(string(activeResp.Kvs[0].Value), 10, 64)
		if err != nil {
			return nil, fmt.Errorf("invalid active schema version")
		}
		version = uint32(activeVersion)
	}

	resp, err := s.cli.Get(ctx, schemaVersionKey(schemaID, version))
	if err != nil {
		return nil, err
	}
	if len(resp.Kvs) == 0 {
		return nil, fmt.Errorf("schema %q version %d %w", schemaID, version, ErrNotFound)
	}

	var schema model.SchemaDefinition
	if err := json.Unmarshal(resp.Kvs[0].Value, &schema); err != nil {
		return nil, err
	}

	return &schema, nil
}

// ============================================================
// ListSchemaVersions
// ============================================================

// ListSchemaVersions returns up to pageSize versions of a schema in ascending
// version order, starting after pageToken, and the token for the next page
// ("" on the last page). An unknown schema id yields an empty list.
func (s *EtcdStore) ListSchemaVersions(
	ctx context.Context,
	schemaID string,
	pageSize int,
	pageToken string,
) ([]*model.SchemaDefinition, string, error) {
	if schemaID == "" {
		return nil, "", fmt.Errorf("schema id is required")
	}
	if err := checkKeySegment("schema", schemaID); err != nil {
		return nil, "", err
	}
	if pageSize <= 0 {
		pageSize = DefaultPageSize
	}
	var after uint64
	if pageToken != "" {
		last, err := decodePageToken(pageToken, schemaTokenKind)
		if err == nil {
			after, err = strconv.ParseUint(last, 10, 32)
		}
		if err != nil {
			return nil, "", fmt.Errorf("%w: invalid page token", ErrInvalidArgument)
		}
	}

	// Version keys sort as strings ("10" < "2"), so list the keys, order
	// them numerically and fetch only the requested page's values.
	keys, err := s.cli.Get(ctx, schemaVersionsPrefix(schemaID), clientv3.WithPrefix(), clientv3.WithKeysOnly())
	if err != nil {
		return nil, "", err
	}
	var versions []uint32
	for _, kv := range keys.Kvs {
		num := strings.TrimPrefix(string(kv.Key), schemaVersionsPrefix(schemaID))
		if v, err := strconv.ParseUint(num, 10, 32); err == nil && v > after {
			versions = append(versions, uint32(v))
		}
	}
	sort.Slice(versions, func(i, j int) bool { return versions[i] < versions[j] })

	next := ""
	if len(versions) > pageSize {
		versions = versions[:pageSize]
		next = encodePageToken(schemaTokenKind, strconv.FormatUint(uint64(versions[pageSize-1]), 10))
	}

	schemas := make([]*model.SchemaDefinition, 0, len(versions))
	for start := 0; start < len(versions); start += maxTxnBatch {
		batch := versions[start:min(start+maxTxnBatch, len(versions))]
		ops := make([]clientv3.Op, 0, len(batch))
		for _, v := range batch {
			// Same revision as the key listing, for a consistent page.
			ops = append(ops, clientv3.OpGet(schemaVersionKey(schemaID, v), clientv3.WithRev(keys.Header.Revision)))
		}
		res, err := s.cli.Txn(ctx).Then(ops...).Commit()
		if err != nil {
			return nil, "", err
		}
		for _, r := range res.Responses {
			for _, kv := range r.GetResponseRange().GetKvs() {
				var schema model.SchemaDefinition
				if err := json.Unmarshal(kv.Value, &schema); err != nil {
					return nil, "", err
				}
				schemas = append(schemas, &schema)
			}
		}
	}

	return schemas, next, nil
}

// ============================================================
// DeleteSchema
// ============================================================

// deleteSchemaAttempts bounds retries when flows change while DeleteSchema
// checks them for references.
const deleteSchemaAttempts = 5

// DeleteSchema deletes every version of a schema. It fails with
// ErrFailedPrecondition while the active version of any flow references the
// schema in this registry (queues with a registry_url are not counted).
func (s *EtcdStore) DeleteSchema(
	ctx context.Context,
	schemaID string,
) error {
	if schemaID == "" {
		return fmt.Errorf("schema id is required")
	}
	// "." / ".." would resolve to (a parent of) schemaRootPrefix and the
	// prefix delete below would wipe every schema (and flow).
	if err := checkKeySegment("schema", schemaID); err != nil {
		return err
	}

	for attempt := 0; attempt < deleteSchemaAttempts; attempt++ {
		// Pin a revision, check every active flow spec at it, then delete
		// only if no flow key changed since: a flow created or updated
		// concurrently to reference this schema cannot be missed.
		head, err := s.cli.Get(ctx, healthKey, clientv3.WithCountOnly())
		if err != nil {
			return err
		}
		rev := head.Header.Revision

		var users []string
		err = s.activeSpecs(ctx, rev, func(spec *flowpipev1.FlowSpec) {
			for _, ref := range schemaRefs(spec) {
				if ref.schemaID == schemaID {
					users = append(users, spec.GetName())
					return
				}
			}
		})
		if err != nil {
			return err
		}
		if len(users) > 0 {
			sort.Strings(users)
			return fmt.Errorf("%w: schema %q is referenced by flow(s) %s", ErrFailedPrecondition, schemaID, strings.Join(users, ", "))
		}

		if deleteSchemaRaceHook != nil {
			deleteSchemaRaceHook()
		}

		// Trailing slash: without it the prefix delete would also remove every
		// schema whose id starts with this one ("orders" -> "orders-v2").
		res, err := s.cli.Txn(ctx).If(
			clientv3.Compare(clientv3.ModRevision(rootPrefix+"/"), "<", rev+1).WithPrefix(),
		).Then(
			clientv3.OpDelete(schemaPrefix(schemaID)+"/", clientv3.WithPrefix()),
		).Commit()
		if err != nil {
			return err
		}
		if res.Succeeded {
			return nil
		}
	}
	return fmt.Errorf("schema %q %w (flows kept changing during the reference check)", schemaID, ErrConflict)
}
