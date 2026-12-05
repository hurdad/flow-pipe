package controller

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"strconv"
	"time"

	flowpipev1 "github.com/hurdad/flow-pipe/gen/go/flowpipe/v1"
	"google.golang.org/protobuf/encoding/protojson"
	appsv1 "k8s.io/api/apps/v1"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
	"sigs.k8s.io/yaml"
)

const (
	flowLabelKey          = "flowpipe.io/flow-name"
	runtimeConfigKey      = "flow.yaml"
	runtimeConfigMountDir = "/config"
	runtimeConfigPath     = "/config/flow.yaml"
	runtimeConfigHashKey  = "flowpipe.io/flow-config-checksum"
	resourceProfileKey    = "flowpipe.io/resource-profile"

	// flowVersionKey (workload annotation) records the flow version the
	// workload was last applied for, so a rejected update can report which
	// version is still running.
	flowVersionKey = "flowpipe.io/flow-version"

	// templateChecksumKey (workload annotation) is a checksum of the whole
	// desired pod template, including controller-side inputs (default
	// image, policy settings, telemetry env). Jobs are recreated when it
	// changes.
	templateChecksumKey = "flowpipe.io/pod-template-checksum"

	// allowAbsolutePluginPathsEnv is set to "0" on every runtime container:
	// flow specs may only load plugins from the image's plugin directory.
	allowAbsolutePluginPathsEnv = "FLOWPIPE_ALLOW_ABSOLUTE_PLUGIN_PATHS"

	// jobRecreateRequeue is how soon a flow is reconciled again while an
	// outdated Job's pods are still terminating.
	jobRecreateRequeue = 2 * time.Second
)

// workloadKind identifies the Kubernetes workload kinds a flow can run as.
type workloadKind int

const (
	kindNone workloadKind = iota
	kindDeployment
	kindDaemonSet
	kindJob
	kindCronJob
)

func (k workloadKind) String() string {
	switch k {
	case kindDeployment:
		return "deployment"
	case kindDaemonSet:
		return "daemonset"
	case kindJob:
		return "job"
	case kindCronJob:
		return "cronjob"
	default:
		return "none"
	}
}

// deleteOptions deletes with the given propagation (background: dependents
// such as ReplicaSets, Pods and Jobs are removed instead of orphaned;
// foreground: the object stays until its dependents are gone). uid, when
// set, is a precondition: an object replaced since it was checked is left
// alone.
func deleteOptions(policy metav1.DeletionPropagation, uid string) metav1.DeleteOptions {
	opts := metav1.DeleteOptions{PropagationPolicy: &policy}
	if uid != "" {
		opts.Preconditions = metav1.NewUIDPreconditions(uid)
	}
	return opts
}

// requeueError reports a reconcile that made progress but must look again
// soon (e.g. an outdated Job's pods are still terminating). It is not a
// failure: the flow is DEPLOYING and requeued after the delay without
// rate-limited backoff.
type requeueError struct {
	after  time.Duration
	reason string
}

func (e *requeueError) Error() string { return e.reason }

// notManagedError refuses to touch an object that exists under a name the
// controller wants but does not carry the flow's ownership label.
func notManagedError(flow, kind, name string) error {
	return &PolicyError{Flow: flow, Reason: fmt.Sprintf(
		"%s %q exists and is not managed by flow-pipe (missing label %s=%s)", kind, name, flowLabelKey, flow)}
}

// managedBy reports whether an object's labels mark it as flow's.
func managedBy(labels map[string]string, flow string) bool {
	return labels[flowLabelKey] == flow
}

// runtimeResult describes the workload applied for a flow.
type runtimeResult struct {
	kind workloadKind
	name string
	// object is the workload as returned by the API (Deployment, DaemonSet,
	// Job or CronJob), including its status.
	object any
}

// ensureRuntime is applyRuntime without version tracking; it returns the
// workload name.
func ensureRuntime(
	ctx context.Context,
	client kubernetes.Interface,
	namespace string,
	spec *flowpipev1.FlowSpec,
	imagePullPolicy corev1.PullPolicy,
	observabilityEnabled bool,
	otelEndpoint string,
	policy RuntimePolicy,
) (string, error) {
	res, err := applyRuntime(ctx, client, namespace, spec, 0, imagePullPolicy, observabilityEnabled, otelEndpoint, policy)
	return res.name, err
}

// resolveImage returns the runtime image for spec: its own, else the
// policy's default. Both must pass the image allow-list.
func resolveImage(spec *flowpipev1.FlowSpec, policy RuntimePolicy) (string, error) {
	image := spec.GetKubernetes().GetImage()
	if image == "" {
		image = policy.DefaultImage
	}
	if image == "" {
		return "", &PolicyError{Flow: spec.Name, Reason: "runtime image is required (set spec.kubernetes.image or configure a default runtime image)"}
	}
	if !policy.imageAllowed(image) {
		return "", &PolicyError{Flow: spec.Name, Reason: fmt.Sprintf("image %q does not match any allowed image prefix", image)}
	}
	return image, nil
}

