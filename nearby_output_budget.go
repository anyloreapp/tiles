package main

import (
	"unicode/utf8"

	"github.com/paulmach/orb"
	"github.com/paulmach/orb/geojson"
)

// Свойства MVT переиспользуют строки из словаря слоя. Оцениваем каждое вхождение
// до json.Marshal, чтобы небольшой словарь не раздулся в гигантский JSON-ответ.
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
			!geometryJSONFits(object.Feature.Geometry, &remaining, 0) {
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
	if depth > maxJSONNestingDepth || !spendJSON(remaining, 2) {
		return false
	}
	switch value := value.(type) {
	case nil, bool:
		return spendJSON(remaining, 5)
	case string:
		return jsonStringFits(value, remaining)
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

// jsonStringFits списывает базовую длину строки за один раз и доплачивает только за экранирование,
// избегая записи по указателю на каждом байте обычного ASCII-текста.
func jsonStringFits(value string, remaining *int) bool {
	if !spendJSON(remaining, len(value)) {
		return false
	}
	extraBytes := 0
	for offset := 0; offset < len(value); {
		character := value[offset]
		if character >= 0x20 && character < utf8.RuneSelf {
			switch character {
			case '"', '\\':
				extraBytes++
			case '<', '>', '&':
				extraBytes += 5
			}
			offset++
			continue
		}
		if character < 0x20 {
			switch character {
			case '\n', '\r', '\t', '\b', '\f':
				extraBytes++
			default:
				extraBytes += 5
			}
			offset++
			continue
		}
		runeValue, decodedWidth := utf8.DecodeRuneInString(value[offset:])
		if runeValue == '\u2028' || runeValue == '\u2029' {
			extraBytes += 6 - decodedWidth
		} else if runeValue == utf8.RuneError && decodedWidth == 1 {
			extraBytes += 5
		}
		offset += decodedWidth
	}
	return spendJSON(remaining, extraBytes)
}

func geometryJSONFits(geometry orb.Geometry, remaining *int, depth int) bool {
	if depth > maxJSONNestingDepth || !spendJSON(remaining, 128) {
		return false
	}
	// 64 байта с запасом покрывают две координаты float64 в JSON и разделители.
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
			if !geometryJSONFits(line, remaining, depth+1) {
				return false
			}
		}
	case orb.Polygon:
		for _, ring := range geometry {
			if !geometryJSONFits(ring, remaining, depth+1) {
				return false
			}
		}
	case orb.MultiPolygon:
		for _, polygon := range geometry {
			if !geometryJSONFits(polygon, remaining, depth+1) {
				return false
			}
		}
	case orb.Collection:
		for _, part := range geometry {
			if !geometryJSONFits(part, remaining, depth+1) {
				return false
			}
		}
	default:
		return false
	}
	return true
}
