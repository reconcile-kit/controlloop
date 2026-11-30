package controlloop

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/reconcile-kit/api/resource"
)

type cacheRaceResource struct {
	resource.Resource
	ObjectID int
	Spec     string
	Status   string
}

func (r *cacheRaceResource) GetGK() resource.GroupKind {
	return resource.GroupKind{Group: "test", Kind: "cache-race"}
}

func (r *cacheRaceResource) GetObjectID() int {
	return r.ObjectID
}

func (r *cacheRaceResource) GetUpdatedAt() string {
	return r.UpdatedAt
}

func (r *cacheRaceResource) GetFinalizers() []string {
	return r.Finalizers
}

func (r *cacheRaceResource) DeepCopy() *cacheRaceResource {
	copy := *r
	copy.Finalizers = append([]string{}, r.Finalizers...)
	return &copy
}

func cacheRaceObject(id, version int) *cacheRaceResource {
	return &cacheRaceResource{
		Resource: resource.Resource{
			Namespace:      "ns",
			Name:           "obj",
			Version:        version,
			CurrentVersion: version,
			UpdatedAt:      "2026-11-25T10:00:00Z",
			Finalizers:     []string{"cleanup"},
		},
		ObjectID: id,
	}
}

type cacheRaceStorage struct {
	testExternalStorage[*cacheRaceResource]
	get          func() (*cacheRaceResource, bool, error)
	pending      func() ([]*cacheRaceResource, error)
	update       func(*cacheRaceResource) error
	updateStatus func(*cacheRaceResource) error
	getCalls     atomic.Int32
}

func (s *cacheRaceStorage) Get(
	context.Context,
	resource.GroupKind,
	resource.ObjectKey,
) (*cacheRaceResource, bool, error) {
	s.getCalls.Add(1)
	return s.get()
}

func (s *cacheRaceStorage) UpdateStatus(_ context.Context, item *cacheRaceResource) error {
	return s.updateStatus(item)
}

func (s *cacheRaceStorage) Update(_ context.Context, item *cacheRaceResource) error {
	return s.update(item)
}

func (s *cacheRaceStorage) ListPending(context.Context, string, resource.GroupKind) ([]*cacheRaceResource, error) {
	return s.pending()
}

func cacheRaceController(t *testing.T, external *cacheRaceStorage) *StorageController[*cacheRaceResource] {
	t.Helper()

	controller, err := NewStorageController("test", external, NewMemoryStorage[*cacheRaceResource]())
	if err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() { controller.memoryStorage.Queue.queue.ShutDown() })
	return controller
}

func cacheRaceGate(t *testing.T) (chan struct{}, func()) {
	t.Helper()

	gate := make(chan struct{})
	var once sync.Once
	release := func() { once.Do(func() { close(gate) }) }
	t.Cleanup(release)
	return gate, release
}

func cacheRaceAwait[T any](t *testing.T, ch <-chan T) T {
	t.Helper()

	select {
	case result := <-ch:
		return result
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for the scheduled operation")
		var zero T
		return zero
	}
}

func cacheRaceNext(t *testing.T, storage *MemoryStorage[*cacheRaceResource]) *cacheRaceResource {
	t.Helper()

	if storage.Queue.queue.Len() == 0 {
		t.Fatal("expected a queued pass for the next worker")
	}

	key, shutdown := storage.Queue.get()
	if shutdown {
		t.Fatal("queue shut down before the next pass")
	}
	item, state := storage.Lookup(key)
	if state != CacheHit {
		t.Fatalf("next queued object: cache state=%v, want CacheHit", state)
	}
	storage.Queue.queue.Done(key)
	return item
}

