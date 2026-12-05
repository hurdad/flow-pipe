package controller

import (
	"context"
	"errors"
	"strings"
	"testing"

	flowpipev1 "github.com/hurdad/flow-pipe/gen/go/flowpipe/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes/fake"
)

// optionsSpec asks for everything a flow spec can ask of its pods.
func optionsSpec(name string) *flowpipev1.FlowSpec {
	spec := streamingSpec(name)
	sa := "flow-controller" // e.g. the controller's own service account
	rc := "unconfined"
	spec.KubernetesOptions = &flowpipev1.KubernetesOptions{
		ServiceAccountName: &sa,
		ImagePullSecrets:   []string{"regcred"},
		RuntimeClassName:   &rc,
		PodLabels: map[string]string{
			flowLabelKey:                  "other-flow",
			"flowpipe.io/anything":        "x",
			"app.kubernetes.io/name":      "spoof",
			"team":                        "edge",
			"sub.flowpipe.io/also-banned": "x",
		},
		PodAnnotations: map[string]string{
			runtimeConfigHashKey: "spoofed",
			"container.apparmor.security.beta.kubernetes.io/runtime": "unconfined",
			"seccomp.security.alpha.kubernetes.io/pod":               "unconfined",
			"example.com/note": "kept",
		},
	}
	return spec
}

