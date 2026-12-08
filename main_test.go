package main

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

type recordingTileServer struct {
	path string
}

func (server *recordingTileServer) ServeHTTP(writer http.ResponseWriter, request *http.Request) int {
	server.path = request.URL.Path
	writer.WriteHeader(http.StatusNoContent)
	return http.StatusNoContent
}

func TestRoutes(t *testing.T) {
	tests := []struct {
		name       string
		path       string
		wantStatus int
		wantPath   string
	}{
		{name: "tilejson", path: "/tiles/siberia", wantStatus: 204, wantPath: "/siberia.json"},
		{name: "alias tilejson", path: "/tiles/regional", wantStatus: 204, wantPath: "/siberia.json"},
		{name: "tile", path: "/tiles/siberia/14/12419/5100", wantStatus: 204, wantPath: "/siberia/14/12419/5100.mvt"},
		{name: "alias tile", path: "/tiles/regional/14/12419/5100", wantStatus: 204, wantPath: "/siberia/14/12419/5100.mvt"},
		{name: "tilejson tile URL", path: "/tiles/siberia/14/12419/5100.mvt", wantStatus: 204, wantPath: "/siberia/14/12419/5100.mvt"},
		{name: "unknown archive", path: "/tiles/secret", wantStatus: 404},
		{name: "removed dated alias", path: "/tiles/siberia-260928", wantStatus: 404},
		{name: "invalid coordinate", path: "/tiles/siberia/14/../5100", wantStatus: 404},
		{name: "invalid zoom", path: "/tiles/siberia/300/0/0", wantStatus: 404},
		{name: "out of range", path: "/tiles/siberia/1/2/0", wantStatus: 404},
		{name: "health", path: "/healthz", wantStatus: 204},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			server := &recordingTileServer{}
			handler := newHandler(server, []string{"siberia"}, map[string]string{"regional": "siberia"}, regionCatalog{})
			response := httptest.NewRecorder()
			handler.ServeHTTP(response, httptest.NewRequest(http.MethodGet, test.path, nil))
			if response.Code != test.wantStatus || server.path != test.wantPath {
				t.Fatalf("status=%d path=%q, want status=%d path=%q", response.Code, server.path, test.wantStatus, test.wantPath)
			}
		})
	}
}

func TestCatalogAndMethod(t *testing.T) {
	handler := newHandler(&recordingTileServer{}, []string{"siberia"}, nil, regionCatalog{})
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/tiles/catalog", nil))
	if response.Code != 200 || !strings.Contains(response.Body.String(), `"siberia"`) {
		t.Fatalf("unexpected catalog response: %d %s", response.Code, response.Body.String())
	}

	response = httptest.NewRecorder()
	handler.ServeHTTP(response, httptest.NewRequest(http.MethodPost, "/tiles/siberia", nil))
	if response.Code != 405 {
		t.Fatalf("POST status=%d, want 405", response.Code)
	}
}

func TestConfiguration(t *testing.T) {
	t.Setenv("TILE_BUCKET_URL", "s3://example?region=eu-central-1")
	t.Setenv("TILE_PUBLIC_URL", "https://tiles.example.com/tiles")
	t.Setenv("TILE_ARCHIVES", "siberia,russia")
	t.Setenv("TILE_ALIASES", "regional=siberia")
	config, err := loadConfiguration()
	if err != nil || len(config.archives) != 2 || config.aliases["regional"] != "siberia" {
		t.Fatalf("loadConfiguration() = %+v, %v", config, err)
	}

	t.Setenv("TILE_ARCHIVES", "../secret")
	if _, err := loadConfiguration(); err == nil {
		t.Fatal("invalid archive name was accepted")
	}
	t.Setenv("TILE_ARCHIVES", "siberia")
	for _, alias := range []string{"siberia=missing", "../secret=siberia", "siberia=siberia", "old=siberia,old=siberia"} {
		t.Setenv("TILE_ALIASES", alias)
		if _, err := loadConfiguration(); err == nil {
			t.Fatalf("invalid archive alias %q was accepted", alias)
		}
	}
}

func TestConfigurationRejectsReservedArchiveAndAlias(t *testing.T) {
	t.Setenv("TILE_BUCKET_URL", "file:///data")
	t.Setenv("TILE_PUBLIC_URL", "https://tiles.example.com/tiles")
	for _, test := range []struct{ archives, aliases string }{
		{"catalog", ""}, {"test", "catalog=test"},
	} {
		t.Setenv("TILE_ARCHIVES", test.archives)
		t.Setenv("TILE_ALIASES", test.aliases)
		if _, err := loadConfiguration(); err == nil {
			t.Errorf("reserved name accepted: %+v", test)
		}
	}
}

