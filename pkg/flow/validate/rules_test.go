package validate_test

import (
	"errors"
	"strings"
	"testing"

	flowpipev1 "github.com/hurdad/flow-pipe/gen/go/flowpipe/v1"
	"github.com/hurdad/flow-pipe/pkg/flow/validate"
)

// pipeline returns a valid src -> q1 -> sink flow to mutate in tests.
func pipeline() *flowpipev1.FlowSpec {
	return &flowpipev1.FlowSpec{
		Name:   "flow",
		Queues: []*flowpipev1.QueueSpec{{Name: "q1", Capacity: 128}},
		Stages: []*flowpipev1.StageSpec{
			{Name: "src", Type: "noop", Threads: 1, OutputQueue: strPtr("q1")},
			{Name: "sink", Type: "noop", Threads: 1, InputQueue: strPtr("q1")},
		},
	}
}

func u32(v uint32) *uint32 { return &v }

// expectInvalid asserts that Validate fails with the given field and a
// message containing substr.
func expectInvalid(t *testing.T, spec *flowpipev1.FlowSpec, field, substr string) {
	t.Helper()
	err := validate.Validate(spec)
	var vErr *validate.Error
	if !errors.As(err, &vErr) {
		t.Fatalf("expected a validate.Error (%s: %s), got %v", field, substr, err)
	}
	if vErr.Field != field || !strings.Contains(vErr.Message, substr) {
		t.Fatalf("got %q, want field %q containing %q", err, field, substr)
	}
}

func TestValidateWiring(t *testing.T) {
	if err := validate.Validate(pipeline()); err != nil {
		t.Fatalf("baseline pipeline: %v", err)
	}

	// A queue no stage touches is allowed.
	spec := pipeline()
	spec.Queues = append(spec.Queues, &flowpipev1.QueueSpec{Name: "spare"})
	if err := validate.Validate(spec); err != nil {
		t.Fatalf("unused queue: %v", err)
	}

	spec = pipeline()
	spec.Stages = spec.Stages[:1] // src only
	expectInvalid(t, spec, "queues", `queue "q1" has producers but no consuming stage`)

	spec = pipeline()
	spec.Stages = spec.Stages[1:] // sink only
	expectInvalid(t, spec, "queues", `queue "q1" has consumers but no producing stage`)

	spec = pipeline()
	spec.Stages = append(spec.Stages, &flowpipev1.StageSpec{Name: "loop", Type: "noop", Threads: 1, InputQueue: strPtr("q1"), OutputQueue: strPtr("q1")})
	expectInvalid(t, spec, "stages.output_queue", `stage "loop" uses queue "q1" as both input and output`)

	// q1 -> a -> q2 -> b -> q1
	spec = &flowpipev1.FlowSpec{
		Name:   "flow",
		Queues: []*flowpipev1.QueueSpec{{Name: "q1"}, {Name: "q2"}},
		Stages: []*flowpipev1.StageSpec{
			{Name: "a", Type: "noop", Threads: 1, InputQueue: strPtr("q1"), OutputQueue: strPtr("q2")},
			{Name: "b", Type: "noop", Threads: 1, InputQueue: strPtr("q2"), OutputQueue: strPtr("q1")},
		},
	}
	expectInvalid(t, spec, "stages", "flow contains a cycle through queue")

	// A diamond (fan-out then fan-in) is not a cycle.
	spec = &flowpipev1.FlowSpec{
		Name:   "flow",
		Queues: []*flowpipev1.QueueSpec{{Name: "in"}, {Name: "a"}, {Name: "b"}, {Name: "out"}},
		Stages: []*flowpipev1.StageSpec{
			{Name: "src", Type: "noop", Threads: 1, OutputQueue: strPtr("in")},
			{Name: "ta", Type: "noop", Threads: 1, InputQueue: strPtr("in"), OutputQueue: strPtr("a")},
			{Name: "tb", Type: "noop", Threads: 1, InputQueue: strPtr("in"), OutputQueue: strPtr("b")},
			{Name: "ma", Type: "noop", Threads: 1, InputQueue: strPtr("a"), OutputQueue: strPtr("out")},
			{Name: "mb", Type: "noop", Threads: 1, InputQueue: strPtr("b"), OutputQueue: strPtr("out")},
			{Name: "sink", Type: "noop", Threads: 1, InputQueue: strPtr("out")},
		},
	}
	if err := validate.Validate(spec); err != nil {
		t.Fatalf("diamond: %v", err)
	}
}

