package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/protomaps/go-pmtiles/pmtiles"
)

const packageCatalogSchema = "anylore-tile-packages-v1"
const legacyEchoQuestPackageCatalogSchema = "echoquest-tile-packages-v1"
const maximumCatalogBytes = 16 << 20

const (
	packageGridZoom         = 5
	packageGridSize         = 1 << packageGridZoom
	packageOverviewMaxZoom  = 7
	packageDetailMinZoom    = 8
	packageMaxZoom          = 14
	packageGuardTiles       = 2
	packageWorldMaxLatitude = 85.0511287
	maxReleaseNameLength    = 128
	maxPackageLayerLength   = 64
	maxPackageLayersCount   = 64
	maxJSONNestingDepth     = 64
	maxStorageKeyLength     = 256
)

var packageGridNames [packageGridSize][packageGridSize]string

func init() {
	for column := 0; column < packageGridSize; column++ {
		for row := 0; row < packageGridSize; row++ {
			packageGridNames[column][row] = "g5-" + strconv.Itoa(column) + "-" + strconv.Itoa(row)
		}
	}
}

func isSupportedPackageCatalogSchema(schema string) bool {
	return schema == packageCatalogSchema || schema == legacyEchoQuestPackageCatalogSchema
}

func isValidArchiveName(value string) bool {
	if value == "" {
		return false
	}
	for index := 0; index < len(value); index++ {
		character := value[index]
		if !((character >= 'a' && character <= 'z') ||
			(character >= 'A' && character <= 'Z') ||
			(character >= '0' && character <= '9') ||
			character == '_' || character == '-') {
			return false
		}
	}
	return true
}

func isValidReleaseName(value string) bool {
	if len(value) == 0 || len(value) > maxReleaseNameLength {
		return false
	}
	first := value[0]
	if !((first >= 'a' && first <= 'z') || (first >= '0' && first <= '9')) {
		return false
	}
	for index := 1; index < len(value); index++ {
		character := value[index]
		if !((character >= 'a' && character <= 'z') || (character >= '0' && character <= '9') || character == '-') {
			return false
		}
	}
	return true
}

func isValidSHA256Hex(value string) bool {
	if len(value) != 64 {
		return false
	}
	for index := 0; index < len(value); index++ {
		character := value[index]
		if !((character >= 'a' && character <= 'f') || (character >= '0' && character <= '9')) {
			return false
		}
	}
	return true
}

type packageLayout struct {
	GridZoom      int `json:"grid_zoom"`
	DetailMinZoom int `json:"detail_minzoom"`
	MaxZoom       int `json:"maxzoom"`
	GuardTiles    int `json:"guard_tiles"`
}

var supportedPackageLayout = packageLayout{
	GridZoom:      packageGridZoom,
	DetailMinZoom: packageDetailMinZoom,
	MaxZoom:       packageMaxZoom,
	GuardTiles:    packageGuardTiles,
}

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
	if operationError := json.Unmarshal(data, &coordinates); operationError != nil {
		return operationError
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

	// Индекс заполняется в decodePackageCatalog для O(1)-маршрутизации тайлов без аллокаций.
	indexed         bool
	overview        packageDefinition
	gridDefinitions []packageDefinition
	grid            [packageGridSize][packageGridSize]*packageDefinition
}

