package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"math"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/paulmach/orb"
	"github.com/paulmach/orb/encoding/mvt"
	"github.com/paulmach/orb/geojson"
	"github.com/paulmach/orb/maptile"
	"github.com/protomaps/go-pmtiles/pmtiles"
)

func pointerTo[T any](value T) *T { return &value }

func testPackageCatalog(identifier string, names ...string) *packageCatalog {
	fingerprint := strings.Repeat("a", 64)
	catalog := &packageCatalog{Schema: packageCatalogSchema, Status: "validated-candidate", Release: identifier,
		Layout: supportedPackageLayout, Compatibility: fingerprint, Engine: fingerprint, Coverage: names,
		Packages: make(map[string]packageDefinition)}
	for _, name := range append([]string{"overview"}, names...) {
		minimum, maximum := 8, 14
		column, row, _ := packageCoordinates(name)
		bounds := packageOwnershipBounds(column, row)
		if name == "overview" {
			minimum, maximum = 0, 7
			bounds = catalogBounds{-180, -85.0511287, 180, 85.0511287}
		}
		catalog.Packages[name] = packageDefinition{Package: name, Revision: identifier, SnapshotDate: "2026-11-09",
			Compatibility: fingerprint, Bounds: bounds, MinZoom: pointerTo(minimum), MaxZoom: pointerTo(maximum),
			TileCount: pointerTo(uint64(0)), Layers: []string{"building", "poi"}, Seams: make(map[string]packageSeam)}
	}
	for _, name := range names {
		for _, neighbor := range packageNeighbors(name) {
			if _, present := catalog.Packages[neighbor]; present {
				catalog.Packages[name].Seams[neighbor] = packageSeam{fingerprint, expectedSeamTiles(name, neighbor)}
			}
		}
	}
	return catalog
}

func encodeCatalog(t *testing.T, catalog *packageCatalog) []byte {
	t.Helper()
	payload, err := json.Marshal(catalog)
	if err != nil {
		t.Fatal(err)
	}
	return payload
}

func TestPackageCatalogValidation(t *testing.T) {
	for _, names := range [][]string{{"g5-15-15", "g5-16-15", "g5-16-16"}, {"g5-31-0", "g5-0-0", "g5-0-1"}, {"g5-0-31", "g5-1-31"}} {
		if _, err := decodePackageCatalog(encodeCatalog(t, testPackageCatalog("release-a", names...)), "release-a"); err != nil {
			t.Fatal(err)
		}
	}
	cases := map[string]func(*packageCatalog){
		"layout":             func(c *packageCatalog) { c.Layout.GridZoom = 6 },
		"duplicate coverage": func(c *packageCatalog) { c.Coverage[1] = c.Coverage[0] },
		"missing package":    func(c *packageCatalog) { delete(c.Packages, "g5-15-15") },
		"bounds":             func(c *packageCatalog) { p := c.Packages["g5-15-15"]; p.Bounds[0]++; c.Packages[p.Package] = p },
		"missing zoom":       func(c *packageCatalog) { p := c.Packages["overview"]; p.MinZoom = nil; c.Packages[p.Package] = p },
		"profile":            func(c *packageCatalog) { c.Compatibility = strings.Repeat("b", 64) },
		"date": func(c *packageCatalog) {
			p := c.Packages["overview"]
			p.SnapshotDate = "today"
			c.Packages[p.Package] = p
		},
		"mismatched seams": func(c *packageCatalog) {
			c.Packages["g5-15-15"].Seams["g5-16-15"] = packageSeam{strings.Repeat("b", 64), 4176}
		},
		"missing seams": func(c *packageCatalog) { delete(c.Packages["g5-15-15"].Seams, "g5-16-15") },
		"false seam count": func(c *packageCatalog) {
			for _, p := range c.Packages {
				for n, seam := range p.Seams {
					seam.Tiles = 1
					p.Seams[n] = seam
				}
			}
		},
		"traversal": func(c *packageCatalog) {
			p := c.Packages["overview"]
			p.TileCount = pointerTo(uint64(1))
			p.Archive = &packageArchive{"../secret.pmtiles", strings.Repeat("a", 64), 200}
			c.Packages[p.Package] = p
		},
	}
	for name, modify := range cases {
		t.Run(name, func(t *testing.T) {
			catalog := testPackageCatalog("release-a", "g5-15-15", "g5-16-15")
			modify(catalog)
			if _, err := decodePackageCatalog(encodeCatalog(t, catalog), "release-a"); err == nil {
				t.Fatal("accepted invalid catalog")
			}
		})
	}
	payload := encodeCatalog(t, testPackageCatalog("release-a", "g5-15-15"))
	for _, invalid := range [][]byte{
		bytes.Replace(payload, []byte(`"release":"release-a"`), []byte(`"release":"other","release":"release-a"`), 1),
		bytes.Replace(payload, []byte(`[-180,-85.0511287,180,85.0511287]`), []byte(`[null,-85.0511287,180,85.0511287]`), 1),
		append(append([]byte{}, payload...), []byte(` {}`)...),
	} {
		if _, err := decodePackageCatalog(invalid, "release-a"); err == nil {
			t.Fatal("accepted ambiguous JSON")
		}
	}
}