// PUT A/v1 10:00 -> response A/v1 10:01 -> cache updated without another pass.
func TestStorageControllerStatusWriteUpdatesCacheWithoutRequeue(t *testing.T) {
	old := cacheRaceObject(1, 1)
	external := &cacheRaceStorage{
		get: func() (*cacheRaceResource, bool, error) {
			return nil, false, errors.New("unexpected GET after successful status write")
		},
		updateStatus: func(item *cacheRaceResource) error {
			item.UpdatedAt = "2026-11-25T10:01:00Z"
			item.Status = "ready"
			return nil
		},
	}
	controller := cacheRaceController(t, external)
	controller.memoryStorage.AddWithoutRequeue(old.DeepCopy())

	if err := controller.UpdateStatus(context.Background(), old.DeepCopy()); err != nil {
		t.Fatal(err)
	}

	got, found := controller.memoryStorage.Get(old.GetName())
	if !found || got.Status != "ready" || got.UpdatedAt != "2026-11-25T10:01:00Z" {
		t.Fatalf("cached status response = %+v, found=%v, want updated ready status", got, found)
	}
	if calls := external.getCalls.Load(); calls != 0 {
		t.Fatalf("GET calls = %d, want no read after successful status write", calls)
	}
	if queued := controller.memoryStorage.Queue.queue.Len(); queued != 0 {
		t.Fatalf("queued passes = %d, want no pass after status write", queued)
	}
}

// GET finds an object on another shard -> return it to the caller, cache stays empty.
func TestStorageControllerGetReturnsOtherShardWithoutCaching(t *testing.T) {
	other := cacheRaceObject(2, 1)
	other.ShardID = "other"
	external := &cacheRaceStorage{
		get: func() (*cacheRaceResource, bool, error) { return other.DeepCopy(), true, nil },
	}
	controller := cacheRaceController(t, external)

	got, found, err := controller.Get(context.Background(), other.GetName())

	if err != nil || !found || got.ObjectID != other.ObjectID {
		t.Fatalf("GET object = %+v, found=%v, error=%v, want the other shard's object", got, found, err)
	}
	if cached, exists := controller.memoryStorage.Get(other.GetName()); exists {
		t.Fatalf("another shard's object entered the local cache: %+v", cached)
	}
	if queued := controller.memoryStorage.Queue.queue.Len(); queued != 0 {
		t.Fatalf("queued passes = %d, want no local pass for another shard", queued)
	}
}

// DB commits V1 -> informer caches V2 -> delayed status response returns V1.
// The next worker must receive V2, without another HTTP read.
func TestStorageControllerDelayedStatusKeepsNewerVersion(t *testing.T) {
	old := cacheRaceObject(1, 1)
	newer := cacheRaceObject(1, 2)
	newer.Spec = "new spec"
	newer.UpdatedAt = "2026-11-25T10:02:00Z"
	committed := make(chan struct{})
	response, release := cacheRaceGate(t)
	external := &cacheRaceStorage{
		get: func() (*cacheRaceResource, bool, error) { return newer.DeepCopy(), true, nil },
		updateStatus: func(item *cacheRaceResource) error {
			item.UpdatedAt = "2026-11-25T10:01:00Z"
			close(committed)
			<-response
			return nil
		},
	}
	controller := cacheRaceController(t, external)
	controller.memoryStorage.AddWithoutRequeue(old.DeepCopy())
	finished := make(chan error, 1)

	go func() { finished <- controller.UpdateStatus(context.Background(), old.DeepCopy()) }()
	cacheRaceAwait(t, committed)
	if err := controller.Receive(context.Background(), old.GetName()); err != nil {
		t.Fatal(err)
	}
	release()
	if err := cacheRaceAwait(t, finished); err != nil {
		t.Fatal(err)
	}

	got := cacheRaceNext(t, controller.memoryStorage)
	if got.Version != 2 || got.Spec != newer.Spec {
		t.Fatalf("next worker received %+v, want version 2 with the new spec", got)
	}
	if calls := external.getCalls.Load(); calls != 1 {
		t.Fatalf("GET calls = %d, want only the informer GET", calls)
	}
}