func decodePackageCatalog(contents []byte, identifier string) (*packageCatalog, error) {
	if len(contents) > maximumCatalogBytes {
		return nil, errors.New("catalog exceeds size limit")
	}
	if operationError := validateJSON(contents); operationError != nil {
		return nil, operationError
	}
	var catalog packageCatalog
	if operationError := json.Unmarshal(contents, &catalog); operationError != nil {
		return nil, operationError
	}
	if !isSupportedPackageCatalogSchema(catalog.Schema) || catalog.Layout != supportedPackageLayout || catalog.Status != "validated-candidate" {
		return nil, errors.New("unsupported or unvalidated package catalog")
	}
	if !isValidReleaseName(catalog.Release) || catalog.Release != identifier || !isValidSHA256Hex(catalog.Compatibility) || !isValidSHA256Hex(catalog.Engine) {
		return nil, errors.New("invalid release identity or profile fingerprint")
	}
	if len(catalog.Coverage) == 0 || len(catalog.Coverage) > packageGridSize*packageGridSize || len(catalog.Packages) != len(catalog.Coverage)+1 {
		return nil, errors.New("catalog must contain exactly its coverage and overview")
	}
	var covered [packageGridSize][packageGridSize]bool
	type gridCoordinate struct{ column, row int }
	coordinates := make([]gridCoordinate, len(catalog.Coverage))
	for index, name := range catalog.Coverage {
		column, row, valid := packageCoordinates(name)
		if !valid || covered[column][row] {
			return nil, fmt.Errorf("invalid or duplicate coverage %q", name)
		}
		covered[column][row] = true
		coordinates[index] = gridCoordinate{column: column, row: row}
	}

	overviewDefinition, present := catalog.Packages["overview"]
	if !present {
		return nil, fmt.Errorf("invalid package identity %q", "overview")
	}
	overviewBounds := catalogBounds{-180, -packageWorldMaxLatitude, 180, packageWorldMaxLatitude}
	if operationError := validatePackageDefinition(&catalog, "overview", overviewDefinition, 0, packageOverviewMaxZoom, overviewBounds); operationError != nil {
		return nil, operationError
	}
	if len(overviewDefinition.Seams) != 0 {
		return nil, fmt.Errorf("unexpected boundary evidence for %q", "overview")
	}
	catalog.overview = overviewDefinition
	catalog.gridDefinitions = make([]packageDefinition, len(catalog.Coverage))

	for index, name := range catalog.Coverage {
		definition, exists := catalog.Packages[name]
		if !exists {
			return nil, fmt.Errorf("invalid package identity %q", name)
		}
		column, row := coordinates[index].column, coordinates[index].row
		expectedBounds := packageOwnershipBounds(column, row)
		if operationError := validatePackageDefinition(&catalog, name, definition, packageDetailMinZoom, packageMaxZoom, expectedBounds); operationError != nil {
			return nil, operationError
		}
		expectedSeams := 0
		for horizontal := -1; horizontal <= 1; horizontal++ {
			for vertical := -1; vertical <= 1; vertical++ {
				neighborRow := row + vertical
				if (horizontal == 0 && vertical == 0) || neighborRow < 0 || neighborRow >= packageGridSize {
					continue
				}
				neighborColumn := (column + horizontal + packageGridSize) % packageGridSize
				if !covered[neighborColumn][neighborRow] {
					continue
				}
				expectedSeams++
				neighbor := packageGridNames[neighborColumn][neighborRow]
				seam, seamPresent := definition.Seams[neighbor]
				reciprocal, oppositePresent := catalog.Packages[neighbor].Seams[name]
				if !seamPresent || !oppositePresent || !isValidSHA256Hex(seam.SHA256) ||
					seam.Tiles != expectedSeamTilesByCoordinates(column, row, neighborColumn, neighborRow) ||
					seam != reciprocal {
					return nil, fmt.Errorf("incompatible or missing boundary %s / %s", name, neighbor)
				}
			}
		}
		if len(definition.Seams) != expectedSeams {
			return nil, fmt.Errorf("unexpected boundary evidence for %q", name)
		}
		catalog.gridDefinitions[index] = definition
		catalog.grid[column][row] = &catalog.gridDefinitions[index]
	}

	catalog.indexed = true
	sort.Strings(catalog.Coverage)
	return &catalog, nil
}

