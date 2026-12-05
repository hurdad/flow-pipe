package controller

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"sort"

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

// backgroundDelete removes dependents (ReplicaSets, Pods, Jobs) in the
// background instead of orphaning them (the default for some clients).
func backgroundDelete() metav1.DeleteOptions {
	policy := metav1.DeletePropagationBackground
	return metav1.DeleteOptions{PropagationPolicy: &policy}
}

// ensureRuntime creates or updates the ConfigMap and workload for spec and
// removes workloads of other kinds left behind by an earlier execution mode.
// policy restricts what the spec may request (see RuntimePolicy).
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
	if client == nil {
		return "", fmt.Errorf("kubernetes client is required for runtime reconciliation")
	}
	if spec == nil {
		return "", fmt.Errorf("flow spec is required")
	}
	if spec.Name == "" {
		return "", fmt.Errorf("flow name is required")
	}

	image := ""
	if spec.Kubernetes != nil && spec.Kubernetes.Image != nil {
		image = *spec.Kubernetes.Image
	}
	if image == "" {
		return "", fmt.Errorf("runtime image is required for flow %q", spec.Name)
	}
	if !policy.imageAllowed(image) {
		return "", &PolicyError{Flow: spec.Name, Reason: fmt.Sprintf("image %q does not match any allowed image prefix", image)}
	}

	configMapName := fmt.Sprintf("%s-config", spec.Name)
	configChecksum, err := applyConfigMap(ctx, client, namespace, configMapName, spec)
	if err != nil {
		return "", err
	}

	mode := flowpipev1.ExecutionMode_EXECUTION_MODE_STREAMING
	if spec.Execution != nil {
		mode = spec.Execution.Mode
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
	options := spec.GetKubernetesOptions()

	var (
		kind workloadKind
		name string
	)
	switch {
	case mode == flowpipev1.ExecutionMode_EXECUTION_MODE_JOB && options.GetCron().GetSchedule() != "":
		params.restartPolicy = restartPolicyFromSpec(spec)
		kind = kindCronJob
		name, err = applyCronJob(ctx, client, namespace, spec.Name, params, options.Cron)
	case mode == flowpipev1.ExecutionMode_EXECUTION_MODE_JOB:
		params.restartPolicy = restartPolicyFromSpec(spec)
		kind = kindJob
		name, err = applyJob(ctx, client, namespace, spec.Name, params)
	case mode == flowpipev1.ExecutionMode_EXECUTION_MODE_STREAMING &&
		options.GetStreamingWorkloadKind() == flowpipev1.StreamingWorkloadKind_STREAMING_WORKLOAD_KIND_DAEMONSET:
		kind = kindDaemonSet
		name, err = applyDaemonSet(ctx, client, namespace, fmt.Sprintf("%s-runtime", spec.Name), params)
	default:
		// Streaming (and unspecified) mode runs as a Deployment.
		kind = kindDeployment
		name, err = applyDeployment(ctx, client, namespace, fmt.Sprintf("%s-runtime", spec.Name), params)
	}
	if err != nil {
		return name, err
	}

	// A flow that switched mode (streaming <-> job, Deployment <-> DaemonSet,
	// Job <-> CronJob) must not keep running its previous workload.
	if err := deleteWorkloads(ctx, client, namespace, spec.Name, kind); err != nil {
		return name, err
	}
	return name, nil
}

func applyConfigMap(
	ctx context.Context,
	client kubernetes.Interface,
	namespace string,
	name string,
	spec *flowpipev1.FlowSpec,
) (string, error) {
	payload, err := protojson.MarshalOptions{UseProtoNames: true}.Marshal(spec)
	if err != nil {
		return "", fmt.Errorf("marshal flow spec: %w", err)
	}
	yamlPayload, err := yaml.JSONToYAML(payload)
	if err != nil {
		return "", fmt.Errorf("marshal flow spec as yaml: %w", err)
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
		if apierrors.IsNotFound(err) {
			_, err = cmClient.Create(ctx, desired, metav1.CreateOptions{})
			return checksumValue, err
		}
		return checksumValue, err
	}

	current.Data = desired.Data
	current.Labels = desired.Labels
	_, err = cmClient.Update(ctx, current, metav1.UpdateOptions{})
	return checksumValue, err
}

