package main

import (
	"context"
	"encoding/json"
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
	"github.com/paulmach/orb/planar"
	"github.com/protomaps/go-pmtiles/pmtiles"
)

func TestWildcardCORSSetsHeaderWithoutOriginHeader(testCase *testing.T) {
	base := newHandler(&recordingTileServer{}, []string{"siberia"}, nil, regionCatalog{})
	handler := withCORS(base, []string{"*"})

	// Запрос без Origin (например прогрев CDN или curl) обязан получить ACAO: *,
	// чтобы прокси без Vary: Origin не закэшировал ответ без CORS.
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/tiles/catalog", nil))
	if response.Code != http.StatusOK {
		testCase.Fatalf("status=%d, want 200", response.Code)
	}
	if response.Header().Get("Access-Control-Allow-Origin") != "*" {
		testCase.Fatalf("missing wildcard ACAO without Origin header: %v", response.Header())
	}
	if response.Header().Get("Vary") != "" {
		testCase.Fatalf("unexpected Vary header for wildcard CORS: %q", response.Header().Get("Vary"))
	}

	// Preflight OPTIONS без Origin по-прежнему отклоняется.
	preflight := httptest.NewRecorder()
	handler.ServeHTTP(preflight, httptest.NewRequest(http.MethodOptions, "/tiles/catalog", nil))
	if preflight.Code != http.StatusForbidden {
		testCase.Fatalf("OPTIONS without Origin status=%d, want 403", preflight.Code)
	}
}

func TestCatalogEndpointHandlesNilActiveReleaseAndEmptyArchives(testCase *testing.T) {
	// Режим именованных архивов с пустым списком должен возвращать [], а не null, плюс ETag/304.
	archiveHandler := newHandler(&recordingTileServer{}, nil, nil, regionCatalog{})
	response := httptest.NewRecorder()
	archiveHandler.ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/tiles/catalog", nil))
	if response.Code != http.StatusOK || strings.TrimSpace(response.Body.String()) != `{"tiles":[]}` {
		testCase.Fatalf("unexpected empty catalog: %d %q", response.Code, response.Body.String())
	}
	etag := response.Header().Get("ETag")
	if etag == "" || response.Header().Get("Cache-Control") != "no-cache" {
		testCase.Fatalf("missing cache headers on catalog: %v", response.Header())
	}
	revalidated := httptest.NewRecorder()
	conditional := httptest.NewRequest(http.MethodGet, "/tiles/catalog", nil)
	conditional.Header.Set("If-None-Match", etag)
	archiveHandler.ServeHTTP(revalidated, conditional)
	if revalidated.Code != http.StatusNotModified {
		testCase.Fatalf("conditional catalog status=%d, want 304", revalidated.Code)
	}

	// Пакетный режим до загрузки активного выпуска должен отдавать 503 без паники.
	storage := memoryReleaseStorage(testCase, "release-a")
	manager := newReleaseManager(storage, "active.json")
	defer manager.close()
	service := &packageService{releases: manager, publicURL: "https://example.test/tiles"}
	packageHandler := newApplicationHandler(&recordingTileServer{}, nil, nil, regionCatalog{}, service, time.Second, 2)
	unready := httptest.NewRecorder()
	packageHandler.ServeHTTP(unready, httptest.NewRequest(http.MethodGet, "/tiles/catalog", nil))
	if unready.Code != http.StatusServiceUnavailable || unready.Header().Get("Cache-Control") != "no-store" {
		testCase.Fatalf("unready package catalog: %d %v", unready.Code, unready.Header())
	}

	// После загрузки выпуска /tiles/catalog и /regions работают с ETag и 304.
	if operationError := manager.refresh(context.Background()); operationError != nil {
		testCase.Fatal(operationError)
	}
	ready := httptest.NewRecorder()
	packageHandler.ServeHTTP(ready, httptest.NewRequest(http.MethodGet, "/tiles/catalog", nil))
	if ready.Code != http.StatusOK || !strings.Contains(ready.Body.String(), `"release":"release-a"`) {
		testCase.Fatalf("ready package catalog: %d %s", ready.Code, ready.Body.String())
	}
	regionsResponse := httptest.NewRecorder()
	packageHandler.ServeHTTP(regionsResponse, httptest.NewRequest(http.MethodGet, "/regions", nil))
	if regionsResponse.Code != http.StatusOK || regionsResponse.Header().Get("Cache-Control") != "no-cache" || regionsResponse.Header().Get("X-Map-Release") != "release-a" {
		testCase.Fatalf("package regions: %d %v", regionsResponse.Code, regionsResponse.Header())
	}
	pinnedRegions := httptest.NewRecorder()
	packageHandler.ServeHTTP(pinnedRegions, httptest.NewRequest(http.MethodGet, "/regions?release=release-a", nil))
	if pinnedRegions.Code != http.StatusOK || !strings.Contains(pinnedRegions.Header().Get("Cache-Control"), "immutable") {
		testCase.Fatalf("pinned package regions: %d %v", pinnedRegions.Code, pinnedRegions.Header())
	}
}