func TestValidateLimits(t *testing.T) {
	spec := pipeline()
	spec.Stages[0].Threads = validate.MaxStageThreads
	if err := validate.Validate(spec); err != nil {
		t.Fatalf("threads at the limit: %v", err)
	}
	spec.Stages[0].Threads = validate.MaxStageThreads + 1
	expectInvalid(t, spec, "stages.threads", "exceeds the maximum of 1024")

	spec = pipeline()
	for i := range 5 {
		spec.Stages = append(spec.Stages, &flowpipev1.StageSpec{Name: "x" + string(rune('a'+i)), Type: "noop", Threads: 1000})
	}
	expectInvalid(t, spec, "stages.threads", "more than the maximum of 4096")

	spec = pipeline()
	spec.Queues[0].Capacity = validate.MaxQueueCapacity
	if err := validate.Validate(spec); err != nil {
		t.Fatalf("capacity at the limit: %v", err)
	}
	spec.Queues[0].Capacity = validate.MaxQueueCapacity + 1
	expectInvalid(t, spec, "queues.capacity", "exceeds the maximum of 16777216")
}

func TestValidateQueueSchema(t *testing.T) {
	spec := pipeline()
	spec.Queues[0].Schema = &flowpipev1.QueueSchema{SchemaId: "trade_normalized"}
	if err := validate.Validate(spec); err != nil {
		t.Fatalf("valid schema id: %v", err)
	}
	spec.Queues[0].Schema.SchemaId = ""
	expectInvalid(t, spec, "queues.schema.schema_id", `queue "q1": schema id is required`)
	spec.Queues[0].Schema.SchemaId = "../x"
	expectInvalid(t, spec, "queues.schema.schema_id", "must consist of")
}

func TestValidateEnv(t *testing.T) {
	spec := pipeline()
	spec.Env = map[string]string{"MY_VAR": "1", "my.env-name": "2", "_x": "3", ".hidden": "4"}
	if err := validate.Validate(spec); err != nil {
		t.Fatalf("valid env: %v", err)
	}
	for _, bad := range []string{"", "1ABC", "A=B", "A B", ".", "..", "..x", "é"} {
		spec.Env = map[string]string{bad: "v"}
		expectInvalid(t, spec, "env", "invalid environment variable name")
	}
}

