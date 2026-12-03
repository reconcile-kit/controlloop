package controlloop

import (
	"cmp"
	"context"
	"reflect"
	"sync"
	"time"

	"github.com/reconcile-kit/api/resource"
	"k8s.io/client-go/util/workqueue"
)

func NewMemoryStorage[T resource.Object[T]](opts ...StorageOption) *MemoryStorage[T] {
	currentsOptions := &storageOpts{}
	for _, o := range opts {
		o(currentsOptions)
	}
	rateLimiter := workqueue.DefaultTypedControllerRateLimiter[resource.ObjectKey]()
	if currentsOptions.rateLimits != nil {
		rateLimiter = workqueue.NewTypedItemExponentialFailureRateLimiter[resource.ObjectKey](currentsOptions.rateLimits.Min, currentsOptions.rateLimits.Max)
	}
	q := NewQueue[T](rateLimiter, currentsOptions.metricsProvider)
	return &MemoryStorage[T]{
		m:       &sync.RWMutex{},
		Queue:   q,
		objects: make(map[resource.ObjectKey]storageEntry[T]),
	}
}

type MemoryStorage[T resource.Object[T]] struct {
	m            *sync.RWMutex
	Queue        *Queue[T]
	objects      map[resource.ObjectKey]storageEntry[T]
	sequence     uint64
	lastDeletion uint64
}

// CacheState describes the snapshot available locally for a key.
type CacheState uint8

const (
	CacheMiss  CacheState = iota // No snapshot is stored.
	CacheHit                     // The stored snapshot can be used.
	CacheStale                   // A snapshot is stored and requires a refresh.
)

type storageEntry[T resource.Object[T]] struct {
	item     T
	revision uint64
	state    CacheState
}

func (s *MemoryStorage[T]) Add(item T) {
	s.m.Lock()
	defer s.m.Unlock()

	s.storeEntry(storageEntry[T]{item: item, state: CacheHit}, true)
}

func (s *MemoryStorage[T]) AddWithoutRequeue(item T) {
	s.m.Lock()
	defer s.m.Unlock()

	s.storeEntry(storageEntry[T]{item: item, state: CacheHit}, false)
}

// Get returns a copy of the last stored snapshot, including one awaiting refresh.
func (s *MemoryStorage[T]) Get(key resource.ObjectKey) (T, bool) {
	entry, _ := s.getEntry(key)

	return entry.item, entry.state != CacheMiss
}

// Lookup returns the snapshot and its local cache state.
//
//	store V1 -> 409 -> (V1, CacheStale) -> GET V2 -> (V2, CacheHit)
//	                                       GET 404 -> (nil, CacheMiss)
func (s *MemoryStorage[T]) Lookup(key resource.ObjectKey) (T, CacheState) {
	entry, _ := s.getEntry(key)

	return entry.item, entry.state
}

func (s *MemoryStorage[T]) List() map[resource.ObjectKey]T {
	s.m.RLock()
	defer s.m.RUnlock()

	res := make(map[resource.ObjectKey]T, len(s.objects))

	for key, entry := range s.objects {
		if entry.state != CacheMiss {
			res[key] = entry.item.DeepCopy()
		}
	}

	return res
}

func (s *MemoryStorage[T]) Update(item T) error {
	s.m.Lock()
	defer s.m.Unlock()

	curr := s.objects[item.GetName()]
	if curr.state == CacheMiss {
		return KeyNotExist
	}

	if curr.item.GetGeneration() > item.GetGeneration() {
		return AlreadyUpdated
	}

	item.IncGeneration()
	curr.item = item

	s.storeEntry(curr, true)

	return nil
}

func (s *MemoryStorage[T]) UpdateWithoutRequeue(item T) error {
	s.m.Lock()
	defer s.m.Unlock()

	curr := s.objects[item.GetName()]
	if curr.state == CacheMiss {
		return KeyNotExist
	}

	if curr.item.GetGeneration() > item.GetGeneration() {
		return AlreadyUpdated
	}

	item.IncGeneration()
	curr.item = item

	s.storeEntry(curr, false)
	return nil
}

