package validate_test

import (
	"errors"
	"strings"
	"testing"

	flowpipev1 "github.com/hurdad/flow-pipe/gen/go/flowpipe/v1"
	"github.com/hurdad/flow-pipe/pkg/flow/validate"
)

func TestFlowName(t *testing.T) {
	valid := []string{"a", "0", "orders", "simple-pipeline", "a1-b2", strings.Repeat("a", validate.MaxFlowNameLength)}
	for _, name := range valid {
		if err := validate.FlowName(name); err != nil {
			t.Errorf("FlowName(%q) = %v, want nil", name, err)
		}
	}

	invalid := []string{
		"", ".", "..", "../schemas/x", "a/b", "/a", "a/", "Orders", "a_b", "a.b",
		"-a", "a-", " a", "a b", strings.Repeat("a", validate.MaxFlowNameLength+1),
	}
	for _, name := range invalid {
		err := validate.FlowName(name)
		var vErr *validate.Error
		if !errors.As(err, &vErr) || vErr.Field != "name" {
			t.Errorf("FlowName(%q) = %v, want a name validation error", name, err)
		}
	}
}

func TestSchemaID(t *testing.T) {
	valid := []string{"trade", "trade_normalized", "orders.v2", "Orders-1", "a", strings.Repeat("a", validate.MaxSchemaIDLength)}
	for _, id := range valid {
		if err := validate.SchemaID(id); err != nil {
			t.Errorf("SchemaID(%q) = %v, want nil", id, err)
		}
	}

	invalid := []string{
		"", ".", "..", "../flows/x", "a/b", "/a", "_a", "a.", "a b",
		strings.Repeat("a", validate.MaxSchemaIDLength+1),
	}
	for _, id := range invalid {
		err := validate.SchemaID(id)
		var vErr *validate.Error
		if !errors.As(err, &vErr) || vErr.Field != "schema_id" {
			t.Errorf("SchemaID(%q) = %v, want a schema_id validation error", id, err)
		}
	}
}

func TestValidateRejectsUnsafeName(t *testing.T) {
	spec := &flowpipev1.FlowSpec{
		Name:   "..",
		Stages: []*flowpipev1.StageSpec{{Name: "s", Type: "noop", Threads: 1}},
	}
	err := validate.Validate(spec)
	var vErr *validate.Error
	if !errors.As(err, &vErr) || vErr.Field != "name" {
		t.Fatalf("Validate(name %q) = %v, want a name validation error", spec.Name, err)
	}
}
