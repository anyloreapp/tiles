package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/paulmach/orb/maptile"
)

type tileGetter interface {
	Get(context.Context, string) (int, map[string]string, []byte)
}

type packageService struct {
	releases  *releaseManager
	tiles     tileGetter
	publicURL string
	mapName   string
}

func packageRoute(path string, aliases map[string]string) (string, bool) {
	if path == "/regions" || path == "/objects/nearby" {
		return path, true
	}
	if !strings.HasPrefix(path, "/tiles/") {
		return "", false
	}
	parts := strings.Split(strings.TrimPrefix(path, "/tiles/"), "/")
	if parts[0] != "world" && aliases[parts[0]] != "world" {
		return "", false
	}
	parts[0] = "world"
	return "/tiles/" + strings.Join(parts, "/"), true
}

func (service *packageService) ServeHTTP(writer http.ResponseWriter, request *http.Request) {
	writer.Header().Set("Cache-Control", "no-store")
	if request.URL.Path == "/objects/nearby" || request.URL.Path == "/regions" {
		query, err := url.ParseQuery(request.URL.RawQuery)
		if err != nil || len(query["release"]) > 1 || (query.Has("release") && !releaseNamePattern.MatchString(query.Get("release"))) {
			http.Error(writer, "invalid release parameter", http.StatusBadRequest)
			return
		}
		identifier := query.Get("release")
		if request.URL.Path == "/objects/nearby" && identifier == "" {
			http.Error(writer, "release is required; use the release from map TileJSON", http.StatusBadRequest)
			return
		}
		release := service.resolve(writer, request, identifier)
		if release == nil {
			return
		}
		writer.Header().Set("X-Map-Release", release.catalog.Release)
		catalog := release.regionCatalog()
		if request.URL.Path == "/regions" {
			serveMapJSON(writer, request, catalog, identifier != "")
			return
		}
		server := &releaseTileServer{release: release, tiles: service.tiles}
		serveNearbyWithPlanner(writer, request, server, catalog, release.nearbyPlan)
		return
	}
	parts := strings.Split(strings.TrimPrefix(request.URL.Path, "/tiles/world"), "/")
	if len(parts) == 1 && parts[0] == "" {
		release := service.resolve(writer, request, "")
		if release != nil {
			service.serveTileJSON(writer, request, release, false)
		}
		return
	}
	if len(parts) < 2 || parts[0] != "" {
		http.NotFound(writer, request)
		return
	}
	parts = parts[1:]
	if len(parts) == 1 {
		if !releaseNamePattern.MatchString(parts[0]) {
			http.NotFound(writer, request)
			return
		}
		if release := service.resolve(writer, request, parts[0]); release != nil {
			service.serveTileJSON(writer, request, release, true)
		}
		return
	}
	if len(parts) == 3 && validCoordinates(parts[0], parts[1], strings.TrimSuffix(parts[2], ".mvt")) {
		zoom, _ := strconv.Atoi(parts[0])
		if zoom > 14 {
			http.NotFound(writer, request)
			return
		}
		// Transitional XYZ aliases cannot pin a whole viewport. Only TileJSON's
		// versioned URLs provide that guarantee; never cache these redirects.
		release := service.resolve(writer, request, "")
		if release != nil {
			http.Redirect(writer, request, service.publicURL+"/world/"+release.catalog.Release+"/"+strings.Join(parts, "/"), http.StatusTemporaryRedirect)
		}
		return
	}
	if len(parts) != 4 || !releaseNamePattern.MatchString(parts[0]) || !validCoordinates(parts[1], parts[2], strings.TrimSuffix(parts[3], ".mvt")) {
		http.NotFound(writer, request)
		return
	}
	zoom, _ := strconv.ParseUint(parts[1], 10, 8)
	column, _ := strconv.ParseUint(parts[2], 10, 32)
	row, _ := strconv.ParseUint(strings.TrimSuffix(parts[3], ".mvt"), 10, 32)
	if zoom > 14 {
		http.NotFound(writer, request)
		return
	}
	release := service.resolve(writer, request, parts[0])
	if release == nil {
		return
	}
	server := &releaseTileServer{release: release, tiles: service.tiles}
	server.serveTile(writer, request, uint8(zoom), uint32(column), uint32(row))
}

