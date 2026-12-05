package controller

import (
	"context"
	"errors"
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
			if err := c.reconcileWithTimeout(itemCtx, name); err != nil {
				c.logger.Error(itemCtx, "reconcile failed", slog.String("flow", name), slog.Any("error", err))
				c.reconcileFailure.Add(itemCtx, 1, metric.WithAttributes(attribute.String("flow.name", name)))
				queue.Retry(name)
			} else {
				c.reconcileSuccess.Add(itemCtx, 1, metric.WithAttributes(attribute.String("flow.name", name)))
				queue.Forget(name)
			}
			span.End()
		}
	}
}

// reconcileWithTimeout bounds one reconcile so a hung API call cannot stall
// a worker forever; a timed-out reconcile is retried like any failure.
func (c *Controller) reconcileWithTimeout(ctx context.Context, name string) error {
	if c.reconcileTimeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, c.reconcileTimeout)
		defer cancel()
	}
	return c.reconcile(ctx, name)
}

func (c *Controller) reconcile(ctx context.Context, name string) error {
	ctx, span := c.tracer.Start(ctx,
		"controller.reconcile",
		trace.WithAttributes(attribute.String("flow.name", name)),
	)
	defer span.End()

	spec, version, err := c.store.GetActiveFlow(ctx, name)
	if err != nil {
		span.RecordError(err)
		span.SetStatus(codes.Error, err.Error())
		return err
	}

	if spec == nil {
		// Flow deleted or not yet fully written
		c.logger.Info(ctx, "deleting flow", slog.String("flow", name))
		if err := deleteRuntimeResources(ctx, c.kube, c.runtimeNamespace, name); err != nil {
			span.RecordError(err)
			span.SetStatus(codes.Error, err.Error())
			return err
		}
		span.SetAttributes(attribute.String("result", "missing"))
		return nil
	}

	for _, warning := range c.policy.warnings(spec) {
		c.logger.Warn(ctx, "flow spec option ignored by runtime policy", slog.String("flow", name), slog.String("reason", warning))
	}

	workload, err := ensureRuntime(
		ctx,
		c.kube,
		c.runtimeNamespace,
		spec,
		pullPolicyFromSpec(spec),
		c.observabilityEnabled,
		c.otelEndpoint,
		c.policy,
	)
	var policyErr *PolicyError
	if errors.As(err, &policyErr) {
		// Retrying cannot help: report the rejection in the flow status.
		c.logger.Warn(ctx, "flow rejected by runtime policy", slog.String("flow", name), slog.String("reason", policyErr.Reason))
		span.SetAttributes(attribute.String("result", "rejected"))
		return c.writeStatus(ctx, span, name, &flowpipev1.FlowStatus{
			State:         flowpipev1.FlowState_FLOW_STATE_FAILED,
			Message:       policyErr.Error(),
			ActiveVersion: version,
			LastUpdated:   timestamppb.New(time.Now()),
		})
	}
	if err != nil {
		span.RecordError(err)
		span.SetStatus(codes.Error, err.Error())
		return err
	}

	// Minimal, correct status update
	status := &flowpipev1.FlowStatus{
		State:         flowpipev1.FlowState_FLOW_STATE_DEPLOYING,
		Message:       "flow runtime created",
		ActiveVersion: version,
		Workload:      workload,
		LastUpdated:   timestamppb.New(time.Now()),
	}

	if err := c.writeStatus(ctx, span, name, status); err != nil {
		return err
	}

	span.SetAttributes(
		attribute.Int64("flow.version", int64(version)),
		attribute.String("status.state", status.State.String()),
	)
	span.SetStatus(codes.Ok, "status updated")
	c.logger.Info(ctx, "flow status updated", slog.String("flow", name), slog.Int64("version", int64(version)))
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
