package main

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/paulmach/orb"
	"github.com/paulmach/orb/encoding/mvt"
	"github.com/paulmach/orb/geojson"
	"github.com/paulmach/orb/maptile"
)

type tileHandlerFunc func(http.ResponseWriter, *http.Request) int

func (handler tileHandlerFunc) ServeHTTP(writer http.ResponseWriter, request *http.Request) int {
	return handler(writer, request)
}

func nearbyTestCatalog() regionCatalog {
	return regionCatalog{
		DefaultLayers: []string{"poi"},
		Regions: []region{{Name: "test", Bounds: [4]float64{92.8, 55.9, 93, 56.1},
			Zoom: 14, Revision: "test-v1", Layers: []string{"poi"}}},
	}
}

const nearbyTestURL = "/objects/nearby?latitude=56.01&longitude=92.87&radius=40"

func TestNearbyTilesAtDateLineAreValid(t *testing.T) {
	entry := region{Name: "world", Bounds: [4]float64{-180, -85.0511, 180, 85.0511}, Zoom: 14}
	for _, longitude := range []float64{-180, -179.999, 179.999, 180} {
		tiles := nearbyTiles(entry, 0, longitude, 250, maxSearchTiles)
		if len(tiles) == 0 {
			t.Fatal("no tiles at date line")
		}
		west, east := false, false
		for _, tile := range tiles {
			if !tile.Valid() {
				t.Errorf("longitude %v produced invalid tile %+v", longitude, tile)
			}
			west = west || tile.X == 0
			east = east || tile.X == (1<<entry.Zoom)-1
		}
		if !west || !east {
			t.Errorf("longitude %v did not include both sides of the date line", longitude)
		}
	}
}

func TestNearbyDistinguishesMissingTilesFromUnavailableArchives(t *testing.T) {
	for _, status := range []int{http.StatusNoContent, http.StatusNotFound, http.StatusForbidden, http.StatusInternalServerError} {
		t.Run(http.StatusText(status), func(t *testing.T) {
			server := tileHandlerFunc(func(writer http.ResponseWriter, request *http.Request) int {
				writer.WriteHeader(status)
				return status
			})
			response := httptest.NewRecorder()
			serveNearby(response, httptest.NewRequest(http.MethodGet, nearbyTestURL, nil), server, nearbyTestCatalog())
			want := http.StatusBadGateway
			if status == http.StatusNoContent {
				want = http.StatusOK
			}
			if response.Code != want {
				t.Fatalf("upstream %d: got %d, want %d", status, response.Code, want)
			}
		})
	}
}

func TestNearbyRejectsMalformedMVTWithoutPanicking(t *testing.T) {
	// A layer with a POINT feature but no geometry command stream.
	missingGeometry := []byte{0x1a, 0x10, 0x0a, 0x03, 'p', 'o', 'i', 0x12, 0x04, 0x08, 0x01, 0x18, 0x01, 0x28, 0x80, 0x20, 0x78, 0x02}
	for _, payload := range [][]byte{{0x1f}, missingGeometry} {
		t.Run(string(payload), func(t *testing.T) {
			response := httptest.NewRecorder()
			serveNearby(response, httptest.NewRequest(http.MethodGet, nearbyTestURL, nil), &fixtureTileServer{tile: payload}, nearbyTestCatalog())
			if response.Code != http.StatusBadGateway {
				t.Fatalf("malformed tile returned %d", response.Code)
			}
		})
	}
}

func TestNearbyDoesNotReturnEmptySuccessOnInvalidJSONProperties(t *testing.T) {
	feature := geojson.NewFeature(orb.Point{92.87, 56.01})
	feature.ID = uint64(1)
	feature.Properties["invalid"] = math.NaN()
	layers := mvt.NewLayers(map[string]*geojson.FeatureCollection{"poi": {Features: []*geojson.Feature{feature}}})
	layers.ProjectToTile(maptile.At(orb.Point{92.87, 56.01}, 14))
	payload, err := mvt.Marshal(layers)
	if err != nil {
		t.Fatal(err)
	}
	response := httptest.NewRecorder()
	serveNearby(response, httptest.NewRequest(http.MethodGet, nearbyTestURL, nil), &fixtureTileServer{tile: payload}, nearbyTestCatalog())
	if response.Code != http.StatusBadGateway {
		t.Fatalf("invalid JSON property returned %d: %q", response.Code, response.Body.String())
	}
}

func TestReadTileDoesNotStartCanceledRequest(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	server := tileHandlerFunc(func(http.ResponseWriter, *http.Request) int {
		t.Fatal("canceled request still read a tile")
		return http.StatusOK
	})
	request := httptest.NewRequest(http.MethodGet, nearbyTestURL, nil).WithContext(ctx)
	if _, _, err := readTile(request, server, "test", maptile.New(0, 0, 0)); err == nil {
		t.Fatal("canceled request was accepted")
	}
}

func TestNearbyPreflightsFullTileBudgetForGetAndHead(t *testing.T) {
	catalog := nearbyTestCatalog()
	catalog.Regions = append(catalog.Regions, region{Name: "highzoom", Bounds: catalog.Regions[0].Bounds, Zoom: 22, Layers: []string{"poi"}})
	for _, method := range []string{http.MethodGet, http.MethodHead} {
		t.Run(method, func(t *testing.T) {
			server := tileHandlerFunc(func(http.ResponseWriter, *http.Request) int {
				t.Error("over-budget query performed storage I/O")
				return http.StatusNoContent
			})
			response := httptest.NewRecorder()
			serveNearby(response, httptest.NewRequest(method, nearbyTestURL, nil), server, catalog)
			if response.Code != http.StatusUnprocessableEntity {
				t.Fatalf("over-budget %s returned %d", method, response.Code)
			}
		})
	}
}