// Real, small PMTiles files exercise the pinned go-pmtiles reader and local
// storage verifier together, including sparse zooms and nested object keys.
func writeTestPackage(t *testing.T, directory string, catalog *packageCatalog, name, revision string, tile maptile.Tile, payload []byte) {
	t.Helper()
	definition := catalog.Packages[name]
	definition.Revision = revision
	definition.TileCount = pointerTo(uint64(1))
	root := pmtiles.SerializeEntries([]pmtiles.EntryV3{{TileID: pmtiles.ZxyToID(uint8(tile.Z), tile.X, tile.Y), Offset: 0, Length: uint32(len(payload)), RunLength: 1}}, pmtiles.Gzip)
	metadata, err := pmtiles.SerializeMetadata(map[string]interface{}{"vector_layers": []map[string]interface{}{{"id": "building", "fields": map[string]string{}}}}, pmtiles.Gzip)
	if err != nil {
		t.Fatal(err)
	}
	header := pmtiles.HeaderV3{SpecVersion: 3, RootOffset: 127, RootLength: uint64(len(root)), MetadataOffset: 16384, MetadataLength: uint64(len(metadata)),
		LeafDirectoryOffset: 16384 + uint64(len(metadata)), TileDataOffset: 16384 + uint64(len(metadata)), TileDataLength: uint64(len(payload)),
		AddressedTilesCount: 1, TileEntriesCount: 1, TileContentsCount: 1, Clustered: true,
		InternalCompression: pmtiles.Gzip, TileCompression: pmtiles.Gzip, TileType: pmtiles.Mvt,
		MinZoom: uint8(tile.Z), MaxZoom: uint8(tile.Z), CenterZoom: uint8(tile.Z),
		MinLonE7: int32(math.Round(definition.Bounds[0] * 1e7)), MinLatE7: int32(math.Round(definition.Bounds[1] * 1e7)),
		MaxLonE7: int32(math.Round(definition.Bounds[2] * 1e7)), MaxLatE7: int32(math.Round(definition.Bounds[3] * 1e7))}
	archive := make([]byte, 16384)
	copy(archive, pmtiles.SerializeHeader(header))
	copy(archive[127:], root)
	archive = append(archive, metadata...)
	archive = append(archive, payload...)
	digest := sha256.Sum256(archive)
	key := "packages/" + revision + "/" + name + ".pmtiles"
	path := filepath.Join(directory, filepath.FromSlash(key))
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, archive, 0600); err != nil {
		t.Fatal(err)
	}
	definition.Archive = &packageArchive{key, hex.EncodeToString(digest[:]), int64(len(archive))}
	catalog.Packages[name] = definition
}

func writeTestCatalog(t *testing.T, directory string, catalog *packageCatalog, activate bool) {
	t.Helper()
	payload := encodeCatalog(t, catalog)
	path := filepath.Join(directory, "releases", catalog.Release+".json")
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, payload, 0600); err != nil {
		t.Fatal(err)
	}
	if activate {
		activateTestRelease(t, directory, catalog.Release, payload)
	}
}

