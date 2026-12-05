package validate

import (
	"fmt"
	"sort"

	flowpipev1 "github.com/hurdad/flow-pipe/gen/go/flowpipe/v1"
)

// Resource limits, matching the runtime's defaults (runtime/src/runtime.cc:
// kDefaultMaxStageThreads, kDefaultMaxQueueCapacity). The runtime would
// reject a flow above them at start-up; checking here turns a crash-looping
// pod into an error at submit time. MaxTotalThreads has no runtime
// counterpart: every stage thread is an OS thread in one pod, and thousands
// of them are almost certainly a typo.
const (
	MaxStageThreads  = 1024
	MaxTotalThreads  = 4096
	MaxQueueCapacity = 1 << 24 // 16777216 payloads
)

// Validate performs semantic validation of a FlowSpec.
// The spec is expected to be normalized before validation.
//
// Besides structural checks it mirrors the runtime's wiring validation
// (ValidateStageWiring in runtime/src/runtime.cc) and the Kubernetes API's
// rules for the fields the controller copies into pod specs, so a flow that
// would never start is rejected when it is submitted rather than when the
// controller or runtime first sees it.
func Validate(spec *flowpipev1.FlowSpec) error {
	if spec == nil {
		return &Error{"spec", "flow spec is nil"}
	}

	// --------------------------------------------------
	// Flow-level validation
	// --------------------------------------------------

	if err := FlowName(spec.Name); err != nil {
		return err
	}

	if len(spec.Stages) == 0 {
		return &Error{
			Field:   "stages",
			Message: "flow must contain at least one stage",
		}
	}

	if err := validateQueues(spec.Queues); err != nil {
		return err
	}
	if err := validateStages(spec); err != nil {
		return err
	}
	if err := validateEnv(spec.Env); err != nil {
		return err
	}
	return validateKubernetes(spec)
}

// validateQueues checks queue names, capacities and schema references.
func validateQueues(queues []*flowpipev1.QueueSpec) error {
	names := map[string]struct{}{}

	for _, q := range queues {
		if q.Name == "" {
			return &Error{"queues.name", "queue name is required"}
		}

		if _, exists := names[q.Name]; exists {
			return &Error{
				Field:   "queues.name",
				Message: fmt.Sprintf("duplicate queue name %q", q.Name),
			}
		}
		names[q.Name] = struct{}{}

		// Capacity 0 is defaulted by normalization; only the upper bound is
		// checked here.
		if q.Capacity > MaxQueueCapacity {
			return &Error{
				Field:   "queues.capacity",
				Message: fmt.Sprintf("queue %q capacity %d exceeds the maximum of %d", q.Name, q.Capacity, MaxQueueCapacity),
			}
		}

		// The runtime rejects a schema without an id; the id is also an etcd
		// key segment in the schema registry.
		if q.Schema != nil {
			if err := SchemaID(q.Schema.GetSchemaId()); err != nil {
				return &Error{
					Field:   "queues.schema.schema_id",
					Message: fmt.Sprintf("queue %q: %s", q.Name, err.(*Error).Message),
				}
			}
		}
	}
	return nil
}

