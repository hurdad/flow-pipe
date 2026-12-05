package store

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/hurdad/flow-pipe/api/internal/model"
	flowpipev1 "github.com/hurdad/flow-pipe/gen/go/flowpipe/v1"
)

func jsonSchema(id string) *model.SchemaDefinition {
	return &model.SchemaDefinition{
		SchemaID:  id,
		Format:    flowpipev1.InMemorySchemaFormat_IN_MEMORY_SCHEMA_FORMAT_JSON,
		RawSchema: []byte(`{"type":"object"}`),
	}
}

func TestCreateSchemaValidation(t *testing.T) {
	st := newClosedStore(t)
	ctx := context.Background()

	cases := []struct {
		name   string
		schema *model.SchemaDefinition
		want   string
	}{
		{"nil", nil, "schema is nil"},
		{"no id", &model.SchemaDefinition{Format: flowpipev1.InMemorySchemaFormat_IN_MEMORY_SCHEMA_FORMAT_JSON, RawSchema: []byte("x")}, "schema id is required"},
		{"no format", &model.SchemaDefinition{SchemaID: "s", RawSchema: []byte("x")}, "schema format is required"},
		{"no payload", &model.SchemaDefinition{SchemaID: "s", Format: flowpipev1.InMemorySchemaFormat_IN_MEMORY_SCHEMA_FORMAT_JSON}, "schema payload is required"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := st.CreateSchema(ctx, tc.schema); err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("expected %q, got %v", tc.want, err)
			}
		})
	}

	if _, err := st.GetSchema(ctx, "", 0); err == nil {
		t.Error("GetSchema: expected error for empty id")
	}
	if _, _, err := st.ListSchemaVersions(ctx, "", 0, ""); err == nil {
		t.Error("ListSchemaVersions: expected error for empty id")
	}
	if err := st.DeleteSchema(ctx, ""); err == nil {
		t.Error("DeleteSchema: expected error for empty id")
	}
}

func TestSchemaSpecificVersionAndPrefixIsolation(t *testing.T) {
	st := newTestStore(t)
	ctx := context.Background()

	for i := 0; i < 2; i++ {
		if _, err := st.CreateSchema(ctx, jsonSchema("orders")); err != nil {
			t.Fatalf("CreateSchema orders: %v", err)
		}
	}
	if _, err := st.CreateSchema(ctx, jsonSchema("orders-v2")); err != nil {
		t.Fatalf("CreateSchema orders-v2: %v", err)
	}

	v1, err := st.GetSchema(ctx, "orders", 1)
	if err != nil || v1.Version != 1 {
		t.Fatalf("GetSchema v1 = %+v, %v", v1, err)
	}
	if _, err := st.GetSchema(ctx, "orders", 9); err == nil || !strings.Contains(err.Error(), "version 9 not found") {
		t.Fatalf("expected version-not-found, got %v", err)
	}

	if err := st.DeleteSchema(ctx, "orders"); err != nil {
		t.Fatalf("DeleteSchema: %v", err)
	}
	if _, err := st.GetSchema(ctx, "orders-v2", 0); err != nil {
		t.Fatalf("deleting %q removed %q too: %v", "orders", "orders-v2", err)
	}
}

func TestSchemaCorruptData(t *testing.T) {
	st := newTestStore(t)
	ctx := context.Background()

	if _, err := st.cli.Put(ctx, schemaActiveKey("bad"), "nope"); err != nil {
		t.Fatalf("put: %v", err)
	}
	if _, err := st.CreateSchema(ctx, jsonSchema("bad")); err == nil || !strings.Contains(err.Error(), "invalid active schema version") {
		t.Fatalf("CreateSchema: expected invalid active version, got %v", err)
	}
	if _, err := st.GetSchema(ctx, "bad", 0); err == nil || !strings.Contains(err.Error(), "invalid active schema version") {
		t.Fatalf("GetSchema: expected invalid active version, got %v", err)
	}

	if _, err := st.cli.Put(ctx, schemaVersionKey("garbled", 1), "{not json"); err != nil {
		t.Fatalf("put: %v", err)
	}
	if _, err := st.GetSchema(ctx, "garbled", 1); err == nil {
		t.Fatal("GetSchema: expected JSON error")
	}
	if _, _, err := st.ListSchemaVersions(ctx, "garbled", 0, ""); err == nil {
		t.Fatal("ListSchemaVersions: expected JSON error")
	}
}

func TestSchemaStoreErrorsFromEtcd(t *testing.T) {
	st := newClosedStore(t)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	if _, err := st.CreateSchema(ctx, jsonSchema("x")); err == nil {
		t.Error("CreateSchema: expected error")
	}
	if _, err := st.GetSchema(ctx, "x", 0); err == nil {
		t.Error("GetSchema(active): expected error")
	}
	if _, err := st.GetSchema(ctx, "x", 1); err == nil {
		t.Error("GetSchema(v1): expected error")
	}
	if _, _, err := st.ListSchemaVersions(ctx, "x", 0, ""); err == nil {
		t.Error("ListSchemaVersions: expected error")
	}
	if err := st.DeleteSchema(ctx, "x"); err == nil {
		t.Error("DeleteSchema: expected error")
	}
}
