package main

import (
	"unicode/utf8"

	"github.com/paulmach/orb"
	"github.com/paulmach/orb/geojson"
)

// MVT properties share dictionary strings. Count each JSON occurrence before
// Marshal can expand a small shared dictionary into a much larger response.
func nearbyResponseFits(result nearbyResponse) bool {
	remaining := maxSearchResponseBytes
	if !spendJSON(&remaining, 64) || !jsonValueFits(result.Release, &remaining, 0) {
		return false
	}
	for _, object := range result.Objects {
		if !spendJSON(&remaining, 1024) ||
			!jsonValueFits(object.SourceKey, &remaining, 0) ||
			!jsonValueFits(object.Layer, &remaining, 0) ||
			!jsonValueFits(object.Region, &remaining, 0) ||
			!jsonValueFits(object.Revision, &remaining, 0) ||
			!jsonValueFits(object.Feature.ID, &remaining, 0) ||
			!jsonValueFits(object.Feature.Properties, &remaining, 0) ||
			!geometryJSONFits(object.Feature.Geometry, &remaining) {
			return false
		}
	}
	return true
}

func spendJSON(remaining *int, amount int) bool {
	if amount < 0 || amount > *remaining {
		return false
	}
	*remaining -= amount
	return true
}

func jsonValueFits(value any, remaining *int, depth int) bool {
	if depth > 64 || !spendJSON(remaining, 2) {
		return false
	}
	switch value := value.(type) {
	case nil, bool:
		return spendJSON(remaining, 5)
	case string:
		if len(value) > *remaining {
			return false
		}
		for offset := 0; offset < len(value); {
			character := value[offset]
			width := 1
			size := 1
			if character == '"' || character == '\\' || character == '\n' || character == '\r' || character == '\t' || character == '\b' || character == '\f' {
				size = 2
			} else if character < 0x20 || character == '<' || character == '>' || character == '&' {
				size = 6
			} else if character >= utf8.RuneSelf {
				runeValue, decodedWidth := utf8.DecodeRuneInString(value[offset:])
				width, size = decodedWidth, decodedWidth
				if runeValue == '\u2028' || runeValue == '\u2029' || (runeValue == utf8.RuneError && decodedWidth == 1) {
					size = 6
				}
			}
			if !spendJSON(remaining, size) {
				return false
			}
			offset += width
		}
		return true
	case geojson.Properties:
		return jsonValueFits(map[string]any(value), remaining, depth+1)
	case map[string]any:
		for key, member := range value {
			if !spendJSON(remaining, 2) || !jsonValueFits(key, remaining, depth+1) || !jsonValueFits(member, remaining, depth+1) {
				return false
			}
		}
		return true
	case []any:
		for _, member := range value {
			if !spendJSON(remaining, 1) || !jsonValueFits(member, remaining, depth+1) {
				return false
			}
		}
		return true
	case float64, float32, int, int8, int16, int32, int64, uint, uint8, uint16, uint32, uint64:
		return spendJSON(remaining, 32)
	default:
		return false
	}
}

func geometryJSONFits(geometry orb.Geometry, remaining *int) bool {
	if !spendJSON(remaining, 128) {
		return false
	}
	// 64 bytes safely covers two JSON float64 coordinates and punctuation.
	points := func(count int) bool { return count <= *remaining/64 && spendJSON(remaining, count*64) }
	switch geometry := geometry.(type) {
	case nil:
		return true
	case orb.Point:
		return points(1)
	case orb.MultiPoint:
		return points(len(geometry))
	case orb.LineString:
		return points(len(geometry))
	case orb.Ring:
		return points(len(geometry))
	case orb.Bound:
		return points(5)
	case orb.MultiLineString:
		for _, line := range geometry {
			if !geometryJSONFits(line, remaining) {
				return false
			}
		}
	case orb.Polygon:
		for _, ring := range geometry {
			if !geometryJSONFits(ring, remaining) {
				return false
			}
		}
	case orb.MultiPolygon:
		for _, polygon := range geometry {
			if !geometryJSONFits(polygon, remaining) {
				return false
			}
		}
	case orb.Collection:
		for _, part := range geometry {
			if !geometryJSONFits(part, remaining) {
				return false
			}
		}
	default:
		return false
	}
	return true
}
