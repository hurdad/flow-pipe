package controller

import (
	"fmt"
	"sort"
	"strings"
	"time"

	flowpipev1 "github.com/hurdad/flow-pipe/gen/go/flowpipe/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
)

// RuntimePolicy limits what a flow spec may request for its runtime pods.
//
// Flow specs are written by any API user, but the controller creates the
// pods with its own (namespace-wide) permissions. Without these limits a
// user could run an arbitrary image as any service account in the runtime
// namespace, including the controller's own. Every list accepts "*" to
// allow any value. The zero value is the most restrictive policy that still
// runs flows: any image, the default service account without a token, no
// pull secrets and no runtime class from the spec.
//
// It also carries the controller-side settings applied to every runtime pod
// (default image, /tmp size, termination grace period).
type RuntimePolicy struct {
	// AllowedServiceAccounts lists service accounts a spec may name. A
	// spec's serviceAccountName outside this list is ignored.
	AllowedServiceAccounts []string

	// DefaultServiceAccount runs pods whose spec names no (allowed) service
	// account. Empty means the namespace's "default" service account.
	DefaultServiceAccount string

	// AllowedImagePrefixes restricts runtime images to these prefixes (e.g.
	// "ghcr.io/acme/"). Empty allows every image.
	AllowedImagePrefixes []string

	// AllowedImagePullSecrets lists pull secrets a spec may reference;
	// others are dropped.
	AllowedImagePullSecrets []string

	// AllowedRuntimeClasses lists runtime classes a spec may select; others
	// are ignored.
	AllowedRuntimeClasses []string

	// DefaultImage runs flows whose spec names no image. It must still match
	// AllowedImagePrefixes. Empty: such flows are rejected.
	DefaultImage string

	// ReservedLabelKeys are pod label keys a spec may not set, in addition
	// to the built-in reservedLabelKeys/reservedLabelDomains. An entry
	// ending in "/" reserves every key with that prefix.
	ReservedLabelKeys []string

	// DeniedEnvPrefixes are env var name prefixes a spec may not set, in
	// addition to builtinDeniedEnvPrefixes. Such variables are dropped.
	DeniedEnvPrefixes []string

	// TmpSizeLimit caps the /tmp emptyDir of runtime pods. nil: unlimited.
	TmpSizeLimit *resource.Quantity

	// TerminationGracePeriod of runtime pods. <= 0: Kubernetes default.
	TerminationGracePeriod time.Duration
}

const policyWildcard = "*"

// runtimeUserID is the uid/gid runtime containers run as. It matches the
// non-root USER of the runtime image (runtime/docker/Dockerfile).
const runtimeUserID int64 = 65532

// PolicyError reports a flow spec the RuntimePolicy refuses outright. It is
// not retried: the flow's status is set to FAILED instead.
type PolicyError struct {
	Flow   string
	Reason string
}

func (e *PolicyError) Error() string {
	return fmt.Sprintf("flow %q rejected by runtime policy: %s", e.Flow, e.Reason)
}

func listAllows(list []string, value string) bool {
	for _, allowed := range list {
		if allowed == policyWildcard || allowed == value {
			return true
		}
	}
	return false
}

// imageAllowed reports whether image matches AllowedImagePrefixes. Prefixes
// are expected to end at a name boundary ('/', ':' or '@'; see
// NormalizeImagePrefixes): "ghcr.io/acme" would otherwise also allow
// "ghcr.io/acme.evil.com/x". A prefix that does not end at a boundary only
// matches when the image continues with a boundary character.
func (p RuntimePolicy) imageAllowed(image string) bool {
	if len(p.AllowedImagePrefixes) == 0 {
		return true
	}
	for _, prefix := range p.AllowedImagePrefixes {
		if prefix == policyWildcard {
			return true
		}
		rest, ok := strings.CutPrefix(image, prefix)
		if !ok {
			continue
		}
		if endsAtImageBoundary(prefix) || (rest != "" && strings.ContainsRune("/:@", rune(rest[0]))) {
			return true
		}
	}
	return false
}

// endsAtImageBoundary reports whether prefix ends with '/', ':' or '@'.
func endsAtImageBoundary(prefix string) bool {
	return prefix != "" && strings.ContainsRune("/:@", rune(prefix[len(prefix)-1]))
}