func (service *packageService) resolve(writer http.ResponseWriter, request *http.Request, identifier string) *packageRelease {
	if identifier == "" {
		if release := service.releases.current(); release != nil {
			return release
		}
		http.Error(writer, "map release is not ready", http.StatusServiceUnavailable)
		return nil
	}
	release, err := service.releases.get(request.Context(), identifier, "")
	if err != nil {
		status := http.StatusServiceUnavailable
		if errors.Is(err, errReleaseNotFound) {
			status = http.StatusNotFound
		}
		http.Error(writer, "map release unavailable", status)
		return nil
	}
	return release
}

func (service *packageService) serveTileJSON(writer http.ResponseWriter, request *http.Request, release *packageRelease, immutable bool) {
	available := make(map[string]bool)
	for _, definition := range release.catalog.Packages {
		for _, layer := range definition.Layers {
			available[layer] = true
		}
	}
	names := make([]string, 0, len(available))
	for name := range available {
		names = append(names, name)
	}
	sort.Strings(names)
	layers := make([]map[string]any, 0, len(names))
	for _, name := range names {
		layers = append(layers, map[string]any{"id": name, "fields": map[string]string{}})
	}
	identifier := release.catalog.Release
	mapName := service.mapName
	if mapName == "" {
		mapName = "Anylore"
	}
	writer.Header().Set("X-Map-Release", identifier)
	serveMapJSON(writer, request, map[string]any{
		"tilejson": "3.0.0", "name": mapName, "scheme": "xyz", "minzoom": 0, "maxzoom": 14,
		"bounds":        []float64{-180, -85.0511287, 180, 85.0511287},
		"tiles":         []string{service.publicURL + "/world/" + identifier + "/{z}/{x}/{y}.mvt"},
		"vector_layers": layers, "release": identifier,
		"objects_url": strings.TrimSuffix(service.publicURL, "/tiles") + "/objects/nearby?release=" + identifier,
		"attribution": `<a href="https://www.openstreetmap.org/copyright">© OpenStreetMap contributors</a> · <a href="https://openmaptiles.org/">© OpenMapTiles</a>`,
	}, immutable)
}

func serveMapJSON(writer http.ResponseWriter, request *http.Request, value any, immutable bool) {
	payload, err := json.Marshal(value)
	if err != nil {
		http.Error(writer, "invalid map metadata", http.StatusInternalServerError)
		return
	}
	digest := sha256.Sum256(payload)
	writer.Header().Set("ETag", `"`+hex.EncodeToString(digest[:])+`"`)
	writer.Header().Set("Content-Type", "application/json")
	writer.Header().Set("Cache-Control", "no-cache")
	if immutable {
		writer.Header().Set("Cache-Control", "public, max-age=31536000, immutable")
	}
	http.ServeContent(writer, request, "", time.Time{}, bytes.NewReader(payload))
}

type releaseTileServer struct {
	release *packageRelease
	tiles   tileGetter
}

func (server *releaseTileServer) ServeHTTP(writer http.ResponseWriter, request *http.Request) int {
	parts := strings.Split(strings.TrimPrefix(request.URL.Path, "/"), "/")
	if len(parts) != 4 || !validCoordinates(parts[1], parts[2], strings.TrimSuffix(parts[3], ".mvt")) {
		writer.WriteHeader(404)
		return 404
	}
	zoom, _ := strconv.ParseUint(parts[1], 10, 8)
	column, _ := strconv.ParseUint(parts[2], 10, 32)
	row, _ := strconv.ParseUint(strings.TrimSuffix(parts[3], ".mvt"), 10, 32)
	definition, exists := server.release.catalog.owner(uint8(zoom), uint32(column), uint32(row))
	if !exists || definition.Package != parts[0] {
		writer.WriteHeader(404)
		return 404
	}
	return server.serveTile(writer, request, uint8(zoom), uint32(column), uint32(row))
}

