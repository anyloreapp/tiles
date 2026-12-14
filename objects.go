package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"

	"github.com/paulmach/orb"
	"github.com/paulmach/orb/geojson"
	"github.com/paulmach/orb/maptile"
)

const (
	maxSearchRadiusMeters   = 250
	maxSearchTiles          = 32
	defaultSearchResults    = 100
	maxSearchResults        = 200
	maxSearchLatitude       = 85.0511
	metersPerLatitudeDegree = 111195.0
)

type nearbyObject struct {
	SourceKey      string           `json:"source_key"`
	Layer          string           `json:"layer"`
	Region         string           `json:"region"`
	Revision       string           `json:"revision"`
	DistanceMeters float64          `json:"distance_meters"`
	Feature        *geojson.Feature `json:"feature"`
}

type nearbyResponse struct {
	Release   string         `json:"release,omitempty"`
	Objects   []nearbyObject `json:"objects"`
	Truncated bool           `json:"truncated"`
}

type regionTiles struct {
	entry region
	tiles []maptile.Tile
}

type nearbyPlanner func(float64, float64, float64, map[string]bool) ([]regionTiles, error)

type directTileReader interface {
	readRawTile(context.Context, string, maptile.Tile) ([]byte, bool, error)
}

type tileHandlerAdapter struct {
	server tileHandler
}

func (adapter tileHandlerAdapter) readRawTile(requestContext context.Context, name string, tile maptile.Tile) ([]byte, bool, error) {
	return readTileWithContext(requestContext, adapter.server, name, tile)
}

type objectLookupKey struct {
	layer     string
	sourceKey string
}

func serveNearby(writer http.ResponseWriter, request *http.Request, tileServer tileHandler, catalog regionCatalog) {
	serveNearbyWithPlanner(writer, request, tileServer, catalog, func(latitude, longitude, radius float64, layers map[string]bool) ([]regionTiles, error) {
		return planRegionTiles(catalog, latitude, longitude, radius, layers)
	})
}

func planRegionTiles(catalog regionCatalog, latitude, longitude, radius float64, layers map[string]bool) ([]regionTiles, error) {
	var plan []regionTiles
	readTiles := 0
	for _, entry := range catalog.Regions {
		if !layersSupportAny(entry.Layers, layers) {
			continue
		}
		tiles := nearbyTiles(entry, latitude, longitude, radius, maxSearchTiles-readTiles)
		if readTiles+len(tiles) > maxSearchTiles {
			return nil, errors.New("search covers too many tiles; reduce radius")
		}
		readTiles += len(tiles)
		if len(tiles) > 0 {
			plan = append(plan, regionTiles{entry: entry, tiles: tiles})
		}
	}
	return plan, nil
}

func serveNearbyWithPlanner(writer http.ResponseWriter, request *http.Request, tileServer tileHandler, catalog regionCatalog, planner nearbyPlanner) {
	writer.Header().Set("Cache-Control", "no-store")
	query, parseError := url.ParseQuery(request.URL.RawQuery)
	if parseError != nil {
		if len(catalog.Regions) == 0 {
			http.Error(writer, "region catalog is not configured", http.StatusServiceUnavailable)
			return
		}
		http.Error(writer, "invalid query encoding", http.StatusBadRequest)
		return
	}
	serveNearbyWithParsedQuery(writer, request, query, tileHandlerAdapter{server: tileServer}, catalog, planner)
}

