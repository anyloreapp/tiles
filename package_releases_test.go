package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/protomaps/go-pmtiles/pmtiles"
)

type controlledReleaseStorage struct {
	mutex   sync.Mutex
	objects map[string][]byte
	started chan struct{}
	proceed chan struct{}
	reads   int
}

func (storage *controlledReleaseStorage) Read(ctx context.Context, key string, maximum int64) ([]byte, error) {
	storage.mutex.Lock()
	payload, exists := storage.objects[key]
	var proceed chan struct{}
	if key != "active.json" {
		storage.reads++
		proceed = storage.proceed
		if storage.started != nil {
			close(storage.started)
			storage.started = nil
		}
	}
	storage.mutex.Unlock()
	if proceed != nil {
		select {
		case <-proceed:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	if !exists {
		return nil, errReleaseNotFound
	}
	return payload, nil
}

func (storage *controlledReleaseStorage) Verify(context.Context, packageDefinition) (pmtiles.HeaderV3, error) {
	return pmtiles.HeaderV3{}, errors.New("unexpected archive")
}

func memoryReleaseStorage(t *testing.T, identifier string) *controlledReleaseStorage {
	payload := encodeCatalog(t, testPackageCatalog(identifier, "g5-15-15"))
	digest := sha256.Sum256(payload)
	pointer, _ := json.Marshal(activeReleasePointer{identifier, hex.EncodeToString(digest[:])})
	return &controlledReleaseStorage{objects: map[string][]byte{"active.json": pointer, "releases/" + identifier + ".json": payload}}
}

func TestReleaseLoadContinuesAfterHTTPTimeoutAndIsCoalesced(t *testing.T) {
	storage := memoryReleaseStorage(t, "release-a")
	started := make(chan struct{})
	storage.started = started
	storage.proceed = make(chan struct{})
	manager := newReleaseManager(storage, "active.json")
	defer manager.close()
	ctx, cancel := context.WithCancel(context.Background())
	completed := make(chan error, 1)
	go func() { _, err := manager.get(ctx, "release-a", ""); completed <- err }()
	<-started
	cancel()
	if err := <-completed; !errors.Is(err, context.Canceled) {
		t.Fatalf("request cancellation: %v", err)
	}
	close(storage.proceed)
	if _, err := manager.get(context.Background(), "release-a", ""); err != nil {
		t.Fatal(err)
	}
	storage.mutex.Lock()
	reads := storage.reads
	storage.mutex.Unlock()
	if reads != 1 {
		t.Fatalf("retried catalog read %d times", reads)
	}
}

func TestReleaseLoadHasIndependentDeadline(t *testing.T) {
	storage := memoryReleaseStorage(t, "release-a")
	storage.proceed = make(chan struct{})
	manager := newReleaseManager(storage, "active.json")
	defer manager.close()
	manager.loadTimeout = 20 * time.Millisecond
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	if _, err := manager.get(ctx, "release-a", ""); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("load deadline: %v", err)
	}
}

func TestSupersededPointerCannotActivateAfterSlowValidation(t *testing.T) {
	storage := memoryReleaseStorage(t, "release-a")
	started := make(chan struct{})
	storage.started = started
	storage.proceed = make(chan struct{})
	manager := newReleaseManager(storage, "active.json")
	defer manager.close()
	completed := make(chan error, 1)
	go func() { completed <- manager.refresh(context.Background()) }()
	<-started
	storage.mutex.Lock()
	storage.objects["active.json"] = []byte(`{"release":"release-b","catalog_sha256":"changed"}`)
	storage.mutex.Unlock()
	close(storage.proceed)
	if err := <-completed; err == nil || manager.current() != nil {
		t.Fatal("superseded pointer activated")
	}
}

func TestReleaseDigestMismatchDoesNotReplaceActive(t *testing.T) {
	storage := memoryReleaseStorage(t, "release-a")
	manager := newReleaseManager(storage, "active.json")
	defer manager.close()
	if err := manager.refresh(context.Background()); err != nil {
		t.Fatal(err)
	}
	previous := manager.current()
	for _, payload := range [][]byte{[]byte(`{"release":"release-a","catalog_sha256":"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"}`), []byte(`{"release":"release-b"}`)} {
		storage.objects["active.json"] = payload
		if err := manager.refresh(context.Background()); err == nil || manager.current() != previous {
			t.Fatal("invalid pointer replaced release")
		}
	}
}

func TestReleaseCacheIsBoundedAndEvictedCatalogReloads(t *testing.T) {
	storage := memoryReleaseStorage(t, "release-a")
	manager := newReleaseManager(storage, "active.json")
	defer manager.close()
	if err := manager.refresh(context.Background()); err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"release-b", "release-c", "release-d", "release-e", "release-f"} {
		storage.objects["releases/"+id+".json"] = encodeCatalog(t, testPackageCatalog(id, "g5-15-15"))
		if _, err := manager.get(context.Background(), id, ""); err != nil {
			t.Fatal(err)
		}
	}
	if len(manager.cached) > retainedReleaseCount || manager.cached["release-a"] == nil || manager.cached["release-b"] != nil {
		t.Fatal("invalid release cache retention")
	}
	storage.mutex.Lock()
	previous := storage.reads
	storage.mutex.Unlock()
	if _, err := manager.get(context.Background(), "release-b", ""); err != nil {
		t.Fatal(err)
	}
	storage.mutex.Lock()
	reads := storage.reads
	storage.mutex.Unlock()
	if reads != previous+1 {
		t.Fatal("historical catalog not reloaded")
	}
}
