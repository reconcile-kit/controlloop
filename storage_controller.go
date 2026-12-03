package controlloop

import (
	"context"
	"errors"
	"fmt"

	"github.com/reconcile-kit/api/resource"
	"github.com/reconcile-kit/controlloop/assertions"
)

type Storage[T resource.Object[T]] interface {
	Create(ctx context.Context, item T) error
	Get(ctx context.Context, objectKey resource.ObjectKey) (T, bool, error)
	List(ctx context.Context, listOpts resource.ListOpts) (map[resource.ObjectKey]T, error)
	Update(ctx context.Context, item T) error
	UpdateStatus(ctx context.Context, item T) error
	Delete(ctx context.Context, objectKey resource.ObjectKey) error
}

type Receiver interface {
	Receive(ctx context.Context, objectKey resource.ObjectKey) error
	Remove(ctx context.Context, objectKey resource.ObjectKey) error
	Init(ctx context.Context) error
	GetGroupKind() resource.GroupKind
}

type ReconcileStorage[T resource.Object[T]] interface {
	Storage[T]
	GetMemoryStorage() *MemoryStorage[T]

	// RefreshForReconcile reads the current object for this worker without
	// enqueueing it again. A missing object returns found=false and a nil error.
	RefreshObjectCache(ctx context.Context, key resource.ObjectKey) (T, bool, error)
}

type StorageController[T resource.Object[T]] struct {
	shardID         string
	groupKind       resource.GroupKind
	memoryStorage   *MemoryStorage[T]
	externalStorage resource.ExternalStorage[T]
}

func NewStorageController[T resource.Object[T]](
	shardID string,
	externalStorage resource.ExternalStorage[T],
	memoryStorage *MemoryStorage[T],
) (*StorageController[T], error) {
	gk := assertions.GetGroupKindFromType[T]()
	if gk.Kind == "" || gk.Group == "" {
		return nil, fmt.Errorf("group and kind must be set in resource")
	}
	if shardID == "" {
		return nil, fmt.Errorf("shardID is empty for %s %s ", gk.Kind, gk.Group)
	}
	sc := &StorageController[T]{
		shardID:         shardID,
		groupKind:       gk,
		memoryStorage:   memoryStorage,
		externalStorage: externalStorage,
	}

	return sc, nil
}

func (s *StorageController[T]) Init(ctx context.Context) error {
	revision := s.memoryStorage.getRevision()

	items, err := s.externalStorage.ListPending(ctx, s.shardID, s.groupKind)
	if err != nil {
		return fmt.Errorf("cannot list pending resources: %w", err)
	}
	for _, item := range items {
		key := item.GetName()
		if s.memoryStorage.applyReadWithEnqueue(key, revision, item, true, true) {
			continue
		}

		if err := s.Receive(ctx, key); err != nil {
			return err
		}
	}
	return nil
}

func (s *StorageController[T]) Receive(ctx context.Context, key resource.ObjectKey) error {
	_, _, err := s.getRefreshedObjectWithEnqueue(ctx, key, func(T) bool { return true })
	return err
}

// A delete event carries the name alone. Its GET also discovers a replacement.
//
//	Redis delete(A) arrives after create(B) -> GET B -> enqueue B
func (s *StorageController[T]) Remove(ctx context.Context, key resource.ObjectKey) error {
	return s.Receive(ctx, key)
}

// RefreshForReconcile reads the current object for this shard from external storage
// and updates the cache. The worker already holds the queue key.
func (s *StorageController[T]) RefreshObjectCache(ctx context.Context, key resource.ObjectKey) (T, bool, error) {
	item, found, err := s.getRefreshedObjectWithEnqueue(ctx, key, nil)
	if found && !s.owns(item) {
		var zero T
		return zero, false, nil
	}

	return item, found, err
}

func (s *StorageController[T]) getRefreshedObjectWithEnqueue(
	ctx context.Context,
	key resource.ObjectKey,
	enqueueFunc func(T) bool,
) (T, bool, error) {
	var zero T
	for {
		if err := ctx.Err(); err != nil {
			return zero, false, err
		}

		revision := s.memoryStorage.getRevision()
		item, found, err := s.externalStorage.Get(ctx, s.groupKind, key)
		if err != nil {
			return zero, false, fmt.Errorf("cannot refresh resource: %w", err)
		}
		// A delete event for A on this shard can find B on another shard.
		// A plain Get can return B to its caller. Only local GET results enter the cache.
		isResourceExistsForCloop := found && s.owns(item)
		needEnqueue := isResourceExistsForCloop && enqueueFunc != nil && enqueueFunc(item)
		if !s.memoryStorage.applyReadWithEnqueue(key, revision, item, isResourceExistsForCloop, needEnqueue) {
			continue
		}
		if !found {
			return zero, false, nil
		}

		return item, true, nil
	}
}