func TestInvalidPackageRoutesDoNotConsumeConcurrencySlot(testCase *testing.T) {
	storage := memoryReleaseStorage(testCase, "release-a")
	manager := newReleaseManager(storage, "active.json")
	defer manager.close()
	if operationError := manager.refresh(context.Background()); operationError != nil {
		testCase.Fatal(operationError)
	}
	blocking := &waitingTileServer{
		entered:   make(chan struct{}, 1),
		released:  make(chan struct{}),
		cancelled: make(chan struct{}, 1),
	}
	defer close(blocking.released)
	service := &packageService{releases: manager, publicURL: "https://example.test/tiles"}
	handler := newApplicationHandler(blocking, []string{"siberia"}, map[string]string{"alias": "world"}, regionCatalog{}, service, 50*time.Millisecond, 1)

	done := make(chan struct{})
	go func() {
		defer close(done)
		handler.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/tiles/siberia", nil))
	}()
	<-blocking.entered

	// Занятый единственный слот не должен превращать синтаксический 404 в 503.
	for _, invalidPath := range []string{"/tiles/world/", "/tiles/world/UPPER", "/tiles/world/release-a/15/0/0", "/tiles/alias/14/0/0"} {
		recorder := httptest.NewRecorder()
		handler.ServeHTTP(recorder, httptest.NewRequest(http.MethodGet, invalidPath, nil))
		if recorder.Code != http.StatusNotFound {
			testCase.Fatalf("invalid path %s under saturation returned %d, want 404", invalidPath, recorder.Code)
		}
	}

	// Валидный запрос, которому требуется слот, мгновенно получает 503 с Retry-After и no-store.
	busy := httptest.NewRecorder()
	handler.ServeHTTP(busy, httptest.NewRequest(http.MethodGet, "/tiles/world", nil))
	if busy.Code != http.StatusServiceUnavailable || busy.Header().Get("Retry-After") != "1" || busy.Header().Get("Cache-Control") != "no-store" {
		testCase.Fatalf("busy response: %d %v", busy.Code, busy.Header())
	}
	<-done
}

func TestConfigurationValidationRejectsCredentialsForceQueryAndEmptyAliases(testCase *testing.T) {
	testCase.Setenv("TILE_BUCKET_URL", "file:///data")
	testCase.Setenv("TILE_PUBLIC_URL", "https://tiles.example.com/tiles")
	testCase.Setenv("TILE_ARCHIVES", "siberia")

	for _, invalidCase := range []struct{ key, value string }{
		{"TILE_PUBLIC_URL", "https://user:secret@tiles.example.com/tiles"},
		{"TILE_PUBLIC_URL", "https://tiles.example.com/tiles?"},
		{"TILE_CORS_ALLOWED_ORIGINS", "https://user:secret@anylore.app"},
		{"TILE_CORS_ALLOWED_ORIGINS", "https://anylore.app?"},
		{"TILE_ALIASES", "a=siberia,,b=siberia"},
	} {
		testCase.Run(invalidCase.key+"="+invalidCase.value, func(subTest *testing.T) {
			subTest.Setenv(invalidCase.key, invalidCase.value)
			if _, operationError := loadConfiguration(); operationError == nil {
				subTest.Fatalf("accepted invalid configuration %s=%q", invalidCase.key, invalidCase.value)
			}
		})
	}
}

func TestRegionCatalogRejectsDuplicateKeysAndBlankRevision(testCase *testing.T) {
	for _, contents := range []string{
		`{"default_layers":["poi"],"default_layers":["poi"],"regions":[{"name":"test","bounds":[-1,-1,1,1],"zoom":14,"revision":"v1","layers":["poi"]}]}`,
		`{"default_layers":["poi"],"regions":[{"name":"test","zoom":14,"revision":"v1","layers":["poi"]}]}`,
		`{"default_layers":["poi"],"regions":[{"name":"test","bounds":null,"zoom":14,"revision":"v1","layers":["poi"]}]}`,
		`{"default_layers":["poi"],"regions":[{"name":"test","bounds":[-1,-1,1,1],"zoom":14,"revision":"   ","layers":["poi"]}]}`,
	} {
		path := filepath.Join(testCase.TempDir(), "regions.json")
		if operationError := os.WriteFile(path, []byte(contents), 0600); operationError != nil {
			testCase.Fatal(operationError)
		}
		if _, operationError := loadRegionCatalog(path, []string{"test"}); operationError == nil {
			testCase.Fatalf("accepted invalid region catalog: %s", contents)
		}
	}
}