func TestStorageControllerDelayedReceiveKeepsNewerSnapshot(t *testing.T) {
	cases := []struct {
		name      string
		version   int
		updatedAt string
	}{
		{name: "same version, newer status", version: 1, updatedAt: "2026-11-25T10:01:00Z"},
		{name: "newer spec version", version: 2, updatedAt: "2026-11-25T10:01:00Z"},
		{name: "same timestamp, different payload", version: 1, updatedAt: "2026-11-25T10:00:00Z"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			old := cacheRaceObject(1, 1)
			newer := cacheRaceObject(1, tc.version)
			newer.Status = "ready"
			newer.UpdatedAt = tc.updatedAt
			var controller *StorageController[*cacheRaceResource]
			var reads int
			external := &cacheRaceStorage{
				get: func() (*cacheRaceResource, bool, error) {
					reads++
					if reads != 1 {
						return newer.DeepCopy(), true, nil
					}
					response := old.DeepCopy()
					var err error
					if tc.version == 1 {
						err = controller.UpdateStatus(context.Background(), old.DeepCopy())
					} else {
						err = controller.Receive(context.Background(), old.GetName())
					}
					return response, true, err
				},
				updateStatus: func(item *cacheRaceResource) error {
					*item = *newer.DeepCopy()
					return nil
				},
			}
			controller = cacheRaceController(t, external)
			controller.memoryStorage.AddWithoutRequeue(old.DeepCopy())

			if err := controller.Receive(context.Background(), old.GetName()); err != nil {
				t.Fatal(err)
			}

			got := cacheRaceNext(t, controller.memoryStorage)
			if got.Version != newer.Version || got.Status != newer.Status {
				t.Fatalf("next worker received %+v, want %+v", got, newer)
			}
			if old.UpdatedAt == newer.UpdatedAt && external.getCalls.Load() < 2 {
				t.Fatal("different payloads with identical timestamps require an authoritative GET")
			}
		})
	}
}

// ListPending captures A -> cache receives B -> B is deleted -> list returns A.
// The initial list must retain change history even for keys now absent.
func TestStorageControllerStartupListDoesNotResurrectDeletedResource(t *testing.T) {
	old := cacheRaceObject(1, 2)
	replacement := cacheRaceObject(2, 1)
	var controller *StorageController[*cacheRaceResource]
	exists := true
	external := &cacheRaceStorage{
		pending: func() ([]*cacheRaceResource, error) {
			response := []*cacheRaceResource{old.DeepCopy()}
			if err := controller.Receive(context.Background(), old.GetName()); err != nil {
				return nil, err
			}
			exists = false
			return response, controller.Remove(context.Background(), old.GetName())
		},
		get: func() (*cacheRaceResource, bool, error) {
			return replacement.DeepCopy(), exists, nil
		},
	}
	controller = cacheRaceController(t, external)
	controller.memoryStorage.AddWithoutRequeue(old)

	if err := controller.Init(context.Background()); err != nil {
		t.Fatal(err)
	}

	if got, found := controller.memoryStorage.Get(old.GetName()); found {
		t.Fatalf("initial list resurrected a deleted resource: %+v", got)
	}
}

type cacheRaceReconciler func(context.Context, *cacheRaceResource) (Result, error)

func (r cacheRaceReconciler) Reconcile(ctx context.Context, item *cacheRaceResource) (Result, error) {
	return r(ctx, item)
}

// The wrapper exposes only the public contract used by an external decorator.
type cacheRaceReconcileStorage struct {
	ReconcileStorage[*cacheRaceResource]
}

// A's finalizer write deletes A -> informer caches B -> A's response arrives.
// Both installing that response and finishing A must preserve B's queued pass.
func TestControlLoopDeleteCompletionPreservesRecreatedResource(t *testing.T) {
	cases := []struct {
		name     string
		received bool
	}{
		{name: "informer receives replacement", received: true},
		{name: "GET discovers replacement"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			old := cacheRaceObject(41, 2)
			old.DeletionTimestamp = "2026-11-25T10:01:00Z"
			replacement := cacheRaceObject(42, 1)
			committed := make(chan struct{})
			response, release := cacheRaceGate(t)
			external := &cacheRaceStorage{
				get: func() (*cacheRaceResource, bool, error) { return replacement.DeepCopy(), true, nil },
				updateStatus: func(item *cacheRaceResource) error {
					// The server returns the deleted row, including its former finalizers.
					*item = *old.DeepCopy()
					close(committed)
					<-response
					return nil
				},
			}
			controller := cacheRaceController(t, external)
			handled := make(chan *cacheRaceResource, 1)
			reconciler := cacheRaceReconciler(func(ctx context.Context, item *cacheRaceResource) (Result, error) {
				if item.ObjectID == old.ObjectID {
					item.Finalizers = []string{}
					return Result{}, controller.UpdateStatus(ctx, item)
				}
				handled <- item.DeepCopy()
				return Result{}, nil
			})
			loop := New[*cacheRaceResource](reconciler, cacheRaceReconcileStorage{controller})
			controller.memoryStorage.Add(old.DeepCopy())
			loop.Run()
			t.Cleanup(func() {
				release()
				stopped := make(chan struct{})
				go func() {
					loop.Stop()
					close(stopped)
				}()
				cacheRaceAwait(t, stopped)
			})

			cacheRaceAwait(t, committed)
			if tc.received {
				if err := controller.Receive(context.Background(), old.GetName()); err != nil {
					t.Fatal(err)
				}
			}
			release()

			got := cacheRaceAwait(t, handled)
			if got.ObjectID != replacement.ObjectID {
				t.Fatalf("worker received object ID %d, want replacement %d", got.ObjectID, replacement.ObjectID)
			}
		})
	}
}