func validatePackageDefinition(catalog *packageCatalog, name string, definition packageDefinition, minimumZoom, maximumZoom int, expectedBounds catalogBounds) error {
	if definition.Package != name || definition.Compatibility != catalog.Compatibility || !isValidReleaseName(definition.Revision) {
		return fmt.Errorf("invalid package identity %q", name)
	}
	if _, operationError := time.Parse("2006-01-02", definition.SnapshotDate); operationError != nil {
		return fmt.Errorf("invalid snapshot date for %q", name)
	}
	if definition.MinZoom == nil || definition.MaxZoom == nil || *definition.MinZoom != minimumZoom || *definition.MaxZoom != maximumZoom || definition.TileCount == nil {
		return fmt.Errorf("invalid zoom range or tile count for %q", name)
	}
	for index, coordinate := range expectedBounds {
		if math.Abs(coordinate-definition.Bounds[index]) > 1e-9 {
			return fmt.Errorf("changed ownership bounds for %q", name)
		}
	}
	if *definition.TileCount == 0 {
		if definition.Archive != nil {
			return errors.New("empty package references an archive")
		}
	} else if definition.Archive == nil ||
		definition.Archive.Key != "packages/"+definition.Revision+"/"+name+".pmtiles" ||
		!isValidSHA256Hex(definition.Archive.SHA256) ||
		definition.Archive.Bytes < pmtiles.HeaderV3LenBytes {
		return fmt.Errorf("invalid immutable archive reference for %q", name)
	}
	if len(definition.Layers) > maxPackageLayersCount || (definition.Archive != nil && len(definition.Layers) == 0) {
		return errors.New("invalid package layers")
	}
	seenLayers := make(map[string]struct{}, len(definition.Layers))
	for _, layer := range definition.Layers {
		if len(layer) > maxPackageLayerLength || !isValidArchiveName(layer) || hasMapKey(seenLayers, layer) {
			return errors.New("invalid or duplicate package layer")
		}
		seenLayers[layer] = struct{}{}
	}
	return nil
}

func packageCoordinates(name string) (int, int, bool) {
	if !strings.HasPrefix(name, "g5-") {
		return 0, 0, false
	}
	remainder := name[3:]
	separator := strings.IndexByte(remainder, '-')
	if separator <= 0 || separator >= len(remainder)-1 {
		return 0, 0, false
	}
	columnText, rowText := remainder[:separator], remainder[separator+1:]
	column, columnValid := parseGridIndex(columnText)
	row, rowValid := parseGridIndex(rowText)
	return column, row, columnValid && rowValid
}

// parseGridIndex отклоняет ведущие нули (например "05"), чтобы каноническое имя ячейки было единственным.
func parseGridIndex(value string) (int, bool) {
	if len(value) == 0 || (len(value) > 1 && value[0] == '0') {
		return 0, false
	}
	for index := 0; index < len(value); index++ {
		if value[index] < '0' || value[index] > '9' {
			return 0, false
		}
	}
	parsed, operationError := strconv.Atoi(value)
	return parsed, operationError == nil && parsed >= 0 && parsed < packageGridSize
}

func packageOwnershipBounds(column, row int) catalogBounds {
	latitude := func(vertical int) float64 {
		return math.Atan(math.Sinh(math.Pi*(1-2*float64(vertical)/packageGridSize))) * 180 / math.Pi
	}
	return catalogBounds{
		float64(column)/packageGridSize*360 - 180,
		latitude(row + 1),
		float64(column+1)/packageGridSize*360 - 180,
		latitude(row),
	}
}

func packageNeighbors(name string) []string {
	column, row, valid := packageCoordinates(name)
	if !valid {
		return nil
	}
	result := make([]string, 0, 8)
	for horizontal := -1; horizontal <= 1; horizontal++ {
		for vertical := -1; vertical <= 1; vertical++ {
			neighborRow := row + vertical
			if (horizontal == 0 && vertical == 0) || neighborRow < 0 || neighborRow >= packageGridSize {
				continue
			}
			neighborColumn := (column + horizontal + packageGridSize) % packageGridSize
			result = append(result, packageGridNames[neighborColumn][neighborRow])
		}
	}
	return result
}

