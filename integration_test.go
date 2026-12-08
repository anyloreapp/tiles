package main

import (
	"encoding/json"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"

	"github.com/protomaps/go-pmtiles/pmtiles"
)

// Opt in with TILE_TEST_DATA_DIR=/absolute/path/to/tiles/data. No S3 or running
// service is used; this reads the local archive through the real PMTiles server.
func TestLocalPMTilesIntegration(t *testing.T) {
	directory := os.Getenv("TILE_TEST_DATA_DIR")
	if directory == "" {
		t.Skip("set TILE_TEST_DATA_DIR to test the local siberia.pmtiles archive")
	}
	catalog, err := loadRegionCatalog("regions.json", []string{"siberia"})
	if err != nil {
		t.Fatal(err)
	}
	server, err := pmtiles.NewServer("file://"+directory, "", log.New(io.Discard, "", 0), 64, "https://tiles.example.com/tiles")
	if err != nil {
		t.Fatal(err)
	}
	server.Start()
	handler := newHandler(server, []string{"siberia"}, map[string]string{"legacy": "siberia"}, catalog)
	for _, path := range []string{"/tiles/siberia", "/tiles/legacy", "/tiles/siberia/14/12419/5100.mvt", nearbyTestURL, nearbyTestURL + "&layers=building"} {
		t.Run(path, func(t *testing.T) {
			response := httptest.NewRecorder()
			handler.ServeHTTP(response, httptest.NewRequest(http.MethodGet, path, nil))
			if response.Code != http.StatusOK || response.Body.Len() == 0 {
				t.Fatalf("GET returned %d: %s", response.Code, response.Body.String())
			}
			if strings.HasPrefix(path, "/objects/") {
				var result nearbyResponse
				if err := json.Unmarshal(response.Body.Bytes(), &result); err != nil {
					t.Fatal(err)
				}
				if len(result.Objects) == 0 {
					t.Fatal("known populated area returned no objects")
				}
				for _, object := range result.Objects {
					if !strings.HasPrefix(object.SourceKey, "osm:") || object.Feature.Geometry == nil || object.Revision == "" {
						t.Fatalf("invalid object: %+v", object)
					}
				}
				t.Logf("%d objects from the local archive", len(result.Objects))
			}
			if etag := response.Header().Get("ETag"); etag != "" {
				request := httptest.NewRequest(http.MethodGet, path, nil)
				request.Header.Set("If-None-Match", etag)
				cached := httptest.NewRecorder()
				handler.ServeHTTP(cached, request)
				if cached.Code != http.StatusNotModified || cached.Body.Len() != 0 {
					t.Fatalf("conditional request returned %d", cached.Code)
				}
			}
			head := httptest.NewRecorder()
			handler.ServeHTTP(head, httptest.NewRequest(http.MethodHead, path, nil))
			if head.Code != http.StatusOK || head.Body.Len() != 0 {
				t.Fatalf("HEAD returned %d with %d body bytes", head.Code, head.Body.Len())
			}
		})
	}
}