func TestConfigurationLimitsAndCORS(t *testing.T) {
	t.Setenv("TILE_BUCKET_URL", "file:///data")
	t.Setenv("TILE_PUBLIC_URL", "https://tiles.example.com/tiles")
	t.Setenv("TILE_ARCHIVES", "siberia")
	t.Setenv("TILE_CACHE_SIZE_MB", "256")
	t.Setenv("TILE_MAX_CONCURRENCY", "64")
	t.Setenv("TILE_REQUEST_TIMEOUT", "20s")
	t.Setenv("TILE_CORS_ALLOWED_ORIGINS", "https://anylore.app, http://localhost:3000/")
	t.Setenv("TILE_MAP_NAME", "Custom Map")

	config, err := loadConfiguration()
	if err != nil {
		t.Fatalf("loadConfiguration() error = %v", err)
	}
	if config.cacheSizeMB != 256 || config.maxConcurrency != 64 || config.requestTimeout != 20*time.Second || config.mapName != "Custom Map" {
		t.Fatalf("unexpected limits: %+v", config)
	}
	if len(config.corsAllowedOrigins) != 2 || config.corsAllowedOrigins[0] != "https://anylore.app" || config.corsAllowedOrigins[1] != "http://localhost:3000" {
		t.Fatalf("unexpected cors origins: %+v", config.corsAllowedOrigins)
	}

	for _, bad := range []struct{ key, value string }{
		{"TILE_CACHE_SIZE_MB", "0"},
		{"TILE_CACHE_SIZE_MB", "9999"},
		{"TILE_MAX_CONCURRENCY", "0"},
		{"TILE_MAX_CONCURRENCY", "1000"},
		{"TILE_REQUEST_TIMEOUT", "500ms"},
		{"TILE_REQUEST_TIMEOUT", "10m"},
		{"TILE_CORS_ALLOWED_ORIGINS", "*,https://anylore.app"},
		{"TILE_CORS_ALLOWED_ORIGINS", "https://anylore.app/path"},
		{"TILE_CORS_ALLOWED_ORIGINS", "ftp://anylore.app"},
	} {
		t.Run(bad.key+"="+bad.value, func(t *testing.T) {
			t.Setenv(bad.key, bad.value)
			if _, err := loadConfiguration(); err == nil {
				t.Fatalf("expected error for %s=%q", bad.key, bad.value)
			}
		})
	}
}

func TestCORSHandler(t *testing.T) {
	base := newHandler(&recordingTileServer{}, []string{"siberia"}, nil, regionCatalog{})

	t.Run("specific origin", func(t *testing.T) {
		handler := withCORS(base, []string{"https://anylore.app"})

		preflight := httptest.NewRequest(http.MethodOptions, "/tiles/siberia/14/12419/5100", nil)
		preflight.Header.Set("Origin", "https://anylore.app")
		recorder := httptest.NewRecorder()
		handler.ServeHTTP(recorder, preflight)
		if recorder.Code != http.StatusNoContent || recorder.Header().Get("Access-Control-Allow-Origin") != "https://anylore.app" || recorder.Header().Get("Vary") != "Origin" {
			t.Fatalf("unexpected preflight response: %d %v", recorder.Code, recorder.Header())
		}

		rejected := httptest.NewRequest(http.MethodOptions, "/tiles/siberia", nil)
		rejected.Header.Set("Origin", "https://evil.example")
		recorder = httptest.NewRecorder()
		handler.ServeHTTP(recorder, rejected)
		if recorder.Code != http.StatusForbidden || recorder.Header().Get("Access-Control-Allow-Origin") != "" {
			t.Fatalf("unexpected rejected preflight: %d %v", recorder.Code, recorder.Header())
		}

		allowedGet := httptest.NewRequest(http.MethodGet, "/tiles/catalog", nil)
		allowedGet.Header.Set("Origin", "https://anylore.app")
		recorder = httptest.NewRecorder()
		handler.ServeHTTP(recorder, allowedGet)
		if recorder.Code != http.StatusOK || recorder.Header().Get("Access-Control-Allow-Origin") != "https://anylore.app" {
			t.Fatalf("unexpected GET CORS response: %d %v", recorder.Code, recorder.Header())
		}
	})

	t.Run("wildcard", func(t *testing.T) {
		handler := withCORS(base, []string{"*"})
		request := httptest.NewRequest(http.MethodGet, "/tiles/catalog", nil)
		request.Header.Set("Origin", "http://localhost:3000")
		recorder := httptest.NewRecorder()
		handler.ServeHTTP(recorder, request)
		if recorder.Code != http.StatusOK || recorder.Header().Get("Access-Control-Allow-Origin") != "*" {
			t.Fatalf("unexpected wildcard CORS response: %d %v", recorder.Code, recorder.Header())
		}
	})
}