func (s *MemoryStorage[T]) Delete(objectKey resource.ObjectKey) {
	s.m.Lock()
	defer s.m.Unlock()

	s.deleteEntry(objectKey)
}

// getRevision captures the local state before an HTTP request starts.
func (s *MemoryStorage[T]) getRevision() uint64 {
	s.m.RLock()
	defer s.m.RUnlock()

	return s.sequence
}

func (s *MemoryStorage[T]) getEntry(key resource.ObjectKey) (storageEntry[T], bool) {
	s.m.RLock()
	defer s.m.RUnlock()

	entry, tracked := s.objects[key]
	if entry.state != CacheMiss {
		entry.item = entry.item.DeepCopy()
	}

	return entry, tracked
}

func (s *MemoryStorage[T]) storeEntry(entry storageEntry[T], enqueue bool) {
	s.sequence++
	entry.revision = s.sequence
	entry.item = entry.item.DeepCopy()

	s.objects[entry.item.GetName()] = entry
	if enqueue {
		s.Queue.add(entry.item)
	}
}

func (s *MemoryStorage[T]) deleteEntry(key resource.ObjectKey) {
	s.sequence++
	s.lastDeletion = s.sequence

	delete(s.objects, key)

	s.Queue.finalize(key)
}

// applyReadWithEnqueue accepts a GET or startup list only while the key stayed unchanged.
// After deletion the entry is gone. Use the store's last deletion as a
// conservative check before restoring any absent key from an older snapshot.
//
//	GET A starts -> delete A -> create B -> old A arrives -> retry GET
//	GET 404 starts -> create B -> old 404 arrives -> keep B, retry GET
func (s *MemoryStorage[T]) applyReadWithEnqueue(
	key resource.ObjectKey,
	revision uint64,
	item T,
	found bool,
	enqueue bool,
) bool {
	s.m.Lock()
	defer s.m.Unlock()

	current, exists := s.objects[key]
	if exists && current.revision > revision {
		return false
	}
	if !exists && found && s.lastDeletion > revision {
		return false
	}

	if found {
		s.storeEntry(storageEntry[T]{item: item, state: CacheHit}, enqueue)
		return true
	}

	s.deleteEntry(key)
	return true
}

// applyWrite preserves a newer snapshot already delivered by the informer.
// An absent key can be filled only if no deletion overlapped the request.
//
//	cache A/v2 <- delayed PUT A/v1 -> keep A/v2
//	PUT A starts -> delete A -> response A -> retry GET
func (s *MemoryStorage[T]) applyWrite(item T, revision uint64, enqueue bool) bool {
	s.m.Lock()
	defer s.m.Unlock()

	current, exists := s.objects[item.GetName()]
	if exists {
		if current.state != CacheHit {
			return false
		}
		order, known := compareSnapshots(item, current.item)
		if !known {
			return false
		}
		if order <= 0 {
			if enqueue {
				s.Queue.add(current.item)
			}
			return true
		}
	} else if s.lastDeletion > revision {
		return false
	}

	s.storeEntry(storageEntry[T]{item: item, state: CacheHit}, enqueue)
	return true
}

// With no prior snapshot the entry tracks only the pending refresh. A failed
// write cannot supply the first getEntry object for this key.
func (s *MemoryStorage[T]) requestEntryRefresh(key resource.ObjectKey) {
	s.m.Lock()
	defer s.m.Unlock()

	entry := s.objects[key]
	if entry.state == CacheHit {
		entry.state = CacheStale
	}

	s.sequence++
	entry.revision = s.sequence
	s.objects[key] = entry
}

// A worker may finish deleting A after the informer has already queued B.
//
//	worker takes A -> cache receives B -> finish A -> leave B queued
func (s *MemoryStorage[T]) finishDelete(key resource.ObjectKey, expectedID int) {
	s.m.Lock()
	defer s.m.Unlock()

	entry := s.objects[key]
	if entry.state == CacheMiss {
		return
	}
	if entry.state == CacheHit && entry.item.GetDeletionTimestamp() != "" && getObjectID(entry.item) == expectedID {
		s.deleteEntry(key)
		return
	}
	s.Queue.add(entry.item)
}