func TestStorageControllerDeleteEventChecksCurrentResource(t *testing.T) {
	cases := []struct {
		name       string
		shard      string
		exists     bool
		wantCached bool
	}{
		{name: "resource is gone", exists: false},
		{name: "replacement exists", shard: "test", exists: true, wantCached: true},
		{name: "replacement belongs to another shard", shard: "other", exists: true},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			old := cacheRaceObject(1, 2)
			replacement := cacheRaceObject(2, 1)
			replacement.ShardID = tc.shard
			external := &cacheRaceStorage{
				get: func() (*cacheRaceResource, bool, error) {
					if tc.exists {
						return replacement.DeepCopy(), true, nil
					}
					return nil, false, nil
				},
			}
			controller := cacheRaceController(t, external)
			controller.memoryStorage.AddWithoutRequeue(old)
			informer := NewStorageInformer("test", nil, []Receiver{controller})

			err := informer.currentReceive(
				context.Background(),
				old.GetGK(),
				old.GetName(),
				resource.MessageTypeDelete,
			)
			if err != nil {
				t.Fatal(err)
			}

			got, found := controller.memoryStorage.Get(old.GetName())
			if found != tc.wantCached {
				t.Fatalf("cached = %v, want %v", found, tc.wantCached)
			}
			if tc.wantCached && got.ObjectID != replacement.ObjectID {
				t.Fatalf("cached object ID = %d, want replacement %d", got.ObjectID, replacement.ObjectID)
			}
			if calls := external.getCalls.Load(); calls != 1 {
				t.Fatalf("GET calls = %d, want one authoritative read for the delete event", calls)
			}
		})
	}
}

// GET captures A -> cache receives deletion -> the old response arrives.
// Also covers cache miss -> insert B -> delete B -> stale A response.
func TestStorageControllerDelayedReadDoesNotResurrectDeletedResource(t *testing.T) {
	for _, cached := range []bool{true, false} {
		t.Run(fmt.Sprintf("initially cached=%v", cached), func(t *testing.T) {
			old := cacheRaceObject(1, 2)
			replacement := cacheRaceObject(2, 1)
			var controller *StorageController[*cacheRaceResource]
			var reads int
			external := &cacheRaceStorage{
				get: func() (*cacheRaceResource, bool, error) {
					reads++
					if reads != 1 {
						return nil, false, nil
					}
					response := old.DeepCopy()
					if !cached {
						controller.memoryStorage.AddWithoutRequeue(replacement)
					}
					controller.memoryStorage.Delete(old.GetName())
					return response, true, nil
				},
			}
			controller = cacheRaceController(t, external)
			if cached {
				controller.memoryStorage.AddWithoutRequeue(old)
			}

			if cached {
				if err := controller.Receive(context.Background(), old.GetName()); err != nil {
					t.Fatal(err)
				}
			} else {
				got, found, err := controller.Get(context.Background(), old.GetName())
				if err != nil || found {
					t.Fatalf("cache miss returned %+v, found=%v, error=%v", got, found, err)
				}
			}

			if got, found := controller.memoryStorage.Get(old.GetName()); found {
				t.Fatalf("deleted resource reappeared in cache: %+v", got)
			}
			if calls := external.getCalls.Load(); calls != 2 {
				t.Fatalf("GET calls = %d, want a retry after deletion", calls)
			}
		})
	}
}

