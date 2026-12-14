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

const immutableCacheControl = "public, max-age=31536000, immutable"

type tileGetter interface {
	Get(context.Context, string) (int, map[string]string, []byte)
}

type encodedJSON struct {
	payload []byte
	etag    string
}

type packageService struct {
	releases  *releaseManager
	tiles     tileGetter
	publicURL string
	mapName   string
}

type packageRouteKind uint8

const (
	packageRouteInvalid packageRouteKind = iota
	packageRouteRegions
	packageRouteNearby
	packageRouteActiveTileJSON
	packageRouteReleaseTileJSON
	packageRouteTile
)

type parsedPackageRoute struct {
	kind              packageRouteKind
	canonicalPath     string
	releaseIdentifier string
	zoom              uint8
	column            uint32
	row               uint32
}

// parsePackageRoute один раз разбирает маршрут пакетного режима и отсекает синтаксический 404 до семафора.
func parsePackageRoute(requestPath string, aliases map[string]string) (parsedPackageRoute, bool) {
	if requestPath == "/regions" {
		return parsedPackageRoute{kind: packageRouteRegions, canonicalPath: "/regions"}, true
	}
	if requestPath == "/objects/nearby" {
		return parsedPackageRoute{kind: packageRouteNearby, canonicalPath: "/objects/nearby"}, true
	}
	remainder, hasPrefix := strings.CutPrefix(requestPath, "/tiles/")
	if !hasPrefix {
		return parsedPackageRoute{}, false
	}
	sourceName, rest, hasSlash := strings.Cut(remainder, "/")
	if sourceName != "world" && aliases[sourceName] != "world" {
		return parsedPackageRoute{}, false
	}
	if !hasSlash {
		return parsedPackageRoute{kind: packageRouteActiveTileJSON, canonicalPath: "/tiles/world"}, true
	}
	if rest == "" {
		return parsedPackageRoute{kind: packageRouteInvalid}, true
	}
	releaseIdentifier, coordinates, hasCoordinates := strings.Cut(rest, "/")
	if !isValidReleaseName(releaseIdentifier) {
		return parsedPackageRoute{kind: packageRouteInvalid}, true
	}
	if !hasCoordinates {
		canonicalPath := requestPath
		if sourceName != "world" {
			canonicalPath = "/tiles/world/" + releaseIdentifier
		}
		return parsedPackageRoute{
			kind:              packageRouteReleaseTileJSON,
			canonicalPath:     canonicalPath,
			releaseIdentifier: releaseIdentifier,
		}, true
	}
	zoomText, tail, hasSecondSlash := strings.Cut(coordinates, "/")
	if !hasSecondSlash {
		return parsedPackageRoute{kind: packageRouteInvalid}, true
	}
	columnText, rowSegment, hasThirdSlash := strings.Cut(tail, "/")
	if !hasThirdSlash || strings.ContainsRune(rowSegment, '/') {
		return parsedPackageRoute{kind: packageRouteInvalid}, true
	}
	rowText := strings.TrimSuffix(rowSegment, ".mvt")
	zoom, column, row, valid := parseTileCoordinates(zoomText, columnText, rowText, packageMaxZoom)
	if !valid {
		return parsedPackageRoute{kind: packageRouteInvalid}, true
	}
	canonicalPath := requestPath
	if sourceName != "world" {
		canonicalPath = "/tiles/world/" + releaseIdentifier + "/" + coordinates
	}
	return parsedPackageRoute{
		kind:              packageRouteTile,
		canonicalPath:     canonicalPath,
		releaseIdentifier: releaseIdentifier,
		zoom:              zoom,
		column:            column,
		row:               row,
	}, true
}

