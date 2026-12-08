package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"sync"
	"sync/atomic"
	"time"

	"github.com/protomaps/go-pmtiles/pmtiles"
	"golang.org/x/sync/errgroup"
)

const retainedReleaseCount = 4
const releaseLoadTimeout = 2 * time.Minute

type activeReleasePointer struct {
	Release       string `json:"release"`
	CatalogSHA256 string `json:"catalog_sha256"`
}

type packageRelease struct {
	catalog *packageCatalog
	sha256  string
	headers map[string]pmtiles.HeaderV3
}

type releaseManager struct {
	storage     releaseStorage
	activeKey   string
	active      atomic.Pointer[packageRelease]
	context     context.Context
	cancel      context.CancelFunc
	loadTimeout time.Duration
	pending     *pendingRelease
	mutex       sync.Mutex
	cached      map[string]*packageRelease
	order       []string
}

type pendingRelease struct {
	identifier string
	done       chan struct{}
	release    *packageRelease
	err        error
}

func newReleaseManager(storage releaseStorage, activeKey string) *releaseManager {
	ctx, cancel := context.WithCancel(context.Background())
	return &releaseManager{storage: storage, activeKey: activeKey, context: ctx, cancel: cancel, loadTimeout: releaseLoadTimeout, cached: make(map[string]*packageRelease)}
}

func (manager *releaseManager) close() {
	manager.mutex.Lock()
	manager.cancel()
	pending := manager.pending
	manager.mutex.Unlock()
	if pending != nil {
		<-pending.done
	}
}

func (manager *releaseManager) current() *packageRelease { return manager.active.Load() }

func (manager *releaseManager) cachedRelease(identifier string, expected string) (*packageRelease, error) {
	if release := manager.current(); release != nil && release.catalog.Release == identifier {
		if expected != "" && release.sha256 != expected {
			return nil, errors.New("immutable catalog digest changed")
		}
		return release, nil
	}
	manager.mutex.Lock()
	defer manager.mutex.Unlock()
	release := manager.cached[identifier]
	if release != nil && expected != "" && release.sha256 != expected {
		return nil, errors.New("immutable catalog digest changed")
	}
	if release != nil {
		for index, name := range manager.order {
			if name == identifier {
				manager.order = append(manager.order[:index], manager.order[index+1:]...)
				break
			}
		}
		manager.order = append(manager.order, identifier)
	}
	return release, nil
}

func (manager *releaseManager) get(ctx context.Context, identifier, expected string) (*packageRelease, error) {
	if !releaseNamePattern.MatchString(identifier) {
		return nil, errReleaseNotFound
	}
	for {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if release, err := manager.cachedRelease(identifier, expected); release != nil || err != nil {
			return release, err
		}
		manager.mutex.Lock()
		if err := manager.context.Err(); err != nil {
			manager.mutex.Unlock()
			return nil, err
		}
		pending := manager.pending
		if pending == nil {
			pending = &pendingRelease{identifier: identifier, done: make(chan struct{})}
			manager.pending = pending
			go func() {
				checkingContext, cancel := context.WithTimeout(manager.context, manager.loadTimeout)
				pending.release, pending.err = manager.load(checkingContext, identifier, expected)
				cancel()
				manager.mutex.Lock()
				manager.pending = nil
				close(pending.done)
				manager.mutex.Unlock()
			}()
		}
		manager.mutex.Unlock()
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-pending.done:
			if pending.identifier != identifier {
				continue
			}
			if pending.err != nil {
				return nil, pending.err
			}
			if expected != "" && pending.release.sha256 != expected {
				return nil, errors.New("catalog checksum differs from active pointer")
			}
			return pending.release, nil
		}
	}
}