func TestNearbyReturns503WhenContextCanceledDuringTileRead(testCase *testing.T) {
	requestContext, cancel := context.WithCancel(context.Background())
	server := tileHandlerFunc(func(writer http.ResponseWriter, request *http.Request) int {
		cancel()
		writer.WriteHeader(http.StatusInternalServerError)
		return http.StatusInternalServerError
	})
	response := httptest.NewRecorder()
	serveNearby(response, httptest.NewRequest(http.MethodGet, nearbyTestURL, nil).WithContext(requestContext), server, nearbyTestCatalog())
	if response.Code != http.StatusServiceUnavailable {
		testCase.Fatalf("canceled tile read returned %d, want 503", response.Code)
	}
}

func referenceGeometryDistanceMeters(geometry orb.Geometry, center orb.Point) float64 {
	project := func(point orb.Point) orb.Point {
		longitudeDelta := point[0] - center[0]
		if longitudeDelta > 180 {
			longitudeDelta -= 360
		} else if longitudeDelta < -180 {
			longitudeDelta += 360
		}
		return orb.Point{longitudeDelta * metersPerLatitudeDegree * math.Cos(center[1]*math.Pi/180), (point[1] - center[1]) * metersPerLatitudeDegree}
	}
	switch shape := geometry.(type) {
	case orb.Point:
		return planar.Distance(project(shape), orb.Point{})
	case orb.MultiPoint:
		nearest := math.Inf(1)
		for _, point := range shape {
			nearest = math.Min(nearest, referenceGeometryDistanceMeters(point, center))
		}
		return nearest
	case orb.LineString:
		line := make(orb.LineString, len(shape))
		for index, point := range shape {
			line[index] = project(point)
		}
		return planar.DistanceFrom(line, orb.Point{})
	case orb.Ring:
		line := make(orb.LineString, len(shape))
		for index, point := range shape {
			line[index] = project(point)
		}
		return planar.DistanceFrom(line, orb.Point{})
	case orb.MultiLineString:
		nearest := math.Inf(1)
		for _, line := range shape {
			nearest = math.Min(nearest, referenceGeometryDistanceMeters(line, center))
		}
		return nearest
	case orb.Polygon:
		if len(shape) == 0 {
			return math.Inf(1)
		}
		polygon := make(orb.Polygon, len(shape))
		for ringIndex, ring := range shape {
			polygon[ringIndex] = make(orb.Ring, len(ring))
			for pointIndex, point := range ring {
				polygon[ringIndex][pointIndex] = project(point)
			}
		}
		if planar.PolygonContains(polygon, orb.Point{}) {
			return 0
		}
		return planar.DistanceFrom(polygon, orb.Point{})
	case orb.MultiPolygon:
		nearest := math.Inf(1)
		for _, polygon := range shape {
			nearest = math.Min(nearest, referenceGeometryDistanceMeters(polygon, center))
		}
		return nearest
	case orb.Bound:
		return referenceGeometryDistanceMeters(orb.Polygon{shape.ToRing()}, center)
	case orb.Collection:
		nearest := math.Inf(1)
		for _, part := range shape {
			nearest = math.Min(nearest, referenceGeometryDistanceMeters(part, center))
		}
		return nearest
	default:
		return math.Inf(1)
	}
}