func (service *packageService) serveRoute(writer http.ResponseWriter, request *http.Request, route parsedPackageRoute) {
	writer.Header().Set("Cache-Control", "no-store")
	switch route.kind {
	case packageRouteRegions, packageRouteNearby:
		query, parseError := url.ParseQuery(request.URL.RawQuery)
		if parseError != nil || len(query["release"]) > 1 || (query.Has("release") && !isValidReleaseName(query.Get("release"))) {
			http.Error(writer, "invalid release parameter", http.StatusBadRequest)
			return
		}
		identifier := query.Get("release")
		if route.kind == packageRouteNearby && identifier == "" {
			http.Error(writer, "release is required; use the release from map TileJSON", http.StatusBadRequest)
			return
		}
		release := service.resolve(writer, request, identifier)
		if release == nil {
			return
		}
		writer.Header().Set("X-Map-Release", release.catalog.Release)
		if route.kind == packageRouteRegions {
			serveEncodedJSON(writer, request, release.encodedRegionsJSON(), identifier != "")
			return
		}
		server := &releaseTileServer{release: release, tiles: service.tiles}
		serveNearbyWithParsedQuery(writer, request, query, server, release.regionCatalog(), release.nearbyPlan)
	case packageRouteActiveTileJSON:
		if release := service.resolve(writer, request, ""); release != nil {
			service.serveTileJSON(writer, request, release, false)
		}
	case packageRouteReleaseTileJSON:
		if release := service.resolve(writer, request, route.releaseIdentifier); release != nil {
			service.serveTileJSON(writer, request, release, true)
		}
	case packageRouteTile:
		release := service.resolve(writer, request, route.releaseIdentifier)
		if release == nil {
			return
		}
		server := &releaseTileServer{release: release, tiles: service.tiles}
		server.serveTile(writer, request, route.zoom, route.column, route.row)
	default:
		http.NotFound(writer, request)
	}
}

func (service *packageService) resolve(writer http.ResponseWriter, request *http.Request, identifier string) *packageRelease {
	if identifier == "" {
		if release := service.releases.current(); release != nil {
			return release
		}
		http.Error(writer, "map release is not ready", http.StatusServiceUnavailable)
		return nil
	}
	release, operationError := service.releases.get(request.Context(), identifier, "")
	if operationError != nil {
		status := http.StatusServiceUnavailable
		if errors.Is(operationError, errReleaseNotFound) {
			status = http.StatusNotFound
		}
		http.Error(writer, "map release unavailable", status)
		return nil
	}
	return release
}

func (service *packageService) serveTileJSON(writer http.ResponseWriter, request *http.Request, release *packageRelease, immutable bool) {
	mapName := service.mapName
	if mapName == "" {
		mapName = defaultMapName
	}
	encoded, encodeError := release.encodedTileJSON(service.publicURL, mapName)
	if encodeError != nil {
		writer.Header().Set("Cache-Control", "no-store")
		http.Error(writer, "invalid map metadata", http.StatusInternalServerError)
		return
	}
	writer.Header().Set("X-Map-Release", release.catalog.Release)
	serveEncodedJSON(writer, request, encoded, immutable)
}

func encodeJSON(value any) (encodedJSON, error) {
	payload, operationError := json.Marshal(value)
	if operationError != nil {
		return encodedJSON{}, operationError
	}
	digest := sha256.Sum256(payload)
	return encodedJSON{
		payload: payload,
		etag:    `"` + hex.EncodeToString(digest[:]) + `"`,
	}, nil
}

func serveMapJSON(writer http.ResponseWriter, request *http.Request, value any, immutable bool) {
	encoded, operationError := encodeJSON(value)
	if operationError != nil {
		writer.Header().Set("Cache-Control", "no-store")
		http.Error(writer, "invalid map metadata", http.StatusInternalServerError)
		return
	}
	serveEncodedJSON(writer, request, encoded, immutable)
}

func serveEncodedJSON(writer http.ResponseWriter, request *http.Request, encoded encodedJSON, immutable bool) {
	writer.Header().Set("ETag", encoded.etag)
	writer.Header().Set("Content-Type", "application/json")
	if immutable {
		writer.Header().Set("Cache-Control", immutableCacheControl)
	} else {
		writer.Header().Set("Cache-Control", "no-cache")
	}
	http.ServeContent(writer, request, "", time.Time{}, bytes.NewReader(encoded.payload))
}

type releaseTileServer struct {
	release *packageRelease
	tiles   tileGetter
}

func (server *releaseTileServer) serveTile(writer http.ResponseWriter, request *http.Request, zoom uint8, column, row uint32) int {
	definition, exists := server.release.catalog.owner(zoom, column, row)
	if !exists {
		writer.Header().Set("X-Map-Release", server.release.catalog.Release)
		writer.Header().Set("Cache-Control", immutableCacheControl)
		writer.WriteHeader(http.StatusNoContent)
		return http.StatusNoContent
	}
	return server.serveTileWithDefinition(writer, request, definition, zoom, column, row)
}

