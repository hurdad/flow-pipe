package validate

import (
	"fmt"
	"regexp"
)

// MaxFlowNameLength caps flow names. The controller derives Kubernetes object
// names from the flow name, and a CronJob name may be at most 52 characters
// (the Job controller appends an 11-character suffix to the 63-char limit).
const MaxFlowNameLength = 52

// MaxSchemaIDLength caps schema ids so etcd keys stay bounded.
const MaxSchemaIDLength = 128

// flowNameRE is a DNS-1123 label: lowercase alphanumerics and '-', starting
// and ending with an alphanumeric. Besides keeping Kubernetes happy, it rules
// out '/', '.' and "..", which would otherwise escape the flow's etcd keyspace.
var flowNameRE = regexp.MustCompile(`^[a-z0-9]([-a-z0-9]*[a-z0-9])?$`)

// schemaIDRE is looser than a flow name (schema ids are never Kubernetes
// names, and existing flows use ids such as "trade_normalized") but still a
// single path segment: no '/', and it cannot be "." or "..".
var schemaIDRE = regexp.MustCompile(`^[A-Za-z0-9]([A-Za-z0-9._-]*[A-Za-z0-9])?$`)

// FlowName reports whether name is a valid flow name.
func FlowName(name string) error {
	if name == "" {
		return &Error{"name", "flow name is required"}
	}
	if len(name) > MaxFlowNameLength {
		return &Error{"name", fmt.Sprintf("flow name %q is longer than %d characters", name, MaxFlowNameLength)}
	}
	if !flowNameRE.MatchString(name) {
		return &Error{"name", fmt.Sprintf(
			"flow name %q must consist of lowercase alphanumerics or '-', and start and end with an alphanumeric", name)}
	}
	return nil
}

// SchemaID reports whether id is a valid schema registry id.
func SchemaID(id string) error {
	if id == "" {
		return &Error{"schema_id", "schema id is required"}
	}
	if len(id) > MaxSchemaIDLength {
		return &Error{"schema_id", fmt.Sprintf("schema id %q is longer than %d characters", id, MaxSchemaIDLength)}
	}
	if !schemaIDRE.MatchString(id) {
		return &Error{"schema_id", fmt.Sprintf(
			"schema id %q must consist of alphanumerics, '.', '_' or '-', and start and end with an alphanumeric", id)}
	}
	return nil
}
