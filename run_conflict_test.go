package controlloop

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/reconcile-kit/api/resource"
	"k8s.io/client-go/util/workqueue"
)

type conflictRetrySnapshot struct {
	ready    int
	requeues int
}

type conflictRetryQueue struct {
	workqueue.TypedRateLimitingInterface[resource.ObjectKey]
	done chan conflictRetrySnapshot
}

func (q *conflictRetryQueue) Done(key resource.ObjectKey) {
	q.TypedRateLimitingInterface.Done(key)
	snapshot := conflictRetrySnapshot{
		ready:    q.Len(),
		requeues: q.NumRequeues(key),
	}

	select {
	case q.done <- snapshot:
	default:
	}
}

// Reconcile A -> PUT 409 -> GET -> Run schedules one delayed retry of A.
// Completing the pass must not expose an immediate copy of A in the queue.
func TestControlLoopConflictOwnKeyUsesRunBackoff(t *testing.T) {
	cases := []struct {
		name       string
		refreshErr error
		wantState  CacheState
	}{
		{
			name:      "successful refresh",
			wantState: CacheHit,
		},
		{
			name:       "failed refresh",
			refreshErr: errors.New("state manager unavailable"),
			wantState:  CacheStale,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			old := cacheRaceObject(41, 1)
			newer := cacheRaceObject(41, 2)
			external := &cacheRaceStorage{
				get: func() (*cacheRaceResource, bool, error) {
					if tc.refreshErr != nil {
						return nil, false, tc.refreshErr
					}
					return newer.DeepCopy(), true, nil
				},
				updateStatus: func(*cacheRaceResource) error {
					return resource.ConflictError
				},
			}
			storage := NewMemoryStorage[*cacheRaceResource](WithCustomRateLimits(time.Hour, time.Hour))
			controller, err := NewStorageController("test", external, storage)
			if err != nil {
				t.Fatal(err)
			}
			queue := &conflictRetryQueue{
				TypedRateLimitingInterface: storage.Queue.queue,
				done:                       make(chan conflictRetrySnapshot, 1),
			}
			storage.Queue.queue = queue
			reconciler := cacheRaceReconciler(func(ctx context.Context, item *cacheRaceResource) (Result, error) {
				return Result{}, controller.UpdateStatus(ctx, item)
			})
			loop := New[*cacheRaceResource](reconciler, cacheRaceReconcileStorage{controller})
			storage.Add(old)

			loop.Run()
			t.Cleanup(func() {
				queue.ShutDown()
				loop.Stop()
			})

			snapshot := cacheRaceAwait(t, queue.done)
			if snapshot.requeues != 1 || snapshot.ready != 0 {
				t.Fatalf(
					"completed conflict pass: requeues=%d ready=%d, want one delayed retry and no ready key",
					snapshot.requeues,
					snapshot.ready,
				)
			}
			if calls := external.getCalls.Load(); calls != 1 {
				t.Fatalf("refresh GETs = %d, want 1", calls)
			}
			item, state := storage.Lookup(old.GetName())
			if state != tc.wantState {
				t.Fatalf("cache state = %v, want %v", state, tc.wantState)
			}
			if tc.refreshErr == nil && item.Version != newer.Version {
				t.Fatalf("cached version = %d, want %d", item.Version, newer.Version)
			}
		})
	}
}

// Reconcile A -> PUT 409 -> GET replacement B -> handler handles the error.
// B still needs its own pass even when A does not request a retry.
func TestControlLoopConflictRefreshQueuesReplacement(t *testing.T) {
	old := cacheRaceObject(41, 2)
	replacement := cacheRaceObject(42, 1)
	external := &cacheRaceStorage{
		get: func() (*cacheRaceResource, bool, error) {
			return replacement.DeepCopy(), true, nil
		},
		updateStatus: func(*cacheRaceResource) error {
			return resource.ConflictError
		},
	}
	controller := cacheRaceController(t, external)
	handled := make(chan *cacheRaceResource, 1)
	reconciler := cacheRaceReconciler(func(ctx context.Context, item *cacheRaceResource) (Result, error) {
		if item.ObjectID == old.ObjectID {
			if err := controller.UpdateStatus(ctx, item); !errors.Is(err, resource.ConflictError) {
				t.Errorf("UpdateStatus error = %v, want conflict", err)
			}
			return Result{}, nil
		}
		handled <- item.DeepCopy()
		return Result{}, nil
	})
	loop := New[*cacheRaceResource](reconciler, cacheRaceReconcileStorage{controller})
	controller.memoryStorage.Add(old)

	loop.Run()
	t.Cleanup(func() {
		controller.memoryStorage.Queue.queue.ShutDown()
		loop.Stop()
	})

	got := cacheRaceAwait(t, handled)
	if got.ObjectID != replacement.ObjectID {
		t.Fatalf("next handled object ID = %d, want replacement ID %d", got.ObjectID, replacement.ObjectID)
	}
}

// A child needs its own retry if the conflict GET fails, even when only one
// part of its group/kind/namespace/name differs from the parent's.
func TestControlLoopConflictSchedulesChildRetry(t *testing.T) {
	parent := cacheRaceObject(41, 1)
	child := cacheRaceObject(42, 1)
	child.Name = "child"
	sameName := cacheRaceObject(43, 1)
	otherNamespace := cacheRaceObject(44, 1)
	otherNamespace.Namespace = "other"
	unavailable := errors.New("state manager unavailable")
	external := &cacheRaceStorage{
		get:    func() (*cacheRaceResource, bool, error) { return nil, false, unavailable },
		update: func(*cacheRaceResource) error { return resource.ConflictError },
	}
	controller := cacheRaceController(t, external)
	otherKind := cacheRaceController(t, external)
	otherKind.groupKind.Kind = "other-kind"
	otherGroup := cacheRaceController(t, external)
	otherGroup.groupKind.Group = "other-group"
	done := make(chan struct{})

	reconciler := cacheRaceReconciler(func(ctx context.Context, _ *cacheRaceResource) (Result, error) {
		for _, target := range []struct {
			controller *StorageController[*cacheRaceResource]
			item       *cacheRaceResource
		}{
			{controller, child},
			{controller, otherNamespace},
			{otherKind, sameName},
			{otherGroup, sameName},
		} {
			err := target.controller.Update(ctx, target.item)
			if !errors.Is(err, resource.ConflictError) || !errors.Is(err, unavailable) {
				t.Errorf("child update error = %v, want conflict and GET error", err)
			}
			if retries := target.controller.memoryStorage.Queue.queue.NumRequeues(target.item.GetName()); retries != 1 {
				t.Errorf("child %v %v retries = %d, want 1", target.controller.GetGroupKind(), target.item.GetName(), retries)
			}
		}
		close(done)
		return Result{}, nil
	})
	loop := New[*cacheRaceResource](reconciler, controller)
	controller.memoryStorage.Add(parent)

	loop.Run()
	t.Cleanup(func() {
		controller.memoryStorage.Queue.queue.ShutDown()
		loop.Stop()
	})

	cacheRaceAwait(t, done)
}
