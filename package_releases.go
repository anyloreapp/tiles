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

const (
	retainedReleaseCount     = 4
	releaseLoadTimeout       = 2 * time.Minute
	maxActivePointerBytes    = 4096
	archiveVerifyConcurrency = 4
)

var errCatalogDigestMismatch = errors.New("catalog checksum differs from active pointer")

type activeReleasePointer struct {
	Release       string `json:"release"`
	CatalogSHA256 string `json:"catalog_sha256"`
}

type packageRelease struct {
	catalog *packageCatalog
	sha256  string
	headers map[string]pmtiles.HeaderV3

	// Производные метаданные вычисляются один раз для неизменяемого выпуска.
	metadataOnce   sync.Once
	cachedRegions  regionCatalog
	regionsJSON    encodedJSON
	vectorLayers   []map[string]any
	tileJSONMutex  sync.RWMutex
	tileJSONKey    string
	tileJSONCached encodedJSON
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
	expected   string
	done       chan struct{}
	release    *packageRelease
	err        error
}

func newReleaseManager(storage releaseStorage, activeKey string) *releaseManager {
	managerContext, cancel := context.WithCancel(context.Background())
	return &releaseManager{
		storage:     storage,
		activeKey:   activeKey,
		context:     managerContext,
		cancel:      cancel,
		loadTimeout: releaseLoadTimeout,
		cached:      make(map[string]*packageRelease),
	}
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

func (manager *releaseManager) cachedReleaseLocked(identifier, expected string) (*packageRelease, error) {
	if release := manager.current(); release != nil && release.catalog.Release == identifier {
		if expected != "" && release.sha256 != expected {
			return nil, errors.New("immutable catalog digest changed")
		}
		return release, nil
	}
	release := manager.cached[identifier]
	if release == nil {
		return nil, nil
	}
	if expected != "" && release.sha256 != expected {
		return nil, errors.New("immutable catalog digest changed")
	}
	manager.touchOrderLocked(identifier)
	return release, nil
}

func (manager *releaseManager) touchOrderLocked(identifier string) {
	for index, name := range manager.order {
		if name == identifier {
			manager.order = append(manager.order[:index], manager.order[index+1:]...)
			break
		}
	}
	manager.order = append(manager.order, identifier)
}

func (manager *releaseManager) storeCachedLocked(identifier string, release *packageRelease) {
	manager.cached[identifier] = release
	manager.touchOrderLocked(identifier)
	for len(manager.order) > retainedReleaseCount {
		evictIndex := 0
		if current := manager.current(); current != nil && manager.order[evictIndex] == current.catalog.Release {
			if len(manager.order) == 1 {
				break
			}
			evictIndex = 1
		}
		delete(manager.cached, manager.order[evictIndex])
		manager.order = append(manager.order[:evictIndex], manager.order[evictIndex+1:]...)
	}
}

func (manager *releaseManager) activate(release *packageRelease) {
	manager.mutex.Lock()
	manager.active.Store(release)
	manager.storeCachedLocked(release.catalog.Release, release)
	manager.mutex.Unlock()
}

func (manager *releaseManager) get(requestContext context.Context, identifier, expected string) (*packageRelease, error) {
	if !isValidReleaseName(identifier) {
		return nil, errReleaseNotFound
	}
	for {
		if operationError := requestContext.Err(); operationError != nil {
			return nil, operationError
		}
		// Быстрый путь без блокировки для активного выпуска.
		if release := manager.current(); release != nil && release.catalog.Release == identifier {
			if expected != "" && release.sha256 != expected {
				return nil, errors.New("immutable catalog digest changed")
			}
			return release, nil
		}

		manager.mutex.Lock()
		if operationError := manager.context.Err(); operationError != nil {
			manager.mutex.Unlock()
			return nil, operationError
		}
		if release, cacheError := manager.cachedReleaseLocked(identifier, expected); release != nil || cacheError != nil {
			manager.mutex.Unlock()
			return release, cacheError
		}
		pending := manager.pending
		if pending == nil {
			pending = &pendingRelease{identifier: identifier, expected: expected, done: make(chan struct{})}
			manager.pending = pending
			loadTimeout := manager.loadTimeout
			go func() {
				checkingContext, cancel := context.WithTimeout(manager.context, loadTimeout)
				release, loadError := manager.load(checkingContext, identifier, expected)
				cancel()
				manager.mutex.Lock()
				if loadError == nil {
					manager.storeCachedLocked(identifier, release)
				}
				pending.release = release
				pending.err = loadError
				manager.pending = nil
				close(pending.done)
				manager.mutex.Unlock()
			}()
		}
		manager.mutex.Unlock()

		select {
		case <-requestContext.Done():
			return nil, requestContext.Err()
		case <-pending.done:
			if pending.identifier != identifier {
				continue
			}
			if pending.err != nil {
				// Ошибка несовпадения SHA-256 от некорректного active.json не должна ломать
				// независимый клиентский запрос по имени выпуска без expected.
				if pending.expected != expected && errors.Is(pending.err, errCatalogDigestMismatch) {
					continue
				}
				return nil, pending.err
			}
			if expected != "" && pending.release.sha256 != expected {
				return nil, errCatalogDigestMismatch
			}
			return pending.release, nil
		}
	}
}

// Одна общая фоновая загрузка переживает таймаут отдельного HTTP-запроса.
// Её срок жизни и параллелизм ограничены независимо; повторы подключаются к ней.
func (manager *releaseManager) load(loadContext context.Context, identifier, expected string) (*packageRelease, error) {
	contents, operationError := manager.storage.Read(loadContext, "releases/"+identifier+".json", maximumCatalogBytes)
	if operationError != nil {
		return nil, operationError
	}
	digest := sha256.Sum256(contents)
	actual := hex.EncodeToString(digest[:])
	if expected != "" && expected != actual {
		return nil, errCatalogDigestMismatch
	}
	catalog, operationError := decodePackageCatalog(contents, identifier)
	if operationError != nil {
		return nil, operationError
	}
	release := &packageRelease{
		catalog: catalog,
		sha256:  actual,
		headers: make(map[string]pmtiles.HeaderV3, len(catalog.Packages)),
	}
	previous := manager.cachedSnapshots()
	group, checkingContext := errgroup.WithContext(loadContext)
	group.SetLimit(archiveVerifyConcurrency)
	var headerMutex sync.Mutex
	for _, definition := range catalog.Packages {
		if definition.Archive == nil {
			continue
		}
		group.Go(func() error {
			if contextError := checkingContext.Err(); contextError != nil {
				return contextError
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
			var verifyError error
			if !found {
				header, verifyError = manager.storage.Verify(checkingContext, definition)
			}
			if verifyError == nil {
				verifyError = validatePackageHeader(header, definition)
			}
			if verifyError != nil {
				return fmt.Errorf("package %s: %w", definition.Package, verifyError)
			}
			headerMutex.Lock()
			release.headers[definition.Archive.Key] = header
			headerMutex.Unlock()
			return nil
		})
	}
	if operationError := group.Wait(); operationError != nil {
		return nil, operationError
	}
	if operationError := loadContext.Err(); operationError != nil {
		return nil, operationError
	}
	return release, nil
}

func (manager *releaseManager) cachedSnapshots() []*packageRelease {
	current := manager.current()
	manager.mutex.Lock()
	defer manager.mutex.Unlock()
	result := make([]*packageRelease, 0, len(manager.cached)+1)
	if current != nil {
		result = append(result, current)
	}
	for _, release := range manager.cached {
		if release != current {
			result = append(result, release)
		}
	}
	return result
}

func (manager *releaseManager) refresh(requestContext context.Context) error {
	contents, operationError := manager.storage.Read(requestContext, manager.activeKey, maxActivePointerBytes)
	if operationError != nil {
		return operationError
	}
	if operationError := validateJSON(contents); operationError != nil {
		return operationError
	}
	var pointer activeReleasePointer
	if operationError := json.Unmarshal(contents, &pointer); operationError != nil {
		return operationError
	}
	if !isValidReleaseName(pointer.Release) || !isValidSHA256Hex(pointer.CatalogSHA256) {
		return errors.New("invalid active release pointer")
	}
	// В установившемся режиме указатель не меняется: избегаем второго чтения active.json из хранилища.
	if current := manager.current(); current != nil && current.catalog.Release == pointer.Release {
		if current.sha256 != pointer.CatalogSHA256 {
			return errors.New("immutable catalog digest changed")
		}
		return nil
	}
	release, operationError := manager.get(requestContext, pointer.Release, pointer.CatalogSHA256)
	if operationError != nil {
		return operationError
	}
	// Проверка архивов может быть долгой: не активируем выпуск, который успели заменить.
	latest, operationError := manager.storage.Read(requestContext, manager.activeKey, maxActivePointerBytes)
	if operationError != nil {
		return operationError
	}
	if !bytes.Equal(contents, latest) {
		return errors.New("active pointer changed during validation")
	}
	manager.activate(release)
	return nil
}

func (manager *releaseManager) poll(pollContext context.Context, interval time.Duration, logger *log.Logger) {
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-pollContext.Done():
			return
		case <-ticker.C:
			previous := manager.current()
			checkingContext, cancel := context.WithTimeout(pollContext, manager.loadTimeout)
			operationError := manager.refresh(checkingContext)
			cancel()
			if pollContext.Err() != nil {
				return
			}
			if operationError != nil {
				logger.Printf("keeping active map release; refresh failed: %v", operationError)
			} else if current := manager.current(); current != nil && previous != current {
				logger.Printf("activated map release %s", current.catalog.Release)
			}
		}
	}
}
