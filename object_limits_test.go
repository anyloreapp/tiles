package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strconv"
	"testing"

	"github.com/paulmach/orb"
	"github.com/paulmach/orb/encoding/mvt"
	"github.com/paulmach/orb/geojson"
	"github.com/paulmach/orb/maptile"
)

// TestNearbyTileEnumerationIsBounded проверяет лимит при максимальном zoom и близости к полюсу.
func TestNearbyTileEnumerationIsBounded(testCase *testing.T) {
	entry := region{Name: "polar", Bounds: [4]float64{-180, -85.0511, 180, 85.0511}, Zoom: 22}
	for _, maximum := range []int{0, 1, maxSearchTiles} {
		result := nearbyTiles(entry, 85, 0, 250, maximum)
		if len(result) != maximum+1 {
			testCase.Fatalf("budget %d generated %d tiles", maximum, len(result))
		}
	}
	entry.Bounds = [4]float64{10, 10, 11, 11}
	if result := nearbyTiles(entry, 85, 0, 250, maxSearchTiles); len(result) != 0 {
		testCase.Fatal("tiles outside region were enumerated")
	}
}

// TestRoundedFeatureIDsCannotMerge проверяет настоящую сериализацию MVT на границе точности.
func TestRoundedFeatureIDsCannotMerge(testCase *testing.T) {
	for _, explicitKeys := range []bool{false, true} {
		testCase.Run(strconv.FormatBool(explicitKeys), func(testCase *testing.T) {
			location := orb.Point{92.87, 56.01}
			tile := maptile.At(location, 14)
			features := []*geojson.Feature{}
			for _, identifier := range []uint64{1 << 53, (1 << 53) + 1} {
				feature := geojson.NewFeature(location)
				feature.ID = identifier
				if explicitKeys {
					feature.Properties["source_key"] = "osm:node:" + strconv.FormatUint(identifier, 10)
				}
				features = append(features, feature)
			}
			layers := mvt.NewLayers(map[string]*geojson.FeatureCollection{"poi": {Features: features}})
			layers.ProjectToTile(tile)
			payload, operationError := mvt.MarshalGzipped(layers)
			if operationError != nil {
				testCase.Fatal(operationError)
			}
			catalog := regionCatalog{DefaultLayers: []string{"poi"}, Regions: []region{{Name: "test", Bounds: [4]float64{92.8, 55.9, 93, 56.1}, Zoom: 14, Layers: []string{"poi"}}}}
			response := httptest.NewRecorder()
			newHandler(&fixtureTileServer{tile: payload}, []string{"test"}, nil, catalog).ServeHTTP(response,
				httptest.NewRequest(http.MethodGet, "/objects/nearby?latitude=56.01&longitude=92.87&radius=40", nil))
			var result nearbyResponse
			if response.Code != http.StatusOK || json.Unmarshal(response.Body.Bytes(), &result) != nil {
				testCase.Fatalf("invalid response: %d %s", response.Code, response.Body.String())
			}
			if !explicitKeys && len(result.Objects) != 0 {
				testCase.Fatal("rounded identifiers were accepted without stable source keys")
			}
			if explicitKeys && (len(result.Objects) != 2 || result.Objects[0].SourceKey == result.Objects[1].SourceKey) {
				testCase.Fatal("distinct source keys were merged")
			}
			for _, object := range result.Objects {
				if object.Feature.ID != nil {
					testCase.Fatal("rounded ID was returned to client")
				}
			}
		})
	}
}