func getDeployment(t *testing.T, kube *fake.Clientset, name string) *corev1.PodTemplateSpec {
	t.Helper()
	d, err := kube.AppsV1().Deployments("ns").Get(context.Background(), name, metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	return &d.Spec.Template
}

func TestDefaultPolicyIgnoresPrivilegedSpecOptions(t *testing.T) {
	kube := fake.NewSimpleClientset()
	if _, err := ensureRuntime(context.Background(), kube, "ns", optionsSpec("f"), "", false, "", RuntimePolicy{}); err != nil {
		t.Fatal(err)
	}
	tmpl := getDeployment(t, kube, "f-runtime")
	pod := tmpl.Spec

	if pod.ServiceAccountName != "" {
		t.Fatalf("spec service account must be ignored, got %q", pod.ServiceAccountName)
	}
	if pod.AutomountServiceAccountToken == nil || *pod.AutomountServiceAccountToken {
		t.Fatal("runtime pods must not mount an API token by default")
	}
	if len(pod.ImagePullSecrets) != 0 {
		t.Fatalf("pull secrets must be ignored: %v", pod.ImagePullSecrets)
	}
	if pod.RuntimeClassName != nil {
		t.Fatalf("runtime class must be ignored: %v", *pod.RuntimeClassName)
	}

	if tmpl.Labels[flowLabelKey] != "f" || tmpl.Labels["team"] != "edge" {
		t.Fatalf("labels: %v", tmpl.Labels)
	}
	for _, k := range []string{"flowpipe.io/anything", "app.kubernetes.io/name", "sub.flowpipe.io/also-banned"} {
		if _, ok := tmpl.Labels[k]; ok {
			t.Fatalf("reserved label %q applied", k)
		}
	}
	if tmpl.Annotations[runtimeConfigHashKey] == "spoofed" || tmpl.Annotations["example.com/note"] != "kept" {
		t.Fatalf("annotations: %v", tmpl.Annotations)
	}
	for k := range tmpl.Annotations {
		if strings.Contains(k, "apparmor") || strings.Contains(k, "seccomp") {
			t.Fatalf("security annotation %q applied", k)
		}
	}
}

func TestPolicyDefaultServiceAccountAndWarnings(t *testing.T) {
	p := RuntimePolicy{DefaultServiceAccount: "flow-runtime"}
	got := p.resolve(optionsSpec("f").KubernetesOptions)
	if got.serviceAccount != "flow-runtime" || got.automountToken {
		t.Fatalf("default service account: %+v", got)
	}
	// serviceAccount, pull secret, runtime class, 4 labels, 3 annotations.
	if len(got.warnings) != 10 {
		t.Fatalf("expected 10 warnings, got %d: %q", len(got.warnings), got.warnings)
	}
	if w := p.warnings(streamingSpec("plain")); len(w) != 0 {
		t.Fatalf("a spec without options must not warn: %q", w)
	}

	// No options at all: default service account, no token.
	none := p.resolve(nil)
	if none.serviceAccount != "flow-runtime" || none.automountToken || none.runtimeClass != nil {
		t.Fatalf("nil options: %+v", none)
	}
}

func TestPolicyAllowListsAndWildcard(t *testing.T) {
	p := RuntimePolicy{
		AllowedServiceAccounts:  []string{"flow-controller"},
		AllowedImagePullSecrets: []string{"*"},
		AllowedRuntimeClasses:   []string{"unconfined"},
	}
	got := p.resolve(optionsSpec("f").KubernetesOptions)
	if got.serviceAccount != "flow-controller" || !got.automountToken {
		t.Fatalf("allowed service account: %+v", got)
	}
	if len(got.pullSecrets) != 1 || got.pullSecrets[0].Name != "regcred" {
		t.Fatalf("wildcard pull secrets: %v", got.pullSecrets)
	}
	if got.runtimeClass == nil || *got.runtimeClass != "unconfined" {
		t.Fatalf("runtime class: %v", got.runtimeClass)
	}
}

func TestPolicyImagePrefixes(t *testing.T) {
	p := RuntimePolicy{AllowedImagePrefixes: []string{"ghcr.io/acme/", "registry.local/"}}
	if !p.imageAllowed("ghcr.io/acme/flow-pipe:1") || !p.imageAllowed("registry.local/x") {
		t.Fatal("matching prefixes must be allowed")
	}
	if p.imageAllowed("docker.io/evil/miner:latest") {
		t.Fatal("non-matching image must be rejected")
	}
	if !(RuntimePolicy{}).imageAllowed("anything") || !(RuntimePolicy{AllowedImagePrefixes: []string{"*"}}).imageAllowed("x") {
		t.Fatal("empty list or wildcard allows every image")
	}

	kube := fake.NewSimpleClientset()
	_, err := ensureRuntime(context.Background(), kube, "ns", streamingSpec("f"), "", false, "", p)
	var pe *PolicyError
	if !errors.As(err, &pe) || pe.Flow != "f" || !strings.Contains(pe.Error(), "runtime:test") {
		t.Fatalf("expected PolicyError, got %v", err)
	}
	if len(kube.Actions()) != 0 {
		t.Fatalf("a rejected flow must not touch the cluster: %v", kube.Actions())
	}
}

func TestRuntimePodsAreRestricted(t *testing.T) {
	ctx := context.Background()
	image := "runtime:test"
	job := &flowpipev1.FlowSpec{Name: "j", Kubernetes: &flowpipev1.KubernetesSettings{Image: &image},
		Execution: &flowpipev1.Execution{Mode: flowpipev1.ExecutionMode_EXECUTION_MODE_JOB}}
	cron := &flowpipev1.FlowSpec{Name: "c", Kubernetes: &flowpipev1.KubernetesSettings{Image: &image},
		Execution:         &flowpipev1.Execution{Mode: flowpipev1.ExecutionMode_EXECUTION_MODE_JOB},
		KubernetesOptions: &flowpipev1.KubernetesOptions{Cron: &flowpipev1.KubernetesCronOptions{Schedule: "* * * * *"}}}
	ds := streamingSpec("d")
	ds.KubernetesOptions = &flowpipev1.KubernetesOptions{StreamingWorkloadKind: flowpipev1.StreamingWorkloadKind_STREAMING_WORKLOAD_KIND_DAEMONSET}

	kube := fake.NewSimpleClientset()
	// Even with every option allowed, the security context is fixed.
	allowAll := RuntimePolicy{AllowedServiceAccounts: []string{"*"}, AllowedImagePullSecrets: []string{"*"}, AllowedRuntimeClasses: []string{"*"}}
	for _, spec := range []*flowpipev1.FlowSpec{optionsSpec("s"), ds, job, cron} {
		if _, err := ensureRuntime(ctx, kube, "ns", spec, "", false, "", allowAll); err != nil {
			t.Fatal(err)
		}
	}

	templates := map[string]corev1.PodTemplateSpec{}
	if d, err := kube.AppsV1().Deployments("ns").Get(ctx, "s-runtime", metav1.GetOptions{}); err == nil {
		templates["deployment"] = d.Spec.Template
	}
	if d, err := kube.AppsV1().DaemonSets("ns").Get(ctx, "d-runtime", metav1.GetOptions{}); err == nil {
		templates["daemonset"] = d.Spec.Template
	}
	if j, err := kube.BatchV1().Jobs("ns").Get(ctx, "j", metav1.GetOptions{}); err == nil {
		templates["job"] = j.Spec.Template
	}
	if c, err := kube.BatchV1().CronJobs("ns").Get(ctx, "c", metav1.GetOptions{}); err == nil {
		templates["cronjob"] = c.Spec.JobTemplate.Spec.Template
	}
	if len(templates) != 4 {
		t.Fatalf("expected 4 workloads, got %d", len(templates))
	}

	for kind, tmpl := range templates {
		psc := tmpl.Spec.SecurityContext
		if psc == nil || psc.RunAsNonRoot == nil || !*psc.RunAsNonRoot || *psc.RunAsUser != runtimeUserID ||
			*psc.RunAsGroup != runtimeUserID || psc.SeccompProfile.Type != corev1.SeccompProfileTypeRuntimeDefault {
			t.Fatalf("%s pod security context: %+v", kind, psc)
		}
		c := tmpl.Spec.Containers[0]
		sc := c.SecurityContext
		if sc == nil || *sc.AllowPrivilegeEscalation || !*sc.ReadOnlyRootFilesystem || *sc.Privileged ||
			len(sc.Capabilities.Drop) != 1 || sc.Capabilities.Drop[0] != "ALL" || !*sc.RunAsNonRoot {
			t.Fatalf("%s container security context: %+v", kind, sc)
		}
		var tmp, cfg bool
		for _, m := range c.VolumeMounts {
			tmp = tmp || m.MountPath == "/tmp"
			cfg = cfg || (m.MountPath == runtimeConfigMountDir && m.ReadOnly)
		}
		if !tmp || !cfg {
			t.Fatalf("%s mounts: %+v", kind, c.VolumeMounts)
		}
	}
}