func activateTestRelease(t *testing.T, directory, identifier string, payload []byte) {
	t.Helper()
	digest := sha256.Sum256(payload)
	pointer, _ := json.Marshal(activeReleasePointer{identifier, hex.EncodeToString(digest[:])})
	if err := os.WriteFile(filepath.Join(directory, "active.json"), pointer, 0600); err != nil {
		t.Fatal(err)
	}
}

func testPackagePayload(t *testing.T, tile maptile.Tile, geometry orb.Geometry, name string) []byte {
	t.Helper()
	feature := geojson.NewFeature(geometry)
	feature.ID = uint64(1232)
	feature.Properties["source_key"] = "osm:way:123"
	feature.Properties["name"] = name
	layers := mvt.NewLayers(map[string]*geojson.FeatureCollection{"building": {Features: []*geojson.Feature{feature}}})
	layers.ProjectToTile(tile)
	data, err := mvt.MarshalGzipped(layers)
	if err != nil {
		t.Fatal(err)
	}
	return data
}

func requestPackage(t *testing.T, handler http.Handler, method, path string) *httptest.ResponseRecorder {
	t.Helper()
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, httptest.NewRequest(method, path, nil))
	return response
}

func TestPackageServiceRealArchivesAndPartialUpdate(t *testing.T) {
	directory := t.TempDir()
	leftTile, rightTile := maptile.At(orb.Point{-0.0002, 1}, 14), maptile.At(orb.Point{0.0002, 1}, 14)
	leftData := testPackagePayload(t, leftTile, orb.LineString{{-0.0005, 1}, {0, 1}}, "old")
	rightData := testPackagePayload(t, rightTile, orb.LineString{{0, 1}, {0.0005, 1}}, "old")
	catalog := testPackageCatalog("release-a", "g5-15-15", "g5-16-15")
	writeTestPackage(t, directory, catalog, "g5-15-15", "release-a", leftTile, leftData)
	writeTestPackage(t, directory, catalog, "g5-16-15", "release-a", rightTile, rightData)
	writeTestPackage(t, directory, catalog, "overview", "release-a", maptile.Tile{Z: 0}, leftData)
	writeTestCatalog(t, directory, catalog, true)
	storage, err := openReleaseStorage(context.Background(), "file://"+directory)
	if err != nil {
		t.Fatal(err)
	}
	defer storage.bucket.Close()
	manager := newReleaseManager(storage, "active.json")
	if err := manager.refresh(context.Background()); err != nil {
		t.Fatal(err)
	}
	backend := testArchiveServer(t, pmtiles.NewFileBucket(directory), defaultRequestTimeout)
	service := &packageService{releases: manager, tiles: backend, publicURL: "https://example.test/tiles"}
	handler := newApplicationHandler(backend, nil, map[string]string{"siberia": "world"}, regionCatalog{}, service, time.Second, 4)
	path := fmt.Sprintf("/tiles/world/release-a/14/%d/%d.mvt", leftTile.X, leftTile.Y)
	response := requestPackage(t, handler, "GET", path)
	if response.Code != 200 || !bytes.Equal(response.Body.Bytes(), leftData) || response.Header().Get("Content-Encoding") != "gzip" {
		t.Fatalf("real tile: %d %s", response.Code, response.Body.String())
	}
	if !strings.Contains(response.Header().Get("Cache-Control"), "immutable") {
		t.Fatal("unpinned cache")
	}
	conditional := httptest.NewRequest("GET", path, nil)
	conditional.Header.Set("If-None-Match", response.Header().Get("ETag"))
	revalidated := httptest.NewRecorder()
	handler.ServeHTTP(revalidated, conditional)
	if revalidated.Code != 304 {
		t.Fatalf("ETag: %d", revalidated.Code)
	}
	if response := requestPackage(t, handler, "HEAD", path); response.Code != 200 || response.Body.Len() != 0 {
		t.Fatal("invalid HEAD")
	}
	for _, path := range []string{"/tiles/world/release-a/8/127/127", "/tiles/world/release-a/14/0/0", "/tiles/world/release-a/14/8191/8000"} {
		if response := requestPackage(t, handler, "GET", path); response.Code != 204 {
			t.Fatalf("empty tile %s: %d %s", path, response.Code, response.Body.String())
		}
	}
	if response := requestPackage(t, handler, "GET", "/tiles/world/release-a/0/0/0"); response.Code != 200 {
		t.Fatalf("overview: %d", response.Code)
	}
	for _, path := range []string{"/tiles/world/", "/tiles/world/release-a/15/0/0", "/tiles/world/14/16384/0", "/tiles/packages/release-a/g5-15-15.pmtiles"} {
		if response := requestPackage(t, handler, "GET", path); response.Code != 404 {
			t.Fatalf("invalid route %s: %d", path, response.Code)
		}
	}
	alias := requestPackage(t, handler, "GET", "/tiles/siberia")
	if alias.Code != 200 || !strings.Contains(alias.Body.String(), "/world/release-a/{z}") || alias.Header().Get("Cache-Control") != "no-cache" {
		t.Fatalf("alias metadata: %s", alias.Body.String())
	}
	if unversioned := requestPackage(t, handler, "GET", "/tiles/siberia/14/8191/8146"); unversioned.Code != 404 {
		t.Fatalf("unversioned package tile should return 404, got %d", unversioned.Code)
	}
	query := "/objects/nearby?latitude=1&longitude=0&radius=200"
	if response := requestPackage(t, handler, "GET", query); response.Code != 400 {
		t.Fatal("unpinned search accepted")
	}
	response = requestPackage(t, handler, "GET", query+"&release=release-a")
	var objects nearbyResponse
	if err := json.Unmarshal(response.Body.Bytes(), &objects); err != nil {
		t.Fatalf("nearby %d: %s", response.Code, response.Body.String())
	}
	if len(objects.Objects) != 1 || objects.Release != "release-a" || objects.Objects[0].Revision != "release-a" {
		t.Fatalf("nearby: %+v", objects)
	}
	if parts, ok := objects.Objects[0].Feature.Geometry.(orb.Collection); !ok || len(parts) != 2 {
		t.Fatalf("lost boundary fragment: %v", objects.Objects[0].Feature.Geometry)
	}
	// Only the right-hand archive is rebuilt. The left reference stays unchanged.
	catalog.Release = "release-b"
	newData := testPackagePayload(t, rightTile, orb.LineString{{0, 1}, {0.0005, 1}}, "new")
	writeTestPackage(t, directory, catalog, "g5-16-15", "release-b", rightTile, newData)
	writeTestCatalog(t, directory, catalog, true)
	if err := manager.refresh(context.Background()); err != nil {
		t.Fatal(err)
	}
	oldPath := fmt.Sprintf("/tiles/world/release-a/14/%d/%d", rightTile.X, rightTile.Y)
	newPath := strings.Replace(oldPath, "release-a", "release-b", 1)
	if response := requestPackage(t, handler, "GET", oldPath); !bytes.Equal(response.Body.Bytes(), rightData) {
		t.Fatal("old pinned tiles changed")
	}
	if response := requestPackage(t, handler, "GET", newPath); !bytes.Equal(response.Body.Bytes(), newData) {
		t.Fatalf("new archive not routed: %d", response.Code)
	}
	response = requestPackage(t, handler, "GET", query+"&release=release-b")
	if err := json.Unmarshal(response.Body.Bytes(), &objects); err != nil {
		t.Fatal(err)
	}
	if objects.Release != "release-b" || len(objects.Objects) != 1 {
		t.Fatalf("new nearby: %s", response.Body.String())
	}
	if parts, ok := objects.Objects[0].Feature.Geometry.(orb.Collection); !ok || len(parts) != 2 {
		t.Fatal("different archive dates prevented composition merge")
	}
	// A missing archive cannot be mistaken for empty coverage or activated.
	catalog.Release = "release-broken"
	definition := catalog.Packages["g5-16-15"]
	definition.Revision = "release-broken"
	copyArchive := *definition.Archive
	copyArchive.Key = "packages/release-broken/g5-16-15.pmtiles"
	definition.Archive = &copyArchive
	catalog.Packages[definition.Package] = definition
	writeTestCatalog(t, directory, catalog, true)
	if err := manager.refresh(context.Background()); err == nil || manager.current().catalog.Release != "release-b" {
		t.Fatal("broken release activated")
	}
	if response := requestPackage(t, handler, "GET", newPath); response.Code != 200 {
		t.Fatal("current release interrupted")
	}
	// Rollback and cold resolution of an old pinned release survive restarts.
	old, err := manager.get(context.Background(), "release-a", "")
	if err != nil {
		t.Fatal(err)
	}
	writeTestCatalog(t, directory, old.catalog, true)
	if err := manager.refresh(context.Background()); err != nil || manager.current().catalog.Release != "release-a" {
		t.Fatalf("rollback: %v", err)
	}
	cold := newReleaseManager(storage, "active.json")
	if _, err := cold.get(context.Background(), "release-b", ""); err != nil {
		t.Fatalf("cold historical release: %v", err)
	}
	// Deleting a referenced physical file produces a storage error, never 204.
	if err := os.Remove(filepath.Join(directory, "packages/release-b/g5-16-15.pmtiles")); err != nil {
		t.Fatal(err)
	}
	if response := requestPackage(t, handler, "GET", newPath); response.Code != 502 || response.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("missing archive: %d", response.Code)
	}
}