func TestGeometryDistanceMetersMatchesReferenceAndZeroAllocs(testCase *testing.T) {
	center := orb.Point{92.87, 56.01}
	polygonWithHole := orb.Polygon{
		{{92.8690, 56.0090}, {92.8710, 56.0090}, {92.8710, 56.0110}, {92.8690, 56.0110}, {92.8690, 56.0090}},
		{{92.8696, 56.0096}, {92.8704, 56.0096}, {92.8704, 56.0104}, {92.8696, 56.0104}, {92.8696, 56.0096}},
	}
	concavePolygon := orb.Polygon{{
		{92.8695, 56.0095}, {92.8705, 56.0095}, {92.8705, 56.0098},
		{92.8698, 56.0098}, {92.8698, 56.0105}, {92.8695, 56.0105}, {92.8695, 56.0095},
	}}
	shapes := []struct {
		name     string
		geometry orb.Geometry
		centers  []orb.Point
	}{
		{
			name:     "empty polygon does not panic",
			geometry: orb.Polygon{},
			centers:  []orb.Point{center},
		},
		{
			name:     "polygon with empty ring",
			geometry: orb.Polygon{{}},
			centers:  []orb.Point{center},
		},
		{
			name:     "point and multipoint",
			geometry: orb.MultiPoint{{92.8705, 56.01}, {92.8701, 56.0102}},
			centers:  []orb.Point{center, {92.8705, 56.01}},
		},
		{
			name:     "linestring and multilinestring",
			geometry: orb.MultiLineString{{{92.869, 56.01}, {92.871, 56.01}}, {{92.87, 56.009}, {92.87, 56.011}}},
			centers:  []orb.Point{center, {92.8703, 56.0104}, {92.875, 56.015}},
		},
		{
			name:     "ring",
			geometry: orb.Ring{{92.8698, 56.0098}, {92.8702, 56.0098}, {92.8702, 56.0102}, {92.8698, 56.0102}, {92.8698, 56.0098}},
			centers:  []orb.Point{center, {92.8705, 56.01}},
		},
		{
			name:     "polygon with hole",
			geometry: polygonWithHole,
			centers: []orb.Point{
				center,             // Внутри выреза (дырки)
				{92.8696, 56.0100}, // На границе выреза
				{92.8693, 56.0100}, // Между внешним контуром и вырезом
				{92.8690, 56.0090}, // В вершине внешнего контура
				{92.8720, 56.0120}, // Снаружи полигона
			},
		},
		{
			name:     "concave polygon",
			geometry: concavePolygon,
			centers:  []orb.Point{{92.8696, 56.0096}, {92.8702, 56.0102}, {92.8705, 56.0095}},
		},
		{
			name:     "multipolygon and collection",
			geometry: orb.Collection{orb.MultiPolygon{concavePolygon, polygonWithHole}, orb.Point{92.8702, 56.01}},
			centers:  []orb.Point{center, {92.8693, 56.0100}, {92.88, 56.02}},
		},
		{
			name:     "bound",
			geometry: orb.Bound{Min: orb.Point{92.8695, 56.0095}, Max: orb.Point{92.8705, 56.0105}},
			centers:  []orb.Point{center, {92.871, 56.01}},
		},
		{
			name:     "date line",
			geometry: orb.Polygon{{{-179.9995, -0.0005}, {-179.9985, -0.0005}, {-179.9985, 0.0005}, {-179.9995, 0.0005}, {-179.9995, -0.0005}}},
			centers:  []orb.Point{{179.9995, 0}, {-179.999, 0}},
		},
	}
	for _, sample := range shapes {
		testCase.Run(sample.name, func(subTest *testing.T) {
			for _, probe := range sample.centers {
				want := referenceGeometryDistanceMeters(sample.geometry, probe)
				got := geometryDistanceMeters(sample.geometry, probe)
				if math.IsInf(want, 1) {
					if !math.IsInf(got, 1) {
						subTest.Fatalf("center=%v: got %v, want +Inf", probe, got)
					}
					continue
				}
				if math.Abs(got-want) > 1e-9 {
					subTest.Fatalf("center=%v: got %.12f, want %.12f", probe, got, want)
				}
				projection := newLocalProjection(probe)
				for _, radius := range []float64{10, 50, 250} {
					bounded := projection.distanceMetersWithin(sample.geometry, radius)
					if want <= radius && math.Abs(bounded-want) > 1e-9 {
						subTest.Fatalf("center=%v radius=%.0f: bounded=%.12f, want=%.12f", probe, radius, bounded, want)
					}
					if want > radius && bounded <= radius {
						subTest.Fatalf("center=%v radius=%.0f: false positive bounded=%.12f (true=%.12f)", probe, radius, bounded, want)
					}
				}
			}
		})
	}

	projection := newLocalProjection(center)
	allocations := testing.AllocsPerRun(100, func() {
		_ = projection.distanceMetersWithin(polygonWithHole, 250)
	})
	if allocations != 0 {
		testCase.Fatalf("distanceMetersWithin allocated %.1f times per call, want 0", allocations)
	}
}

