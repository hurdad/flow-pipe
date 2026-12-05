package controller

import (
	"context"
	"log/slog"
	"time"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"

	"github.com/hurdad/flow-pipe/controller/internal/store"
)

// enqueueExisting enqueues every flow in the store. It returns the store
// revision of the listing and the set of flow names found.
func (c *Controller) enqueueExisting(ctx context.Context, queue WorkQueue) (int64, map[string]struct{}, error) {
	flows, rev, err := c.store.ListFlows(ctx)
	if err != nil {
		return 0, nil, err
	}

	known := make(map[string]struct{}, len(flows))
	for _, f := range flows {
		known[f.Name] = struct{}{}
		queue.Add(f.Name)
		c.logger.Debug(ctx, "queued existing flow", slog.String("flow", f.Name))
	}

	c.logger.Info(ctx, "seeded existing flows", slog.Int("count", len(flows)), slog.Int64("revision", rev))
	return rev, known, nil
}

// enqueueOrphans enqueues flows that still own objects in the runtime
// namespace but are absent from known (the store listing). Reconciling a
// flow without an active spec deletes its runtime resources, and because
// reconcile re-reads the store a flow created after the listing is not
// harmed. Failures are logged: garbage collection is best effort and is
// retried at the next resync.
func (c *Controller) enqueueOrphans(ctx context.Context, queue WorkQueue, known map[string]struct{}) {
	if c.kube == nil {
		return
	}
	names, err := listFlowNamesInCluster(ctx, c.kube, c.runtimeNamespace)
	if err != nil {
		c.logger.Warn(ctx, "listing runtime objects for garbage collection failed", slog.Any("error", err))
	}
	for name := range names {
		if _, ok := known[name]; ok {
			continue
		}
		c.logger.Info(ctx, "queued orphaned runtime objects for deletion", slog.String("flow", name))
		queue.Add(name)
	}
}

// resync enqueues every flow and every orphan and returns the listing
// revision.
func (c *Controller) resync(ctx context.Context, queue WorkQueue) (int64, error) {
	rev, known, err := c.enqueueExisting(ctx, queue)
	if err != nil {
		return 0, err
	}
	c.enqueueOrphans(ctx, queue, known)
	return rev, nil
}

// nextRevision is the revision to watch from after a listing at rev.
func nextRevision(rev int64) int64 {
	if rev <= 0 {
		return 0 // unknown: watch from "now"
	}
	return rev + 1
}

// sleepCtx waits for d or until ctx is done; it reports whether d elapsed.
func sleepCtx(ctx context.Context, d time.Duration) bool {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-t.C:
		return true
	}
}

// runWatch keeps a watch open from the revision after rev until ctx is done.
// Whenever the watch ends (compaction, error, closed channel) it backs off,
// re-lists (enqueueing everything, since events may have been missed) and
// watches again from the new listing revision. It also resyncs every
// resyncInterval.
func (c *Controller) runWatch(ctx context.Context, queue WorkQueue, rev int64) {
	var resync <-chan time.Time
	if c.resyncInterval > 0 {
		ticker := time.NewTicker(c.resyncInterval)
		defer ticker.Stop()
		resync = ticker.C
	}

	backoff := c.watchBackoffMin
	for {
		err := c.consumeWatch(ctx, queue, nextRevision(rev), resync, func() { backoff = c.watchBackoffMin })
		if ctx.Err() != nil {
			return
		}
		c.logger.Warn(ctx, "watch ended; re-listing flows", slog.Any("error", err))

		for {
			if !sleepCtx(ctx, backoff) {
				return
			}
			backoff = min(backoff*2, c.watchBackoffMax)

			newRev, err := c.resync(ctx, queue)
			if err == nil {
				rev = newRev
				break
			}
			c.logger.Error(ctx, "re-listing flows failed", slog.Any("error", err))
		}
	}
}

// consumeWatch enqueues events from one watch stream until it ends or ctx is
// done, returning the stream's error. onEvent is called for every event
// received (used to reset the restart backoff).
func (c *Controller) consumeWatch(
	ctx context.Context,
	queue WorkQueue,
	fromRevision int64,
	resync <-chan time.Time,
	onEvent func(),
) error {
	watch := c.store.WatchFlows(ctx, fromRevision)
	defer watch.Stop()

	for {
		select {
		case <-ctx.Done():
			return nil

		case <-resync:
			c.logger.Info(ctx, "periodic resync")
			if _, err := c.resync(ctx, queue); err != nil {
				c.logger.Error(ctx, "periodic resync failed", slog.Any("error", err))
			}

		case ev, ok := <-watch.Events():
			if !ok {
				c.logger.Info(ctx, "watch stream closed")
				return watch.Err()
			}
			onEvent()

			if ev.Flow == nil {
				continue
			}

			c.watchEvents.Add(ctx, 1, metric.WithAttributes(
				attribute.String("flow.name", ev.Flow.Name),
				attribute.String("event.type", string(ev.Type)),
			))
			c.logger.Debug(
				ctx,
				"watch event received",
				slog.String("event", string(ev.Type)),
				slog.String("flow", ev.Flow.Name),
			)

			switch ev.Type {
			case store.WatchAdded:
				c.logger.Info(ctx, "new flow submitted", slog.String("flow", ev.Flow.Name))
			case store.WatchUpdated:
				c.logger.Info(ctx, "flow updated", slog.String("flow", ev.Flow.Name))
			case store.WatchDeleted:
				c.logger.Info(ctx, "flow deleted", slog.String("flow", ev.Flow.Name))
			default:
				continue
			}
			queue.Add(ev.Flow.Name)
			c.logger.Debug(ctx, "queued flow for reconcile", slog.String("flow", ev.Flow.Name))
		}
	}
}