func TestPackageNearbyOwnershipAtDateLine(t *testing.T) {
	catalog := testPackageCatalog("release-a", "g5-0-15", "g5-31-15")
	for name, p := range catalog.Packages {
		p.Archive = &packageArchive{}
		catalog.Packages[name] = p
	}
	release := &packageRelease{catalog: catalog}
	plan, err := release.nearbyPlan(1, 179.9999, 250, map[string]bool{"building": true})
	if err != nil {
		t.Fatal(err)
	}
	seen := make(map[maptile.Tile]bool)
	if len(plan) != 2 {
		t.Fatalf("wrapped plan has %d regions", len(plan))
	}
	for _, group := range plan {
		for _, tile := range group.tiles {
			if seen[tile] {
				t.Fatal("duplicate tile read")
			}
			seen[tile] = true
			owner, _ := catalog.owner(uint8(tile.Z), tile.X, tile.Y)
			if owner.Package != group.entry.Name {
				t.Fatal("wrong owner")
			}
		}
	}
}

func TestConcurrentReleaseSwitches(t *testing.T) {
	directory := t.TempDir()
	first := testPackageCatalog("release-a", "g5-15-15")
	second := testPackageCatalog("release-b", "g5-15-15")
	writeTestCatalog(t, directory, first, true)
	writeTestCatalog(t, directory, second, false)
	storage, err := openReleaseStorage(context.Background(), "file://"+directory)
	if err != nil {
		t.Fatal(err)
	}
	defer storage.bucket.Close()
	manager := newReleaseManager(storage, "active.json")
	if err := manager.refresh(context.Background()); err != nil {
		t.Fatal(err)
	}
	var readers sync.WaitGroup
	for index := 0; index < 8; index++ {
		readers.Add(1)
		go func() {
			defer readers.Done()
			for count := 0; count < 30; count++ {
				for _, id := range []string{"release-a", "release-b"} {
					release, err := manager.get(context.Background(), id, "")
					if err != nil || release.catalog.Release != id {
						t.Errorf("pinned read: %v", err)
						return
					}
				}
				if manager.current() == nil {
					t.Error("lost active release")
				}
			}
		}()
	}
	for count := 0; count < 6; count++ {
		next := first
		if count%2 == 0 {
			next = second
		}
		// Published catalogs are immutable. Switch only the active pointer.
		activateTestRelease(t, directory, next.Release, encodeCatalog(t, next))
		if err := manager.refresh(context.Background()); err != nil {
			t.Fatal(err)
		}
	}
	readers.Wait()
}