func serveNearbyWithParsedQuery(writer http.ResponseWriter, request *http.Request, query url.Values, tileServer directTileReader, catalog regionCatalog, planner nearbyPlanner) {
	if len(catalog.Regions) == 0 {
		http.Error(writer, "region catalog is not configured", http.StatusServiceUnavailable)
		return
	}
	latitude, longitude, radius, layers, limit, queryError := parseNearbyQueryValues(query, catalog)
	if queryError != nil {
		http.Error(writer, queryError.Error(), http.StatusBadRequest)
		return
	}
	selectedLayers := make(map[string]bool, len(layers))
	for _, layer := range layers {
		selectedLayers[layer] = true
	}
	plan, planError := planner(latitude, longitude, radius, selectedLayers)
	if planError != nil {
		http.Error(writer, planError.Error(), http.StatusUnprocessableEntity)
		return
	}
	if request.Method == http.MethodHead {
		writer.Header().Set("Content-Type", "application/json")
		return
	}

	projection := newLocalProjection(orb.Point{longitude, latitude})
	selectedObjects := make(map[objectLookupKey]nearbyObject)
	budget := &nearbyBudget{}
	for _, planned := range plan {
		entry := planned.entry
		activeLayers := intersectLayers(entry.Layers, selectedLayers)
		if len(activeLayers) == 0 {
			continue
		}
		// Сначала собираем все фрагменты объекта внутри одного региона,
		// чтобы не смешивать геометрию разных редакций при сравнении снимков.
		regionObjects := make(map[objectLookupKey]nearbyObject)
		for _, tile := range planned.tiles {
			if request.Context().Err() != nil {
				http.Error(writer, "tile request cancelled", http.StatusServiceUnavailable)
				return
			}
			payload, missing, tileError := tileServer.readRawTile(request.Context(), entry.Name, tile)
			if tileError != nil {
				if request.Context().Err() != nil || errors.Is(tileError, errDirectoryBusy) || errors.Is(tileError, context.Canceled) || errors.Is(tileError, context.DeadlineExceeded) {
					http.Error(writer, "tile request cancelled", http.StatusServiceUnavailable)
					return
				}
				http.Error(writer, "tile read failed", http.StatusBadGateway)
				return
			}
			if missing {
				continue
			}
			decodedLayers, decodeError := decodeTileMVTWithBudget(payload, budget)
			if decodeError != nil {
				if errors.Is(decodeError, errSearchTooLarge) {
					http.Error(writer, errSearchTooLarge.Error(), http.StatusUnprocessableEntity)
					return
				}
				http.Error(writer, "tile decode failed", http.StatusBadGateway)
				return
			}
			for _, layer := range decodedLayers {
				if !hasMapKey(activeLayers, layer.Name) {
					continue
				}
				layer.ProjectToWGS84(tile)
				for _, feature := range layer.Features {
					if request.Context().Err() != nil {
						http.Error(writer, "tile request cancelled", http.StatusServiceUnavailable)
						return
					}
					if feature == nil || feature.Geometry == nil {
						continue
					}
					distance := projection.distanceMetersWithin(feature.Geometry, radius)
					if math.IsNaN(distance) || math.IsInf(distance, 0) || distance > radius {
						continue
					}
					identifier, validIdentifier := featureIdentifier(feature.ID)
					explicitKey, hasExplicitKey := explicitOSMSourceKey(feature.Properties)
					if !validIdentifier && !hasExplicitKey {
						continue
					}
					if !validIdentifier {
						// Устойчивая source_key остаётся, но округлённый ID нельзя возвращать клиенту.
						feature.ID = nil
					}
					key := explicitKey
					if !hasExplicitKey {
						key = "archive:" + entry.Name + ":" + layer.Name + ":" + identifier
					}
					object := nearbyObject{
						SourceKey:      key,
						Layer:          layer.Name,
						Region:         entry.Name,
						Revision:       entry.Revision,
						DistanceMeters: distance,
						Feature:        feature,
					}
					lookup := objectLookupKey{layer: layer.Name, sourceKey: key}
					if previous, exists := regionObjects[lookup]; exists {
						regionObjects[lookup] = mergeObjectParts(previous, object)
					} else {
						if reserveError := reserveSearch(&budget.objects, 1, maxSearchObjects); reserveError != nil {
							http.Error(writer, reserveError.Error(), http.StatusUnprocessableEntity)
							return
						}
						regionObjects[lookup] = object
					}
				}
			}
		}
		for lookup, object := range regionObjects {
			if previous, exists := selectedObjects[lookup]; exists {
				selectedObjects[lookup] = mergeObjectParts(previous, object)
			} else {
				selectedObjects[lookup] = object
			}
		}
	}

	result := nearbyResponse{
		Release: catalog.Release,
		Objects: make([]nearbyObject, 0, len(selectedObjects)),
	}
	for _, object := range selectedObjects {
		result.Objects = append(result.Objects, object)
	}
	sort.Slice(result.Objects, func(first, second int) bool {
		if result.Objects[first].DistanceMeters != result.Objects[second].DistanceMeters {
			return result.Objects[first].DistanceMeters < result.Objects[second].DistanceMeters
		}
		if result.Objects[first].Layer != result.Objects[second].Layer {
			return result.Objects[first].Layer < result.Objects[second].Layer
		}
		return result.Objects[first].SourceKey < result.Objects[second].SourceKey
	})
	if len(result.Objects) > limit {
		result.Objects = result.Objects[:limit]
		result.Truncated = true
	}
	for index := range result.Objects {
		result.Objects[index].DistanceMeters = math.Round(result.Objects[index].DistanceMeters*10) / 10
	}
	if !nearbyResponseFits(result) {
		http.Error(writer, errSearchTooLarge.Error(), http.StatusUnprocessableEntity)
		return
	}
	payload, marshalError := json.Marshal(result)
	if marshalError != nil {
		http.Error(writer, "tile contains invalid object data", http.StatusBadGateway)
		return
	}
	if len(payload) > maxSearchResponseBytes {
		http.Error(writer, errSearchTooLarge.Error(), http.StatusUnprocessableEntity)
		return
	}
	writer.Header().Set("Content-Type", "application/json")
	_, _ = writer.Write(payload)
	_, _ = writer.Write([]byte{'\n'})
}