// replicasFromSpec returns the Deployment replica count: spec.kubernetes.
// replicas, or 1 when unset or 0.
func replicasFromSpec(spec *flowpipev1.FlowSpec) int32 {
	r := spec.GetKubernetes().GetReplicas()
	if r == 0 {
		return 1
	}
	if r > math.MaxInt32 {
		return math.MaxInt32
	}
	return int32(r)
}

// workloadKindFor returns the workload kind spec runs as.
func workloadKindFor(spec *flowpipev1.FlowSpec) workloadKind {
	mode := flowpipev1.ExecutionMode_EXECUTION_MODE_STREAMING
	if spec.GetExecution() != nil {
		mode = spec.GetExecution().GetMode()
	}
	options := spec.GetKubernetesOptions()
	switch {
	case mode == flowpipev1.ExecutionMode_EXECUTION_MODE_JOB && options.GetCron().GetSchedule() != "":
		return kindCronJob
	case mode == flowpipev1.ExecutionMode_EXECUTION_MODE_JOB:
		return kindJob
	case mode == flowpipev1.ExecutionMode_EXECUTION_MODE_STREAMING &&
		options.GetStreamingWorkloadKind() == flowpipev1.StreamingWorkloadKind_STREAMING_WORKLOAD_KIND_DAEMONSET:
		return kindDaemonSet
	default:
		// Streaming (and unspecified) mode runs as a Deployment.
		return kindDeployment
	}
}

// specWarnings lists spec settings the runtime ignores, for logging.
func specWarnings(spec *flowpipev1.FlowSpec) []string {
	var out []string
	if spec.GetKubernetes() != nil && spec.GetKubernetes().Replicas != nil {
		if kind := workloadKindFor(spec); kind != kindDeployment {
			out = append(out, fmt.Sprintf("kubernetes.replicas is only used for Deployment-based streaming flows; ignored for a %s", kind))
		} else if spec.GetKubernetes().GetReplicas() == 0 {
			out = append(out, "kubernetes.replicas 0 is not supported; using 1")
		}
	}
	return out
}

// applyRuntime creates or updates the ConfigMap and workload for spec and
// removes workloads of other kinds left behind by an earlier execution mode.
// policy restricts what the spec may request (see RuntimePolicy). version
// (0: unknown) is recorded on the workload.
//
// Errors the API or the policy will keep returning (see isTerminal) leave
// the previously deployed workload untouched: the ConfigMap is restored to
// its previous content, and workloads of other kinds are only removed after
// the new one was applied.
func applyRuntime(
	ctx context.Context,
	client kubernetes.Interface,
	namespace string,
	spec *flowpipev1.FlowSpec,
	version uint64,
	imagePullPolicy corev1.PullPolicy,
	observabilityEnabled bool,
	otelEndpoint string,
	policy RuntimePolicy,
) (runtimeResult, error) {
	if client == nil {
		return runtimeResult{}, fmt.Errorf("kubernetes client is required for runtime reconciliation")
	}
	if spec == nil {
		return runtimeResult{}, fmt.Errorf("flow spec is required")
	}
	if spec.Name == "" {
		return runtimeResult{}, fmt.Errorf("flow name is required")
	}

	image, err := resolveImage(spec, policy)
	if err != nil {
		return runtimeResult{}, err
	}

	configMapName := fmt.Sprintf("%s-config", spec.Name)
	configChecksum, restoreConfig, err := applyConfigMap(ctx, client, namespace, configMapName, spec)
	if err != nil {
		return runtimeResult{}, err
	}

	params := podTemplateParams{
		flowName:             spec.Name,
		configMapName:        configMapName,
		image:                image,
		imagePullPolicy:      imagePullPolicy,
		configChecksum:       configChecksum,
		observabilityEnabled: observabilityEnabled,
		otelEndpoint:         otelEndpoint,
		resources:            spec.GetKubernetes().GetResources(),
		options:              spec.GetKubernetesOptions(),
		env:                  spec.GetEnv(),
		policy:               policy,
	}
	kind := workloadKindFor(spec)
	if kind == kindJob || kind == kindCronJob {
		params.restartPolicy = restartPolicyFromSpec(spec)
	}
	template := runtimePodTemplate(params)
	meta := workloadMeta{flowName: spec.Name, version: version, templateChecksum: checksumOf(template)}

	res := runtimeResult{kind: kind}
	switch kind {
	case kindCronJob:
		res.name = spec.Name
		res.object, err = applyCronJob(ctx, client, namespace, res.name, template, meta, spec.GetKubernetesOptions().GetCron())
	case kindJob:
		res.name = spec.Name
		res.object, err = applyJob(ctx, client, namespace, res.name, template, meta, configChecksum)
	case kindDaemonSet:
		res.name = fmt.Sprintf("%s-runtime", spec.Name)
		res.object, err = applyDaemonSet(ctx, client, namespace, res.name, template, meta)
	default:
		res.name = fmt.Sprintf("%s-runtime", spec.Name)
		res.object, err = applyDeployment(ctx, client, namespace, res.name, template, meta, replicasFromSpec(spec))
	}
	if err != nil {
		if isTerminal(err) {
			// Keep the previous version's pods on their own config.
			if rerr := restoreConfig(ctx); rerr != nil {
				return res, fmt.Errorf("restore configmap %q after rejected update: %w", configMapName, rerr)
			}
		}
		return res, err
	}

	// A flow that switched mode (streaming <-> job, Deployment <-> DaemonSet,
	// Job <-> CronJob) must not keep running its previous workload.
	if err := deleteWorkloads(ctx, client, namespace, spec.Name, kind); err != nil {
		return res, err
	}
	return res, nil
}