func TestReleaseManagerDigestMismatchDoesNotPoisonConcurrentClientGet(testCase *testing.T) {
	storage := memoryReleaseStorage(testCase, "release-a")
	storage.objects["active.json"] = []byte(`{"release":"release-a","catalog_sha256":"` + strings.Repeat("f", 64) + `"}`)
	started := make(chan struct{})
	storage.started = started
	storage.proceed = make(chan struct{})

	manager := newReleaseManager(storage, "active.json")
	defer manager.close()

	refreshResult := make(chan error, 1)
	go func() {
		refreshResult <- manager.refresh(context.Background())
	}()
	<-started

	clientResult := make(chan error, 1)
	go func() {
		release, operationError := manager.get(context.Background(), "release-a", "")
		if operationError == nil && release.catalog.Release != "release-a" {
			operationError = errReleaseNotFound
		}
		clientResult <- operationError
	}()

	// Небольшая пауза, чтобы клиентский get успел подписаться на pending.done.
	time.Sleep(15 * time.Millisecond)
	close(storage.proceed)

	if operationError := <-refreshResult; operationError == nil {
		testCase.Fatal("refresh accepted mismatched catalog digest")
	}
	if operationError := <-clientResult; operationError != nil {
		testCase.Fatalf("independent client get was poisoned by bad active pointer: %v", operationError)
	}
}

type countingPointerStorage struct {
	*controlledReleaseStorage
	pointerMutex sync.Mutex
	pointerReads int
}

func (storage *countingPointerStorage) Read(requestContext context.Context, key string, maximum int64) ([]byte, error) {
	if key == "active.json" {
		storage.pointerMutex.Lock()
		storage.pointerReads++
		storage.pointerMutex.Unlock()
	}
	return storage.controlledReleaseStorage.Read(requestContext, key, maximum)
}

func TestSteadyStateRefreshReadsActivePointerOnce(testCase *testing.T) {
	storage := &countingPointerStorage{controlledReleaseStorage: memoryReleaseStorage(testCase, "release-a")}
	manager := newReleaseManager(storage, "active.json")
	defer manager.close()

	if operationError := manager.refresh(context.Background()); operationError != nil {
		testCase.Fatal(operationError)
	}
	storage.pointerMutex.Lock()
	storage.pointerReads = 0
	storage.pointerMutex.Unlock()

	if operationError := manager.refresh(context.Background()); operationError != nil {
		testCase.Fatal(operationError)
	}
	storage.pointerMutex.Lock()
	reads := storage.pointerReads
	storage.pointerMutex.Unlock()
	if reads != 1 {
		testCase.Fatalf("steady-state refresh read active.json %d times, want 1", reads)
	}
}

func TestValidatePackageHeaderAllowsZeroOffsetEmptyLeafDirectory(testCase *testing.T) {
	catalog := testPackageCatalog("release-a", "g5-15-15")
	definition := catalog.Packages["g5-15-15"]
	definition.TileCount = pointerTo(uint64(1))
	definition.Archive = &packageArchive{Key: "packages/release-a/g5-15-15.pmtiles", SHA256: strings.Repeat("a", 64), Bytes: 20000}

	header := pmtiles.HeaderV3{
		SpecVersion:         3,
		RootOffset:          127,
		RootLength:          64,
		MetadataOffset:      16384,
		MetadataLength:      64,
		LeafDirectoryOffset: 0,
		LeafDirectoryLength: 0,
		TileDataOffset:      16448,
		TileDataLength:      1024,
		AddressedTilesCount: 1,
		TileEntriesCount:    1,
		TileContentsCount:   1,
		InternalCompression: pmtiles.Gzip,
		TileCompression:     pmtiles.Gzip,
		TileType:            pmtiles.Mvt,
		MinZoom:             14,
		MaxZoom:             14,
		CenterZoom:          14,
		MinLonE7:            int32(math.Round(definition.Bounds[0] * 1e7)),
		MinLatE7:            int32(math.Round(definition.Bounds[1] * 1e7)),
		MaxLonE7:            int32(math.Round(definition.Bounds[2] * 1e7)),
		MaxLatE7:            int32(math.Round(definition.Bounds[3] * 1e7)),
	}
	if operationError := validatePackageHeader(header, definition); operationError != nil {
		testCase.Fatalf("spec-valid archive without leaf directories was rejected: %v", operationError)
	}
	header.LeafDirectoryLength = 16
	if operationError := validatePackageHeader(header, definition); operationError == nil {
		testCase.Fatal("non-empty leaf directory at offset 0 was accepted")
	}
}

