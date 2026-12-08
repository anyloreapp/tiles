"""Stable XYZ ownership, coverage planning, and shared boundary windows."""

import math
import re

from shapely.geometry import Polygon, box
from shapely.ops import unary_union

MAX_LATITUDE = 85.0511287798066
LAYOUT = {"grid_zoom": 5, "detail_minzoom": 8, "maxzoom": 14, "guard_tiles": 2}
# OpenMapTiles can draw features from a full tile outside the tile being encoded.
# Keep all checked tiles away from the source filter at the render boundary.
RENDER_CONTEXT_TILES = 1


def identifier(grid_zoom, column, row):
    return f"g{grid_zoom}-{column}-{row}"


def parse_identifier(value):
    match = re.fullmatch(r"g([0-9]+)-([0-9]+)-([0-9]+)", value)
    if not match:
        raise ValueError(f"Invalid package identifier: {value}")
    grid_zoom, column, row = map(int, match.groups())
    if not 1 <= grid_zoom <= 14 or column >= 1 << grid_zoom or row >= 1 << grid_zoom:
        raise ValueError(f"Package outside XYZ grid: {value}")
    return grid_zoom, column, row


def tile_rectangle(package, zoom):
    grid_zoom, column, row = parse_identifier(package)
    if zoom < grid_zoom:
        raise ValueError("A detail tile cannot have more than one package owner")
    scale = 1 << (zoom - grid_zoom)
    return column * scale, row * scale, (column + 1) * scale, (row + 1) * scale


def owner(zoom, column, row, layout=LAYOUT):
    if not 0 <= zoom <= layout["maxzoom"] or not 0 <= column < 1 << zoom or not 0 <= row < 1 << zoom:
        raise ValueError("Tile outside XYZ grid")
    if zoom < layout["detail_minzoom"]:
        return "overview"
    shift = zoom - layout["grid_zoom"]
    return identifier(layout["grid_zoom"], column >> shift, row >> shift)


def bounds(rectangle, zoom):
    left, top, right, bottom = rectangle
    size = 1 << zoom
    longitude = lambda column: column / size * 360 - 180
    latitude = lambda row: math.degrees(math.atan(math.sinh(math.pi * (1 - 2 * row / size))))
    return [longitude(left), latitude(bottom), longitude(right), latitude(top)]


def windows(rectangle, zoom):
    """Split a possibly wrapped, padded rectangle into legal world windows."""
    left, top, right, bottom = rectangle
    size = 1 << zoom
    top, bottom = max(0, top), min(size, bottom)
    if right - left >= size:
        return [(0, top, size, bottom)]
    left, right = left % size, left % size + right - left
    return [(left, top, min(right, size), bottom)] + ([(0, top, right - size, bottom)] if right > size else [])


def render_windows(package, layout=LAYOUT, neighbor=None):
    zoom = layout["detail_minzoom"]
    left, top, right, bottom = tile_rectangle(package, zoom)
    if neighbor is not None:
        level, x, y = parse_identifier(package)
        other_level, other_x, other_y = parse_identifier(neighbor)
        if level != other_level or abs(x - other_x) + abs(y - other_y) != 1:
            raise ValueError("A shared render requires two cells with a common unwrapped edge")
        x0, y0, x1, y1 = tile_rectangle(neighbor, zoom)
        left, top, right, bottom = min(left, x0), min(top, y0), max(right, x1), max(bottom, y1)
    padding = layout["guard_tiles"] + RENDER_CONTEXT_TILES
    return [bounds(window, zoom) for window in windows(
        (left - padding, top - padding, right + padding, bottom + padding), zoom)]


def render_groups(packages):
    """Maximum matching on the XYZ checkerboard. Keep dateline renders local."""
    by_position = {parse_identifier(package): package for package in packages}
    adjacent = {}
    for (level, x, y), package in by_position.items():
        if (x + y) % 2 == 0:
            adjacent[package] = []
            for dx, dy in ((0, 1), (1, 0)):
                candidates = [by_position.get((level, x + sign * dx, y + sign * dy)) for sign in (-1, 1)]
                adjacent[package].extend(sorted(name for name in candidates if name is not None))

    partners = {}

    def match(package, visited):
        for neighbor in adjacent[package]:
            if neighbor in visited:
                continue
            visited.add(neighbor)
            if neighbor not in partners or match(partners[neighbor], visited):
                partners[neighbor] = package
                return True
        return False

    for package in sorted(adjacent):
        match(package, set())
    singles = set(by_position.values()) - partners.keys() - set(partners.values())
    return sorted([tuple(sorted(pair)) for pair in partners.items()] + [(name,) for name in singles])


def neighbors(package):
    grid_zoom, column, row = parse_identifier(package)
    size = 1 << grid_zoom
    return sorted({identifier(grid_zoom, (column + horizontal) % size, row + vertical)
                   for horizontal in (-1, 0, 1) for vertical in (-1, 0, 1)
                   if (horizontal or vertical) and 0 <= row + vertical < size})


def seam_tiles(first, second, layout=LAYOUT):
    """Same ordered tile set for both packages, including the boundary corners."""
    if second not in neighbors(first):
        raise ValueError("Seam requires neighboring packages")
    padding = layout["guard_tiles"]
    for zoom in range(layout["detail_minzoom"], layout["maxzoom"] + 1):
        rectangles = []
        for package in (first, second):
            left, top, right, bottom = tile_rectangle(package, zoom)
            rectangles.append(windows((left - padding, top - padding, right + padding, bottom + padding), zoom))
        coordinates = set()
        for first_window in rectangles[0]:
            for second_window in rectangles[1]:
                left, top = max(first_window[0], second_window[0]), max(first_window[1], second_window[1])
                right, bottom = min(first_window[2], second_window[2]), min(first_window[3], second_window[3])
                coordinates.update((column, row) for column in range(left, right) for row in range(top, bottom))
        for column, row in sorted(coordinates):
            yield zoom, column, row


def read_polygon(path):
    lines = iter(line.strip() for line in path.read_text().splitlines() if line.strip())
    next(lines)  # Geofabrik polygon label
    positive, negative = [], []
    for label in lines:
        if label == "END":
            break
        coordinates = []
        for line in lines:
            if line == "END":
                break
            longitude, latitude = map(float, line.split())
            if not -180 <= longitude <= 180 or not -90 <= latitude <= 90:
                raise ValueError("Invalid polygon coordinate")
            coordinates.append((longitude, max(-MAX_LATITUDE, min(MAX_LATITUDE, latitude))))
        if any(abs(first[0] - second[0]) > 180 for first, second in zip(coordinates, coordinates[1:])):
            raise ValueError("Polygon ring crosses 180 degrees; split it at the antimeridian first")
        polygon = Polygon(coordinates)
        if not polygon.is_valid or polygon.is_empty:
            raise ValueError("Invalid coverage polygon")
        (negative if label.startswith("!") else positive).append(polygon)
    else:
        raise ValueError("Unterminated polygon")
    geometry = unary_union(positive).difference(unary_union(negative))
    if geometry.is_empty or not geometry.is_valid:
        raise ValueError("Empty or invalid coverage")
    return geometry


def coverage_packages(path, layout=LAYOUT):
    geometry = read_polygon(path)
    grid_zoom = layout["grid_zoom"]
    return sorted(identifier(grid_zoom, column, row)
                  for column in range(1 << grid_zoom) for row in range(1 << grid_zoom)
                  if geometry.intersection(box(*bounds((column, row, column + 1, row + 1), grid_zoom))).area > 0)