// NormalizeImagePrefixes appends '/' to every allow-list prefix that ends
// with a letter or digit, so "ghcr.io/acme" means the "ghcr.io/acme/"
// namespace and cannot match "ghcr.io/acme.evil.com/...". It returns the
// normalized list and the original prefixes that were changed (for
// logging). "*" and prefixes already ending in '/', ':' or '@' (or any
// other character) are kept.
func NormalizeImagePrefixes(prefixes []string) (normalized, changed []string) {
	normalized = make([]string, 0, len(prefixes))
	for _, prefix := range prefixes {
		if prefix != policyWildcard && prefix != "" && isAlphanumeric(prefix[len(prefix)-1]) {
			changed = append(changed, prefix)
			prefix += "/"
		}
		normalized = append(normalized, prefix)
	}
	return normalized, changed
}

func isAlphanumeric(b byte) bool {
	return (b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z') || (b >= '0' && b <= '9')
}

// podOptions is the result of applying the policy to a spec's
// KubernetesOptions: what the pod actually gets.
type podOptions struct {
	serviceAccount string
	// automountToken is true only for a service account the spec asked for
	// and the policy allows; otherwise runtime pods get no API token.
	automountToken bool
	pullSecrets    []corev1.LocalObjectReference
	runtimeClass   *string
	labels         map[string]string
	annotations    map[string]string
	// warnings describe every spec value that was dropped.
	warnings []string
}

// reservedLabelDomains may not be set from a spec: the controller owns them
// and uses flowpipe.io/flow-name as the workload selector; the chart uses
// app.kubernetes.io/* to select its own pods.
var reservedLabelDomains = []string{"flowpipe.io", "app.kubernetes.io"}

// reservedLabelKeys are plain (domain-less) keys that may not be set from a
// spec: "app" is a common selector key (e.g. app=flow-pipe-controller), and a
// runtime pod carrying it could be picked up by another workload's Service
// or NetworkPolicy.
var reservedLabelKeys = []string{"app"}

// reservedAnnotationPrefixes may not be set from a spec: flowpipe.io/* is
// controller-owned and the others would weaken the pod's security profile.
var reservedAnnotationPrefixes = []string{
	"container.apparmor.security.beta.kubernetes.io/",
	"seccomp.security.alpha.kubernetes.io/",
	"container.seccomp.security.alpha.kubernetes.io/",
}

// builtinDeniedEnvPrefixes may not be set from a spec: LD_* changes how the
// runtime binary is loaded (LD_PRELOAD, LD_LIBRARY_PATH) and FLOWPIPE_* /
// FLOW_PIPE_* are the runtime's own control variables (limits, plugin
// loading, telemetry), which the controller sets.
var builtinDeniedEnvPrefixes = []string{"LD_", "FLOWPIPE_", "FLOW_PIPE_"}

// keyDomain returns the prefix of a "domain/name" label or annotation key.
func keyDomain(key string) string {
	if i := strings.Index(key, "/"); i >= 0 {
		return key[:i]
	}
	return ""
}

func isReservedDomain(domain string) bool {
	for _, d := range reservedLabelDomains {
		if domain == d || strings.HasSuffix(domain, "."+d) {
			return true
		}
	}
	return false
}

// isReservedLabel reports whether a spec may not set the pod label key.
func (p RuntimePolicy) isReservedLabel(key string) bool {
	if isReservedDomain(keyDomain(key)) {
		return true
	}
	for _, reserved := range reservedLabelKeys {
		if key == reserved {
			return true
		}
	}
	for _, reserved := range p.ReservedLabelKeys {
		if key == reserved || (strings.HasSuffix(reserved, "/") && strings.HasPrefix(key, reserved)) {
			return true
		}
	}
	return false
}

func isReservedAnnotation(key string) bool {
	if isReservedDomain(keyDomain(key)) {
		return true
	}
	for _, prefix := range reservedAnnotationPrefixes {
		if strings.HasPrefix(key, prefix) {
			return true
		}
	}
	return false
}

// envDenied reports whether a spec may not set the env var name.
func (p RuntimePolicy) envDenied(name string) bool {
	for _, prefix := range builtinDeniedEnvPrefixes {
		if strings.HasPrefix(name, prefix) {
			return true
		}
	}
	for _, prefix := range p.DeniedEnvPrefixes {
		if prefix != "" && strings.HasPrefix(name, prefix) {
			return true
		}
	}
	return false
}

// specEnv returns the spec env vars the policy allows, sorted by name, and
// a warning for every one it drops.
func (p RuntimePolicy) specEnv(env map[string]string) ([]corev1.EnvVar, []string) {
	var (
		out      []corev1.EnvVar
		warnings []string
	)
	for _, key := range sortedKeys(env) {
		if p.envDenied(key) {
			warnings = append(warnings, fmt.Sprintf("env var %q is reserved; ignored", key))
			continue
		}
		out = append(out, corev1.EnvVar{Name: key, Value: env[key]})
	}
	return out, warnings
}

// resolve applies the policy to options (which may be nil).
func (p RuntimePolicy) resolve(options *flowpipev1.KubernetesOptions) podOptions {
	out := podOptions{serviceAccount: p.DefaultServiceAccount}

	if sa := options.GetServiceAccountName(); sa != "" {
		if listAllows(p.AllowedServiceAccounts, sa) {
			out.serviceAccount = sa
			out.automountToken = true
		} else {
			out.warnings = append(out.warnings, fmt.Sprintf("serviceAccountName %q is not allowed; using the default runtime service account", sa))
		}
	}

	for _, name := range options.GetImagePullSecrets() {
		if name == "" {
			continue
		}
		if !listAllows(p.AllowedImagePullSecrets, name) {
			out.warnings = append(out.warnings, fmt.Sprintf("imagePullSecret %q is not allowed; ignored", name))
			continue
		}
		out.pullSecrets = append(out.pullSecrets, corev1.LocalObjectReference{Name: name})
	}

	if options != nil && options.RuntimeClassName != nil {
		rc := *options.RuntimeClassName
		if listAllows(p.AllowedRuntimeClasses, rc) {
			out.runtimeClass = &rc
		} else {
			out.warnings = append(out.warnings, fmt.Sprintf("runtimeClassName %q is not allowed; ignored", rc))
		}
	}

	// Sorted iteration keeps warnings deterministic.
	for _, key := range sortedKeys(options.GetPodLabels()) {
		if p.isReservedLabel(key) {
			out.warnings = append(out.warnings, fmt.Sprintf("pod label %q is reserved; ignored", key))
			continue
		}
		if out.labels == nil {
			out.labels = map[string]string{}
		}
		out.labels[key] = options.GetPodLabels()[key]
	}
	for _, key := range sortedKeys(options.GetPodAnnotations()) {
		if isReservedAnnotation(key) {
			out.warnings = append(out.warnings, fmt.Sprintf("pod annotation %q is reserved; ignored", key))
			continue
		}
		if out.annotations == nil {
			out.annotations = map[string]string{}
		}
		out.annotations[key] = options.GetPodAnnotations()[key]
	}

	return out
}

// warnings lists what the policy drops from spec, for logging.
func (p RuntimePolicy) warnings(spec *flowpipev1.FlowSpec) []string {
	out := p.resolve(spec.GetKubernetesOptions()).warnings
	_, envWarnings := p.specEnv(spec.GetEnv())
	return append(out, envWarnings...)
}

func sortedKeys(m map[string]string) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

// applyRestrictedSecurity enforces the "restricted" Pod Security Standard on
// a runtime pod template. Flow specs cannot override it. The root
// filesystem is read-only: the runtime only reads /config/flow.yaml, and an
// emptyDir at /tmp (capped at tmpSizeLimit when set) provides scratch space.
func applyRestrictedSecurity(template *corev1.PodTemplateSpec, tmpSizeLimit *resource.Quantity) {
	uid := runtimeUserID
	template.Spec.SecurityContext = &corev1.PodSecurityContext{
		RunAsNonRoot:   boolPtr(true),
		RunAsUser:      &uid,
		RunAsGroup:     &uid,
		FSGroup:        &uid,
		SeccompProfile: &corev1.SeccompProfile{Type: corev1.SeccompProfileTypeRuntimeDefault},
	}

	template.Spec.Volumes = append(template.Spec.Volumes, corev1.Volume{
		Name:         "tmp",
		VolumeSource: corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{SizeLimit: tmpSizeLimit}},
	})

	for i := range template.Spec.Containers {
		c := &template.Spec.Containers[i]
		c.SecurityContext = &corev1.SecurityContext{
			RunAsNonRoot:             boolPtr(true),
			RunAsUser:                &uid,
			RunAsGroup:               &uid,
			AllowPrivilegeEscalation: boolPtr(false),
			ReadOnlyRootFilesystem:   boolPtr(true),
			Privileged:               boolPtr(false),
			Capabilities:             &corev1.Capabilities{Drop: []corev1.Capability{"ALL"}},
			SeccompProfile:           &corev1.SeccompProfile{Type: corev1.SeccompProfileTypeRuntimeDefault},
		}
		c.VolumeMounts = append(c.VolumeMounts, corev1.VolumeMount{Name: "tmp", MountPath: "/tmp"})
	}
}

func boolPtr(v bool) *bool {
	return &v
}