// isTerminal reports errors that retrying cannot fix: a policy rejection
// (including an object the controller does not own) or the API refusing
// the object as invalid.
func isTerminal(err error) bool {
	var policyErr *PolicyError
	return errors.As(err, &policyErr) || apierrors.IsInvalid(err) || apierrors.IsBadRequest(err)
}

// checksumOf returns a hex SHA-256 of v's JSON encoding (map keys are
// sorted, so it is deterministic).
func checksumOf(v any) string {
	data, err := json.Marshal(v)
	if err != nil {
		// Unreachable for API types; still yield a value that never matches.
		return "unmarshalable:" + err.Error()
	}
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

// applyConfigMap writes the flow spec ConfigMap and returns its checksum
// and a function that restores the previous content (deletes the ConfigMap
// if it was created here).
func applyConfigMap(
	ctx context.Context,
	client kubernetes.Interface,
	namespace string,
	name string,
	spec *flowpipev1.FlowSpec,
) (string, func(context.Context) error, error) {
	noop := func(context.Context) error { return nil }

	payload, err := protojson.MarshalOptions{UseProtoNames: true}.Marshal(spec)
	if err != nil {
		return "", noop, fmt.Errorf("marshal flow spec: %w", err)
	}
	yamlPayload, err := yaml.JSONToYAML(payload)
	if err != nil {
		return "", noop, fmt.Errorf("marshal flow spec as yaml: %w", err)
	}
	checksum := sha256.Sum256(yamlPayload)
	checksumValue := hex.EncodeToString(checksum[:])

	desired := &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{
			Name:      name,
			Namespace: namespace,
			Labels: map[string]string{
				flowLabelKey: spec.Name,
			},
		},
		Data: map[string]string{
			runtimeConfigKey: string(yamlPayload),
		},
	}

	cmClient := client.CoreV1().ConfigMaps(namespace)
	current, err := cmClient.Get(ctx, name, metav1.GetOptions{})
	if err != nil {
		if !apierrors.IsNotFound(err) {
			return checksumValue, noop, err
		}
		created, err := cmClient.Create(ctx, desired, metav1.CreateOptions{})
		if err != nil {
			return checksumValue, noop, err
		}
		return checksumValue, func(ctx context.Context) error {
			err := cmClient.Delete(ctx, name, deleteOptions(metav1.DeletePropagationBackground, string(created.UID)))
			if apierrors.IsNotFound(err) {
				return nil
			}
			return err
		}, nil
	}
	if !managedBy(current.Labels, spec.Name) {
		return checksumValue, noop, notManagedError(spec.Name, "configmap", name)
	}

	previous := current.Data
	unchanged := current.Data[runtimeConfigKey] == desired.Data[runtimeConfigKey] && len(current.Data) == 1
	current.Data = desired.Data
	current.Labels = desired.Labels
	if _, err := cmClient.Update(ctx, current, metav1.UpdateOptions{}); err != nil {
		return checksumValue, noop, err
	}
	if unchanged {
		return checksumValue, noop, nil
	}
	return checksumValue, func(ctx context.Context) error {
		cm, err := cmClient.Get(ctx, name, metav1.GetOptions{})
		if err != nil {
			return err
		}
		cm.Data = previous
		_, err = cmClient.Update(ctx, cm, metav1.UpdateOptions{})
		return err
	}, nil
}

// flowSelector selects a flow's pods. It only uses the reserved flow label,
// which specs cannot set (see RuntimePolicy.isReservedLabel).
func flowSelector(flowName string) *metav1.LabelSelector {
	return &metav1.LabelSelector{
		MatchLabels: map[string]string{
			flowLabelKey: flowName,
		},
	}
}

// workloadMeta is the controller-owned metadata of a flow workload.
type workloadMeta struct {
	flowName         string
	version          uint64
	templateChecksum string
}

func (m workloadMeta) labels() map[string]string {
	return map[string]string{flowLabelKey: m.flowName}
}

// annotate sets the controller-owned annotations on obj, keeping any
// others (e.g. deployment.kubernetes.io/revision). It reports whether
// anything changed.
func (m workloadMeta) annotate(obj *metav1.ObjectMeta) bool {
	want := map[string]string{templateChecksumKey: m.templateChecksum}
	if m.version > 0 {
		want[flowVersionKey] = strconv.FormatUint(m.version, 10)
	}
	changed := false
	for k, v := range want {
		if obj.Annotations[k] != v {
			if obj.Annotations == nil {
				obj.Annotations = map[string]string{}
			}
			obj.Annotations[k] = v
			changed = true
		}
	}
	return changed
}

