package controller

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/metric"
	"go.opentelemetry.io/otel/trace"

	flowpipev1 "github.com/hurdad/flow-pipe/gen/go/flowpipe/v1"
	"google.golang.org/protobuf/types/known/timestamppb"
)

func (c *Controller) worker(ctx context.Context, queue WorkQueue) {
	for {
		select {
		case <-ctx.Done():
			return
		default:
			name, lag, ok := queue.Get()
			if !ok {
				// queue shut down → idle until ctx is done
				time.Sleep(50 * time.Millisecond)
				continue
			}

			queueDepth := queue.Len()
			// Per-item span context: never carry it into the next item.
			itemCtx, span := c.tracer.Start(ctx,
				"controller.dequeue",
				trace.WithAttributes(
					attribute.String("flow.name", name),
					attribute.Float64("queue.lag_ms", float64(lag.Milliseconds())),
					attribute.Int("queue.depth", queueDepth),
				),
			)

			if lag > 0 {
				c.queueLagSeconds.Record(itemCtx, lag.Seconds(), metric.WithAttributes(attribute.String("flow.name", name)))
			}

			c.logger.Info(itemCtx, "reconcile requested", slog.String("flow", name), slog.Duration("queue_lag", lag), slog.Int("queue_depth", queueDepth))
			requeue, err := c.reconcileWithTimeout(itemCtx, name)
			if err != nil {
				c.logger.Error(itemCtx, "reconcile failed", slog.String("flow", name), slog.Any("error", err))
				c.reconcileFailure.Add(itemCtx, 1, metric.WithAttributes(attribute.String("flow.name", name)))
				queue.Retry(name)
			} else {
				c.reconcileSuccess.Add(itemCtx, 1, metric.WithAttributes(attribute.String("flow.name", name)))
				queue.Forget(name)
				if requeue > 0 {
					queue.AddAfter(name, requeue)
				}
			}
			span.End()
		}
	}
}

// reconcileWithTimeout bounds one reconcile so a hung API call cannot stall
// a worker forever; a timed-out reconcile is retried like any failure. It
// returns when to look at the flow again (0: only on the next event).
func (c *Controller) reconcileWithTimeout(ctx context.Context, name string) (time.Duration, error) {
	if c.reconcileTimeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, c.reconcileTimeout)
		defer cancel()
	}
	return c.reconcileFlow(ctx, name)
}

// reconcile is reconcileFlow without the requeue delay.
func (c *Controller) reconcile(ctx context.Context, name string) error {
	_, err := c.reconcileFlow(ctx, name)
	return err
}

// reconcileFlow makes the cluster run the flow's active version and stores
// the flow's derived status (see status.go). Errors are retried with
// backoff, except terminal ones (policy/validation rejections), which set
// FAILED instead. The returned delay asks for another look without counting
// as a failure.
func (c *Controller) reconcileFlow(ctx context.Context, name string) (time.Duration, error) {
	ctx, span := c.tracer.Start(ctx,
		"controller.reconcile",
		trace.WithAttributes(attribute.String("flow.name", name)),
	)
	defer span.End()

	fail := func(err error) (time.Duration, error) {
		span.RecordError(err)
		span.SetStatus(codes.Error, err.Error())
		return 0, err
	}

	spec, version, err := c.store.GetActiveFlow(ctx, name)
	if err != nil {
		return fail(err)
	}

	if spec == nil {
		// Flow deleted or not yet fully written
		c.logger.Info(ctx, "deleting flow", slog.String("flow", name))
		if err := deleteRuntimeResources(ctx, c.kube, c.runtimeNamespace, name); err != nil {
			return fail(err)
		}
		c.forgetFlowState(name)
		span.SetAttributes(attribute.String("result", "missing"))
		return 0, nil
	}

	for _, warning := range append(c.policy.warnings(spec), specWarnings(spec)...) {
		c.logger.Warn(ctx, "flow spec option ignored by runtime policy", slog.String("flow", name), slog.String("reason", warning))
	}

	res, err := applyRuntime(
		ctx,
		c.kube,
		c.runtimeNamespace,
		spec,
		version,
		pullPolicyFromSpec(spec),
		c.observabilityEnabled,
		c.otelEndpoint,
		c.policy,
	)
	var waiting *requeueError
	switch {
	case err != nil && isTerminal(err):
		// Retrying cannot help: report the rejection in the flow status.
		// The previously deployed workload (if any) keeps running.
		c.logger.Warn(ctx, "flow version rejected", slog.String("flow", name), slog.Uint64("version", version), slog.Any("error", err))
		span.SetAttributes(attribute.String("result", "rejected"))
		return 0, c.setStatus(ctx, span, name, c.rejectionStatus(ctx, name, version, err))
	case errors.As(err, &waiting):
		span.SetAttributes(attribute.String("result", "waiting"))
		return waiting.after, c.setStatus(ctx, span, name, &flowpipev1.FlowStatus{
			State:         flowpipev1.FlowState_FLOW_STATE_DEPLOYING,
			Message:       waiting.reason,
			ActiveVersion: version,
			Workload:      res.name,
		})
	case err != nil:
		return fail(err)
	}

	obs, err := c.observe(ctx, name, res)
	if err != nil {
		return fail(err)
	}
	status := &flowpipev1.FlowStatus{
		State:         obs.state,
		Message:       obs.message,
		ActiveVersion: version,
		Workload:      res.name,
	}
	if err := c.setStatus(ctx, span, name, status); err != nil {
		return 0, err
	}

	span.SetAttributes(
		attribute.Int64("flow.version", int64(version)),
		attribute.String("status.state", status.State.String()),
	)
	span.SetStatus(codes.Ok, "status updated")
	return obs.recheck, nil
}

