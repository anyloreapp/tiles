package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"os"
	"strings"
)

// region описывает один независимо опубликованный архив и его слои для поиска.
// Bounds заданы как [west, south, east, north] в WGS84; пересечение регионов допустимо.
type region struct {
	Name            string     `json:"name"`
	Bounds          [4]float64 `json:"bounds"`
	Zoom            uint8      `json:"zoom"`
	Revision        string     `json:"revision"`
	ArchiveRevision string     `json:"archive_revision,omitempty"`
	Layers          []string   `json:"layers"`
}

type regionCatalog struct {
	Release         string   `json:"release,omitempty"`
	Regions         []region `json:"regions"`
	DefaultLayers   []string `json:"default_layers"`
	availableLayers map[string]struct{}
}

// Прямое декодирование JSON-массива в [4]float64 молча отбрасывает лишние значения
// и заполняет отсутствующие или null нулями. Делегируем проверку общему catalogBounds.
func (entry *region) UnmarshalJSON(data []byte) error {
	type regionFields region
	var decoded regionFields
	wrapper := struct {
		*regionFields
		Bounds *catalogBounds `json:"bounds"`
	}{regionFields: &decoded}
	if operationError := json.Unmarshal(data, &wrapper); operationError != nil {
		return operationError
	}
	if wrapper.Bounds == nil {
		return fmt.Errorf("region %q bounds must contain exactly four numbers", decoded.Name)
	}
	decoded.Bounds = [4]float64(*wrapper.Bounds)
	*entry = region(decoded)
	return nil
}

func loadRegionCatalog(path string, archives []string) (regionCatalog, error) {
	if path == "" {
		return regionCatalog{}, nil
	}
	contents, operationError := os.ReadFile(path)
	if operationError != nil {
		return regionCatalog{}, fmt.Errorf("read region catalog: %w", operationError)
	}
	if operationError := validateJSON(contents); operationError != nil {
		return regionCatalog{}, fmt.Errorf("decode region catalog: %w", operationError)
	}
	var catalog regionCatalog
	if operationError := json.Unmarshal(contents, &catalog); operationError != nil {
		return regionCatalog{}, fmt.Errorf("decode region catalog: %w", operationError)
	}
	if len(catalog.Regions) == 0 {
		return regionCatalog{}, errors.New("region catalog must contain at least one region")
	}
	allowedArchives := make(map[string]struct{}, len(archives))
	for _, name := range archives {
		allowedArchives[name] = struct{}{}
	}
	seenRegions := make(map[string]struct{}, len(catalog.Regions))
	availableLayers := make(map[string]struct{})
	for _, entry := range catalog.Regions {
		if _, allowed := allowedArchives[entry.Name]; !allowed ||
			hasMapKey(seenRegions, entry.Name) ||
			strings.TrimSpace(entry.Revision) == "" ||
			entry.Zoom == 0 || entry.Zoom > 22 {
			return regionCatalog{}, fmt.Errorf("invalid region %q", entry.Name)
		}
		seenRegions[entry.Name] = struct{}{}
		west, south, east, north := entry.Bounds[0], entry.Bounds[1], entry.Bounds[2], entry.Bounds[3]
		for _, coordinate := range entry.Bounds {
			if math.IsNaN(coordinate) || math.IsInf(coordinate, 0) {
				return regionCatalog{}, fmt.Errorf("invalid bounds for %q", entry.Name)
			}
		}
		if west < -180 || east > 180 || west >= east || south < -maxSearchLatitude || north > maxSearchLatitude || south >= north {
			return regionCatalog{}, fmt.Errorf("invalid bounds for %q", entry.Name)
		}
		if len(entry.Layers) == 0 {
			return regionCatalog{}, fmt.Errorf("region %q has no searchable layers", entry.Name)
		}
		seenLayers := make(map[string]struct{}, len(entry.Layers))
		for _, layer := range entry.Layers {
			if !isValidArchiveName(layer) || hasMapKey(seenLayers, layer) {
				return regionCatalog{}, fmt.Errorf("invalid layer %q in region %q", layer, entry.Name)
			}
			seenLayers[layer] = struct{}{}
			availableLayers[layer] = struct{}{}
		}
	}
	if len(catalog.DefaultLayers) == 0 {
		return regionCatalog{}, errors.New("region catalog must define default_layers")
	}
	seenDefaults := make(map[string]struct{}, len(catalog.DefaultLayers))
	for _, layer := range catalog.DefaultLayers {
		if !hasMapKey(availableLayers, layer) || hasMapKey(seenDefaults, layer) {
			return regionCatalog{}, fmt.Errorf("invalid default layer %q", layer)
		}
		seenDefaults[layer] = struct{}{}
	}
	catalog.availableLayers = availableLayers
	return catalog, nil
}

func hasMapKey[K comparable, V any](items map[K]V, key K) bool {
	_, exists := items[key]
	return exists
}