// validateStages checks each stage and the queue wiring between them.
func validateStages(spec *flowpipev1.FlowSpec) error {
	queueNames := map[string]struct{}{}
	for _, q := range spec.Queues {
		queueNames[q.Name] = struct{}{}
	}

	stageNames := map[string]struct{}{}
	producers := map[string]struct{}{}
	consumers := map[string]struct{}{}
	// edges[q] lists the queues written by stages that read q.
	edges := map[string][]string{}
	var totalThreads uint64

	for _, s := range spec.Stages {
		if s.Name == "" {
			return &Error{"stages.name", "stage name is required"}
		}

		if _, exists := stageNames[s.Name]; exists {
			return &Error{
				Field:   "stages.name",
				Message: fmt.Sprintf("duplicate stage %q", s.Name),
			}
		}

		stageNames[s.Name] = struct{}{}

		if s.Type == "" {
			return &Error{
				Field:   "stages.type",
				Message: fmt.Sprintf("stage %q missing type", s.Name),
			}
		}

		if s.Threads < 1 {
			return &Error{
				Field:   "stages.threads",
				Message: fmt.Sprintf("stage %q must declare at least one thread", s.Name),
			}
		}
		if s.Threads > MaxStageThreads {
			return &Error{
				Field:   "stages.threads",
				Message: fmt.Sprintf("stage %q threads %d exceeds the maximum of %d", s.Name, s.Threads, MaxStageThreads),
			}
		}
		totalThreads += uint64(s.Threads)

		// input_queue (optional string -> *string)
		if s.InputQueue != nil {
			q := *s.InputQueue
			if _, ok := queueNames[q]; !ok {
				return &Error{
					Field: "stages.input_queue",
					Message: fmt.Sprintf(
						"stage %q references unknown input queue %q",
						s.Name,
						q,
					),
				}
			}
			consumers[q] = struct{}{}
		}

		// output_queue (optional string -> *string)
		if s.OutputQueue != nil {
			q := *s.OutputQueue
			if _, ok := queueNames[q]; !ok {
				return &Error{
					Field: "stages.output_queue",
					Message: fmt.Sprintf(
						"stage %q references unknown output queue %q",
						s.Name,
						q,
					),
				}
			}
			producers[q] = struct{}{}
		}

		if s.InputQueue != nil && s.OutputQueue != nil {
			if *s.InputQueue == *s.OutputQueue {
				return &Error{
					Field:   "stages.output_queue",
					Message: fmt.Sprintf("stage %q uses queue %q as both input and output", s.Name, *s.InputQueue),
				}
			}
			edges[*s.InputQueue] = append(edges[*s.InputQueue], *s.OutputQueue)
		}
	}

	if totalThreads > MaxTotalThreads {
		return &Error{
			Field:   "stages.threads",
			Message: fmt.Sprintf("flow declares %d threads in total, more than the maximum of %d", totalThreads, MaxTotalThreads),
		}
	}

	// Every queue a stage touches needs both ends: a queue nobody reads fills
	// up and blocks its producers forever, and a queue nobody writes is never
	// closed, so its consumers never see end-of-stream. Queues no stage
	// references are harmless and allowed. Iterate in spec order so the
	// reported queue is deterministic.
	for _, q := range spec.Queues {
		_, produced := producers[q.Name]
		_, consumed := consumers[q.Name]
		switch {
		case produced && !consumed:
			return &Error{"queues", fmt.Sprintf("queue %q has producers but no consuming stage", q.Name)}
		case consumed && !produced:
			return &Error{"queues", fmt.Sprintf("queue %q has consumers but no producing stage", q.Name)}
		}
	}

	if q := findCycle(edges); q != "" {
		return &Error{"stages", fmt.Sprintf("flow contains a cycle through queue %q", q)}
	}
	return nil
}

// findCycle returns a queue on a cycle of the queue graph, or "" if it is
// acyclic. A cyclic flow can never complete: each queue on the cycle closes
// only when its producers exit, and they wait for it. Three-colour DFS.
func findCycle(edges map[string][]string) string {
	const (
		unvisited = iota
		inProgress
		done
	)
	marks := map[string]int{}

	// Sorted start points keep the reported queue deterministic.
	starts := make([]string, 0, len(edges))
	for q := range edges {
		starts = append(starts, q)
	}
	sort.Strings(starts)

	var visit func(q string) string
	visit = func(q string) string {
		marks[q] = inProgress
		for _, next := range edges[q] {
			switch marks[next] {
			case inProgress:
				return next
			case unvisited:
				if c := visit(next); c != "" {
					return c
				}
			}
		}
		marks[q] = done
		return ""
	}
	for _, q := range starts {
		if marks[q] == unvisited {
			if c := visit(q); c != "" {
				return c
			}
		}
	}
	return ""
}