// A read observes 404 -> B is created and cached -> the old 404 arrives.
// Applying absence must use the same guard as applying a resource snapshot.
func TestStorageControllerDelayedNotFoundPreservesReplacement(t *testing.T) {
	old := cacheRaceObject(1, 2)
	replacement := cacheRaceObject(2, 1)
	var controller *StorageController[*cacheRaceResource]
	var reads int
	external := &cacheRaceStorage{
		get: func() (*cacheRaceResource, bool, error) {
			reads++
			if reads == 1 {
				err := controller.Receive(context.Background(), old.GetName())
				return nil, false, err
			}
			return replacement.DeepCopy(), true, nil
		},
	}
	controller = cacheRaceController(t, external)
	controller.memoryStorage.AddWithoutRequeue(old)

	if err := controller.Receive(context.Background(), old.GetName()); err != nil {
		t.Fatal(err)
	}

	got := cacheRaceNext(t, controller.memoryStorage)
	if got.ObjectID != replacement.ObjectID {
		t.Fatalf("next worker received object ID %d, want replacement %d", got.ObjectID, replacement.ObjectID)
	}
}

// GET A starts -> another key is inserted and deleted -> GET A returns.
// An unchanged key accepts its response without repeating the read.
func TestStorageControllerReceiveIgnoresOtherKeysChanges(t *testing.T) {
	old := cacheRaceObject(1, 1)
	current := old.DeepCopy()
	current.Status = "ready"
	other := cacheRaceObject(2, 1)
	other.Name = "other"
	var controller *StorageController[*cacheRaceResource]
	var reads int
	external := &cacheRaceStorage{
		get: func() (*cacheRaceResource, bool, error) {
			response := current.DeepCopy()
			reads++
			if reads == 1 {
				controller.memoryStorage.AddWithoutRequeue(other)
				controller.memoryStorage.Delete(other.GetName())
			}
			return response, true, nil
		},
	}
	controller = cacheRaceController(t, external)
	controller.memoryStorage.AddWithoutRequeue(old)

	if err := controller.Receive(context.Background(), old.GetName()); err != nil {
		t.Fatal(err)
	}

	got, found := controller.memoryStorage.Get(old.GetName())
	if !found || got.Status != current.Status {
		t.Fatalf("cached object = %+v, found=%v, want ready status", got, found)
	}
	if calls := external.getCalls.Load(); calls != 1 {
		t.Fatalf("GET calls = %d, want one read of the unchanged key", calls)
	}
}

func TestStorageControllerUpdateConflictRefreshesDeletedResource(t *testing.T) {
	old := cacheRaceObject(1, 1)
	external := &cacheRaceStorage{
		get: func() (*cacheRaceResource, bool, error) { return nil, false, nil },
		update: func(*cacheRaceResource) error {
			return fmt.Errorf("update rejected: %w", resource.ConflictError)
		},
	}
	controller := cacheRaceController(t, external)
	controller.memoryStorage.AddWithoutRequeue(old.DeepCopy())

	err := controller.Update(context.Background(), old)

	if !errors.Is(err, resource.ConflictError) {
		t.Fatalf("Update error = %v, want conflict", err)
	}
	if got, found := controller.memoryStorage.Get(old.GetName()); found {
		t.Fatalf("resource missing from state-manager remains cached: %+v", got)
	}
	if calls := external.getCalls.Load(); calls != 1 {
		t.Fatalf("GET calls = %d, want one authoritative read after conflict", calls)
	}
}

func TestStorageControllerConflictRefreshesBeforeNextPass(t *testing.T) {
	old := cacheRaceObject(1, 1)
	newer := cacheRaceObject(1, 2)
	external := &cacheRaceStorage{
		get:          func() (*cacheRaceResource, bool, error) { return newer.DeepCopy(), true, nil },
		updateStatus: func(*cacheRaceResource) error { return resource.ConflictError },
	}
	controller := cacheRaceController(t, external)
	controller.memoryStorage.Add(old.DeepCopy())
	key, shutdown := controller.memoryStorage.Queue.get()
	if shutdown {
		t.Fatal("queue shut down before the first pass")
	}
	item, state := controller.memoryStorage.Lookup(key)
	if state != CacheHit {
		t.Fatalf("first queued object: cache state=%v, want CacheHit", state)
	}

	err := controller.UpdateStatus(context.Background(), item)
	if !errors.Is(err, resource.ConflictError) {
		t.Fatalf("UpdateStatus error = %v, want conflict", err)
	}
	controller.memoryStorage.Queue.queue.Done(key)

	if calls := external.getCalls.Load(); calls != 1 {
		t.Fatalf("GET calls = %d, want one refresh before the retry", calls)
	}
	got := cacheRaceNext(t, controller.memoryStorage)
	if got.Version != newer.Version {
		t.Fatalf("next worker version = %d, want %d", got.Version, newer.Version)
	}
}

