package controller

import (
	"context"
	"log/slog"
	"sync"

	appsv1 "k8s.io/api/apps/v1"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	apiequality "k8s.io/apimachinery/pkg/api/equality"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/informers"
	batchlisters "k8s.io/client-go/listers/batch/v1"
	corelisters "k8s.io/client-go/listers/core/v1"
	"k8s.io/client-go/tools/cache"
)

// runtimeCache holds the listers of the runtime informers once they have
// synced; reconcile reads pods and Jobs from it instead of the API.
type runtimeCache struct {
	pods corelisters.PodLister
	jobs batchlisters.JobLister
}

// startRuntimeInformers watches the flow-labelled Deployments, DaemonSets,
// Jobs, CronJobs and Pods in the runtime namespace and enqueues the owning
// flow whenever one changes in a way that can change the flow's status, so
// status follows the cluster instead of only the store.
//
// The informers stop when ctx is done; the returned function waits for
// them (call it after ctx is done). Needs list and watch on these
// resources in the runtime namespace.
func (c *Controller) startRuntimeInformers(ctx context.Context, queue WorkQueue) (wait func()) {
	if c.kube == nil {
		return func() {}
	}

	factory := informers.NewSharedInformerFactoryWithOptions(
		c.kube,
		0, // no periodic resync: the controller has its own
		informers.WithNamespace(c.runtimeNamespace),
		informers.WithTweakListOptions(func(o *metav1.ListOptions) {
			// Only objects the controller labels (any flow).
			o.LabelSelector = flowLabelKey
		}),
	)

	handler := c.runtimeEventHandler(ctx, queue)

	podInformer := factory.Core().V1().Pods()
	jobInformer := factory.Batch().V1().Jobs()
	for _, inf := range []cache.SharedIndexInformer{
		factory.Apps().V1().Deployments().Informer(),
		factory.Apps().V1().DaemonSets().Informer(),
		jobInformer.Informer(),
		factory.Batch().V1().CronJobs().Informer(),
		podInformer.Informer(),
	} {
		if _, err := inf.AddEventHandler(handler); err != nil {
			c.logger.Error(ctx, "registering runtime informer handler failed", slog.Any("error", err))
		}
	}

	factory.Start(ctx.Done())

	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		// Until the caches are synced (e.g. missing RBAC keeps them
		// syncing forever) reconcile reads from the API instead.
		synced := factory.WaitForCacheSync(ctx.Done())
		for typ, ok := range synced {
			if !ok {
				if ctx.Err() == nil {
					c.logger.Warn(ctx, "runtime informer did not sync", slog.String("type", typ.String()))
				}
				return
			}
		}
		c.runtimeCache.Store(&runtimeCache{pods: podInformer.Lister(), jobs: jobInformer.Lister()})
		c.logger.Info(ctx, "runtime informers synced")
	}()

	return func() {
		wg.Wait()
		c.runtimeCache.Store(nil)
		factory.Shutdown()
	}
}

// runtimeEventHandler enqueues the flow owning a runtime object on add,
// status-relevant update and delete (including tombstones of deletes the
// informer missed).
func (c *Controller) runtimeEventHandler(ctx context.Context, queue WorkQueue) cache.ResourceEventHandlerFuncs {
	return cache.ResourceEventHandlerFuncs{
		AddFunc: func(obj any) { c.enqueueOwner(ctx, queue, obj) },
		UpdateFunc: func(oldObj, newObj any) {
			if statusRelevantChange(oldObj, newObj) {
				c.enqueueOwner(ctx, queue, newObj)
			}
		},
		DeleteFunc: func(obj any) {
			if tombstone, ok := obj.(cache.DeletedFinalStateUnknown); ok {
				obj = tombstone.Obj
			}
			c.enqueueOwner(ctx, queue, obj)
		},
	}
}

// enqueueOwner enqueues the flow named by obj's flow label.
func (c *Controller) enqueueOwner(ctx context.Context, queue WorkQueue, obj any) {
	meta, ok := obj.(metav1.Object)
	if !ok {
		return
	}
	if name := meta.GetLabels()[flowLabelKey]; name != "" {
		c.logger.Debug(ctx, "runtime object changed", slog.String("flow", name), slog.String("object", meta.GetName()))
		queue.Add(name)
	}
}

// statusRelevantChange reports whether an update can change a flow's
// status: a spec change (generation), a status change, labels, or the start
// of deletion. Pure metadata updates (e.g. resourceVersion or managedFields
// after a no-op update by the controller itself) are ignored, so reconciles
// can never feed themselves.
func statusRelevantChange(oldObj, newObj any) bool {
	oldMeta, ok1 := oldObj.(metav1.Object)
	newMeta, ok2 := newObj.(metav1.Object)
	if !ok1 || !ok2 {
		return true
	}
	if rv := newMeta.GetResourceVersion(); rv != "" && rv == oldMeta.GetResourceVersion() {
		return false // informer resync
	}
	if oldMeta.GetGeneration() != newMeta.GetGeneration() ||
		(oldMeta.GetDeletionTimestamp() == nil) != (newMeta.GetDeletionTimestamp() == nil) ||
		!apiequality.Semantic.DeepEqual(oldMeta.GetLabels(), newMeta.GetLabels()) {
		return true
	}
	switch o := oldObj.(type) {
	case *appsv1.Deployment:
		n, ok := newObj.(*appsv1.Deployment)
		return !ok || !apiequality.Semantic.DeepEqual(o.Status, n.Status)
	case *appsv1.DaemonSet:
		n, ok := newObj.(*appsv1.DaemonSet)
		return !ok || !apiequality.Semantic.DeepEqual(o.Status, n.Status)
	case *batchv1.Job:
		n, ok := newObj.(*batchv1.Job)
		return !ok || !apiequality.Semantic.DeepEqual(o.Status, n.Status)
	case *batchv1.CronJob:
		n, ok := newObj.(*batchv1.CronJob)
		return !ok || !apiequality.Semantic.DeepEqual(o.Status, n.Status)
	case *corev1.Pod:
		n, ok := newObj.(*corev1.Pod)
		return !ok || !apiequality.Semantic.DeepEqual(o.Status, n.Status)
	default:
		return true
	}
}