func (server *releaseTileServer) serveTileWithDefinition(writer http.ResponseWriter, request *http.Request, definition packageDefinition, zoom uint8, column, row uint32) int {
	writer.Header().Set("X-Map-Release", server.release.catalog.Release)
	if definition.Archive == nil {
		writer.Header().Set("Cache-Control", immutableCacheControl)
		writer.WriteHeader(http.StatusNoContent)
		return http.StatusNoContent
	}
	header, headerPresent := server.release.headers[definition.Archive.Key]
	if !headerPresent {
		writer.Header().Set("Cache-Control", "no-store")
		http.Error(writer, "package storage unavailable", http.StatusBadGateway)
		return http.StatusBadGateway
	}
	if zoom < header.MinZoom || zoom > header.MaxZoom {
		writer.Header().Set("Cache-Control", immutableCacheControl)
		writer.WriteHeader(http.StatusNoContent)
		return http.StatusNoContent
	}
	path := formatTileStoragePath(strings.TrimSuffix(definition.Archive.Key, ".pmtiles"), zoom, column, row)
	status, headers, payload := server.tiles.Get(request.Context(), path)
	if request.Context().Err() != nil || status == http.StatusServiceUnavailable {
		writer.Header().Set("Cache-Control", "no-store")
		http.Error(writer, "tile request cancelled", http.StatusServiceUnavailable)
		return http.StatusServiceUnavailable
	}
	if status != http.StatusOK && status != http.StatusNoContent {
		writer.Header().Set("Cache-Control", "no-store")
		http.Error(writer, "package storage unavailable", http.StatusBadGateway)
		return http.StatusBadGateway
	}
	for _, name := range [3]string{"Content-Type", "Content-Encoding", "ETag"} {
		if value := headers[name]; value != "" {
			writer.Header().Set(name, value)
		}
	}
	writer.Header().Set("Cache-Control", immutableCacheControl)
	if status == http.StatusNoContent {
		writer.WriteHeader(status)
		return status
	}
	http.ServeContent(writer, request, "", time.Time{}, bytes.NewReader(payload))
	return status
}

// readRawTile читает сырой байтовый буфер плитки напрямую из PMTiles-хранилища без прослойки HTTP-рекордера.
func (server *releaseTileServer) readRawTile(requestContext context.Context, regionName string, tile maptile.Tile) ([]byte, bool, error) {
	if operationError := requestContext.Err(); operationError != nil {
		return nil, false, operationError
	}
	zoom := uint8(tile.Z)
	definition, exists := server.release.catalog.owner(zoom, tile.X, tile.Y)
	if !exists || definition.Package != regionName {
		return nil, false, fmt.Errorf("tile %s/%d/%d/%d does not match package owner", regionName, tile.Z, tile.X, tile.Y)
	}
	if definition.Archive == nil {
		return nil, true, nil
	}
	header, headerPresent := server.release.headers[definition.Archive.Key]
	if !headerPresent {
		return nil, false, fmt.Errorf("missing verified header for %s", definition.Archive.Key)
	}
	if zoom < header.MinZoom || zoom > header.MaxZoom {
		return nil, true, nil
	}
	path := formatTileStoragePath(strings.TrimSuffix(definition.Archive.Key, ".pmtiles"), zoom, tile.X, tile.Y)
	status, _, payload := server.tiles.Get(requestContext, path)
	if operationError := requestContext.Err(); operationError != nil {
		return nil, false, operationError
	}
	if status == http.StatusServiceUnavailable {
		return nil, false, errDirectoryBusy
	}
	if status == http.StatusNoContent {
		return nil, true, nil
	}
	if status != http.StatusOK {
		return nil, false, fmt.Errorf("tile %s returned %d", path, status)
	}
	if len(payload) > maxTilePayloadBytes {
		return nil, false, errTileTooLarge
	}
	return payload, false, nil
}

func formatTileStoragePath(archivePrefix string, zoom uint8, column, row uint32) string {
	var buffer [96]byte
	result := buffer[:0]
	result = append(result, '/')
	result = append(result, archivePrefix...)
	result = append(result, '/')
	result = strconv.AppendUint(result, uint64(zoom), 10)
	result = append(result, '/')
	result = strconv.AppendUint(result, uint64(column), 10)
	result = append(result, '/')
	result = strconv.AppendUint(result, uint64(row), 10)
	result = append(result, ".mvt"...)
	return string(result)
}