func TestPackageConfiguration(t *testing.T) {
	t.Setenv("TILE_BUCKET_URL", "file:///data")
	t.Setenv("TILE_PUBLIC_URL", "https://example.test/tiles")
	t.Setenv("TILE_ACTIVE_RELEASE_KEY", "active.json")
	t.Setenv("TILE_ARCHIVES", "")
	t.Setenv("TILE_PREFIX", "")
	t.Setenv("TILE_ALIASES", "siberia=world")
	t.Setenv("TILE_RELEASE_POLL_INTERVAL", "1s")
	if config, err := loadConfiguration(); err != nil || len(config.archives) != 0 || config.aliases["siberia"] != "world" {
		t.Fatalf("package configuration: %+v %v", config, err)
	}
	for key, value := range map[string]string{"TILE_PREFIX": "old", "TILE_ACTIVE_RELEASE_KEY": "../active.json", "TILE_ARCHIVES": "world", "TILE_RELEASE_POLL_INTERVAL": "0s"} {
		t.Run(key, func(t *testing.T) {
			t.Setenv(key, value)
			if _, err := loadConfiguration(); err == nil {
				t.Fatal("invalid configuration accepted")
			}
		})
	}
}

func TestActivationRechecksSharedArchive(testCase *testing.T) {
	directory := testCase.TempDir()
	first := testPackageCatalog("release-a", "g5-16-15")
	tile := maptile.At(orb.Point{1, 1}, 14)
	writeTestPackage(testCase, directory, first, "g5-16-15", "release-a", tile, testPackagePayload(testCase, tile, orb.Point{1, 1}, "shared"))
	writeTestCatalog(testCase, directory, first, true)
	storage, operationError := openReleaseStorage(testCase.Context(), "file://"+directory)
	if operationError != nil {
		testCase.Fatal(operationError)
	}
	defer storage.bucket.Close()
	manager := newReleaseManager(storage, "active.json")
	defer manager.close()
	if operationError := manager.refresh(testCase.Context()); operationError != nil {
		testCase.Fatal(operationError)
	}
	second := testPackageCatalog("release-b", "g5-16-15")
	second.Packages["g5-16-15"] = first.Packages["g5-16-15"]
	writeTestCatalog(testCase, directory, second, true)
	path := filepath.Join(directory, first.Packages["g5-16-15"].Archive.Key)
	if operationError := os.Rename(path, path+".offline"); operationError != nil {
		testCase.Fatal(operationError)
	}
	expectRejection := func() {
		testCase.Helper()
		if operationError := manager.refresh(testCase.Context()); operationError == nil || manager.current().catalog.Release != "release-a" {
			testCase.Fatal("activated unavailable release")
		}
	}
	expectRejection()
	if operationError := os.Rename(path+".offline", path); operationError != nil {
		testCase.Fatal(operationError)
	}
	if _, operationError := manager.get(testCase.Context(), "release-b", ""); operationError != nil {
		testCase.Fatal(operationError)
	}
	if operationError := os.Rename(path, path+".offline"); operationError != nil {
		testCase.Fatal(operationError)
	}
	expectRejection()
	if operationError := os.Rename(path+".offline", path); operationError != nil {
		testCase.Fatal(operationError)
	}
	if operationError := manager.refresh(testCase.Context()); operationError != nil || manager.current().catalog.Release != "release-b" {
		testCase.Fatalf("recovery: %v", operationError)
	}
}