// PUT v1 conflicts and its GET fails. Raw reads keep the saved snapshot,
// while controller reads and the next worker must refresh before returning it.
func TestStorageControllerFailedRefreshPreservesRawSnapshot(t *testing.T) {
	for _, cached := range []bool{true, false} {
		t.Run(fmt.Sprintf("cached=%v", cached), func(t *testing.T) {
			ctx := context.Background()
			old := cacheRaceObject(41, 1)
			old.Status = "saved status"
			newer := cacheRaceObject(41, 2)
			unreachable := errors.New("state manager unreachable")
			available := false
			external := &cacheRaceStorage{
				get: func() (*cacheRaceResource, bool, error) {
					if !available {
						return nil, false, unreachable
					}
					return newer.DeepCopy(), true, nil
				},
				updateStatus: func(*cacheRaceResource) error {
					return fmt.Errorf("status rejected: %w", resource.ConflictError)
				},
			}
			controller := cacheRaceController(t, external)
			store := controller.memoryStorage
			if cached {
				store.AddWithoutRequeue(old.DeepCopy())
			}
			attempt := old.DeepCopy()
			attempt.Status = "uncommitted status"

			err := controller.UpdateStatus(ctx, attempt)

			if !errors.Is(err, resource.ConflictError) || !errors.Is(err, unreachable) {
				t.Fatalf("UpdateStatus error = %v, want conflict and failed refresh", err)
			}
			key := old.GetName()
			got, state := store.Lookup(key)
			wantState := CacheMiss
			if cached {
				wantState = CacheStale
			}
			if state != wantState || (!cached && got != nil) {
				t.Fatalf("Lookup returned object=%+v, state=%v, want state=%v", got, state, wantState)
			}
			raw, found := store.Get(key)
			listed, listedFound := store.List()[key]
			if found != cached || listedFound != cached {
				t.Fatalf("raw Get found=%v, List found=%v, want saved snapshot=%v", found, listedFound, cached)
			}
			if cached {
				if got.Version != old.Version || got.Status != old.Status || raw.Status != old.Status || listed.Status != old.Status {
					t.Fatalf("reads returned Lookup=%+v, Get=%+v, List=%+v, want the saved v1 snapshot", got, raw, listed)
				}
				got.Status = "changed Lookup copy"
				raw.Status = "changed Get copy"
				listed.Status = "changed List copy"
				got, _ = store.Lookup(key)
				if got.Status != old.Status {
					t.Fatal("Lookup, Get or List exposed the stored object instead of a copy")
				}
			}
			if got, found, err := controller.Get(ctx, key); !errors.Is(err, unreachable) || found {
				t.Fatalf("controller Get returned object=%+v, found=%v, error=%v, want refresh failure", got, found, err)
			}

			available = true
			loop := New[*cacheRaceResource](nil, controller)
			got, found, err = loop.next(ctx, key)
			if err != nil || !found || got.Version != newer.Version {
				t.Fatalf("next worker received object=%+v, found=%v, error=%v, want refreshed v2", got, found, err)
			}
			if got, state := store.Lookup(key); state != CacheHit || got.Version != newer.Version {
				t.Fatalf("Lookup returned object=%+v, state=%v, want CacheHit with refreshed v2", got, state)
			}
			if got, found, err := controller.Get(ctx, key); err != nil || !found || got.Version != newer.Version {
				t.Fatalf("controller Get returned object=%+v, found=%v, error=%v, want refreshed v2", got, found, err)
			}
		})
	}
}