func mergeObjectParts(previous, current nearbyObject) nearbyObject {
	chosen := previous
	if current.DistanceMeters < previous.DistanceMeters {
		chosen = current
	}
	// Редакция в ответе обязана описывать всю его геометрию и атрибуты целиком.
	if previous.Revision != current.Revision || orb.Equal(previous.Feature.Geometry, current.Feature.Geometry) {
		return chosen
	}
	parts, isCollection := previous.Feature.Geometry.(orb.Collection)
	if !isCollection {
		parts = orb.Collection{previous.Feature.Geometry}
	}
	additions, isAdditionCollection := current.Feature.Geometry.(orb.Collection)
	if !isAdditionCollection {
		additions = orb.Collection{current.Feature.Geometry}
	}
	var uniqueAdditions orb.Collection
	for _, addition := range additions {
		if !containsGeometry(parts, addition) && !containsGeometry(uniqueAdditions, addition) {
			uniqueAdditions = append(uniqueAdditions, addition)
		}
	}
	if len(uniqueAdditions) == 0 {
		if chosen.Feature == previous.Feature {
			return chosen
		}
		merged := *chosen.Feature
		merged.Geometry = previous.Feature.Geometry
		chosen.Feature = &merged
		return chosen
	}
	combined := make(orb.Collection, 0, len(parts)+len(uniqueAdditions))
	combined = append(combined, parts...)
	combined = append(combined, uniqueAdditions...)
	merged := *chosen.Feature
	merged.Geometry = combined
	chosen.Feature = &merged
	return chosen
}

func containsGeometry(collection orb.Collection, target orb.Geometry) bool {
	for _, candidate := range collection {
		if orb.Equal(candidate, target) {
			return true
		}
	}
	return false
}

func parseNearbyQuery(request *http.Request, catalog regionCatalog) (float64, float64, float64, []string, int, error) {
	query, parseError := url.ParseQuery(request.URL.RawQuery)
	if parseError != nil {
		return 0, 0, 0, nil, 0, errors.New("invalid query encoding")
	}
	return parseNearbyQueryValues(query, catalog)
}