func TestSharedCatalogContract(testCase *testing.T) {
	payload, operationError := os.ReadFile("testdata/catalog_contract.json")
	if operationError != nil {
		testCase.Fatal(operationError)
	}
	var contract struct {
		Catalog json.RawMessage
		Cases   []struct {
			Name     string
			Path     []string
			Value    any
			Accepted bool
		}
	}
	if operationError := json.Unmarshal(payload, &contract); operationError != nil {
		testCase.Fatal(operationError)
	}
	for _, example := range contract.Cases {
		testCase.Run(example.Name, func(testCase *testing.T) {
			var catalog map[string]any
			if operationError := json.Unmarshal(contract.Catalog, &catalog); operationError != nil {
				testCase.Fatal(operationError)
			}
			current := catalog
			for _, field := range example.Path[:len(example.Path)-1] {
				current = current[field].(map[string]any)
			}
			current[example.Path[len(example.Path)-1]] = example.Value
			candidate, operationError := json.Marshal(catalog)
			if operationError != nil {
				testCase.Fatal(operationError)
			}
			if _, operationError := decodePackageCatalog(candidate, "old"); (operationError == nil) != example.Accepted {
				testCase.Fatalf("accepted=%t, error=%v", example.Accepted, operationError)
			}
		})
	}
}