func (s *StorageController[T]) owns(item T) bool {
	owner, ok := any(item).(interface{ GetShardID() string })
	return !ok || owner.GetShardID() == "" || owner.GetShardID() == s.shardID
}

func (s *StorageController[T]) GetGroupKind() resource.GroupKind {
	return s.groupKind
}

func (s *StorageController[T]) Create(ctx context.Context, item T) error {
	item.SetResourceGroup(s.groupKind.Group)
	item.SetKind(s.groupKind.Kind)

	revision := s.memoryStorage.getRevision()
	if err := s.externalStorage.Create(ctx, item); err != nil {
		return fmt.Errorf("cannot create resource: %w", s.refreshOnConflict(ctx, item, err))
	}

	if s.memoryStorage.applyWrite(item, revision, true) {
		return nil
	}
	return s.refreshAfterWrite(ctx, item)
}

func (s *StorageController[T]) Get(ctx context.Context, key resource.ObjectKey) (T, bool, error) {
	if item, state := s.memoryStorage.Lookup(key); state == CacheHit {
		return item, true, nil
	}

	return s.getRefreshedObjectWithEnqueue(ctx, key, nil)
}

func (s *StorageController[T]) List(ctx context.Context, listOpts resource.ListOpts) (map[resource.ObjectKey]T, error) {
	result := map[resource.ObjectKey]T{}
	items, err := s.externalStorage.List(ctx, s.groupKind, listOpts)
	if err != nil {
		return nil, fmt.Errorf("cannot list resources: %w", err)
	}
	for _, item := range items {
		result[item.GetName()] = item
	}
	return result, nil
}

func (s *StorageController[T]) Update(ctx context.Context, item T) error {
	return s.update(ctx, item, s.externalStorage.Update)
}

func (s *StorageController[T]) UpdateStatus(ctx context.Context, item T) error {
	return s.update(ctx, item, s.externalStorage.UpdateStatus)
}

func (s *StorageController[T]) update(ctx context.Context, item T, send func(context.Context, T) error) error {
	item.SetResourceGroup(s.groupKind.Group)
	item.SetKind(s.groupKind.Kind)

	revision := s.memoryStorage.getRevision()
	finalizers, known := any(item).(interface{ GetFinalizers() []string })
	mayDelete := !known || len(finalizers.GetFinalizers()) == 0

	if err := send(ctx, item); err != nil {
		return fmt.Errorf("cannot update resource: %w", s.refreshOnConflict(ctx, item, err))
	}

	// Removing the last finalizer returns the row as it was before deletion.
	//
	//	PUT deleting A -> 2xx with A -> GET finds 404 or replacement B
	if mayDelete && item.GetDeletionTimestamp() != "" {
		return s.refreshAfterWrite(ctx, item)
	}
	if s.memoryStorage.applyWrite(item, revision, false) {
		return nil
	}
	return s.refreshAfterWrite(ctx, item)
}

func (s *StorageController[T]) refreshOnConflict(ctx context.Context, item T, err error) error {
	if !errors.Is(err, resource.ConflictError) {
		return err
	}

	key := item.GetName()
	retryKey := reconcileRetryKey{
		groupKind: s.groupKind,
		key:       key,
	}
	expectedID, ownKey := ctx.Value(retryKey).(int)
	if !ownKey {
		return errors.Join(err, s.refreshAfterWrite(ctx, item))
	}

	// Run schedules the retry when Reconcile returns the conflict. A new
	// object at the same name needs a pass even if the handler handles the error.
	//
	//	PUT A -> 409 -> GET A -> Run retries A with backoff
	//	PUT A -> 409 -> GET B -> enqueue B
	s.memoryStorage.requestEntryRefresh(key)
	_, _, refreshErr := s.getRefreshedObjectWithEnqueue(ctx, key, func(current T) bool {
		return expectedID == 0 || getObjectID(current) != expectedID
	})
	return errors.Join(err, refreshErr)
}

// A failed GET leaves the key marked so the next worker refreshes before reconciling.
//
//	PUT v1 -> 409 -> GET fails -> worker retries GET -> Reconcile(v2)
func (s *StorageController[T]) refreshAfterWrite(ctx context.Context, item T) error {
	s.memoryStorage.requestEntryRefresh(item.GetName())
	err := s.Receive(ctx, item.GetName())
	if err != nil {
		s.memoryStorage.Queue.addRateLimited(item)
	}
	return err
}

func (s *StorageController[T]) Delete(ctx context.Context, item resource.ObjectKey) error {
	err := s.externalStorage.Delete(ctx, s.groupKind, item)
	if err != nil {
		return fmt.Errorf("cannot delete resource: %w", err)
	}

	return nil
}

func (s *StorageController[T]) GetMemoryStorage() *MemoryStorage[T] {
	return s.memoryStorage
}
