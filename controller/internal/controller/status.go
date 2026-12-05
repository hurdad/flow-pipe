package controller

import (
	"context"
	"fmt"
	"sort"
	"time"

	flowpipev1 "github.com/hurdad/flow-pipe/gen/go/flowpipe/v1"
	appsv1 "k8s.io/api/apps/v1"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/types"
)

// Flow status semantics (derived from the workload the reconcile applied
// and, through the runtime informers, from its pods):
//
//	Deployment  RUNNING   rollout of the current template observed and
//	                      complete: all replicas updated and available
//	            FAILED    a pod is failing (see failingWaitingReasons) for
//	                      longer than the pod failure grace, or the
//	                      rollout exceeded its progress deadline
//	            DEPLOYING otherwise
//	DaemonSet   RUNNING   rollout observed and complete on every
//	                      scheduled node
//	            PENDING   no node is eligible to run the DaemonSet
//	            FAILED    a pod is failing beyond the grace
//	            DEPLOYING otherwise
//	Job         SUCCEEDED Complete condition
//	            FAILED    Failed condition (e.g. backoff limit), or a pod
//	                      is failing beyond the grace
//	            RUNNING   a pod of the Job is ready
//	            DEPLOYING otherwise (including while an outdated Job is
//	                      being replaced)
//	CronJob     FAILED    the most recent scheduled Job failed, or its pod
//	                      is failing beyond the grace; later runs remain
//	                      scheduled and a successful run clears it
//	            RUNNING   otherwise, once created (the message says
//	                      whether it is suspended)
//
// A spec rejected by the runtime policy or the Kubernetes API is FAILED;
// see Controller.rejectionStatus. Messages are deterministic (no ages or
// timestamps), so an unchanged situation never rewrites the status.

// DefaultPodFailureGrace is how long a pod may sit in a failing waiting
// state (e.g. ImagePullBackOff) before the flow is reported FAILED.
const DefaultPodFailureGrace = time.Minute

// failingWaitingReasons are container waiting reasons that mean the pod
// will not start without intervention.
var failingWaitingReasons = map[string]bool{
	"CrashLoopBackOff":           true,
	"ImagePullBackOff":           true,
	"ErrImagePull":               true,
	"InvalidImageName":           true,
	"CreateContainerConfigError": true,
}

// maxReasonLength bounds API-provided text copied into status messages.
const maxReasonLength = 256

// observation is the flow state derived from its workload.
type observation struct {
	state   flowpipev1.FlowState
	message string
	// recheck asks for another reconcile after this delay (0: none), e.g.
	// when a failing pod is still within the grace period.
	recheck time.Duration
}

func truncate(s string) string {
	if len(s) <= maxReasonLength {
		return s
	}
	return s[:maxReasonLength] + "..."
}

// observe derives the flow's state from the workload applyRuntime returned.
func (c *Controller) observe(ctx context.Context, flow string, res runtimeResult) (observation, error) {
	switch obj := res.object.(type) {
	case *appsv1.Deployment:
		pods, err := c.flowPods(ctx, flow)
		if err != nil {
			return observation{}, err
		}
		return observeDeployment(obj, pods, c.podFailureGrace, time.Now()), nil
	case *appsv1.DaemonSet:
		pods, err := c.flowPods(ctx, flow)
		if err != nil {
			return observation{}, err
		}
		return observeDaemonSet(obj, pods, c.podFailureGrace, time.Now()), nil
	case *batchv1.Job:
		pods, err := c.flowPods(ctx, flow)
		if err != nil {
			return observation{}, err
		}
		return observeJob(obj, ownedPods(pods, "Job", obj.Name, obj.UID), c.podFailureGrace, time.Now()), nil
	case *batchv1.CronJob:
		jobs, err := c.flowJobs(ctx, flow)
		if err != nil {
			return observation{}, err
		}
		pods, err := c.flowPods(ctx, flow)
		if err != nil {
			return observation{}, err
		}
		return observeCronJob(obj, jobs, pods, c.podFailureGrace, time.Now()), nil
	default:
		return observation{
			state:   flowpipev1.FlowState_FLOW_STATE_DEPLOYING,
			message: fmt.Sprintf("%s %s applied", res.kind, res.name),
		}, nil
	}
}

func deploymentRolledOut(d *appsv1.Deployment) bool {
	want := int32(1)
	if d.Spec.Replicas != nil {
		want = *d.Spec.Replicas
	}
	s := d.Status
	return d.Generation <= s.ObservedGeneration &&
		s.UpdatedReplicas == want && s.Replicas == want && s.AvailableReplicas == want
}

