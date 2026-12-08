package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"os"
)

// region describes one independently published archive and its searchable layers.
// Bounds are [west, south, east, north] in WGS84; overlapping regions are allowed.
type region struct {
	Name            string     `json:"name"`
	Bounds          [4]float64 `json:"bounds"`
	Zoom            uint8      `json:"zoom"`
	Revision        string     `json:"revision"`
	ArchiveRevision string     `json:"archive_revision,omitempty"`
	Layers          []string   `json:"layers"`
}

type regionCatalog struct {
	Release       string   `json:"release,omitempty"`
	Regions       []region `json:"regions"`
	DefaultLayers []string `json:"default_layers"`
}

// JSON arrays decoded directly into [4]float64 silently truncate extra values
// and fill missing or null coordinates with zero. Reject those configurations.
func (entry *region) UnmarshalJSON(data []byte) error {
	type regionFields region
	var decoded regionFields
	value := struct {
		*regionFields
		Bounds []*float64 `json:"bounds"`
	}{regionFields: &decoded}
	if err := json.Unmarshal(data, &value); err != nil {
		return err
	}
	if len(value.Bounds) != 4 {
		return fmt.Errorf("region %q bounds must contain exactly four numbers", decoded.Name)
	}
	for index, coordinate := range value.Bounds {
		if coordinate == nil {
			return fmt.Errorf("region %q bounds must not contain null", decoded.Name)
		}
		decoded.Bounds[index] = *coordinate
	}
	*entry = region(decoded)
	return nil
}

func loadRegionCatalog(path string, archives []string) (regionCatalog, error) {
	if path == "" {
		return regionCatalog{}, nil
	}
	contents, err := os.ReadFile(path)
	if err != nil {
		return regionCatalog{}, fmt.Errorf("read region catalog: %w", err)
	}
	var catalog regionCatalog
	if err := json.Unmarshal(contents, &catalog); err != nil {
		return regionCatalog{}, fmt.Errorf("decode region catalog: %w", err)
	}
	if len(catalog.Regions) == 0 {
		return regionCatalog{}, errors.New("region catalog must contain at least one region")
	}
	allowedArchives := make(map[string]bool, len(archives))
	for _, name := range archives {
		allowedArchives[name] = true
	}
	seenRegions := make(map[string]bool, len(catalog.Regions))
	availableLayers := make(map[string]bool)
	for _, entry := range catalog.Regions {
		if !allowedArchives[entry.Name] || seenRegions[entry.Name] || entry.Revision == "" || entry.Zoom == 0 || entry.Zoom > 22 {
			return regionCatalog{}, fmt.Errorf("invalid region %q", entry.Name)
		}
		seenRegions[entry.Name] = true
		west, south, east, north := entry.Bounds[0], entry.Bounds[1], entry.Bounds[2], entry.Bounds[3]
		for _, coordinate := range entry.Bounds {
			if math.IsNaN(coordinate) || math.IsInf(coordinate, 0) {
				return regionCatalog{}, fmt.Errorf("invalid bounds for %q", entry.Name)
			}
		}
		if west < -180 || east > 180 || west >= east || south < -85.0511 || north > 85.0511 || south >= north {
			return regionCatalog{}, fmt.Errorf("invalid bounds for %q", entry.Name)
		}
		if len(entry.Layers) == 0 {
			return regionCatalog{}, fmt.Errorf("region %q has no searchable layers", entry.Name)
		}
		seenLayers := make(map[string]bool)
		for _, layer := range entry.Layers {
			if !archiveNamePattern.MatchString(layer) || seenLayers[layer] {
				return regionCatalog{}, fmt.Errorf("invalid layer %q in region %q", layer, entry.Name)
			}
			seenLayers[layer] = true
			availableLayers[layer] = true
		}
	}
	if len(catalog.DefaultLayers) == 0 {
		return regionCatalog{}, errors.New("region catalog must define default_layers")
	}
	seenDefaults := make(map[string]bool)
	for _, layer := range catalog.DefaultLayers {
		if !availableLayers[layer] || seenDefaults[layer] {
			return regionCatalog{}, fmt.Errorf("invalid default layer %q", layer)
		}
		seenDefaults[layer] = true
	}
	return catalog, nil
}
