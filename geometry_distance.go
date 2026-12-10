package main

import (
	"math"

	"github.com/paulmach/orb"
)

// localProjection задаёт локальную касательную плоскость в метрах вокруг точки поиска.
// Косинус широты вычисляется один раз на запрос, а расчёты расстояний не выделяют память в куче.
type localProjection struct {
	center         orb.Point
	longitudeScale float64
}

func newLocalProjection(center orb.Point) localProjection {
	return localProjection{
		center:         center,
		longitudeScale: metersPerLatitudeDegree * math.Cos(center[1]*math.Pi/180),
	}
}

func (projection localProjection) project(point orb.Point) (float64, float64) {
	longitudeDelta := point[0] - projection.center[0]
	if longitudeDelta > 180 {
		longitudeDelta -= 360
	} else if longitudeDelta < -180 {
		longitudeDelta += 360
	}
	return longitudeDelta * projection.longitudeScale, (point[1] - projection.center[1]) * metersPerLatitudeDegree
}

// geometryDistanceMeters вычисляет приближённое расстояние в метрах на локальной касательной плоскости.
// Внутренние области полигонов дают 0; неизвестные и пустые геометрии возвращают +Inf.
func geometryDistanceMeters(geometry orb.Geometry, center orb.Point) float64 {
	return newLocalProjection(center).distanceMetersWithin(geometry, math.Inf(1))
}

func (projection localProjection) distanceMetersWithin(geometry orb.Geometry, limitMeters float64) float64 {
	distanceSquared := projection.distanceSquaredWithin(geometry, limitMeters)
	if math.IsInf(distanceSquared, 1) || math.IsNaN(distanceSquared) {
		return distanceSquared
	}
	return math.Sqrt(distanceSquared)
}

func (projection localProjection) distanceSquaredWithin(geometry orb.Geometry, limitMeters float64) float64 {
	switch shape := geometry.(type) {
	case orb.Point:
		projectedX, projectedY := projection.project(shape)
		return projectedX*projectedX + projectedY*projectedY
	case orb.MultiPoint:
		bestSquared := math.Inf(1)
		for _, point := range shape {
			projectedX, projectedY := projection.project(point)
			distanceSquared := projectedX*projectedX + projectedY*projectedY
			if distanceSquared < bestSquared {
				bestSquared = distanceSquared
				if bestSquared == 0 {
					return 0
				}
			}
		}
		return bestSquared
	case orb.LineString:
		return projection.lineDistanceSquared(shape, math.Inf(1), limitMeters)
	case orb.Ring:
		return projection.lineDistanceSquared(orb.LineString(shape), math.Inf(1), limitMeters)
	case orb.MultiLineString:
		bestSquared := math.Inf(1)
		currentLimit := limitMeters
		for _, line := range shape {
			candidate := projection.lineDistanceSquared(line, bestSquared, currentLimit)
			if candidate < bestSquared {
				bestSquared = candidate
				if bestSquared == 0 {
					return 0
				}
				currentLimit = math.Sqrt(bestSquared)
			}
		}
		return bestSquared
	case orb.Polygon:
		return projection.polygonDistanceSquared(shape, limitMeters)
	case orb.MultiPolygon:
		bestSquared := math.Inf(1)
		currentLimit := limitMeters
		for _, polygon := range shape {
			candidate := projection.polygonDistanceSquared(polygon, currentLimit)
			if candidate < bestSquared {
				bestSquared = candidate
				if bestSquared == 0 {
					return 0
				}
				currentLimit = math.Sqrt(bestSquared)
			}
		}
		return bestSquared
	case orb.Bound:
		return projection.polygonDistanceSquared(orb.Polygon{shape.ToRing()}, limitMeters)
	case orb.Collection:
		bestSquared := math.Inf(1)
		currentLimit := limitMeters
		for _, part := range shape {
			candidate := projection.distanceSquaredWithin(part, currentLimit)
			if candidate < bestSquared {
				bestSquared = candidate
				if bestSquared == 0 {
					return 0
				}
				currentLimit = math.Sqrt(bestSquared)
			}
		}
		return bestSquared
	default:
		return math.Inf(1)
	}
}

func (projection localProjection) lineDistanceSquared(line orb.LineString, bestSquared, limitMeters float64) float64 {
	if len(line) < 2 {
		return bestSquared
	}
	previousX, previousY := projection.project(line[0])
	for index := 1; index < len(line); index++ {
		nextX, nextY := projection.project(line[index])
		if !segmentBoxExceedsLimit(previousX, previousY, nextX, nextY, limitMeters) {
			distanceSquared := segmentDistanceSquaredToOrigin(previousX, previousY, nextX, nextY)
			if distanceSquared < bestSquared {
				bestSquared = distanceSquared
				if bestSquared == 0 {
					return 0
				}
				limitMeters = math.Sqrt(bestSquared)
			}
		}
		previousX, previousY = nextX, nextY
	}
	return bestSquared
}