func observeDeployment(d *appsv1.Deployment, pods []*corev1.Pod, grace time.Duration, now time.Time) observation {
	if deploymentRolledOut(d) {
		return observation{
			state:   flowpipev1.FlowState_FLOW_STATE_RUNNING,
			message: fmt.Sprintf("deployment %s is available (%d/%d replicas)", d.Name, d.Status.AvailableReplicas, d.Status.Replicas),
		}
	}
	failure, recheck := podFailure(pods, grace, now)
	if failure != "" {
		return observation{state: flowpipev1.FlowState_FLOW_STATE_FAILED, message: failure}
	}
	for _, cond := range d.Status.Conditions {
		if cond.Type == appsv1.DeploymentProgressing && cond.Status == corev1.ConditionFalse &&
			cond.Reason == "ProgressDeadlineExceeded" {
			return observation{
				state:   flowpipev1.FlowState_FLOW_STATE_FAILED,
				message: fmt.Sprintf("deployment %s exceeded its progress deadline: %s", d.Name, truncate(cond.Message)),
			}
		}
	}
	return observation{
		state:   flowpipev1.FlowState_FLOW_STATE_DEPLOYING,
		message: fmt.Sprintf("deployment %s is rolling out", d.Name),
		recheck: recheck,
	}
}

func observeDaemonSet(ds *appsv1.DaemonSet, pods []*corev1.Pod, grace time.Duration, now time.Time) observation {
	s := ds.Status
	observed := ds.Generation <= s.ObservedGeneration
	if observed && s.DesiredNumberScheduled == 0 {
		return observation{
			state:   flowpipev1.FlowState_FLOW_STATE_PENDING,
			message: fmt.Sprintf("daemonset %s: no node is eligible to run it", ds.Name),
		}
	}
	if observed && s.UpdatedNumberScheduled == s.DesiredNumberScheduled && s.NumberAvailable == s.DesiredNumberScheduled {
		return observation{
			state:   flowpipev1.FlowState_FLOW_STATE_RUNNING,
			message: fmt.Sprintf("daemonset %s is available on %d nodes", ds.Name, s.NumberAvailable),
		}
	}
	failure, recheck := podFailure(pods, grace, now)
	if failure != "" {
		return observation{state: flowpipev1.FlowState_FLOW_STATE_FAILED, message: failure}
	}
	return observation{
		state:   flowpipev1.FlowState_FLOW_STATE_DEPLOYING,
		message: fmt.Sprintf("daemonset %s is rolling out", ds.Name),
		recheck: recheck,
	}
}

func jobCondition(job *batchv1.Job, condition batchv1.JobConditionType) (batchv1.JobCondition, bool) {
	for _, c := range job.Status.Conditions {
		if c.Type == condition && c.Status == corev1.ConditionTrue {
			return c, true
		}
	}
	return batchv1.JobCondition{}, false
}

func observeJob(job *batchv1.Job, pods []*corev1.Pod, grace time.Duration, now time.Time) observation {
	if _, ok := jobCondition(job, batchv1.JobComplete); ok {
		return observation{state: flowpipev1.FlowState_FLOW_STATE_SUCCEEDED, message: fmt.Sprintf("job %s completed", job.Name)}
	}
	if cond, ok := jobCondition(job, batchv1.JobFailed); ok {
		return observation{
			state:   flowpipev1.FlowState_FLOW_STATE_FAILED,
			message: fmt.Sprintf("job %s failed: %s: %s", job.Name, cond.Reason, truncate(cond.Message)),
		}
	}
	failure, recheck := podFailure(pods, grace, now)
	if failure != "" {
		return observation{state: flowpipev1.FlowState_FLOW_STATE_FAILED, message: failure}
	}
	if job.Status.Ready != nil && *job.Status.Ready > 0 {
		return observation{state: flowpipev1.FlowState_FLOW_STATE_RUNNING, message: fmt.Sprintf("job %s is running", job.Name)}
	}
	return observation{
		state:   flowpipev1.FlowState_FLOW_STATE_DEPLOYING,
		message: fmt.Sprintf("job %s is starting", job.Name),
		recheck: recheck,
	}
}

func observeCronJob(cj *batchv1.CronJob, jobs []*batchv1.Job, pods []*corev1.Pod, grace time.Duration, now time.Time) observation {
	var latest *batchv1.Job
	for _, j := range jobs {
		if !isOwnedBy(j.OwnerReferences, "CronJob", cj.Name, cj.UID) {
			continue
		}
		if latest == nil || latest.CreationTimestamp.Before(&j.CreationTimestamp) ||
			(latest.CreationTimestamp.Equal(&j.CreationTimestamp) && latest.Name < j.Name) {
			latest = j
		}
	}

	var recheck time.Duration
	if latest != nil {
		if cond, ok := jobCondition(latest, batchv1.JobFailed); ok {
			return observation{
				state: flowpipev1.FlowState_FLOW_STATE_FAILED,
				message: fmt.Sprintf("cronjob %s: the last scheduled run failed (%s: %s); later runs remain scheduled",
					cj.Name, cond.Reason, truncate(cond.Message)),
			}
		}
		if _, done := jobCondition(latest, batchv1.JobComplete); !done {
			var failure string
			failure, recheck = podFailure(ownedPods(pods, "Job", latest.Name, latest.UID), grace, now)
			if failure != "" {
				return observation{
					state:   flowpipev1.FlowState_FLOW_STATE_FAILED,
					message: fmt.Sprintf("cronjob %s: the current scheduled run is failing: %s", cj.Name, failure),
				}
			}
		}
	}

	message := fmt.Sprintf("cronjob %s is scheduled (%s)", cj.Name, cj.Spec.Schedule)
	if cj.Spec.Suspend != nil && *cj.Spec.Suspend {
		message = fmt.Sprintf("cronjob %s is suspended", cj.Name)
	}
	return observation{state: flowpipev1.FlowState_FLOW_STATE_RUNNING, message: message, recheck: recheck}
}