func (m workloadMeta) objectMeta(name, namespace string) metav1.ObjectMeta {
	meta := metav1.ObjectMeta{Name: name, Namespace: namespace, Labels: m.labels()}
	m.annotate(&meta)
	return meta
}

func applyDeployment(
	ctx context.Context,
	client kubernetes.Interface,
	namespace string,
	name string,
	template corev1.PodTemplateSpec,
	meta workloadMeta,
	replicas int32,
) (*appsv1.Deployment, error) {
	desired := &appsv1.Deployment{
		ObjectMeta: meta.objectMeta(name, namespace),
		Spec: appsv1.DeploymentSpec{
			Replicas: int32Ptr(replicas),
			Selector: flowSelector(meta.flowName),
			Template: template,
		},
	}

	deployments := client.AppsV1().Deployments(namespace)
	current, err := deployments.Get(ctx, name, metav1.GetOptions{})
	if err != nil {
		if apierrors.IsNotFound(err) {
			return deployments.Create(ctx, desired, metav1.CreateOptions{})
		}
		return nil, err
	}
	if !managedBy(current.Labels, meta.flowName) {
		return nil, notManagedError(meta.flowName, "deployment", name)
	}

	current.Spec = desired.Spec
	current.Labels = desired.Labels
	meta.annotate(&current.ObjectMeta)
	return deployments.Update(ctx, current, metav1.UpdateOptions{})
}

func applyDaemonSet(
	ctx context.Context,
	client kubernetes.Interface,
	namespace string,
	name string,
	template corev1.PodTemplateSpec,
	meta workloadMeta,
) (*appsv1.DaemonSet, error) {
	desired := &appsv1.DaemonSet{
		ObjectMeta: meta.objectMeta(name, namespace),
		Spec: appsv1.DaemonSetSpec{
			Selector: flowSelector(meta.flowName),
			Template: template,
		},
	}

	daemonSets := client.AppsV1().DaemonSets(namespace)
	current, err := daemonSets.Get(ctx, name, metav1.GetOptions{})
	if err != nil {
		if apierrors.IsNotFound(err) {
			return daemonSets.Create(ctx, desired, metav1.CreateOptions{})
		}
		return nil, err
	}
	if !managedBy(current.Labels, meta.flowName) {
		return nil, notManagedError(meta.flowName, "daemonset", name)
	}

	current.Spec = desired.Spec
	current.Labels = desired.Labels
	meta.annotate(&current.ObjectMeta)
	return daemonSets.Update(ctx, current, metav1.UpdateOptions{})
}

// jobNeedsRecreate reports whether an existing Job must be replaced (Job pod
// templates are immutable):
//   - the flow spec changed (its config checksum differs): always, so a new
//     version runs even if the previous run completed;
//   - only controller-side inputs changed (template checksum differs: e.g.
//     default image, policy settings, telemetry env): unless the Job
//     already completed successfully, so a finished run is not repeated
//     because the controller's configuration changed.
//
// Jobs created before template checksums were recorded are only compared by
// config checksum, so upgrading the controller does not re-run them.
func jobNeedsRecreate(current *batchv1.Job, configChecksum, templateChecksum string) bool {
	if current.Spec.Template.Annotations[runtimeConfigHashKey] != configChecksum {
		return true
	}
	sum, ok := current.Annotations[templateChecksumKey]
	if !ok || sum == templateChecksum {
		return false
	}
	return !jobHasCondition(current, batchv1.JobComplete)
}

func jobHasCondition(job *batchv1.Job, condition batchv1.JobConditionType) bool {
	for _, c := range job.Status.Conditions {
		if c.Type == condition && c.Status == corev1.ConditionTrue {
			return true
		}
	}
	return false
}

// applyJob creates the flow's Job, replacing an outdated one (see
// jobNeedsRecreate); an up-to-date Job is left alone so a completed run is
// not repeated.
//
// An outdated Job is deleted with foreground propagation, so it only
// disappears once its pods are gone; the replacement is created when the
// old Job no longer exists. Until then a requeueError asks for another look
// shortly (the Job and pod deletions also enqueue the flow), so the worker
// never blocks waiting and two runs never overlap.
func applyJob(
	ctx context.Context,
	client kubernetes.Interface,
	namespace string,
	name string,
	template corev1.PodTemplateSpec,
	meta workloadMeta,
	configChecksum string,
) (*batchv1.Job, error) {
	desired := &batchv1.Job{
		ObjectMeta: meta.objectMeta(name, namespace),
		Spec: batchv1.JobSpec{
			Template: template,
		},
	}
	waiting := &requeueError{after: jobRecreateRequeue, reason: fmt.Sprintf("waiting for the previous run of job %q to terminate", name)}

	jobs := client.BatchV1().Jobs(namespace)
	current, err := jobs.Get(ctx, name, metav1.GetOptions{})
	if err != nil {
		if apierrors.IsNotFound(err) {
			return jobs.Create(ctx, desired, metav1.CreateOptions{})
		}
		return nil, err
	}
	if !managedBy(current.Labels, meta.flowName) {
		return nil, notManagedError(meta.flowName, "job", name)
	}
	if current.DeletionTimestamp != nil {
		// A previous replacement is still being deleted.
		return nil, waiting
	}

	if !jobNeedsRecreate(current, configChecksum, meta.templateChecksum) {
		// Same pod template: keep the Job, but record the version (e.g. a
		// rollback to an identical spec) and checksum on it.
		if !meta.annotate(&current.ObjectMeta) {
			return current, nil
		}
		return jobs.Update(ctx, current, metav1.UpdateOptions{})
	}

	err = jobs.Delete(ctx, name, deleteOptions(metav1.DeletePropagationForeground, string(current.UID)))
	if err != nil && !apierrors.IsNotFound(err) {
		return nil, fmt.Errorf("delete outdated job %q: %w", name, err)
	}
	if _, err := jobs.Get(ctx, name, metav1.GetOptions{}); err == nil {
		return nil, waiting // pods still terminating
	} else if !apierrors.IsNotFound(err) {
		return nil, err
	}
	created, err := jobs.Create(ctx, desired, metav1.CreateOptions{})
	if err != nil {
		return nil, fmt.Errorf("recreate job %q: %w", name, err)
	}
	return created, nil
}