func parseNearbyQueryValues(query url.Values, catalog regionCatalog) (float64, float64, float64, []string, int, error) {
	for _, name := range [5]string{"latitude", "longitude", "radius", "layers", "limit"} {
		if len(query[name]) > 1 {
			return 0, 0, 0, nil, 0, fmt.Errorf("query parameter %q must occur only once", name)
		}
	}
	latitude, latitudeError := strconv.ParseFloat(query.Get("latitude"), 64)
	longitude, longitudeError := strconv.ParseFloat(query.Get("longitude"), 64)
	radius, radiusError := strconv.ParseFloat(query.Get("radius"), 64)
	if latitudeError != nil || longitudeError != nil || radiusError != nil ||
		math.IsNaN(latitude) || math.IsNaN(longitude) || math.IsNaN(radius) ||
		math.IsInf(latitude, 0) || math.IsInf(longitude, 0) || math.IsInf(radius, 0) ||
		latitude < -maxSearchLatitude || latitude > maxSearchLatitude || longitude < -180 || longitude > 180 ||
		radius < 1 || radius > maxSearchRadiusMeters {
		return 0, 0, 0, nil, 0, errors.New("latitude, longitude and radius (1..250 meters) are required")
	}
	layers := catalog.DefaultLayers
	if query.Has("layers") {
		layers = strings.Split(query.Get("layers"), ",")
	}
	available := catalog.availableLayers
	if available == nil {
		available = make(map[string]struct{})
		if catalog.Release != "" {
			for _, layer := range catalog.DefaultLayers {
				available[layer] = struct{}{}
			}
		}
		for _, entry := range catalog.Regions {
			for _, layer := range entry.Layers {
				available[layer] = struct{}{}
			}
		}
	}
	seen := make(map[string]struct{}, len(layers))
	for _, layer := range layers {
		if !hasMapKey(available, layer) || hasMapKey(seen, layer) {
			return 0, 0, 0, nil, 0, fmt.Errorf("invalid layer %q", layer)
		}
		seen[layer] = struct{}{}
	}
	limit := defaultSearchResults
	if query.Has("limit") {
		parsed, parseError := strconv.Atoi(query.Get("limit"))
		if parseError != nil || parsed < 1 || parsed > maxSearchResults {
			return 0, 0, 0, nil, 0, errors.New("limit must be between 1 and 200")
		}
		limit = parsed
	}
	return latitude, longitude, radius, layers, limit, nil
}

func layersSupportAny(regionLayers []string, requested map[string]bool) bool {
	for _, layer := range regionLayers {
		if requested[layer] {
			return true
		}
	}
	return false
}

func intersectLayers(regionLayers []string, requested map[string]bool) map[string]struct{} {
	result := make(map[string]struct{}, len(requested))
	for _, layer := range regionLayers {
		if requested[layer] {
			result[layer] = struct{}{}
		}
	}
	return result
}

func readTile(request *http.Request, server tileHandler, name string, tile maptile.Tile) ([]byte, bool, error) {
	return readTileWithContext(request.Context(), server, name, tile)
}