// PUT V1 -> 409 -> GET fails -> retry GET waits -> only then Reconcile V2.
// Requeue must not let business logic run against the retained V1 snapshot.
func TestControlLoopFailedConflictRefreshGatesBusinessPass(t *testing.T) {
	old := cacheRaceObject(1, 1)
	newer := cacheRaceObject(1, 2)
	refreshing := make(chan struct{})
	response, release := cacheRaceGate(t)
	var reads atomic.Int32
	external := &cacheRaceStorage{
		get: func() (*cacheRaceResource, bool, error) {
			if reads.Add(1) == 1 {
				return nil, false, errors.New("state manager unreachable")
			}
			close(refreshing)
			<-response
			return newer.DeepCopy(), true, nil
		},
		updateStatus: func(*cacheRaceResource) error { return resource.ConflictError },
	}
	controller := cacheRaceController(t, external)
	handled := make(chan *cacheRaceResource, 1)
	var calls atomic.Int32
	reconciler := cacheRaceReconciler(func(ctx context.Context, item *cacheRaceResource) (Result, error) {
		calls.Add(1)
		if item.Version == old.Version {
			return Result{}, controller.UpdateStatus(ctx, item)
		}
		handled <- item.DeepCopy()
		return Result{}, nil
	})
	loop := New[*cacheRaceResource](reconciler, cacheRaceReconcileStorage{controller})
	controller.memoryStorage.Add(old.DeepCopy())
	loop.Run()
	t.Cleanup(func() {
		release()
		stopped := make(chan struct{})
		go func() {
			loop.Stop()
			close(stopped)
		}()
		cacheRaceAwait(t, stopped)
	})

	cacheRaceAwait(t, refreshing)
	if got := calls.Load(); got != 1 {
		t.Fatalf("business passes while refresh is pending = %d, want only the initial pass", got)
	}
	release()

	got := cacheRaceAwait(t, handled)
	if got.Version != newer.Version {
		t.Fatalf("business pass received version %d, want %d", got.Version, newer.Version)
	}
}

// Local objects complete deletion after any final status writes.
func TestMemoryStorageWrappedReconcileLifecycle(t *testing.T) {
	for _, writes := range []int{0, 1, 2} {
		t.Run(fmt.Sprintf("%d status writes", writes), func(t *testing.T) {
			storage := NewMemoryStorageWrapped[*cacheRaceResource]()
			store := storage.memoryStorage
			t.Cleanup(store.Queue.queue.ShutDown)
			ctx := context.Background()
			object := cacheRaceObject(0, 1)
			object.DeletionTimestamp = "2026-11-25T10:01:00Z"
			if err := storage.Create(ctx, object); err != nil {
				t.Fatal(err)
			}
			key, shutdown := store.Queue.get()
			if shutdown {
				t.Fatal("queue shut down before the deleting pass")
			}
			refreshed, found, err := storage.RefreshObjectCache(ctx, key)
			if err != nil || !found {
				t.Fatalf("refresh: found=%v, error=%v", found, err)
			}
			refreshed.Status = "changed snapshot"
			if object.Status != "" {
				t.Fatal("refresh returned the stored object instead of a copy")
			}
			refreshed.Finalizers = []string{}

			for range writes {
				if err := storage.UpdateStatus(ctx, refreshed); err != nil {
					t.Fatal(err)
				}
			}
			store.finishDelete(key, 0)
			store.Queue.queue.Done(key)

			if _, found, err := storage.RefreshObjectCache(ctx, key); err != nil || found {
				t.Fatalf("refresh after local deletion: found=%v, error=%v", found, err)
			}
			if queued := store.Queue.queue.Len(); queued != 0 {
				t.Fatalf("queued passes = %d, want no pass after completed deletion", queued)
			}
		})
	}
}

// Finish deleting A while B already has its own deletion pending -> preserve B.
func TestMemoryStorageWrappedDeletePreservesReplacement(t *testing.T) {
	storage := NewMemoryStorageWrapped[*cacheRaceResource]()
	t.Cleanup(storage.memoryStorage.Queue.queue.ShutDown)
	replacement := cacheRaceObject(42, 1)
	replacement.DeletionTimestamp = "2026-11-25T10:02:00Z"
	if err := storage.Create(context.Background(), replacement); err != nil {
		t.Fatal(err)
	}

	storage.memoryStorage.finishDelete(replacement.GetName(), 41)

	got, found, err := storage.RefreshObjectCache(context.Background(), replacement.GetName())
	if err != nil || !found || got.ObjectID != replacement.ObjectID {
		t.Fatalf("refresh replacement after old completion: object=%+v, found=%v, error=%v", got, found, err)
	}
}