func applyCronJob(
	ctx context.Context,
	client kubernetes.Interface,
	namespace string,
	name string,
	template corev1.PodTemplateSpec,
	meta workloadMeta,
	cron *flowpipev1.KubernetesCronOptions,
) (*batchv1.CronJob, error) {
	desired := &batchv1.CronJob{
		ObjectMeta: meta.objectMeta(name, namespace),
		Spec: batchv1.CronJobSpec{
			Schedule: cron.GetSchedule(),
			JobTemplate: batchv1.JobTemplateSpec{
				// Scheduled Jobs carry the flow label too, so the controller
				// sees them (status) and their pods' owner chain is labelled.
				ObjectMeta: metav1.ObjectMeta{Labels: meta.labels()},
				Spec: batchv1.JobSpec{
					Template: template,
				},
			},
		},
	}

	if cron.TimeZone != nil {
		desired.Spec.TimeZone = cron.TimeZone
	}
	if cron.Suspend != nil {
		desired.Spec.Suspend = cron.Suspend
	}
	if cron.StartingDeadlineSeconds != nil {
		desired.Spec.StartingDeadlineSeconds = cron.StartingDeadlineSeconds
	}
	if cron.SuccessfulJobsHistoryLimit != nil {
		desired.Spec.SuccessfulJobsHistoryLimit = cron.SuccessfulJobsHistoryLimit
	}
	if cron.FailedJobsHistoryLimit != nil {
		desired.Spec.FailedJobsHistoryLimit = cron.FailedJobsHistoryLimit
	}
	if cron.ConcurrencyPolicy != flowpipev1.CronConcurrencyPolicy_CRON_CONCURRENCY_POLICY_UNSPECIFIED {
		desired.Spec.ConcurrencyPolicy = cronConcurrencyPolicyFromSpec(cron.ConcurrencyPolicy)
	}

	cronJobs := client.BatchV1().CronJobs(namespace)
	current, err := cronJobs.Get(ctx, name, metav1.GetOptions{})
	if err != nil {
		if apierrors.IsNotFound(err) {
			return cronJobs.Create(ctx, desired, metav1.CreateOptions{})
		}
		return nil, err
	}
	if !managedBy(current.Labels, meta.flowName) {
		return nil, notManagedError(meta.flowName, "cronjob", name)
	}

	current.Spec = desired.Spec
	current.Labels = desired.Labels
	meta.annotate(&current.ObjectMeta)
	return cronJobs.Update(ctx, current, metav1.UpdateOptions{})
}

// flowObject is one object a flow may own: how to read and delete it.
type flowObject struct {
	kind workloadKind // kindNone for the ConfigMap
	name string       // "deployment", "configmap", ...
	obj  string       // object name
	get  func(context.Context, string) (metav1.Object, error)
	del  func(context.Context, string, metav1.DeleteOptions) error
}

// flowWorkloads lists the workload objects flowName may own.
func flowWorkloads(client kubernetes.Interface, namespace, flowName string) []flowObject {
	streamingName := fmt.Sprintf("%s-runtime", flowName)
	deployments := client.AppsV1().Deployments(namespace)
	daemonSets := client.AppsV1().DaemonSets(namespace)
	jobs := client.BatchV1().Jobs(namespace)
	cronJobs := client.BatchV1().CronJobs(namespace)
	return []flowObject{
		{kindDeployment, "deployment", streamingName,
			func(ctx context.Context, n string) (metav1.Object, error) {
				return deployments.Get(ctx, n, metav1.GetOptions{})
			},
			deployments.Delete},
		{kindDaemonSet, "daemonset", streamingName,
			func(ctx context.Context, n string) (metav1.Object, error) {
				return daemonSets.Get(ctx, n, metav1.GetOptions{})
			},
			daemonSets.Delete},
		{kindJob, "job", flowName,
			func(ctx context.Context, n string) (metav1.Object, error) {
				return jobs.Get(ctx, n, metav1.GetOptions{})
			},
			jobs.Delete},
		{kindCronJob, "cronjob", flowName,
			func(ctx context.Context, n string) (metav1.Object, error) {
				return cronJobs.Get(ctx, n, metav1.GetOptions{})
			},
			cronJobs.Delete},
	}
}

