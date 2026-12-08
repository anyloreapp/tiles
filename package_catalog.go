package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"
)

const packageCatalogSchema = "anylore-tile-packages-v1"
const maximumCatalogBytes = 16 << 20

var releaseNamePattern = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,127}$`)
var sha256Pattern = regexp.MustCompile(`^[a-f0-9]{64}$`)
var packageNamePattern = regexp.MustCompile(`^g5-(0|[1-9][0-9]*)-(0|[1-9][0-9]*)$`)

type packageLayout struct {
	GridZoom      int `json:"grid_zoom"`
	DetailMinZoom int `json:"detail_minzoom"`
	MaxZoom       int `json:"maxzoom"`
	GuardTiles    int `json:"guard_tiles"`
}

var supportedPackageLayout = packageLayout{5, 8, 14, 2}

type packageArchive struct {
	Key    string `json:"key"`
	SHA256 string `json:"sha256"`
	Bytes  int64  `json:"bytes"`
}

type packageSeam struct {
	SHA256 string `json:"sha256"`
	Tiles  int    `json:"tiles"`
}

type catalogBounds [4]float64

func (bounds *catalogBounds) UnmarshalJSON(data []byte) error {
	var coordinates []*float64
	if err := json.Unmarshal(data, &coordinates); err != nil {
		return err
	}
	if len(coordinates) != 4 {
		return errors.New("bounds must contain four numbers")
	}
	for index, coordinate := range coordinates {
		if coordinate == nil || math.IsNaN(*coordinate) || math.IsInf(*coordinate, 0) {
			return errors.New("invalid bounds coordinate")
		}
		bounds[index] = *coordinate
	}
	return nil
}

type packageDefinition struct {
	Package       string                 `json:"package"`
	Revision      string                 `json:"revision"`
	SnapshotDate  string                 `json:"snapshot_date"`
	Compatibility string                 `json:"compatibility"`
	Bounds        catalogBounds          `json:"bounds"`
	MinZoom       *int                   `json:"minzoom"`
	MaxZoom       *int                   `json:"maxzoom"`
	TileCount     *uint64                `json:"tile_count"`
	Archive       *packageArchive        `json:"archive"`
	Layers        []string               `json:"layers"`
	Seams         map[string]packageSeam `json:"seams"`
}

type packageCatalog struct {
	Schema        string                       `json:"schema"`
	Status        string                       `json:"status"`
	Release       string                       `json:"release"`
	Compatibility string                       `json:"compatibility"`
	Engine        string                       `json:"engine"`
	Layout        packageLayout                `json:"layout"`
	Coverage      []string                     `json:"coverage"`
	Packages      map[string]packageDefinition `json:"packages"`
}

func decodePackageCatalog(contents []byte, identifier string) (*packageCatalog, error) {
	if len(contents) > maximumCatalogBytes {
		return nil, errors.New("catalog exceeds size limit")
	}
	if err := validateJSON(contents); err != nil {
		return nil, err
	}
	var catalog packageCatalog
	if err := json.Unmarshal(contents, &catalog); err != nil {
		return nil, err
	}
	if catalog.Schema != packageCatalogSchema || catalog.Layout != supportedPackageLayout || catalog.Status != "validated-candidate" {
		return nil, errors.New("unsupported or unvalidated package catalog")
	}
	if !releaseNamePattern.MatchString(catalog.Release) || catalog.Release != identifier || !sha256Pattern.MatchString(catalog.Compatibility) || !sha256Pattern.MatchString(catalog.Engine) {
		return nil, errors.New("invalid release identity or profile fingerprint")
	}
	if len(catalog.Coverage) == 0 || len(catalog.Coverage) > 1024 || len(catalog.Packages) != len(catalog.Coverage)+1 {
		return nil, errors.New("catalog must contain exactly its coverage and overview")
	}
	covered := make(map[string]bool, len(catalog.Coverage))
	for _, name := range catalog.Coverage {
		if _, _, ok := packageCoordinates(name); !ok || covered[name] {
			return nil, fmt.Errorf("invalid or duplicate coverage %q", name)
		}
		covered[name] = true
	}
	for _, name := range append([]string{"overview"}, catalog.Coverage...) {
		definition, present := catalog.Packages[name]
		if !present || definition.Package != name || definition.Compatibility != catalog.Compatibility || !releaseNamePattern.MatchString(definition.Revision) {
			return nil, fmt.Errorf("invalid package identity %q", name)
		}
		if _, err := time.Parse("2006-01-02", definition.SnapshotDate); err != nil {
			return nil, fmt.Errorf("invalid snapshot date for %q", name)
		}
		minimum, maximum := 8, 14
		expectedBounds := catalogBounds{-180, -85.0511287, 180, 85.0511287}
		if name == "overview" {
			minimum, maximum = 0, 7
		} else {
			column, row, _ := packageCoordinates(name)
			expectedBounds = packageOwnershipBounds(column, row)
		}
		if definition.MinZoom == nil || definition.MaxZoom == nil || *definition.MinZoom != minimum || *definition.MaxZoom != maximum || definition.TileCount == nil {
			return nil, fmt.Errorf("invalid zoom range or tile count for %q", name)
		}
		for index, coordinate := range expectedBounds {
			if math.Abs(coordinate-definition.Bounds[index]) > 1e-9 {
				return nil, fmt.Errorf("changed ownership bounds for %q", name)
			}
		}
		if *definition.TileCount == 0 {
			if definition.Archive != nil {
				return nil, errors.New("empty package references an archive")
			}
		} else if definition.Archive == nil || definition.Archive.Key != "packages/"+definition.Revision+"/"+name+".pmtiles" || !sha256Pattern.MatchString(definition.Archive.SHA256) || definition.Archive.Bytes < 127 {
			return nil, fmt.Errorf("invalid immutable archive reference for %q", name)
		}
		seenLayers := make(map[string]bool)
		if len(definition.Layers) > 64 || (definition.Archive != nil && len(definition.Layers) == 0) {
			return nil, errors.New("invalid package layers")
		}
		for _, layer := range definition.Layers {
			if len(layer) > 64 || !archiveNamePattern.MatchString(layer) || seenLayers[layer] {
				return nil, errors.New("invalid or duplicate package layer")
			}
			seenLayers[layer] = true
		}
		expectedSeams := 0
		if name != "overview" {
			for _, neighbor := range packageNeighbors(name) {
				if !covered[neighbor] {
					continue
				}
				expectedSeams++
				seam, present := definition.Seams[neighbor]
				reciprocal, oppositePresent := catalog.Packages[neighbor].Seams[name]
				if !present || !oppositePresent || !sha256Pattern.MatchString(seam.SHA256) || seam.Tiles != expectedSeamTiles(name, neighbor) || seam != reciprocal {
					return nil, fmt.Errorf("incompatible or missing boundary %s / %s", name, neighbor)
				}
			}
		}
		if len(definition.Seams) != expectedSeams {
			return nil, fmt.Errorf("unexpected boundary evidence for %q", name)
		}
	}
	sort.Strings(catalog.Coverage)
	return &catalog, nil
}

func packageCoordinates(name string) (int, int, bool) {
	parts := packageNamePattern.FindStringSubmatch(name)
	if parts == nil {
		return 0, 0, false
	}
	column, columnError := strconv.Atoi(parts[1])
	row, rowError := strconv.Atoi(parts[2])
	return column, row, columnError == nil && rowError == nil && column < 32 && row < 32
}

func packageOwnershipBounds(column, row int) catalogBounds {
	latitude := func(vertical int) float64 {
		return math.Atan(math.Sinh(math.Pi*(1-2*float64(vertical)/32))) * 180 / math.Pi
	}
	return catalogBounds{float64(column)/32*360 - 180, latitude(row + 1), float64(column+1)/32*360 - 180, latitude(row)}
}

func packageNeighbors(name string) []string {
	column, row, _ := packageCoordinates(name)
	var result []string
	for horizontal := -1; horizontal <= 1; horizontal++ {
		for vertical := -1; vertical <= 1; vertical++ {
			if (horizontal == 0 && vertical == 0) || row+vertical < 0 || row+vertical >= 32 {
				continue
			}
			result = append(result, fmt.Sprintf("g5-%d-%d", (column+horizontal+32)%32, row+vertical))
		}
	}
	return result
}

func expectedSeamTiles(first, second string) int {
	firstColumn, firstRow, _ := packageCoordinates(first)
	secondColumn, secondRow, _ := packageCoordinates(second)
	total := 0
	for zoom := 8; zoom <= 14; zoom++ {
		width, height := 4, 4
		if firstColumn == secondColumn {
			width += 1 << (zoom - 5)
		}
		if firstRow == secondRow {
			height += 1 << (zoom - 5)
			if firstRow == 0 || firstRow == 31 {
				height -= 2
			}
		}
		total += width * height
	}
	return total
}

func (catalog *packageCatalog) owner(zoom uint8, column, row uint32) (packageDefinition, bool) {
	if zoom > 14 || column >= uint32(1)<<zoom || row >= uint32(1)<<zoom {
		return packageDefinition{}, false
	}
	name := "overview"
	if zoom >= 8 {
		name = fmt.Sprintf("g5-%d-%d", column>>(zoom-5), row>>(zoom-5))
	}
	definition, exists := catalog.Packages[name]
	return definition, exists
}

// Reject ambiguous JSON (including duplicate keys inside ignored build metadata)
// before decoding the operational fields. Bound nested metadata independently.
func validateJSON(contents []byte) error {
	decoder := json.NewDecoder(bytes.NewReader(contents))
	decoder.UseNumber()
	var walk func(int) error
	walk = func(depth int) error {
		if depth > 64 {
			return errors.New("JSON nesting exceeds limit")
		}
		token, err := decoder.Token()
		if err != nil {
			return err
		}
		delimiter, composite := token.(json.Delim)
		if !composite {
			return nil
		}
		switch delimiter {
		case '{':
			seen := make(map[string]bool)
			for decoder.More() {
				key, err := decoder.Token()
				if err != nil {
					return err
				}
				name, valid := key.(string)
				if !valid || seen[name] {
					return errors.New("duplicate or invalid JSON key")
				}
				seen[name] = true
				if err := walk(depth + 1); err != nil {
					return err
				}
			}
		case '[':
			for decoder.More() {
				if err := walk(depth + 1); err != nil {
					return err
				}
			}
		default:
			return errors.New("invalid JSON delimiter")
		}
		_, err = decoder.Token()
		return err
	}
	if err := walk(0); err != nil {
		return err
	}
	if _, err := decoder.Token(); err != io.EOF {
		return errors.New("trailing JSON data")
	}
	return nil
}

func validStorageKey(key string) bool {
	if len(key) == 0 || len(key) > 256 {
		return false
	}
	for _, segment := range strings.Split(key, "/") {
		if segment == "" || segment == "." || segment == ".." {
			return false
		}
		for _, character := range segment {
			if !(character >= 'a' && character <= 'z' || character >= 'A' && character <= 'Z' || character >= '0' && character <= '9' || strings.ContainsRune("._-", character)) {
				return false
			}
		}
	}
	return true
}