func (projection localProjection) polygonDistanceSquared(polygon orb.Polygon, limitMeters float64) float64 {
	if len(polygon) == 0 {
		return math.Inf(1)
	}
	outerContains, bestSquared := projection.inspectRing(polygon[0], math.Inf(1), limitMeters)
	if len(polygon) == 1 {
		if outerContains {
			return 0
		}
		return bestSquared
	}
	inside := outerContains
	currentLimit := limitMeters
	if !math.IsInf(bestSquared, 1) {
		currentLimit = math.Min(currentLimit, math.Sqrt(bestSquared))
	}
	for ringIndex := 1; ringIndex < len(polygon); ringIndex++ {
		holeContains, holeSquared := projection.inspectRing(polygon[ringIndex], bestSquared, currentLimit)
		if holeContains {
			inside = false
		}
		if holeSquared < bestSquared {
			bestSquared = holeSquared
			currentLimit = math.Sqrt(bestSquared)
		}
	}
	if inside {
		return 0
	}
	return bestSquared
}

// inspectRing за один проход по вершинам проверяет попадание начала координат внутрь кольца
// и находит минимальный квадрат расстояния до его рёбер в пределах limitMeters.
func (projection localProjection) inspectRing(ring orb.Ring, bestSquared, limitMeters float64) (bool, float64) {
	if len(ring) == 0 {
		return false, bestSquared
	}
	firstX, firstY := projection.project(ring[0])
	lastX, lastY := firstX, firstY
	if len(ring) > 1 {
		lastX, lastY = projection.project(ring[len(ring)-1])
	}
	inside, onEdge := rayIntersectOrigin(firstX, firstY, lastX, lastY)
	previousX, previousY := firstX, firstY
	for index := 0; index < len(ring)-1; index++ {
		var nextX, nextY float64
		if index+1 == len(ring)-1 {
			nextX, nextY = lastX, lastY
		} else {
			nextX, nextY = projection.project(ring[index+1])
		}
		if !onEdge {
			intersects, edgeHit := rayIntersectOrigin(previousX, previousY, nextX, nextY)
			if edgeHit {
				onEdge = true
			} else if intersects {
				inside = !inside
			}
		}
		if !segmentBoxExceedsLimit(previousX, previousY, nextX, nextY, limitMeters) {
			distanceSquared := segmentDistanceSquaredToOrigin(previousX, previousY, nextX, nextY)
			if distanceSquared < bestSquared {
				bestSquared = distanceSquared
				if bestSquared == 0 {
					limitMeters = 0
				} else {
					limitMeters = math.Sqrt(bestSquared)
				}
			}
		}
		previousX, previousY = nextX, nextY
	}
	return inside || onEdge, bestSquared
}

func segmentBoxExceedsLimit(startX, startY, endX, endY, limitMeters float64) bool {
	return (startX > limitMeters && endX > limitMeters) ||
		(startX < -limitMeters && endX < -limitMeters) ||
		(startY > limitMeters && endY > limitMeters) ||
		(startY < -limitMeters && endY < -limitMeters)
}

func segmentDistanceSquaredToOrigin(startX, startY, endX, endY float64) float64 {
	closestX, closestY := startX, startY
	deltaX := endX - closestX
	deltaY := endY - closestY
	if deltaX != 0 || deltaY != 0 {
		parameter := (-closestX*deltaX - closestY*deltaY) / (deltaX*deltaX + deltaY*deltaY)
		if parameter > 1 {
			closestX, closestY = endX, endY
		} else if parameter > 0 {
			closestX += deltaX * parameter
			closestY += deltaY * parameter
		}
	}
	return closestX*closestX + closestY*closestY
}

// rayIntersectOrigin повторяет алгоритм orb/planar.rayIntersect для точки (0, 0).
func rayIntersectOrigin(startX, startY, endX, endY float64) (bool, bool) {
	if startX > endX {
		startX, startY, endX, endY = endX, endY, startX, startY
	}
	if endX < 0 || startX > 0 {
		return false, false
	}
	originX := 0.0
	if startX == 0 {
		if startY == 0 {
			return false, true
		}
		if endX == 0 {
			if (startY >= 0 && 0 >= endY) || (endY >= 0 && 0 >= startY) {
				return false, true
			}
			return false, false
		}
		originX = math.Nextafter(0, math.Inf(1))
	} else if endX == 0 {
		if endY == 0 {
			return false, true
		}
		originX = math.Nextafter(0, math.Inf(1))
	}
	if originX < startX || originX > endX {
		return false, false
	}
	if startY > endY {
		if 0 > startY {
			return false, false
		}
		if 0 < endY {
			return true, false
		}
	} else {
		if 0 > endY {
			return false, false
		}
		if 0 < startY {
			return true, false
		}
	}
	raySlope := -startY / (originX - startX)
	edgeSlope := (endY - startY) / (endX - startX)
	if raySlope == edgeSlope {
		return false, true
	}
	return raySlope <= edgeSlope, false
}