// rejectionStatus is the FAILED status of a version rejected by the runtime
// policy or the Kubernetes API. The message names the rejected version and
// what still runs: the previous workload is left in place.
func (c *Controller) rejectionStatus(ctx context.Context, name string, version uint64, err error) *flowpipev1.FlowStatus {
	reason := "the Kubernetes API: " + truncate(err.Error())
	var policyErr *PolicyError
	if errors.As(err, &policyErr) {
		reason = "runtime policy: " + policyErr.Reason
	}

	running := "no previous version is running"
	kind, workload, runningVersion, found := runningWorkload(ctx, c.kube, c.runtimeNamespace, name)
	switch {
	case found && runningVersion != "":
		running = fmt.Sprintf("version %s is still running (%s %s)", runningVersion, kind, workload)
	case found:
		running = fmt.Sprintf("the previously deployed %s %s is still running (version unknown)", kind, workload)
	}

	return &flowpipev1.FlowStatus{
		State:         flowpipev1.FlowState_FLOW_STATE_FAILED,
		Message:       fmt.Sprintf("version %d rejected by %s; %s", version, reason, running),
		ActiveVersion: version,
		Workload:      workload,
	}
}

// setStatus records status for the flows gauge and stores it unless the
// stored status already says the same (state, message, version, workload),
// so reconciles triggered by unrelated pod or workload events do not write
// to the store.
func (c *Controller) setStatus(ctx context.Context, span trace.Span, name string, status *flowpipev1.FlowStatus) error {
	c.setFlowState(name, status.State)

	current, err := c.store.GetStatus(ctx, name)
	if err != nil {
		c.logger.Warn(ctx, "reading flow status failed; writing it", slog.String("flow", name), slog.Any("error", err))
	} else if current != nil &&
		current.GetState() == status.GetState() &&
		current.GetMessage() == status.GetMessage() &&
		current.GetActiveVersion() == status.GetActiveVersion() &&
		current.GetWorkload() == status.GetWorkload() {
		return nil
	}

	status.LastUpdated = timestamppb.New(time.Now())
	if err := c.writeStatus(ctx, span, name, status); err != nil {
		return err
	}
	c.logger.Info(ctx, "flow status updated", slog.String("flow", name),
		slog.Uint64("version", status.GetActiveVersion()),
		slog.String("state", status.GetState().String()),
		slog.String("message", status.GetMessage()))
	return nil
}

// writeStatus stores status. If the flow was deleted meanwhile the store
// refuses the write (store.ErrFlowNotFound); the error makes the worker
// retry, and the retry sees the missing flow and deletes what this
// reconcile may just have created.
func (c *Controller) writeStatus(ctx context.Context, span trace.Span, name string, status *flowpipev1.FlowStatus) error {
	if err := c.store.UpdateStatus(ctx, name, status); err != nil {
		span.RecordError(err)
		span.SetStatus(codes.Error, err.Error())
		return err
	}
	return nil
}