func expectedSeamTiles(first, second string) int {
	firstColumn, firstRow, firstValid := packageCoordinates(first)
	secondColumn, secondRow, secondValid := packageCoordinates(second)
	if !firstValid || !secondValid {
		return 0
	}
	return expectedSeamTilesByCoordinates(firstColumn, firstRow, secondColumn, secondRow)
}

func expectedSeamTilesByCoordinates(firstColumn, firstRow, secondColumn, secondRow int) int {
	total := 0
	for zoom := packageDetailMinZoom; zoom <= packageMaxZoom; zoom++ {
		width, height := 2*packageGuardTiles, 2*packageGuardTiles
		if firstColumn == secondColumn {
			width += 1 << (zoom - packageGridZoom)
		}
		if firstRow == secondRow {
			height += 1 << (zoom - packageGridZoom)
			if firstRow == 0 || firstRow == packageGridSize-1 {
				height -= packageGuardTiles
			}
		}
		total += width * height
	}
	return total
}

func (catalog *packageCatalog) owner(zoom uint8, column, row uint32) (packageDefinition, bool) {
	if zoom > packageMaxZoom || column >= uint32(1)<<zoom || row >= uint32(1)<<zoom {
		return packageDefinition{}, false
	}
	if zoom < packageDetailMinZoom {
		if catalog.indexed {
			return catalog.overview, true
		}
		definition, exists := catalog.Packages["overview"]
		return definition, exists
	}
	gridColumn := column >> (zoom - packageGridZoom)
	gridRow := row >> (zoom - packageGridZoom)
	if catalog.indexed {
		entry := catalog.grid[gridColumn][gridRow]
		if entry == nil {
			return packageDefinition{}, false
		}
		return *entry, true
	}
	definition, exists := catalog.Packages[packageGridNames[gridColumn][gridRow]]
	return definition, exists
}

// Отклоняем неоднозначный JSON (включая дубликаты ключей внутри игнорируемых метаданных сборки)
// до декодирования рабочих полей и ограничиваем глубину вложенности.
func validateJSON(contents []byte) error {
	decoder := json.NewDecoder(bytes.NewReader(contents))
	decoder.UseNumber()
	var walk func(int) error
	walk = func(depth int) error {
		if depth > maxJSONNestingDepth {
			return errors.New("JSON nesting exceeds limit")
		}
		token, operationError := decoder.Token()
		if operationError != nil {
			return operationError
		}
		delimiter, composite := token.(json.Delim)
		if !composite {
			return nil
		}
		switch delimiter {
		case '{':
			seen := make(map[string]struct{})
			for decoder.More() {
				key, keyError := decoder.Token()
				if keyError != nil {
					return keyError
				}
				name, valid := key.(string)
				if !valid || hasMapKey(seen, name) {
					return errors.New("duplicate or invalid JSON key")
				}
				seen[name] = struct{}{}
				if walkError := walk(depth + 1); walkError != nil {
					return walkError
				}
			}
		case '[':
			for decoder.More() {
				if walkError := walk(depth + 1); walkError != nil {
					return walkError
				}
			}
		default:
			return errors.New("invalid JSON delimiter")
		}
		_, operationError = decoder.Token()
		return operationError
	}
	if operationError := walk(0); operationError != nil {
		return operationError
	}
	if _, operationError := decoder.Token(); operationError != io.EOF {
		return errors.New("trailing JSON data")
	}
	return nil
}

func validStorageKey(key string) bool {
	if len(key) == 0 || len(key) > maxStorageKeyLength {
		return false
	}
	for _, segment := range strings.Split(key, "/") {
		if segment == "" || segment == "." || segment == ".." {
			return false
		}
		for index := 0; index < len(segment); index++ {
			character := segment[index]
			if !((character >= 'a' && character <= 'z') ||
				(character >= 'A' && character <= 'Z') ||
				(character >= '0' && character <= '9') ||
				character == '.' || character == '_' || character == '-') {
				return false
			}
		}
	}
	return true
}