// deleteOwned deletes o if it exists and carries flowName's label; objects
// the controller does not own are left alone. NotFound is not an error.
func deleteOwned(ctx context.Context, o flowObject, flowName string) error {
	current, err := o.get(ctx, o.obj)
	if apierrors.IsNotFound(err) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("get %s %q: %w", o.name, o.obj, err)
	}
	if !managedBy(current.GetLabels(), flowName) {
		return nil
	}
	err = o.del(ctx, o.obj, deleteOptions(metav1.DeletePropagationBackground, string(current.GetUID())))
	if err != nil && !apierrors.IsNotFound(err) {
		return fmt.Errorf("delete %s %q: %w", o.name, o.obj, err)
	}
	return nil
}

// deleteWorkloads deletes every workload kind of flowName except keep
// (kindNone deletes all). Only objects labelled as flowName's are deleted.
func deleteWorkloads(
	ctx context.Context,
	client kubernetes.Interface,
	namespace string,
	flowName string,
	keep workloadKind,
) error {
	var errs []error
	for _, o := range flowWorkloads(client, namespace, flowName) {
		if o.kind == keep {
			continue
		}
		if err := deleteOwned(ctx, o, flowName); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

// deleteRuntimeResources deletes every object flowName owns (workloads and
// ConfigMap). Objects with these names that are not labelled as the flow's
// are left alone, so garbage collection never removes foreign objects.
func deleteRuntimeResources(
	ctx context.Context,
	client kubernetes.Interface,
	namespace string,
	flowName string,
) error {
	if client == nil {
		return fmt.Errorf("kubernetes client is required for runtime deletion")
	}
	if flowName == "" {
		return fmt.Errorf("flow name is required for runtime deletion")
	}

	var errs []error
	if err := deleteWorkloads(ctx, client, namespace, flowName, kindNone); err != nil {
		errs = append(errs, err.(interface{ Unwrap() []error }).Unwrap()...)
	}

	configMaps := client.CoreV1().ConfigMaps(namespace)
	cm := flowObject{name: "configmap", obj: fmt.Sprintf("%s-config", flowName),
		get: func(ctx context.Context, n string) (metav1.Object, error) {
			return configMaps.Get(ctx, n, metav1.GetOptions{})
		},
		del: configMaps.Delete}
	if err := deleteOwned(ctx, cm, flowName); err != nil {
		errs = append(errs, err)
	}

	return errors.Join(errs...)
}

// runningWorkload finds the workload currently deployed for flowName (any
// kind, owned by the flow) and the flow version recorded on it ("" if
// unknown).
func runningWorkload(ctx context.Context, client kubernetes.Interface, namespace, flowName string) (kind workloadKind, name, version string, found bool) {
	for _, o := range flowWorkloads(client, namespace, flowName) {
		obj, err := o.get(ctx, o.obj)
		if err != nil || !managedBy(obj.GetLabels(), flowName) || obj.GetDeletionTimestamp() != nil {
			continue
		}
		return o.kind, o.obj, obj.GetAnnotations()[flowVersionKey], true
	}
	return kindNone, "", "", false
}

// listFlowNamesInCluster returns the flow names found on the
// flowpipe.io/flow-name label of controller-created objects in namespace.
// Errors listing one kind are collected; the names found are still returned.
func listFlowNamesInCluster(ctx context.Context, client kubernetes.Interface, namespace string) (map[string]struct{}, error) {
	opts := metav1.ListOptions{LabelSelector: flowLabelKey}
	names := map[string]struct{}{}
	add := func(labels map[string]string) {
		if name := labels[flowLabelKey]; name != "" {
			names[name] = struct{}{}
		}
	}

	var errs []error
	if list, err := client.AppsV1().Deployments(namespace).List(ctx, opts); err != nil {
		errs = append(errs, fmt.Errorf("list deployments: %w", err))
	} else {
		for i := range list.Items {
			add(list.Items[i].Labels)
		}
	}
	if list, err := client.AppsV1().DaemonSets(namespace).List(ctx, opts); err != nil {
		errs = append(errs, fmt.Errorf("list daemonsets: %w", err))
	} else {
		for i := range list.Items {
			add(list.Items[i].Labels)
		}
	}
	if list, err := client.BatchV1().Jobs(namespace).List(ctx, opts); err != nil {
		errs = append(errs, fmt.Errorf("list jobs: %w", err))
	} else {
		for i := range list.Items {
			add(list.Items[i].Labels)
		}
	}
	if list, err := client.BatchV1().CronJobs(namespace).List(ctx, opts); err != nil {
		errs = append(errs, fmt.Errorf("list cronjobs: %w", err))
	} else {
		for i := range list.Items {
			add(list.Items[i].Labels)
		}
	}
	if list, err := client.CoreV1().ConfigMaps(namespace).List(ctx, opts); err != nil {
		errs = append(errs, fmt.Errorf("list configmaps: %w", err))
	} else {
		for i := range list.Items {
			add(list.Items[i].Labels)
		}
	}
	return names, errors.Join(errs...)
}

func pullPolicyFromSpec(spec *flowpipev1.FlowSpec) corev1.PullPolicy {
	if spec == nil {
		return corev1.PullIfNotPresent
	}

	if spec.Kubernetes == nil {
		return corev1.PullIfNotPresent
	}

	switch spec.Kubernetes.ImagePullPolicy {
	case flowpipev1.ImagePullPolicy_IMAGE_PULL_POLICY_ALWAYS:
		return corev1.PullAlways
	case flowpipev1.ImagePullPolicy_IMAGE_PULL_POLICY_NEVER:
		return corev1.PullNever
	case flowpipev1.ImagePullPolicy_IMAGE_PULL_POLICY_IF_NOT_PRESENT:
		fallthrough
	default:
		return corev1.PullIfNotPresent
	}
}

func restartPolicyFromSpec(spec *flowpipev1.FlowSpec) corev1.RestartPolicy {
	if spec == nil {
		return corev1.RestartPolicyNever
	}

	if spec.Kubernetes == nil {
		return corev1.RestartPolicyNever
	}

	switch spec.Kubernetes.RestartPolicy {
	case flowpipev1.RestartPolicy_RESTART_POLICY_ALWAYS:
		return corev1.RestartPolicyAlways
	case flowpipev1.RestartPolicy_RESTART_POLICY_ON_FAILURE:
		return corev1.RestartPolicyOnFailure
	case flowpipev1.RestartPolicy_RESTART_POLICY_NEVER:
		fallthrough
	default:
		return corev1.RestartPolicyNever
	}
}

// runtimeEnv returns the runtime container env: controller-set telemetry
// variables, then the spec's env vars the policy allows (never overriding a
// controller-set one), then variables the controller enforces last so
// nothing before them can override them.
func runtimeEnv(observabilityEnabled bool, otelEndpoint string, specEnv []corev1.EnvVar) []corev1.EnvVar {
	env := []corev1.EnvVar{
		{Name: "FLOWPIPE_OBSERVABILITY_ENABLED", Value: fmt.Sprintf("%t", observabilityEnabled)},
	}

	if observabilityEnabled {
		env = append(env,
			corev1.EnvVar{Name: "FLOWPIPE_METRICS_ENABLED", Value: "true"},
			corev1.EnvVar{Name: "FLOWPIPE_TRACING_ENABLED", Value: "true"},
			corev1.EnvVar{Name: "FLOWPIPE_LOGS_ENABLED", Value: "true"},
			corev1.EnvVar{
				Name:  "OTEL_EXPORTER_OTLP_ENDPOINT",
				Value: otelEndpoint,
			},
		)
	}
	enforced := []corev1.EnvVar{
		// Plugins only load from the image's plugin directory.
		{Name: allowAbsolutePluginPathsEnv, Value: "0"},
	}

	existing := make(map[string]struct{}, len(env)+len(enforced))
	for _, entry := range append(env, enforced...) {
		existing[entry.Name] = struct{}{}
	}
	for _, entry := range specEnv {
		if _, ok := existing[entry.Name]; ok {
			continue
		}
		env = append(env, entry)
	}

	return append(env, enforced...)
}

// podTemplateParams carries everything needed to build a runtime pod.
type podTemplateParams struct {
	flowName             string
	configMapName        string
	image                string
	imagePullPolicy      corev1.PullPolicy
	configChecksum       string
	observabilityEnabled bool
	otelEndpoint         string
	// restartPolicy is empty for Deployments/DaemonSets (API default Always).
	restartPolicy corev1.RestartPolicy
	resources     *flowpipev1.Resources
	options       *flowpipev1.KubernetesOptions
	env           map[string]string
	policy        RuntimePolicy
}

// runtimePodTemplate builds the pod template shared by every workload kind.
// The restricted security context is applied last so neither the spec nor
// any option can weaken it.
func runtimePodTemplate(p podTemplateParams) corev1.PodTemplateSpec {
	specEnv, _ := p.policy.specEnv(p.env)
	template := corev1.PodTemplateSpec{
		ObjectMeta: metav1.ObjectMeta{
			Labels: map[string]string{
				flowLabelKey: p.flowName,
			},
			Annotations: map[string]string{
				runtimeConfigHashKey: p.configChecksum,
			},
		},
		Spec: corev1.PodSpec{
			RestartPolicy: p.restartPolicy,
			Containers: []corev1.Container{
				{
					Name:            "runtime",
					Image:           p.image,
					ImagePullPolicy: p.imagePullPolicy,
					Args:            []string{runtimeConfigPath},
					Env:             runtimeEnv(p.observabilityEnabled, p.otelEndpoint, specEnv),
					VolumeMounts: []corev1.VolumeMount{
						{
							Name:      "flow-config",
							MountPath: runtimeConfigMountDir,
							ReadOnly:  true,
						},
					},
				},
			},
			Volumes: []corev1.Volume{
				{
					Name: "flow-config",
					VolumeSource: corev1.VolumeSource{
						ConfigMap: &corev1.ConfigMapVolumeSource{
							LocalObjectReference: corev1.LocalObjectReference{Name: p.configMapName},
						},
					},
				},
			},
		},
	}
	// The runtime drains for up to 10s on SIGTERM; the grace period must
	// cover that (default 30s).
	if p.policy.TerminationGracePeriod > 0 {
		seconds := int64(p.policy.TerminationGracePeriod / time.Second)
		template.Spec.TerminationGracePeriodSeconds = &seconds
	}
	applyResourceIntent(&template, p.resources)
	applyKubernetesOptions(&template, p.options, p.policy)
	applyRestrictedSecurity(&template, p.policy.TmpSizeLimit)
	return template
}

func cronConcurrencyPolicyFromSpec(policy flowpipev1.CronConcurrencyPolicy) batchv1.ConcurrencyPolicy {
	switch policy {
	case flowpipev1.CronConcurrencyPolicy_CRON_CONCURRENCY_POLICY_FORBID:
		return batchv1.ForbidConcurrent
	case flowpipev1.CronConcurrencyPolicy_CRON_CONCURRENCY_POLICY_REPLACE:
		return batchv1.ReplaceConcurrent
	case flowpipev1.CronConcurrencyPolicy_CRON_CONCURRENCY_POLICY_ALLOW:
		fallthrough
	default:
		return batchv1.AllowConcurrent
	}
}

// applyKubernetesOptions applies the spec's pod options as filtered by
// policy: reserved labels/annotations are dropped and the service account,
// pull secrets and runtime class must be allow-listed (see RuntimePolicy).
func applyKubernetesOptions(template *corev1.PodTemplateSpec, options *flowpipev1.KubernetesOptions, policy RuntimePolicy) {
	if template == nil {
		return
	}

	resolved := policy.resolve(options)

	if len(resolved.labels) > 0 {
		if template.Labels == nil {
			template.Labels = map[string]string{}
		}
		for key, value := range resolved.labels {
			template.Labels[key] = value
		}
	}

	if len(resolved.annotations) > 0 {
		if template.Annotations == nil {
			template.Annotations = map[string]string{}
		}
		for key, value := range resolved.annotations {
			template.Annotations[key] = value
		}
	}

	template.Spec.ServiceAccountName = resolved.serviceAccount
	// Runtime pods only get an API token for an explicitly allowed account.
	template.Spec.AutomountServiceAccountToken = boolPtr(resolved.automountToken)
	template.Spec.ImagePullSecrets = resolved.pullSecrets
	template.Spec.RuntimeClassName = resolved.runtimeClass
}

// applyResourceIntent maps the spec's resource intent onto the runtime
// container. memory_mb is treated as MiB. Requests are set from the spec;
// memory is also used as the limit so one flow cannot exhaust a node's
// memory. CPU is not limited (CPU limits cause throttling; the request
// already reserves the cores). Without spec values nothing is set.
func applyResourceIntent(template *corev1.PodTemplateSpec, intent *flowpipev1.Resources) {
	if template == nil || intent == nil {
		return
	}

	if intent.Profile != nil && *intent.Profile != "" {
		if template.Annotations == nil {
			template.Annotations = map[string]string{}
		}
		template.Annotations[resourceProfileKey] = *intent.Profile
	}

	if len(template.Spec.Containers) == 0 {
		return
	}

	requests := corev1.ResourceList{}
	limits := corev1.ResourceList{}
	if intent.CpuCores != nil && *intent.CpuCores > 0 {
		requests[corev1.ResourceCPU] = *resource.NewQuantity(int64(*intent.CpuCores), resource.DecimalSI)
	}
	if intent.MemoryMb != nil && *intent.MemoryMb > 0 {
		memory := *resource.NewQuantity(int64(*intent.MemoryMb)*1024*1024, resource.BinarySI)
		requests[corev1.ResourceMemory] = memory
		limits[corev1.ResourceMemory] = memory
	}
	if len(requests) == 0 {
		return
	}

	container := &template.Spec.Containers[0]
	if container.Resources.Requests == nil {
		container.Resources.Requests = corev1.ResourceList{}
	}
	for key, value := range requests {
		container.Resources.Requests[key] = value
	}
	if len(limits) > 0 {
		if container.Resources.Limits == nil {
			container.Resources.Limits = corev1.ResourceList{}
		}
		for key, value := range limits {
			container.Resources.Limits[key] = value
		}
	}
}

// ParseTmpSizeLimit parses the /tmp sizeLimit setting: empty or zero means
// unlimited (nil).
func ParseTmpSizeLimit(v string) (*resource.Quantity, error) {
	if v == "" {
		return nil, nil
	}
	q, err := resource.ParseQuantity(v)
	if err != nil {
		return nil, fmt.Errorf("invalid /tmp size limit %q: %w", v, err)
	}
	if q.Sign() < 0 {
		return nil, fmt.Errorf("invalid /tmp size limit %q: must not be negative", v)
	}
	if q.IsZero() {
		return nil, nil
	}
	return &q, nil
}

func int32Ptr(v int32) *int32 {
	return &v
}