type MemoryStorageWrapped[T resource.Object[T]] struct {
	memoryStorage *MemoryStorage[T]
}

func NewMemoryStorageWrapped[T resource.Object[T]](opts ...StorageOption) *MemoryStorageWrapped[T] {
	return &MemoryStorageWrapped[T]{
		memoryStorage: NewMemoryStorage[T](opts...),
	}
}

func (m MemoryStorageWrapped[T]) Create(ctx context.Context, item T) error {
	m.memoryStorage.Add(item)
	return nil
}

func (m MemoryStorageWrapped[T]) Get(ctx context.Context, key resource.ObjectKey) (T, bool, error) {
	item, ok := m.memoryStorage.Get(key)
	if !ok {
		return item, false, nil
	}
	return item, true, nil
}

func (m MemoryStorageWrapped[T]) List(ctx context.Context, listOpts resource.ListOpts) (map[resource.ObjectKey]T, error) {
	list := m.memoryStorage.List()
	return list, nil
}

func (m MemoryStorageWrapped[T]) Update(ctx context.Context, item T) error {
	return m.memoryStorage.Update(item)
}

func (m MemoryStorageWrapped[T]) UpdateStatus(ctx context.Context, item T) error {
	return m.memoryStorage.UpdateWithoutRequeue(item)
}

func (m MemoryStorageWrapped[T]) Delete(ctx context.Context, objectKey resource.ObjectKey) error {
	m.memoryStorage.Delete(objectKey)
	return nil
}

// RefreshForReconcile reads a copy of the current in-memory object.
func (m MemoryStorageWrapped[T]) RefreshObjectCache(ctx context.Context, key resource.ObjectKey) (T, bool, error) {
	return m.Get(ctx, key)
}

func (m MemoryStorageWrapped[T]) GetMemoryStorage() *MemoryStorage[T] {
	return m.memoryStorage
}

type storageOpts struct {
	rateLimits      *storageRateLimits
	metricsProvider workqueue.MetricsProvider
}

type storageRateLimits struct {
	Min time.Duration
	Max time.Duration
}

type StorageOption func(*storageOpts)

func WithCustomRateLimits(min, max time.Duration) StorageOption {
	return func(o *storageOpts) {
		o.rateLimits = &storageRateLimits{
			Min: min,
			Max: max,
		}
	}
}

func WithMetricsWorkqueueProvider(mp workqueue.MetricsProvider) StorageOption {
	return func(o *storageOpts) {
		o.metricsProvider = mp
	}
}

func getObjectID[T resource.Object[T]](item T) int {
	if metadata, ok := any(item).(interface{ GetObjectID() int }); ok {
		return metadata.GetObjectID()
	}
	return 0
}

// compareSnapshots orders two responses for the same database row. Spec updates
// advance version. Status updates can change DNS records at the same version.
//
//	cache A/v2       <- delayed PUT A/v1       keep v2
//	cache A/v2 10:01 <- delayed PUT A/v2 10:00 keep 10:01
func compareSnapshots[T resource.Object[T]](incoming, cached T) (order int, known bool) {
	if id := getObjectID(incoming); id == 0 || id != getObjectID(cached) {
		return 0, false
	}
	if order := cmp.Compare(incoming.GetVersion(), cached.GetVersion()); order != 0 {
		return order, true
	}

	type timestamped interface{ GetUpdatedAt() string }
	left, leftOK := any(incoming).(timestamped)
	right, rightOK := any(cached).(timestamped)
	if leftOK && rightOK {
		a, errA := time.Parse(time.RFC3339Nano, left.GetUpdatedAt())
		b, errB := time.Parse(time.RFC3339Nano, right.GetUpdatedAt())
		if errA == nil && errB == nil && !a.Equal(b) {
			return a.Compare(b), true
		}
	}

	return 0, reflect.DeepEqual(incoming, cached)
}