// isOwnedBy reports whether refs name the given owner. uid is compared when
// both sides have one.
func isOwnedBy(refs []metav1.OwnerReference, kind, name string, uid types.UID) bool {
	for _, ref := range refs {
		if ref.Kind == kind && ref.Name == name && (uid == "" || ref.UID == "" || ref.UID == uid) {
			return true
		}
	}
	return false
}

// ownedPods returns the pods owned by the named object.
func ownedPods(pods []*corev1.Pod, kind, name string, uid types.UID) []*corev1.Pod {
	var out []*corev1.Pod
	for _, p := range pods {
		if isOwnedBy(p.OwnerReferences, kind, name, uid) {
			out = append(out, p)
		}
	}
	return out
}

// podFailure returns a message for the first pod (by name) with a container
// in a failing waiting state for longer than grace. If a pod is failing but
// still within grace, recheck is the time until its grace ends.
func podFailure(pods []*corev1.Pod, grace time.Duration, now time.Time) (message string, recheck time.Duration) {
	sorted := append([]*corev1.Pod(nil), pods...)
	sort.Slice(sorted, func(i, j int) bool { return sorted[i].Name < sorted[j].Name })

	for _, pod := range sorted {
		if pod.DeletionTimestamp != nil {
			continue
		}
		since := pod.CreationTimestamp.Time
		if pod.Status.StartTime != nil {
			since = pod.Status.StartTime.Time
		}
		statuses := append(append([]corev1.ContainerStatus(nil), pod.Status.InitContainerStatuses...), pod.Status.ContainerStatuses...)
		for _, cs := range statuses {
			if cs.State.Waiting == nil || !failingWaitingReasons[cs.State.Waiting.Reason] {
				continue
			}
			if remaining := grace - now.Sub(since); remaining > 0 {
				if recheck == 0 || remaining < recheck {
					recheck = remaining
				}
				continue
			}
			return describeWaiting(pod, cs), 0
		}
	}
	return "", recheck
}

// describeWaiting describes a failing container. The text must not change
// while the situation does not (e.g. ErrImagePull and ImagePullBackOff
// alternate, and back-off messages count up), or every pod update would
// rewrite the flow status.
func describeWaiting(pod *corev1.Pod, cs corev1.ContainerStatus) string {
	w := cs.State.Waiting
	switch w.Reason {
	case "ImagePullBackOff", "ErrImagePull":
		return fmt.Sprintf("pod %s: container %s cannot pull image %q", pod.Name, cs.Name, cs.Image)
	case "CrashLoopBackOff":
		msg := fmt.Sprintf("pod %s: container %s is crash-looping", pod.Name, cs.Name)
		if t := cs.LastTerminationState.Terminated; t != nil {
			msg += fmt.Sprintf(" (last exit code %d, %s)", t.ExitCode, t.Reason)
		}
		return msg
	default:
		return fmt.Sprintf("pod %s: container %s: %s: %s", pod.Name, cs.Name, w.Reason, truncate(w.Message))
	}
}

// flowSelectorFor selects the objects labelled as flow's.
func flowSelectorFor(flow string) labels.Selector {
	return labels.SelectorFromSet(labels.Set{flowLabelKey: flow})
}

// flowPods returns the flow's pods in the runtime namespace, from the
// informer cache once it is synced, else from the API.
func (c *Controller) flowPods(ctx context.Context, flow string) ([]*corev1.Pod, error) {
	if rc := c.runtimeCache.Load(); rc != nil {
		return rc.pods.Pods(c.runtimeNamespace).List(flowSelectorFor(flow))
	}
	list, err := c.kube.CoreV1().Pods(c.runtimeNamespace).List(ctx, metav1.ListOptions{LabelSelector: flowSelectorFor(flow).String()})
	if err != nil {
		return nil, fmt.Errorf("list pods of flow %q: %w", flow, err)
	}
	out := make([]*corev1.Pod, len(list.Items))
	for i := range list.Items {
		out[i] = &list.Items[i]
	}
	return out, nil
}

// flowJobs returns the flow's Jobs (including CronJob runs), from the
// informer cache once it is synced, else from the API.
func (c *Controller) flowJobs(ctx context.Context, flow string) ([]*batchv1.Job, error) {
	if rc := c.runtimeCache.Load(); rc != nil {
		return rc.jobs.Jobs(c.runtimeNamespace).List(flowSelectorFor(flow))
	}
	list, err := c.kube.BatchV1().Jobs(c.runtimeNamespace).List(ctx, metav1.ListOptions{LabelSelector: flowSelectorFor(flow).String()})
	if err != nil {
		return nil, fmt.Errorf("list jobs of flow %q: %w", flow, err)
	}
	out := make([]*batchv1.Job, len(list.Items))
	for i := range list.Items {
		out[i] = &list.Items[i]
	}
	return out, nil
}