func TestValidateKubernetesFields(t *testing.T) {
	job := flowpipev1.ExecutionMode_EXECUTION_MODE_JOB
	streaming := flowpipev1.ExecutionMode_EXECUTION_MODE_STREAMING

	// Restart policy.
	spec := pipeline()
	spec.Execution = &flowpipev1.Execution{Mode: streaming}
	spec.Kubernetes = &flowpipev1.KubernetesSettings{RestartPolicy: flowpipev1.RestartPolicy_RESTART_POLICY_ALWAYS}
	if err := validate.Validate(spec); err != nil {
		t.Fatalf("Always for streaming: %v", err)
	}
	spec.Execution.Mode = job
	expectInvalid(t, spec, "kubernetes.restart_policy", "not allowed for job execution")
	spec.Kubernetes.RestartPolicy = flowpipev1.RestartPolicy_RESTART_POLICY_ON_FAILURE
	if err := validate.Validate(spec); err != nil {
		t.Fatalf("OnFailure for job: %v", err)
	}

	// Replicas.
	spec = pipeline()
	spec.Kubernetes = &flowpipev1.KubernetesSettings{Replicas: u32(1)}
	if err := validate.Validate(spec); err != nil {
		t.Fatalf("replicas 1: %v", err)
	}
	spec.Kubernetes.Replicas = u32(validate.MaxReplicas)
	if err := validate.Validate(spec); err != nil {
		t.Fatalf("replicas max: %v", err)
	}
	for _, r := range []uint32{0, validate.MaxReplicas + 1} {
		spec.Kubernetes.Replicas = u32(r)
		expectInvalid(t, spec, "kubernetes.replicas", "between 1 and 1000")
	}

	// Pod labels.
	spec = pipeline()
	spec.KubernetesOptions = &flowpipev1.KubernetesOptions{PodLabels: map[string]string{
		"app": "x", "example.com/team": "data_eng", "a.b-c_d": "", "k": strings.Repeat("v", 63),
	}}
	if err := validate.Validate(spec); err != nil {
		t.Fatalf("valid labels: %v", err)
	}
	badKeys := []string{"", "-a", "a/b/c", "/a", "Example.com/a", "example.com/", strings.Repeat("k", 64), strings.Repeat("a", 254) + "/k", "a b"}
	for _, k := range badKeys {
		spec.KubernetesOptions.PodLabels = map[string]string{k: "v"}
		expectInvalid(t, spec, "kubernetes_options.pod_labels", "invalid label key")
	}
	for _, v := range []string{"-v", "v-", "a b", strings.Repeat("v", 64)} {
		spec.KubernetesOptions.PodLabels = map[string]string{"k": v}
		expectInvalid(t, spec, "kubernetes_options.pod_labels", "invalid value for label")
	}

	// Pod annotations: keys are qualified names (case-insensitive), values free.
	spec.KubernetesOptions = &flowpipev1.KubernetesOptions{PodAnnotations: map[string]string{
		"Prometheus.IO/Scrape": "true", "note": "any value / at all",
	}}
	if err := validate.Validate(spec); err != nil {
		t.Fatalf("valid annotations: %v", err)
	}
	spec.KubernetesOptions.PodAnnotations = map[string]string{"bad key": "v"}
	expectInvalid(t, spec, "kubernetes_options.pod_annotations", "invalid annotation key")
	spec.KubernetesOptions.PodAnnotations = map[string]string{"big": strings.Repeat("x", 256*1024)}
	expectInvalid(t, spec, "kubernetes_options.pod_annotations", "more than the limit")

	// Cron schedule and time zone.
	spec = pipeline()
	spec.Execution = &flowpipev1.Execution{Mode: job}
	tz := "America/New_York"
	spec.KubernetesOptions = &flowpipev1.KubernetesOptions{Cron: &flowpipev1.KubernetesCronOptions{Schedule: "*/5 * * * *", TimeZone: &tz}}
	if err := validate.Validate(spec); err != nil {
		t.Fatalf("valid cron: %v", err)
	}
	spec.KubernetesOptions.Cron.Schedule = "61 * * * *"
	expectInvalid(t, spec, "kubernetes_options.cron.schedule", "out of range")
	spec.KubernetesOptions.Cron.Schedule = "0 0 * * *"
	for _, bad := range []string{"Mars/Olympus", "", "Local", "../etc/passwd"} {
		spec.KubernetesOptions.Cron.TimeZone = &bad
		expectInvalid(t, spec, "kubernetes_options.cron.time_zone", "time zone")
	}
	// An empty schedule (plain Job) is not checked.
	spec.KubernetesOptions.Cron = &flowpipev1.KubernetesCronOptions{}
	if err := validate.Validate(spec); err != nil {
		t.Fatalf("empty schedule: %v", err)
	}
}

func TestCronSchedule(t *testing.T) {
	valid := []string{
		"* * * * *", "0 0 * * *", "*/15 * * * *", "0 9-17 * * MON-FRI", "0 0 1,15 * *",
		"5 4 * * sun", "0 0 1 jan *", "0 0 ? * *", "30 2/3 * * *", "0-59/10 * * * *",
		"0 0 31 12 6", "@hourly", "@daily", "@Midnight", "@weekly", "@monthly", "@yearly",
		"@annually", "@every 1h30m", "  0 0 * * *  ",
	}
	for _, s := range valid {
		if err := validate.CronSchedule(s); err != nil {
			t.Errorf("CronSchedule(%q): %v", s, err)
		}
	}
	invalid := []string{
		"", "   ", "* * * *", "* * * * * *", "60 * * * *", "* 24 * * *", "* * 0 * *",
		"* * 32 * *", "* * * 13 *", "* * * * 7", "5-1 * * * *", "*/0 * * * *",
		"*/x * * * *", "1/2/3 * * * *", "1-2-3 * * * *", "*-5 * * * *", "a * * * *",
		"-1 * * * *", "1,,2 * * * *", "@reboot", "@every", "@every -1s", "@every nope",
		"TZ=UTC 0 0 * * *", "CRON_TZ=UTC 0 0 * * *", "* * * FOO *",
	}
	for _, s := range invalid {
		if err := validate.CronSchedule(s); err == nil {
			t.Errorf("CronSchedule(%q): expected an error", s)
		}
	}
}