// flowSelector selects a flow's pods. It only uses the reserved flow label,
// which specs cannot set (see isReservedLabel).
func flowSelector(flowName string) *metav1.LabelSelector {
	return &metav1.LabelSelector{
		MatchLabels: map[string]string{
			flowLabelKey: flowName,
		},
	}
}

func applyDeployment(
	ctx context.Context,
	client kubernetes.Interface,
	namespace string,
	name string,
	params podTemplateParams,
) (string, error) {
	desired := &appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{
			Name:      name,
			Namespace: namespace,
			Labels: map[string]string{
				flowLabelKey: params.flowName,
			},
		},
		Spec: appsv1.DeploymentSpec{
			Replicas: int32Ptr(1),
			Selector: flowSelector(params.flowName),
			Template: runtimePodTemplate(params),
		},
	}

	deployments := client.AppsV1().Deployments(namespace)
	current, err := deployments.Get(ctx, name, metav1.GetOptions{})
	if err != nil {
		if apierrors.IsNotFound(err) {
			_, err = deployments.Create(ctx, desired, metav1.CreateOptions{})
			return name, err
		}
		return name, err
	}

	current.Spec = desired.Spec
	current.Labels = desired.Labels
	_, err = deployments.Update(ctx, current, metav1.UpdateOptions{})
	return name, err
}

func applyDaemonSet(
	ctx context.Context,
	client kubernetes.Interface,
	namespace string,
	name string,
	params podTemplateParams,
) (string, error) {
	desired := &appsv1.DaemonSet{
		ObjectMeta: metav1.ObjectMeta{
			Name:      name,
			Namespace: namespace,
			Labels: map[string]string{
				flowLabelKey: params.flowName,
			},
		},
		Spec: appsv1.DaemonSetSpec{
			Selector: flowSelector(params.flowName),
			Template: runtimePodTemplate(params),
		},
	}

	daemonSets := client.AppsV1().DaemonSets(namespace)
	current, err := daemonSets.Get(ctx, name, metav1.GetOptions{})
	if err != nil {
		if apierrors.IsNotFound(err) {
			_, err = daemonSets.Create(ctx, desired, metav1.CreateOptions{})
			return name, err
		}
		return name, err
	}

	current.Spec = desired.Spec
	current.Labels = desired.Labels
	_, err = daemonSets.Update(ctx, current, metav1.UpdateOptions{})
	return name, err
}

// applyJob creates the flow's Job. Job pod templates are immutable, so when
// the flow spec changed (its config checksum differs from the running Job's)
// the Job is deleted and recreated; an unchanged Job is left alone so a
// completed run is not repeated.
func applyJob(
	ctx context.Context,
	client kubernetes.Interface,
	namespace string,
	name string,
	params podTemplateParams,
) (string, error) {
	desired := &batchv1.Job{
		ObjectMeta: metav1.ObjectMeta{
			Name:      name,
			Namespace: namespace,
			Labels: map[string]string{
				flowLabelKey: params.flowName,
			},
		},
		Spec: batchv1.JobSpec{
			Template: runtimePodTemplate(params),
		},
	}

	jobs := client.BatchV1().Jobs(namespace)
	current, err := jobs.Get(ctx, name, metav1.GetOptions{})
	if err != nil {
		if apierrors.IsNotFound(err) {
			_, err = jobs.Create(ctx, desired, metav1.CreateOptions{})
		}
		return name, err
	}

	if current.DeletionTimestamp != nil {
		// A previous replacement is still being deleted; retry later.
		return name, fmt.Errorf("job %q is still terminating", name)
	}
	if current.Spec.Template.Annotations[runtimeConfigHashKey] == params.configChecksum {
		return name, nil
	}

	if err := jobs.Delete(ctx, name, backgroundDelete()); err != nil && !apierrors.IsNotFound(err) {
		return name, fmt.Errorf("delete outdated job %q: %w", name, err)
	}
	if _, err := jobs.Create(ctx, desired, metav1.CreateOptions{}); err != nil {
		// AlreadyExists while the old Job is going away: the retry recreates it.
		return name, fmt.Errorf("recreate job %q: %w", name, err)
	}
	return name, nil
}