// One shared load continues after an individual HTTP timeout. Its lifetime and
// concurrency are bounded independently; retries join it instead of restarting.
func (manager *releaseManager) load(ctx context.Context, identifier, expected string) (*packageRelease, error) {
	if release, err := manager.cachedRelease(identifier, expected); release != nil || err != nil {
		return release, err
	}
	contents, err := manager.storage.Read(ctx, "releases/"+identifier+".json", maximumCatalogBytes)
	if err != nil {
		return nil, err
	}
	digest := sha256.Sum256(contents)
	actual := hex.EncodeToString(digest[:])
	if expected != "" && expected != actual {
		return nil, errors.New("catalog checksum differs from active pointer")
	}
	catalog, err := decodePackageCatalog(contents, identifier)
	if err != nil {
		return nil, err
	}
	release := &packageRelease{catalog: catalog, sha256: actual, headers: make(map[string]pmtiles.HeaderV3)}
	previous := manager.cachedSnapshots()
	group, checkingContext := errgroup.WithContext(ctx)
	group.SetLimit(4)
	var headerMutex sync.Mutex
	for _, definition := range catalog.Packages {
		if definition.Archive == nil {
			continue
		}
		group.Go(func() error {
			if err := checkingContext.Err(); err != nil {
				return err
			}
			var header pmtiles.HeaderV3
			found := false
			for _, cached := range previous {
				old, exists := cached.catalog.Packages[definition.Package]
				if exists && old.Archive != nil && *old.Archive == *definition.Archive {
					header, found = cached.headers[definition.Archive.Key]
					if found {
						break
					}
				}
			}
			var err error
			if !found {
				header, err = manager.storage.Verify(checkingContext, definition)
			}
			if err == nil {
				err = validatePackageHeader(header, definition)
			}
			if err != nil {
				return fmt.Errorf("package %s: %w", definition.Package, err)
			}
			headerMutex.Lock()
			release.headers[definition.Archive.Key] = header
			headerMutex.Unlock()
			return nil
		})
	}
	if err := group.Wait(); err != nil {
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	manager.mutex.Lock()
	manager.cached[identifier] = release
	manager.order = append(manager.order, identifier)
	for len(manager.order) > retainedReleaseCount {
		index := 0
		if current := manager.current(); current != nil && manager.order[index] == current.catalog.Release {
			index++
		}
		delete(manager.cached, manager.order[index])
		manager.order = append(manager.order[:index], manager.order[index+1:]...)
	}
	manager.mutex.Unlock()
	return release, nil
}

func (manager *releaseManager) cachedSnapshots() []*packageRelease {
	manager.mutex.Lock()
	defer manager.mutex.Unlock()
	result := make([]*packageRelease, 0, len(manager.cached))
	for _, release := range manager.cached {
		result = append(result, release)
	}
	return result
}

func (manager *releaseManager) refresh(ctx context.Context) error {
	contents, err := manager.storage.Read(ctx, manager.activeKey, 4096)
	if err != nil {
		return err
	}
	if err := validateJSON(contents); err != nil {
		return err
	}
	var pointer activeReleasePointer
	if err := json.Unmarshal(contents, &pointer); err != nil {
		return err
	}
	if !releaseNamePattern.MatchString(pointer.Release) || !sha256Pattern.MatchString(pointer.CatalogSHA256) {
		return errors.New("invalid active release pointer")
	}
	release, err := manager.get(ctx, pointer.Release, pointer.CatalogSHA256)
	if err != nil {
		return err
	}
	// Validation may take time. Do not activate a candidate superseded while
	// its archives were being checked; the next poll will load the new pointer.
	latest, err := manager.storage.Read(ctx, manager.activeKey, 4096)
	if err != nil {
		return err
	}
	if !bytes.Equal(contents, latest) {
		return errors.New("active pointer changed during validation")
	}
	manager.active.Store(release)
	return nil
}

func (manager *releaseManager) poll(ctx context.Context, interval time.Duration, logger *log.Logger) {
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			previous := manager.current()
			checkingContext, cancel := context.WithTimeout(ctx, manager.loadTimeout)
			err := manager.refresh(checkingContext)
			cancel()
			if err != nil {
				logger.Printf("keeping active map release; refresh failed: %v", err)
			} else if previous != manager.current() {
				logger.Printf("activated map release %s", manager.current().catalog.Release)
			}
		}
	}
}
