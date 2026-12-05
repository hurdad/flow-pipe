package loader

import (
	"os"
	"path/filepath"
	"testing"
)

func TestLoadFlowSpec(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "flow.yaml")
	input := []byte("name: example-flow\n")
	if err := os.WriteFile(path, input, 0o600); err != nil {
		t.Fatalf("write temp flow: %v", err)
	}

	spec, err := LoadFlowSpec(path)
	if err != nil {
		t.Fatalf("LoadFlowSpec error: %v", err)
	}
	if spec == nil || spec.Name != "example-flow" {
		t.Fatalf("expected flow name %q, got %+v", "example-flow", spec)
	}
}

func TestLoadFlowSpecInvalidYAML(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "flow.yaml")
	input := []byte("name: [oops\n")
	if err := os.WriteFile(path, input, 0o600); err != nil {
		t.Fatalf("write temp flow: %v", err)
	}

	if _, err := LoadFlowSpec(path); err == nil {
		t.Fatal("expected error for invalid yaml")
	}
}

func TestLoadFlowSpecMissingFile(t *testing.T) {
	if _, err := LoadFlowSpec(filepath.Join(t.TempDir(), "missing.yaml")); err == nil {
		t.Fatal("expected error for missing file")
	}
}

func TestLoadFlowSpecUnencodableValue(t *testing.T) {
	// YAML accepts NaN, JSON cannot encode it.
	path := filepath.Join(t.TempDir(), "flow.yaml")
	if err := os.WriteFile(path, []byte("name: x\nweight: .nan\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadFlowSpec(path); err == nil {
		t.Fatal("expected error for NaN value")
	}
}

func TestLoadFlowSpecUnknownField(t *testing.T) {
	path := filepath.Join(t.TempDir(), "flow.yaml")
	if err := os.WriteFile(path, []byte("name: x\nnot_a_field: 1\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadFlowSpec(path); err == nil {
		t.Fatal("expected error for unknown field")
	}
}