func readTileWithContext(requestContext context.Context, server tileHandler, name string, tile maptile.Tile) ([]byte, bool, error) {
	if operationError := requestContext.Err(); operationError != nil {
		return nil, false, operationError
	}
	if directReader, supported := server.(directTileReader); supported {
		return directReader.readRawTile(requestContext, name, tile)
	}
	path := formatTileStoragePath(name, uint8(tile.Z), tile.X, tile.Y)
	if getter, supported := server.(tileGetter); supported {
		status, _, payload := getter.Get(requestContext, path)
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

	forwarded, requestError := http.NewRequestWithContext(requestContext, http.MethodGet, path, nil)
	if requestError != nil {
		return nil, false, requestError
	}
	response := &tileResponse{header: make(http.Header)}
	server.ServeHTTP(response, forwarded)
	if operationError := requestContext.Err(); operationError != nil {
		return nil, false, operationError
	}
	if response.err != nil {
		return nil, false, response.err
	}
	// PMTiles использует 204 для отсутствующей плитки; 404 может означать недоступный архив или сбой хранилища.
	if response.status == http.StatusNoContent {
		return nil, true, nil
	}
	if response.status != http.StatusOK {
		return nil, false, fmt.Errorf("tile %s returned %d", path, response.status)
	}
	return response.body.Bytes(), false, nil
}

func nearbyTiles(entry region, latitude, longitude, radius float64, maximum int) []maptile.Tile {
	latitudeDelta := radius / metersPerLatitudeDegree
	south := math.Max(-maxSearchLatitude, latitude-latitudeDelta)
	north := math.Min(maxSearchLatitude, latitude+latitudeDelta)
	// Берём широту ближе к полюсу, где градус долготы уже, чтобы не потерять крайние плитки на высоких широтах.
	polewardLatitude := math.Max(math.Abs(south), math.Abs(north))
	longitudeDelta := radius / (metersPerLatitudeDegree * math.Max(math.Cos(polewardLatitude*math.Pi/180), 0.001))
	west, east := longitude-longitudeDelta, longitude+longitudeDelta
	ranges := [][2]float64{{math.Max(-180, west), math.Min(180, east)}}
	if west < -180 {
		ranges = append(ranges, [2]float64{west + 360, 180})
	}
	if east > 180 {
		ranges = append(ranges, [2]float64{-180, east - 360})
	}
	seen := make(map[maptile.Tile]struct{})
	var result []maptile.Tile
	// orb отображает +180 градусов в X=2^zoom, на единицу за последней допустимой плиткой.
	lastCoordinate := uint32(1)<<entry.Zoom - 1
	for _, interval := range ranges {
		// Сначала пересекаем покрытие: высокая детализация не должна сканировать пустой мир.
		clippedWest := math.Max(interval[0], entry.Bounds[0])
		clippedEast := math.Min(interval[1], entry.Bounds[2])
		clippedSouth := math.Max(south, entry.Bounds[1])
		clippedNorth := math.Min(north, entry.Bounds[3])
		if clippedWest > clippedEast || clippedSouth > clippedNorth {
			continue
		}
		northwest := maptile.At(orb.Point{clippedWest, clippedNorth}, maptile.Zoom(entry.Zoom))
		southeast := maptile.At(orb.Point{clippedEast, clippedSouth}, maptile.Zoom(entry.Zoom))
		northwest.X = min(northwest.X, lastCoordinate)
		southeast.X = min(southeast.X, lastCoordinate)
		northwest.Y = min(northwest.Y, lastCoordinate)
		southeast.Y = min(southeast.Y, lastCoordinate)
		for horizontal := int(northwest.X); horizontal <= int(southeast.X); horizontal++ {
			for vertical := int(northwest.Y); vertical <= int(southeast.Y); vertical++ {
				tile := maptile.New(uint32(horizontal), uint32(vertical), maptile.Zoom(entry.Zoom))
				bounds := tile.Bound()
				if hasMapKey(seen, tile) || bounds.Max[0] < entry.Bounds[0] || bounds.Min[0] > entry.Bounds[2] ||
					bounds.Max[1] < entry.Bounds[1] || bounds.Min[1] > entry.Bounds[3] {
					continue
				}
				seen[tile] = struct{}{}
				result = append(result, tile)
				// Один дополнительный элемент сообщает вызывающему коду о превышении бюджета.
				if len(result) > maximum {
					return result
				}
			}
		}
	}
	return result
}

func explicitOSMSourceKey(properties geojson.Properties) (string, bool) {
	if properties == nil {
		return "", false
	}
	explicit, isString := properties["source_key"].(string)
	if !isString || !isValidOSMSourceKey(explicit) {
		return "", false
	}
	return explicit, true
}

func isValidOSMSourceKey(value string) bool {
	remainder, hasPrefix := strings.CutPrefix(value, "osm:")
	if !hasPrefix {
		return false
	}
	kind, digits, hasColon := strings.Cut(remainder, ":")
	if !hasColon {
		return false
	}
	if kind != "node" && kind != "way" && kind != "relation" {
		return false
	}
	return isASCIIUnsignedDigits(digits)
}

func sourceKey(archive, layer, identifier string, properties geojson.Properties) string {
	if explicit, valid := explicitOSMSourceKey(properties); valid {
		return explicit
	}
	return "archive:" + archive + ":" + layer + ":" + identifier
}

func featureIdentifier(value any) (string, bool) {
	switch identifier := value.(type) {
	case float64:
		// orb декодирует ID как float64: уже 2^53 может быть округлённым 2^53+1.
		if math.IsNaN(identifier) || math.IsInf(identifier, 0) || identifier < 0 ||
			identifier >= 1<<53 || math.Trunc(identifier) != identifier {
			return "", false
		}
		return strconv.FormatFloat(identifier, 'f', 0, 64), true
	case uint64:
		return strconv.FormatUint(identifier, 10), true
	case int64:
		if identifier < 0 {
			return "", false
		}
		return strconv.FormatInt(identifier, 10), true
	case string:
		return identifier, identifier != ""
	default:
		return "", false
	}
}
