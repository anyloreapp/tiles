package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/http"
	"net/url"
	"regexp"
	"sort"
	"strconv"
	"strings"

	"github.com/paulmach/orb"
	"github.com/paulmach/orb/geojson"
	"github.com/paulmach/orb/maptile"
	"github.com/paulmach/orb/planar"
)

const maxSearchRadiusMeters = 250
const maxSearchTiles = 32
const maxSearchResults = 200

var osmSourceKeyPattern = regexp.MustCompile(`^osm:(node|way|relation):[0-9]+$`)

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

func serveNearby(writer http.ResponseWriter, request *http.Request, tileServer tileHandler, catalog regionCatalog) {
	serveNearbyWithPlanner(writer, request, tileServer, catalog, func(latitude, longitude, radius float64, layers map[string]bool) ([]regionTiles, error) {
		return planRegionTiles(catalog, latitude, longitude, radius, layers)
	})
}

type regionTiles struct {
	entry region
	tiles []maptile.Tile
}

type nearbyPlanner func(float64, float64, float64, map[string]bool) ([]regionTiles, error)

func planRegionTiles(catalog regionCatalog, latitude, longitude, radius float64, layers map[string]bool) ([]regionTiles, error) {
	var plan []regionTiles
	readTiles := 0
	for _, entry := range catalog.Regions {
		if !regionSupportsAnyLayer(entry, layers) {
			continue
		}
		tiles := nearbyTiles(entry, latitude, longitude, radius, maxSearchTiles-readTiles)
		if readTiles+len(tiles) > maxSearchTiles {
			return nil, errors.New("search covers too many tiles; reduce radius")
		}
		readTiles += len(tiles)
		plan = append(plan, regionTiles{entry: entry, tiles: tiles})
	}
	return plan, nil
}

