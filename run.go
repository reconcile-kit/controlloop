package controlloop

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"time"

	"github.com/reconcile-kit/api/resource"
	"github.com/reconcile-kit/controlloop/assertions"
	"k8s.io/utils/clock"
)

const defaultReconcileTime = time.Second * 30
const errorReconcileTime = time.Second * 5

// Run owns the retry for this queue and key. The context value is the
// object_id the worker received, so a replacement can get its own pass.
type reconcileRetryKey[T resource.Object[T]] struct {
	queue *Queue[T]
	key   resource.ObjectKey
}

type ControlLoop[T resource.Object[T]] struct {
	r                Reconcile[T]
	name             string
	stopChannel      chan struct{}
	exitChannel      chan struct{}
	l                Logger
	concurrency      int
	Storage          *MemoryStorage[T]
	Queue            *Queue[T]
	metrics          *defaultControllerMetrics
	reconcileStorage ReconcileStorage[T]
}

func New[T resource.Object[T]](r Reconcile[T], storage ReconcileStorage[T], options ...ClOption) *ControlLoop[T] {
	currentOptions := &opts{}
	for _, o := range options {
		o(currentOptions)
	}
	t := assertions.TypeOf[T]()
	memoryStorage := storage.GetMemoryStorage()
	controlLoop := &ControlLoop[T]{
		r:                r,
		name:             t.Name(),
		stopChannel:      make(chan struct{}),
		exitChannel:      make(chan struct{}),
		Storage:          memoryStorage,
		Queue:            memoryStorage.Queue,
		reconcileStorage: storage,
	}

	if currentOptions.logger != nil {
		controlLoop.l = currentOptions.logger
	} else {
		controlLoop.l = &SimpleLogger{}
	}

	if currentOptions.concurrency > 0 {
		controlLoop.concurrency = currentOptions.concurrency
	} else {
		controlLoop.concurrency = 1
	}

	controlLoop.metrics = newControllerMetrics(currentOptions.metricsProvider, t.Name(), clock.RealClock{})

	return controlLoop
}

func (cl *ControlLoop[T]) Run() {
	stopping := atomic.Bool{}
	stopping.Store(false)

	go func() {
		<-cl.stopChannel
		delayQueueLen := cl.Queue.len()
		if delayQueueLen > 0 {
			stopping.Store(true)
			for object, _ := range cl.Queue.getExistedItems() {
				cl.Queue.queue.Add(object)
			}
		} else {
			cl.Queue.queue.ShutDownWithDrain()
		}
	}()

	f := func(wg *sync.WaitGroup) {
		defer wg.Done()

		r := cl.r
		ctx := context.Background()
		for {
			name, exit := cl.Queue.get()
			if exit {
				return
			}

			object, exists, err := cl.next(ctx, name)
			if err != nil {
				cl.Queue.queue.AddRateLimited(name)
				cl.metrics.reconcileErrors.Inc()
				cl.metrics.reconcileTotal.IncLabeled(labelError)
				cl.l.Error(err.Error())
				cl.Queue.queue.Done(name)
				continue
			}
			if !exists {
				cl.Queue.queue.Done(name)
				continue
			}

			if stopping.Load() && object.GetKillTimestamp() == "" {
				object.SetKillTimestamp(time.Now())
				err := cl.Storage.Update(object)
				if errors.Is(err, AlreadyUpdated) {
					cl.Queue.queue.Add(object.GetName())
					cl.Queue.queue.Done(object.GetName())
				}
				cl.Queue.queue.Done(object.GetName())
				continue
			}

			// Capture which object entered the delete path before handing its mutable
			// snapshot to Reconcile. The informer can cache B while A is running.
			//
			//	dequeue deleting A -> cache gets B -> finish A using A's ID
			expectedID := getObjectID(object)
			deleting := object.GetDeletionTimestamp() != ""
			retryKey := reconcileRetryKey[T]{queue: cl.Queue, key: name}
			reconcileCtx := context.WithValue(ctx, retryKey, expectedID)

			cl.metrics.activeWorkers.Inc()
			result, err := cl.reconcile(reconcileCtx, r, object)
			cl.metrics.activeWorkers.Dec()

			switch {
			case err != nil:
				cl.Queue.addRateLimited(object)
				cl.metrics.reconcileErrors.Inc()
				cl.metrics.reconcileTotal.IncLabeled(labelError)
				cl.l.Error(err.Error())
			case result.RequeueAfter > 0:
				cl.Queue.forget(object.GetName())
				cl.Queue.addAfter(object, result.RequeueAfter)
				cl.metrics.reconcileTotal.IncLabeled(labelRequeueAfter)
			case result.Requeue:
				cl.Queue.forget(object.GetName())
				cl.Queue.add(object)
				cl.metrics.reconcileTotal.IncLabeled(labelRequeue)

			default:
				cl.Queue.forget(object.GetName())
				if deleting {
					cl.Storage.finishDelete(name, expectedID)
				} else {
					cl.Queue.finalize(object.GetName())
				}
				cl.metrics.reconcileTotal.IncLabeled(labelSuccess)
			}

			cl.Queue.done(object)
			if stopping.Load() && cl.Queue.len() == 0 {
				cl.Queue.queue.ShutDownWithDrain()
			}
		}
	}

	wg := &sync.WaitGroup{}

	wg.Add(cl.concurrency)
	go func(wg *sync.WaitGroup) {
		wg.Wait()
		cl.exitChannel <- struct{}{}
	}(wg)

	for range cl.concurrency {
		go f(wg)
	}
	cl.metrics.workerCount.Set(float64(cl.concurrency))
}

// next refreshes an invalidated entry before handing it to business logic.
//
//	PUT(v1) -> 409 -> GET fails -> retry GET -> Reconcile(v2)
func (cl *ControlLoop[T]) next(ctx context.Context, key resource.ObjectKey) (T, bool, error) {
	for {
		entry, tracked := cl.Storage.getEntry(key)
		if !tracked || entry.state == CacheHit {
			return entry.item, tracked, nil
		}

		_, found, err := cl.reconcileStorage.RefreshObjectCache(ctx, key)
		if err != nil || !found {
			var zero T
			return zero, false, err
		}
	}
}

func (cl *ControlLoop[T]) Stop() {
	cl.stopChannel <- struct{}{}
	<-cl.exitChannel
}

func (cl *ControlLoop[T]) reconcile(ctx context.Context, r Reconcile[T], object T) (result Result, reterr error) {
	reconcileStartTS := time.Now()
	defer func() {
		if r := recover(); r != nil {
			cl.metrics.reconcilePanics.Inc()
			err := fmt.Errorf("recovered from panic: %v", r)
			cl.l.Error(err)
			reterr = err
		}
		cl.metrics.reconcileTime.Observe(cl.metrics.sinceInSeconds(reconcileStartTS))
	}()
	return r.Reconcile(ctx, object)
}

const (
	labelError        = "error"
	labelRequeueAfter = "requeue_after"
	labelRequeue      = "requeue"
	labelSuccess      = "success"
)