func (server *releaseTileServer) serveTile(writer http.ResponseWriter, request *http.Request, zoom uint8, column, row uint32) int {
	writer.Header().Set("X-Map-Release", server.release.catalog.Release)
	definition, exists := server.release.catalog.owner(zoom, column, row)
	if !exists || definition.Archive == nil {
		writer.Header().Set("Cache-Control", "public, max-age=31536000, immutable")
		writer.WriteHeader(http.StatusNoContent)
		return http.StatusNoContent
	}
	header := server.release.headers[definition.Archive.Key]
	if zoom < header.MinZoom || zoom > header.MaxZoom {
		writer.Header().Set("Cache-Control", "public, max-age=31536000, immutable")
		writer.WriteHeader(http.StatusNoContent)
		return http.StatusNoContent
	}
	path := fmt.Sprintf("/%s/%d/%d/%d.mvt", strings.TrimSuffix(definition.Archive.Key, ".pmtiles"), zoom, column, row)
	status, headers, payload := server.tiles.Get(request.Context(), path)
	if request.Context().Err() != nil {
		writer.Header().Set("Cache-Control", "no-store")
		http.Error(writer, "tile request cancelled", http.StatusServiceUnavailable)
		return http.StatusServiceUnavailable
	}
	if status != http.StatusOK && status != http.StatusNoContent {
		writer.Header().Set("Cache-Control", "no-store")
		http.Error(writer, "package storage unavailable", http.StatusBadGateway)
		return http.StatusBadGateway
	}
	for _, name := range []string{"Content-Type", "Content-Encoding", "ETag"} {
		if value := headers[name]; value != "" {
			writer.Header().Set(name, value)
		}
	}
	writer.Header().Set("Cache-Control", "public, max-age=31536000, immutable")
	if status == http.StatusNoContent {
		writer.WriteHeader(status)
		return status
	}
	http.ServeContent(writer, request, "", time.Time{}, bytes.NewReader(payload))
	return status
}

func (release *packageRelease) regionCatalog() regionCatalog {
	catalog := regionCatalog{Release: release.catalog.Release, DefaultLayers: []string{"building", "poi"}, Regions: make([]region, 0, len(release.catalog.Coverage))}
	for _, name := range release.catalog.Coverage {
		definition := release.catalog.Packages[name]
		catalog.Regions = append(catalog.Regions, region{Name: name, Bounds: [4]float64(definition.Bounds), Zoom: 14,
			Revision: release.catalog.Release, ArchiveRevision: definition.Revision, Layers: definition.Layers})
	}
	return catalog
}

func (release *packageRelease) nearbyPlan(latitude, longitude, radius float64, layers map[string]bool) ([]regionTiles, error) {
	world := region{Bounds: [4]float64{-180, -85.0511, 180, 85.0511}, Zoom: 14}
	tiles := nearbyTiles(world, latitude, longitude, radius, maxSearchTiles)
	if len(tiles) > maxSearchTiles {
		return nil, errors.New("search covers too many tiles; reduce radius")
	}
	var plan []regionTiles
	indexes := make(map[string]int)
	for _, tile := range tiles {
		definition, present := release.catalog.owner(uint8(tile.Z), tile.X, tile.Y)
		if !present || definition.Archive == nil {
			continue
		}
		entry := region{Name: definition.Package, Bounds: [4]float64(definition.Bounds), Zoom: 14, Revision: release.catalog.Release, Layers: definition.Layers}
		if !regionSupportsAnyLayer(entry, layers) {
			continue
		}
		index, present := indexes[definition.Package]
		if !present {
			index = len(plan)
			indexes[definition.Package] = index
			plan = append(plan, regionTiles{entry: entry, tiles: []maptile.Tile{}})
		}
		plan[index].tiles = append(plan[index].tiles, tile)
	}
	return plan, nil
}