func serveNearbyWithPlanner(writer http.ResponseWriter, request *http.Request, tileServer tileHandler, catalog regionCatalog, planner nearbyPlanner) {
	if len(catalog.Regions) == 0 {
		http.Error(writer, "region catalog is not configured", http.StatusServiceUnavailable)
		return
	}
	latitude, longitude, radius, layers, limit, err := parseNearbyQuery(request, catalog)
	if err != nil {
		http.Error(writer, err.Error(), http.StatusBadRequest)
		return
	}
	selectedLayers := make(map[string]bool, len(layers))
	for _, layer := range layers {
		selectedLayers[layer] = true
	}
	plan, err := planner(latitude, longitude, radius, selectedLayers)
	if err != nil {
		http.Error(writer, err.Error(), http.StatusUnprocessableEntity)
		return
	}
	if request.Method == http.MethodHead {
		writer.Header().Set("Content-Type", "application/json")
		return
	}

	selectedObjects := make(map[string]nearbyObject)
	budget := &nearbyBudget{}
	for _, planned := range plan {
		entry := planned.entry
		// Assemble a region's fragments before choosing between snapshot revisions.
		regionObjects := make(map[string]nearbyObject)
		for _, tile := range planned.tiles {
			if request.Context().Err() != nil {
				http.Error(writer, "tile request cancelled", http.StatusServiceUnavailable)
				return
			}
			payload, missing, tileError := readTile(request, tileServer, entry.Name, tile)
			if tileError != nil {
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
				if !selectedLayers[layer.Name] || !regionSupportsLayer(entry, layer.Name) {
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
					distance := geometryDistanceMeters(feature.Geometry, orb.Point{longitude, latitude})
					if math.IsNaN(distance) || math.IsInf(distance, 0) || distance > radius {
						continue
					}
					identifier, validIdentifier := featureIdentifier(feature.ID)
					explicitKey, hasExplicitKey := feature.Properties["source_key"].(string)
					explicitIdentifier := hasExplicitKey && osmSourceKeyPattern.MatchString(explicitKey)
					if !validIdentifier && !explicitIdentifier {
						continue
					}
					if !validIdentifier {
						// Устойчивая source_key остаётся, но округлённый ID нельзя возвращать клиенту.
						feature.ID = nil
					}
					key := sourceKey(entry.Name, layer.Name, identifier, feature.Properties)
					object := nearbyObject{
						SourceKey: key, Layer: layer.Name, Region: entry.Name,
						Revision: entry.Revision, DistanceMeters: distance,
						Feature: feature,
					}
					lookup := layer.Name + ":" + key
					if previous, exists := regionObjects[lookup]; exists {
						regionObjects[lookup] = mergeObjectParts(previous, object)
					} else {
						if err := reserveSearch(&budget.objects, 1, maxSearchObjects); err != nil {
							http.Error(writer, err.Error(), http.StatusUnprocessableEntity)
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
	result := nearbyResponse{Release: catalog.Release, Objects: make([]nearbyObject, 0, len(selectedObjects))}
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
	payload, err := json.Marshal(result)
	if err != nil {
		http.Error(writer, "tile contains invalid object data", http.StatusBadGateway)
		return
	}
	if len(payload) > maxSearchResponseBytes {
		http.Error(writer, errSearchTooLarge.Error(), http.StatusUnprocessableEntity)
		return
	}
	writer.Header().Set("Content-Type", "application/json")
	_, _ = writer.Write(append(payload, '\n'))
}

func mergeObjectParts(previous, current nearbyObject) nearbyObject {
	chosen := previous
	if current.DistanceMeters < previous.DistanceMeters {
		chosen = current
	}
	// A response's revision must describe all of its geometry and properties.
	if previous.Revision != current.Revision || orb.Equal(previous.Feature.Geometry, current.Feature.Geometry) {
		return chosen
	}
	parts, collection := previous.Feature.Geometry.(orb.Collection)
	if !collection {
		parts = orb.Collection{previous.Feature.Geometry}
	}
	additions, collection := current.Feature.Geometry.(orb.Collection)
	if !collection {
		additions = orb.Collection{current.Feature.Geometry}
	}
	parts = append(orb.Collection(nil), parts...)
	for _, addition := range additions {
		duplicate := false
		for _, part := range parts {
			if orb.Equal(part, addition) {
				duplicate = true
				break
			}
		}
		if !duplicate {
			parts = append(parts, addition)
		}
	}
	merged := *chosen.Feature
	merged.Geometry = parts
	chosen.Feature = &merged
	return chosen
}

func parseNearbyQuery(request *http.Request, catalog regionCatalog) (float64, float64, float64, []string, int, error) {
	query, err := url.ParseQuery(request.URL.RawQuery)
	if err != nil {
		return 0, 0, 0, nil, 0, errors.New("invalid query encoding")
	}
	for _, name := range []string{"latitude", "longitude", "radius", "layers", "limit"} {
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
		latitude < -85.0511 || latitude > 85.0511 || longitude < -180 || longitude > 180 ||
		radius < 1 || radius > maxSearchRadiusMeters {
		return 0, 0, 0, nil, 0, errors.New("latitude, longitude and radius (1..250 meters) are required")
	}
	layers := catalog.DefaultLayers
	if query.Has("layers") {
		layers = strings.Split(query.Get("layers"), ",")
	}
	available := make(map[string]bool)
	if catalog.Release != "" {
		for _, layer := range catalog.DefaultLayers {
			available[layer] = true
		}
	}
	for _, entry := range catalog.Regions {
		for _, layer := range entry.Layers {
			available[layer] = true
		}
	}
	seen := make(map[string]bool)
	for _, layer := range layers {
		if !available[layer] || seen[layer] {
			return 0, 0, 0, nil, 0, fmt.Errorf("invalid layer %q", layer)
		}
		seen[layer] = true
	}
	limit := 100
	if query.Has("limit") {
		parsed, parseError := strconv.Atoi(query.Get("limit"))
		if parseError != nil || parsed < 1 || parsed > maxSearchResults {
			return 0, 0, 0, nil, 0, errors.New("limit must be between 1 and 200")
		}
		limit = parsed
	}
	return latitude, longitude, radius, layers, limit, nil
}

func regionSupportsLayer(entry region, requested string) bool {
	for _, layer := range entry.Layers {
		if layer == requested {
			return true
		}
	}
	return false
}

func regionSupportsAnyLayer(entry region, requested map[string]bool) bool {
	for _, layer := range entry.Layers {
		if requested[layer] {
			return true
		}
	}
	return false
}

func readTile(request *http.Request, server tileHandler, name string, tile maptile.Tile) ([]byte, bool, error) {
	if err := request.Context().Err(); err != nil {
		return nil, false, err
	}
	path := fmt.Sprintf("/%s/%d/%d/%d.mvt", name, tile.Z, tile.X, tile.Y)
	forwarded, err := http.NewRequestWithContext(request.Context(), http.MethodGet, path, nil)
	if err != nil {
		return nil, false, err
	}
	response := &tileResponse{header: make(http.Header)}
	server.ServeHTTP(response, forwarded)
	if err := request.Context().Err(); err != nil {
		return nil, false, err
	}
	if response.err != nil {
		return nil, false, response.err
	}
	// PMTiles uses 204 for an absent tile. A 404 can mean that the configured
	// archive or zoom is unavailable, including failures while reading storage.
	if response.status == http.StatusNoContent {
		return nil, true, nil
	}
	if response.status != http.StatusOK {
		return nil, false, fmt.Errorf("tile %s returned %d", path, response.status)
	}
	return response.body.Bytes(), false, nil
}

func nearbyTiles(entry region, latitude, longitude, radius float64, maximum int) []maptile.Tile {
	latitudeDelta := radius / 111195
	longitudeDelta := radius / (111195 * math.Max(math.Cos(latitude*math.Pi/180), 0.001))
	south := math.Max(-85.0511, latitude-latitudeDelta)
	north := math.Min(85.0511, latitude+latitudeDelta)
	west, east := longitude-longitudeDelta, longitude+longitudeDelta
	ranges := [][2]float64{{math.Max(-180, west), math.Min(180, east)}}
	if west < -180 {
		ranges = append(ranges, [2]float64{west + 360, 180})
	}
	if east > 180 {
		ranges = append(ranges, [2]float64{-180, east - 360})
	}
	seen := make(map[maptile.Tile]bool)
	var result []maptile.Tile
	for _, interval := range ranges {
		// Сначала пересекаем покрытие: высокая детализация не должна сканировать пустой мир.
		west := math.Max(interval[0], entry.Bounds[0])
		east := math.Min(interval[1], entry.Bounds[2])
		clippedSouth := math.Max(south, entry.Bounds[1])
		clippedNorth := math.Min(north, entry.Bounds[3])
		if west > east || clippedSouth > clippedNorth {
			continue
		}
		northwest := maptile.At(orb.Point{west, clippedNorth}, maptile.Zoom(entry.Zoom))
		southeast := maptile.At(orb.Point{east, clippedSouth}, maptile.Zoom(entry.Zoom))
		// orb maps +180 degrees to X=2^zoom, one past the last valid tile.
		lastColumn := uint32(1)<<entry.Zoom - 1
		northwest.X = min(northwest.X, lastColumn)
		southeast.X = min(southeast.X, lastColumn)
		for horizontal := int(northwest.X); horizontal <= int(southeast.X); horizontal++ {
			for vertical := int(northwest.Y); vertical <= int(southeast.Y); vertical++ {
				tile := maptile.New(uint32(horizontal), uint32(vertical), maptile.Zoom(entry.Zoom))
				bounds := tile.Bound()
				if seen[tile] || bounds.Max[0] < entry.Bounds[0] || bounds.Min[0] > entry.Bounds[2] ||
					bounds.Max[1] < entry.Bounds[1] || bounds.Min[1] > entry.Bounds[3] {
					continue
				}
				seen[tile] = true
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

func sourceKey(archive, layer, identifier string, properties geojson.Properties) string {
	if explicit, ok := properties["source_key"].(string); ok && osmSourceKeyPattern.MatchString(explicit) {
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

// geometryDistanceMeters uses a local tangent plane over the capped 250 m radius.
// Polygon interiors count as zero distance; unknown geometries are ignored.
func geometryDistanceMeters(geometry orb.Geometry, center orb.Point) float64 {
	project := func(point orb.Point) orb.Point {
		longitudeDelta := point[0] - center[0]
		if longitudeDelta > 180 {
			longitudeDelta -= 360
		} else if longitudeDelta < -180 {
			longitudeDelta += 360
		}
		return orb.Point{longitudeDelta * 111195 * math.Cos(center[1]*math.Pi/180), (point[1] - center[1]) * 111195}
	}
	switch shape := geometry.(type) {
	case orb.Point:
		return planar.Distance(project(shape), orb.Point{})
	case orb.MultiPoint:
		nearest := math.Inf(1)
		for _, point := range shape {
			nearest = math.Min(nearest, geometryDistanceMeters(point, center))
		}
		return nearest
	case orb.LineString:
		line := make(orb.LineString, len(shape))
		for index, point := range shape {
			line[index] = project(point)
		}
		return planar.DistanceFrom(line, orb.Point{})
	case orb.MultiLineString:
		nearest := math.Inf(1)
		for _, line := range shape {
			nearest = math.Min(nearest, geometryDistanceMeters(line, center))
		}
		return nearest
	case orb.Polygon:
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
			nearest = math.Min(nearest, geometryDistanceMeters(polygon, center))
		}
		return nearest
	case orb.Collection:
		nearest := math.Inf(1)
		for _, part := range shape {
			nearest = math.Min(nearest, geometryDistanceMeters(part, center))
		}
		return nearest
	default:
		return math.Inf(1)
	}
}