func TestNearbyQueryRejectsAmbiguousParameters(t *testing.T) {
	for _, query := range []string{
		"latitude=56.01&longitude=92.87&radius=0.5",
		"latitude=56.01&longitude=92.87&radius=40&radius=250",
		"latitude=56.01&longitude=92.87&radius=40&layers=%ZZ",
		"latitude=56.01&longitude=92.87&radius=40&limit=1;limit=200",
	} {
		request := httptest.NewRequest(http.MethodGet, "/objects/nearby?"+query, nil)
		if _, _, _, _, _, err := parseNearbyQuery(request, nearbyTestCatalog()); err == nil {
			t.Errorf("accepted invalid query %q", query)
		}
	}
}

func TestMergeObjectPartsDoesNotMixRevisionsOrDuplicateGeometry(t *testing.T) {
	first := nearbyObject{Revision: "old", DistanceMeters: 12, Feature: geojson.NewFeature(orb.Point{0, 0})}
	second := nearbyObject{Revision: "new", DistanceMeters: 4, Feature: geojson.NewFeature(orb.Point{1, 0})}
	merged := mergeObjectParts(first, second)
	if merged.Revision != "new" || !orb.Equal(merged.Feature.Geometry, second.Feature.Geometry) {
		t.Fatalf("mixed geometry from different revisions: %+v", merged)
	}
	merged = mergeObjectParts(first, first)
	if !orb.Equal(merged.Feature.Geometry, first.Feature.Geometry) {
		t.Fatal("identical geometry was duplicated")
	}
}

func TestNearbySortsByUnroundedDistance(t *testing.T) {
	center := orb.Point{92.87, 56.01}
	features := []*geojson.Feature{}
	for i, distance := range []float64{1.04, 1.01} {
		feature := geojson.NewFeature(orb.Point{center[0] + distance/(111195*math.Cos(center[1]*math.Pi/180)), center[1]})
		feature.ID = uint64(i + 1)
		features = append(features, feature)
	}
	layers := mvt.NewLayers(map[string]*geojson.FeatureCollection{"poi": {Features: features}})
	// High extent preserves the sub-decimeter distances through MVT quantization.
	layers[0].Extent = 1 << 20
	layers.ProjectToTile(maptile.At(center, 14))
	payload, err := mvt.Marshal(layers)
	if err != nil {
		t.Fatal(err)
	}
	response := httptest.NewRecorder()
	serveNearby(response, httptest.NewRequest(http.MethodGet, nearbyTestURL+"&limit=1", nil), &fixtureTileServer{tile: payload}, nearbyTestCatalog())
	var result nearbyResponse
	if err := json.Unmarshal(response.Body.Bytes(), &result); err != nil {
		t.Fatal(err)
	}
	if len(result.Objects) != 1 || result.Objects[0].SourceKey != "archive:test:poi:2" || !result.Truncated {
		t.Fatalf("limit did not keep the nearest object: %+v", result)
	}
}

func TestNearbyChoosesCompleteRegionBeforeComparingRevisions(t *testing.T) {
	right := maptile.At(orb.Point{92.87, 56.01}, 14)
	left := maptile.New(right.X-1, right.Y, right.Z)
	center := orb.Point{right.Bound().Min[0], right.Center()[1]}
	payloads := make(map[string][]byte)
	for _, part := range []struct {
		archive  string
		tile     maptile.Tile
		distance float64
	}{
		{"old", left, -10}, {"new", left, -30}, {"new", right, 2},
	} {
		point := orb.Point{center[0] + part.distance/(111195*math.Cos(center[1]*math.Pi/180)), center[1]}
		feature := geojson.NewFeature(point)
		feature.ID = uint64(1)
		feature.Properties["source_key"] = "osm:node:1"
		layers := mvt.NewLayers(map[string]*geojson.FeatureCollection{"poi": {Features: []*geojson.Feature{feature}}})
		layers.ProjectToTile(part.tile)
		payload, err := mvt.Marshal(layers)
		if err != nil {
			t.Fatal(err)
		}
		path := fmt.Sprintf("/%s/%d/%d/%d.mvt", part.archive, part.tile.Z, part.tile.X, part.tile.Y)
		payloads[path] = payload
	}
	server := tileHandlerFunc(func(writer http.ResponseWriter, request *http.Request) int {
		if payload, ok := payloads[request.URL.Path]; ok {
			_, _ = writer.Write(payload)
			return http.StatusOK
		}
		writer.WriteHeader(http.StatusNoContent)
		return http.StatusNoContent
	})
	catalog := nearbyTestCatalog()
	catalog.Regions[0].Name, catalog.Regions[0].Revision = "old", "v1"
	newRegion := catalog.Regions[0]
	newRegion.Name, newRegion.Revision = "new", "v2"
	catalog.Regions = append(catalog.Regions, newRegion)
	path := fmt.Sprintf("/objects/nearby?latitude=%.12f&longitude=%.12f&radius=40", center[1], center[0])
	response := httptest.NewRecorder()
	serveNearby(response, httptest.NewRequest(http.MethodGet, path, nil), server, catalog)
	var result nearbyResponse
	if err := json.Unmarshal(response.Body.Bytes(), &result); err != nil {
		t.Fatal(err)
	}
	if len(result.Objects) != 1 || result.Objects[0].Region != "new" || result.Objects[0].Revision != "v2" {
		t.Fatalf("wrong snapshot selected: %+v", result)
	}
	parts, ok := result.Objects[0].Feature.Geometry.(orb.Collection)
	if !ok || len(parts) != 2 {
		t.Fatalf("lost a fragment of the selected snapshot: %#v", result.Objects[0].Feature.Geometry)
	}
}