func applyCronJob(
	ctx context.Context,
	client kubernetes.Interface,
	namespace string,
	name string,
	params podTemplateParams,
	cron *flowpipev1.KubernetesCronOptions,
) (string, error) {
	desired := &batchv1.CronJob{
		ObjectMeta: metav1.ObjectMeta{
			Name:      name,
			Namespace: namespace,
			Labels: map[string]string{
				flowLabelKey: params.flowName,
			},
		},
		Spec: batchv1.CronJobSpec{
			Schedule: cron.GetSchedule(),
			JobTemplate: batchv1.JobTemplateSpec{
				Spec: batchv1.JobSpec{
					Template: runtimePodTemplate(params),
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
			_, err = cronJobs.Create(ctx, desired, metav1.CreateOptions{})
		}
		return name, err
	}

	current.Spec = desired.Spec
	current.Labels = desired.Labels
	_, err = cronJobs.Update(ctx, current, metav1.UpdateOptions{})
	return name, err
}

// deleteWorkloads deletes every workload kind of flowName except keep
// (kindNone deletes all). NotFound is not an error.
func deleteWorkloads(
	ctx context.Context,
	client kubernetes.Interface,
	namespace string,
	flowName string,
	keep workloadKind,
) error {
	streamingName := fmt.Sprintf("%s-runtime", flowName)
	deletes := []struct {
		kind  workloadKind
		label string
		name  string
		del   func(context.Context, string, metav1.DeleteOptions) error
	}{
		{kindDeployment, "deployment", streamingName, client.AppsV1().Deployments(namespace).Delete},
		{kindDaemonSet, "daemonset", streamingName, client.AppsV1().DaemonSets(namespace).Delete},
		{kindJob, "job", flowName, client.BatchV1().Jobs(namespace).Delete},
		{kindCronJob, "cronjob", flowName, client.BatchV1().CronJobs(namespace).Delete},
	}

	var errs []error
	for _, d := range deletes {
		if d.kind == keep {
			continue
		}
		if err := d.del(ctx, d.name, backgroundDelete()); err != nil && !apierrors.IsNotFound(err) {
			errs = append(errs, fmt.Errorf("delete %s %q: %w", d.label, d.name, err))
		}
	}
	return errors.Join(errs...)
}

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

	configMapName := fmt.Sprintf("%s-config", flowName)
	if err := client.CoreV1().ConfigMaps(namespace).Delete(ctx, configMapName, backgroundDelete()); err != nil && !apierrors.IsNotFound(err) {
		errs = append(errs, fmt.Errorf("delete configmap %q: %w", configMapName, err))
	}

	return errors.Join(errs...)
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

func runtimeEnv(observabilityEnabled bool, otelEndpoint string, extraEnv map[string]string) []corev1.EnvVar {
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

	if len(extraEnv) == 0 {
		return env
	}

	existing := make(map[string]struct{}, len(env))
	for _, entry := range env {
		existing[entry.Name] = struct{}{}
	}

	keys := make([]string, 0, len(extraEnv))
	for key := range extraEnv {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	for _, key := range keys {
		if _, ok := existing[key]; ok {
			continue
		}
		env = append(env, corev1.EnvVar{Name: key, Value: extraEnv[key]})
	}

	return env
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
					Env:             runtimeEnv(p.observabilityEnabled, p.otelEndpoint, p.env),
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
	applyResourceIntent(&template, p.resources)
	applyKubernetesOptions(&template, p.options, p.policy)
	applyRestrictedSecurity(&template)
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

func int32Ptr(v int32) *int32 {
	return &v
}