func TestServeTileReturns502WhenVerifiedHeaderMissing(testCase *testing.T) {
	catalog := testPackageCatalog("release-a", "g5-15-15")
	definition := catalog.Packages["g5-15-15"]
	definition.Archive = &packageArchive{Key: "packages/release-a/g5-15-15.pmtiles", SHA256: strings.Repeat("a", 64), Bytes: 20000}
	catalog.Packages["g5-15-15"] = definition
	release := &packageRelease{catalog: catalog, headers: map[string]pmtiles.HeaderV3{}}
	server := &releaseTileServer{release: release}

	tile := maptile.At(orb.Point{-0.0002, 1}, 14)
	recorder := httptest.NewRecorder()
	status := server.serveTile(recorder, httptest.NewRequest(http.MethodGet, "/", nil), uint8(tile.Z), tile.X, tile.Y)
	if status != http.StatusBadGateway || recorder.Code != http.StatusBadGateway {
		testCase.Fatalf("missing verified header returned %d, want 502", recorder.Code)
	}
}

func TestJSONStringFitsHandlesAllEscapeCategories(testCase *testing.T) {
	samples := []string{
		"plain ascii building name 123",
		`quotes " and backslash \`,
		"controls \n \r \t \b \f \x00 \x1f",
		"html <script>&</script>",
		"кириллица и эмодзи 🗺️",
		"line separators \u2028 and \u2029",
		string([]byte{0xff, 0xfe, 'a'}),
	}
	for _, sample := range samples {
		encoded, operationError := json.Marshal(sample)
		if operationError != nil {
			testCase.Fatal(operationError)
		}
		remaining := maxSearchResponseBytes
		if !jsonValueFits(sample, &remaining, 0) {
			testCase.Fatalf("sample %q rejected", sample)
		}
		estimated := maxSearchResponseBytes - remaining
		if estimated < len(encoded) {
			testCase.Fatalf("estimate %d is smaller than marshaled JSON length %d for %q", estimated, len(encoded), sample)
		}
	}
}

func BenchmarkGeometryDistancePolygon(benchmark *testing.B) {
	center := orb.Point{92.87, 56.01}
	projection := newLocalProjection(center)
	building := orb.Polygon{{
		{92.8708, 56.0108}, {92.8712, 56.0108},
		{92.8712, 56.0112}, {92.8708, 56.0112}, {92.8708, 56.0108},
	}}
	benchmark.ReportAllocs()
	for index := 0; index < benchmark.N; index++ {
		_ = projection.distanceMetersWithin(building, 250)
	}
}

func BenchmarkDecodeTileMVT(benchmark *testing.B) {
	location := orb.Point{92.87, 56.01}
	tile := maptile.At(location, 14)
	features := make([]*geojson.Feature, 0, 200)
	for index := 0; index < 200; index++ {
		offset := float64(index) * 0.00001
		feature := geojson.NewFeature(orb.Polygon{{
			{92.8698 + offset, 56.0098}, {92.8700 + offset, 56.0098},
			{92.8700 + offset, 56.0100}, {92.8698 + offset, 56.0100}, {92.8698 + offset, 56.0098},
		}})
		feature.ID = uint64(index + 1)
		feature.Properties["source_key"] = "osm:way:" + string(rune('1'+index%9))
		features = append(features, feature)
	}
	layers := mvt.NewLayers(map[string]*geojson.FeatureCollection{"building": {Features: features}})
	layers.ProjectToTile(tile)
	payload, operationError := mvt.MarshalGzipped(layers)
	if operationError != nil {
		benchmark.Fatal(operationError)
	}
	benchmark.ResetTimer()
	benchmark.ReportAllocs()
	for index := 0; index < benchmark.N; index++ {
		if _, decodeError := decodeTileMVTWithBudget(payload, &nearbyBudget{}); decodeError != nil {
			benchmark.Fatal(decodeError)
		}
	}
}

func BenchmarkPackageCatalogOwner(benchmark *testing.B) {
	payload, marshalError := json.Marshal(testPackageCatalog("release-a", "g5-15-15", "g5-16-15"))
	if marshalError != nil {
		benchmark.Fatal(marshalError)
	}
	catalog, operationError := decodePackageCatalog(payload, "release-a")
	if operationError != nil {
		benchmark.Fatal(operationError)
	}
	benchmark.ResetTimer()
	benchmark.ReportAllocs()
	for index := 0; index < benchmark.N; index++ {
		_, _ = catalog.owner(14, 8191, 8146)
	}
}
