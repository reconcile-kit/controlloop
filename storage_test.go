package controlloop

import (
	"errors"
	"testing"
)

func TestMemoryStorageWritesCopyInput(t *testing.T) {
	tests := []struct {
		name  string
		seed  bool
		write func(*MemoryStorage[*cacheRaceResource], *cacheRaceResource) error
	}{
		{
			name: "Add",
			write: func(store *MemoryStorage[*cacheRaceResource], item *cacheRaceResource) error {
				store.Add(item)
				return nil
			},
		},
		{
			name: "AddWithoutRequeue",
			write: func(store *MemoryStorage[*cacheRaceResource], item *cacheRaceResource) error {
				store.AddWithoutRequeue(item)
				return nil
			},
		},
		{
			name:  "Update",
			seed:  true,
			write: (*MemoryStorage[*cacheRaceResource]).Update,
		},
		{
			name:  "UpdateWithoutRequeue",
			seed:  true,
			write: (*MemoryStorage[*cacheRaceResource]).UpdateWithoutRequeue,
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			store := NewMemoryStorage[*cacheRaceResource]()
			t.Cleanup(store.Queue.queue.ShutDown)
			item := cacheRaceObject(41, 1)
			item.Spec = "stored"
			if test.seed {
				store.AddWithoutRequeue(cacheRaceObject(41, 1))
			}

			if err := test.write(store, item); err != nil {
				t.Fatal(err)
			}
			item.Spec = "changed by caller"
			item.Finalizers[0] = "changed by caller"

			got, found := store.Get(item.GetName())
			if !found {
				t.Fatal("stored object is missing")
			}
			if got.Spec != "stored" {
				t.Fatalf("stored spec = %q, want %q", got.Spec, "stored")
			}
			if len(got.Finalizers) != 1 || got.Finalizers[0] != "cleanup" {
				t.Fatalf("stored finalizers = %v, want [cleanup]", got.Finalizers)
			}
		})
	}
}

func TestMemoryStorageUpdateRejectsStaleGeneration(t *testing.T) {
	store := NewMemoryStorage[*cacheRaceResource]()
	t.Cleanup(store.Queue.queue.ShutDown)
	item := cacheRaceObject(41, 1)
	store.AddWithoutRequeue(item)
	first, firstFound := store.Get(item.GetName())
	second, secondFound := store.Get(item.GetName())
	if !firstFound || !secondFound {
		t.Fatal("stored object is missing")
	}
	first.Spec = "first update"
	second.Spec = "stale update"

	if err := store.Update(first); err != nil {
		t.Fatal(err)
	}
	if err := store.Update(second); !errors.Is(err, AlreadyUpdated) {
		t.Fatalf("stale update error = %v, want %v", err, AlreadyUpdated)
	}

	got, found := store.Get(item.GetName())
	if !found {
		t.Fatal("updated object is missing")
	}
	if got.Spec != "first update" {
		t.Fatalf("stored spec = %q, want %q", got.Spec, "first update")
	}
	if first.GetGeneration() != 1 || got.GetGeneration() != 1 {
		t.Fatalf("caller generation = %d, stored generation = %d, want 1 for both", first.GetGeneration(), got.GetGeneration())
	}
	if second.GetGeneration() != 0 {
		t.Fatalf("stale caller generation = %d, want 0", second.GetGeneration())
	}
}