func (release *packageRelease) ensureMetadata() {
	release.metadataOnce.Do(func() {
		defaultLayers := []string{"building", "poi"}
		availableLayers := make(map[string]struct{}, 32)
		for _, layer := range defaultLayers {
			availableLayers[layer] = struct{}{}
		}
		regions := make([]region, 0, len(release.catalog.Coverage))
		for _, name := range release.catalog.Coverage {
			definition := release.catalog.Packages[name]
			regions = append(regions, region{
				Name:            name,
				Bounds:          [4]float64(definition.Bounds),
				Zoom:            packageMaxZoom,
				Revision:        release.catalog.Release,
				ArchiveRevision: definition.Revision,
				Layers:          definition.Layers,
			})
			for _, layer := range definition.Layers {
				availableLayers[layer] = struct{}{}
			}
		}
		release.cachedRegions = regionCatalog{
			Release:         release.catalog.Release,
			DefaultLayers:   defaultLayers,
			Regions:         regions,
			availableLayers: availableLayers,
		}
		if encoded, encodeError := encodeJSON(release.cachedRegions); encodeError == nil {
			release.regionsJSON = encoded
		}

		// В TileJSON перечисляем все слои, включая слои обзорного архива overview.
		tileJSONLayers := make(map[string]struct{}, len(availableLayers))
		for _, definition := range release.catalog.Packages {
			for _, layer := range definition.Layers {
				tileJSONLayers[layer] = struct{}{}
			}
		}
		names := make([]string, 0, len(tileJSONLayers))
		for name := range tileJSONLayers {
			names = append(names, name)
		}
		sort.Strings(names)
		vectorLayers := make([]map[string]any, 0, len(names))
		for _, name := range names {
			vectorLayers = append(vectorLayers, map[string]any{"id": name, "fields": map[string]string{}})
		}
		release.vectorLayers = vectorLayers
	})
}

func (release *packageRelease) regionCatalog() regionCatalog {
	release.ensureMetadata()
	return release.cachedRegions
}

func (release *packageRelease) encodedRegionsJSON() encodedJSON {
	release.ensureMetadata()
	return release.regionsJSON
}

func (release *packageRelease) encodedTileJSON(publicURL, mapName string) (encodedJSON, error) {
	release.ensureMetadata()
	cacheKey := publicURL + "\x00" + mapName
	release.tileJSONMutex.RLock()
	if release.tileJSONKey == cacheKey {
		cached := release.tileJSONCached
		release.tileJSONMutex.RUnlock()
		return cached, nil
	}
	release.tileJSONMutex.RUnlock()

	identifier := release.catalog.Release
	encoded, encodeError := encodeJSON(map[string]any{
		"tilejson":      "3.0.0",
		"name":          mapName,
		"scheme":        "xyz",
		"minzoom":       0,
		"maxzoom":       packageMaxZoom,
		"bounds":        []float64{-180, -packageWorldMaxLatitude, 180, packageWorldMaxLatitude},
		"tiles":         []string{publicURL + "/world/" + identifier + "/{z}/{x}/{y}.mvt"},
		"vector_layers": release.vectorLayers,
		"release":       identifier,
		"objects_url":   strings.TrimSuffix(publicURL, "/tiles") + "/objects/nearby?release=" + identifier,
		"attribution":   `<a href="https://www.openstreetmap.org/copyright">© OpenStreetMap contributors</a> · <a href="https://openmaptiles.org/">© OpenMapTiles</a>`,
	})
	if encodeError != nil {
		return encodedJSON{}, encodeError
	}

	release.tileJSONMutex.Lock()
	release.tileJSONKey = cacheKey
	release.tileJSONCached = encoded
	release.tileJSONMutex.Unlock()
	return encoded, nil
}

func (release *packageRelease) nearbyPlan(latitude, longitude, radius float64, layers map[string]bool) ([]regionTiles, error) {
	world := region{Bounds: [4]float64{-180, -maxSearchLatitude, 180, maxSearchLatitude}, Zoom: packageMaxZoom}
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
		index, tracked := indexes[definition.Package]
		if !tracked {
			if !layersSupportAny(definition.Layers, layers) {
				continue
			}
			entry := region{
				Name:     definition.Package,
				Bounds:   [4]float64(definition.Bounds),
				Zoom:     packageMaxZoom,
				Revision: release.catalog.Release,
				Layers:   definition.Layers,
			}
			index = len(plan)
			indexes[definition.Package] = index
			plan = append(plan, regionTiles{entry: entry, tiles: make([]maptile.Tile, 0, 4)})
		}
		plan[index].tiles = append(plan[index].tiles, tile)
	}
	return plan, nil
}
