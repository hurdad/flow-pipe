package validate

import (
	"fmt"
	"regexp"
	"sort"
	"strings"
	"time"

	// Embed the IANA time zone database so time_zone validation does not
	// depend on the host (or container image) shipping zoneinfo files.
	_ "time/tzdata"

	flowpipev1 "github.com/hurdad/flow-pipe/gen/go/flowpipe/v1"
)

// MaxReplicas caps KubernetesSettings.replicas.
const MaxReplicas = 1000

// The rules below reimplement the documented Kubernetes API validation
// (k8s.io/apimachinery/pkg/util/validation) for the fields the controller
// copies into pod specs. That package is not a dependency of this module and
// is too heavy to add for a handful of regular expressions.
var (
	// IsEnvVarName.
	envVarNameRE = regexp.MustCompile(`^[-._a-zA-Z][-._a-zA-Z0-9]*$`)
	// The name part of a qualified name (label/annotation key) and a
	// non-empty label value.
	qualifiedNamePartRE = regexp.MustCompile(`^([A-Za-z0-9][-A-Za-z0-9_.]*)?[A-Za-z0-9]$`)
	// A DNS-1123 subdomain, used as a qualified-name prefix.
	dns1123SubdomainRE = regexp.MustCompile(`^[a-z0-9]([-a-z0-9]*[a-z0-9])?(\.[a-z0-9]([-a-z0-9]*[a-z0-9])?)*$`)
)

const (
	qualifiedNameMaxLength    = 63
	labelValueMaxLength       = 63
	dns1123SubdomainMaxLength = 253
	// totalAnnotationSizeLimit is the apiserver's cap on the summed size of
	// all annotation keys and values of an object.
	totalAnnotationSizeLimit = 256 * 1024
)

// sortedKeys returns the keys of m in order, so the first reported error is
// deterministic.
func sortedKeys(m map[string]string) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

// validateEnv checks environment variable names (IsEnvVarName).
func validateEnv(env map[string]string) error {
	for _, name := range sortedKeys(env) {
		if !envVarNameRE.MatchString(name) || name == "." || name == ".." || strings.HasPrefix(name, "..") {
			return &Error{"env", fmt.Sprintf(
				"invalid environment variable name %q: must consist of alphabetic characters, digits, '_', '-' or '.', must not start with a digit and must not be or start with '..'", name)}
		}
	}
	return nil
}

// qualifiedNameError returns why key is not a valid Kubernetes qualified
// name ([prefix/]name), or "" if it is.
func qualifiedNameError(key string) string {
	name := key
	if i := strings.LastIndex(key, "/"); i >= 0 {
		prefix := key[:i]
		name = key[i+1:]
		if strings.Contains(prefix, "/") {
			return "must contain at most one '/'"
		}
		if prefix == "" {
			return "prefix part must be non-empty"
		}
		if len(prefix) > dns1123SubdomainMaxLength || !dns1123SubdomainRE.MatchString(prefix) {
			return "prefix part must be a lowercase DNS-1123 subdomain of at most 253 characters"
		}
	}
	if name == "" {
		return "name part must be non-empty"
	}
	if len(name) > qualifiedNameMaxLength {
		return fmt.Sprintf("name part must be no more than %d characters", qualifiedNameMaxLength)
	}
	if !qualifiedNamePartRE.MatchString(name) {
		return "name part must consist of alphanumerics, '-', '_' or '.', and must start and end with an alphanumeric"
	}
	return ""
}

// labelValueError returns why value is not a valid label value, or "".
func labelValueError(value string) string {
	if value == "" {
		return ""
	}
	if len(value) > labelValueMaxLength {
		return fmt.Sprintf("must be no more than %d characters", labelValueMaxLength)
	}
	if !qualifiedNamePartRE.MatchString(value) {
		return "must be empty or consist of alphanumerics, '-', '_' or '.', and start and end with an alphanumeric"
	}
	return ""
}

// validateKubernetes checks the fields the controller turns into Kubernetes
// objects; the apiserver would otherwise reject the workload on every
// reconcile.
func validateKubernetes(spec *flowpipev1.FlowSpec) error {
	k8s := spec.GetKubernetes()
	opts := spec.GetKubernetesOptions()
	isJob := spec.GetExecution().GetMode() == flowpipev1.ExecutionMode_EXECUTION_MODE_JOB

	// Job and CronJob pod templates only accept OnFailure or Never.
	if isJob && k8s.GetRestartPolicy() == flowpipev1.RestartPolicy_RESTART_POLICY_ALWAYS {
		return &Error{"kubernetes.restart_policy",
			"RESTART_POLICY_ALWAYS is not allowed for job execution; use RESTART_POLICY_ON_FAILURE or RESTART_POLICY_NEVER"}
	}

	if k8s != nil && k8s.Replicas != nil {
		if r := k8s.GetReplicas(); r < 1 || r > MaxReplicas {
			return &Error{"kubernetes.replicas", fmt.Sprintf("replicas must be between 1 and %d, got %d", MaxReplicas, r)}
		}
	}

	for _, key := range sortedKeys(opts.GetPodLabels()) {
		if msg := qualifiedNameError(key); msg != "" {
			return &Error{"kubernetes_options.pod_labels", fmt.Sprintf("invalid label key %q: %s", key, msg)}
		}
		if msg := labelValueError(opts.GetPodLabels()[key]); msg != "" {
			return &Error{"kubernetes_options.pod_labels", fmt.Sprintf("invalid value for label %q: %s", key, msg)}
		}
	}

	annotationSize := 0
	for _, key := range sortedKeys(opts.GetPodAnnotations()) {
		// The apiserver validates annotation keys case-insensitively.
		if msg := qualifiedNameError(strings.ToLower(key)); msg != "" {
			return &Error{"kubernetes_options.pod_annotations", fmt.Sprintf("invalid annotation key %q: %s", key, msg)}
		}
		annotationSize += len(key) + len(opts.GetPodAnnotations()[key])
	}
	if annotationSize > totalAnnotationSizeLimit {
		return &Error{"kubernetes_options.pod_annotations", fmt.Sprintf(
			"annotations total %d bytes, more than the limit of %d", annotationSize, totalAnnotationSizeLimit)}
	}

	if cron := opts.GetCron(); cron != nil {
		if cron.GetSchedule() != "" {
			if err := CronSchedule(cron.GetSchedule()); err != nil {
				return &Error{"kubernetes_options.cron.schedule", err.Error()}
			}
		}
		if cron.TimeZone != nil {
			if err := timeZone(cron.GetTimeZone()); err != nil {
				return &Error{"kubernetes_options.cron.time_zone", err.Error()}
			}
		}
	}
	return nil
}

// timeZone checks a CronJob time zone name. Kubernetes requires an IANA
// name; "Local" (the apiserver's zone) and "" are rejected like the
// apiserver does.
func timeZone(tz string) error {
	if tz == "" || strings.EqualFold(tz, "local") {
		return fmt.Errorf("time zone %q is not a valid IANA time zone name", tz)
	}
	if _, err := time.LoadLocation(tz); err != nil {
		return fmt.Errorf("unknown time zone %q", tz)
	}
	return nil
}
