package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/paulmach/orb"
	"github.com/paulmach/orb/encoding/mvt"
	"github.com/paulmach/orb/geojson"
	"github.com/paulmach/orb/maptile"
)

type fixtureTileServer struct {
	tile []byte
}

func (server *fixtureTileServer) ServeHTTP(writer http.ResponseWriter, request *http.Request) int {
	writer.Header().Set("Content-Encoding", "gzip")
	writer.WriteHeader(http.StatusOK)
	_, _ = writer.Write(server.tile)
	return http.StatusOK
}

func TestNearbyObjectsReadBuildingAndShopFromOneTile(t *testing.T) {
	location := orb.Point{92.87, 56.01}
	tile := maptile.At(location, 14)
	building := geojson.NewFeature(orb.Polygon{{
		{92.8698, 56.0098}, {92.8702, 56.0098},
		{92.8702, 56.0102}, {92.8698, 56.0102}, {92.8698, 56.0098},
	}})
	building.ID = uint64(600406132)
	building.Properties["source_key"] = "osm:way:60040613"
	shop := geojson.NewFeature(orb.Point{92.8701, 56.01})
	shop.ID = uint64(100157034261)
	shop.Properties["class"] = "shop"
	shop.Properties["subclass"] = "supermarket"
	shop.Properties["source_key"] = "osm:node:10015703426"
	layers := mvt.NewLayers(map[string]*geojson.FeatureCollection{
		"building": {Features: []*geojson.Feature{building}},
		"poi":      {Features: []*geojson.Feature{shop}},
	})
	layers.ProjectToTile(tile)
	payload, err := mvt.MarshalGzipped(layers)
	if err != nil {
		t.Fatal(err)
	}
	catalog := regionCatalog{
		DefaultLayers: []string{"building", "poi"},
		Regions:       []region{{Name: "siberia", Bounds: [4]float64{92.8, 55.9, 93, 56.1}, Zoom: 14, Revision: "test-v1", Layers: []string{"building", "poi"}}},
	}
	handler := newHandler(&fixtureTileServer{tile: payload}, []string{"siberia"}, nil, catalog)
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/objects/nearby?latitude=56.01&longitude=92.87&radius=40", nil))
	if response.Code != http.StatusOK {
		t.Fatalf("status %d: %s", response.Code, response.Body.String())
	}
	var result nearbyResponse
	if err := json.Unmarshal(response.Body.Bytes(), &result); err != nil {
		t.Fatal(err)
	}
	if len(result.Objects) != 2 || result.Truncated {
		t.Fatalf("unexpected result: %+v", result)
	}
	if result.Objects[0].Layer != "building" || result.Objects[0].SourceKey != "osm:way:60040613" {
		t.Fatalf("building missing: %+v", result.Objects)
	}
	if result.Objects[1].Layer != "poi" || result.Objects[1].SourceKey != "osm:node:10015703426" || result.Objects[1].Feature.Properties["subclass"] != "supermarket" {
		t.Fatalf("shop missing: %+v", result.Objects)
	}
	response = httptest.NewRecorder()
	handler.ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/objects/nearby?latitude=56.01&longitude=92.87&radius=251", nil))
	if response.Code != http.StatusBadRequest {
		t.Fatalf("invalid radius status=%d", response.Code)
	}
}

func TestSourceKeyDoesNotGuessOSMIdentity(t *testing.T) {
	if got := sourceKey("siberia", "building", "42533420", nil); got != "archive:siberia:building:42533420" {
		t.Fatalf("unexpected inferred identity: %q", got)
	}
	if got := sourceKey("other", "poi", "42533421", geojson.Properties{"source_key": "osm:way:123"}); got != "osm:way:123" {
		t.Fatalf("explicit source identity was not used: %q", got)
	}
}

func TestNearbyTilesAndDistanceAcrossDateLine(t *testing.T) {
	entry := region{Name: "west", Bounds: [4]float64{-180, -1, -179, 1}, Zoom: 14}
	if len(nearbyTiles(entry, 0, 179.999, 250, maxSearchTiles)) == 0 {
		t.Fatal("search did not include the western side of the date line")
	}
	distance := geometryDistanceMeters(orb.Point{-179.999}, orb.Point{179.999, 0})
	if distance < 200 || distance > 250 {
		t.Fatalf("wrapped distance = %.1f m, want about 222 m", distance)
	}
}

func TestMergeObjectPartsKeepsBothTileFragments(t *testing.T) {
	first := nearbyObject{DistanceMeters: 12, Feature: geojson.NewFeature(orb.Polygon{{{0, 0}, {1, 0}, {1, 1}, {0, 0}}})}
	second := nearbyObject{DistanceMeters: 4, Feature: geojson.NewFeature(orb.Polygon{{{1, 0}, {2, 0}, {2, 1}, {1, 0}}})}
	merged := mergeObjectParts(first, second)
	fragments, ok := merged.Feature.Geometry.(orb.Collection)
	if !ok || len(fragments) != 2 || merged.DistanceMeters != 4 {
		t.Fatalf("lost tile fragments or nearest distance: %+v", merged)
	}
	encoded, err := json.Marshal(merged.Feature)
	if err != nil || !strings.Contains(string(encoded), `"GeometryCollection"`) {
		t.Fatalf("merged geometry cannot be returned as GeoJSON: %s, %v", encoded, err)
	}
}

func TestRegionCatalogLoadsCurrentArchive(t *testing.T) {
	catalog, err := loadRegionCatalog("regions.json", []string{"siberia"})
	if err != nil || len(catalog.Regions) != 1 || catalog.Regions[0].Name != "siberia" || catalog.Regions[0].Zoom != 14 {
		t.Fatalf("invalid region catalog: %+v, %v", catalog, err)
	}
	if _, err := loadRegionCatalog("regions.json", []string{"other"}); err == nil {
		t.Fatal("accepted region without a configured archive")
	}
}
