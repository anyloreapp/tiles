"""Versioned catalog contract and fail-closed partial-update checks."""

from datetime import date
from functools import lru_cache
import re

from map_grid import LAYOUT, bounds, identifier, neighbors, parse_identifier, seam_tiles, tile_rectangle

CATALOG_SCHEMA = "anylore-tile-packages-v1"
LEGACY_CATALOG_SCHEMA = "echoquest-tile-packages-v1"
RELEASE_IDENTIFIER = re.compile(r"[a-z0-9][a-z0-9-]{0,127}")
FINGERPRINT = re.compile(r"[a-f0-9]{64}")
OVERVIEW_BOUNDS = [-180, -85.0511287, 180, 85.0511287]


@lru_cache(maxsize=4096)
def seam_tile_count(first, second):
    return sum(1 for _ in seam_tiles(first, second))


def validate_package_metadata(information):
    snapshot = information["snapshot_date"]
    if date.fromisoformat(snapshot).isoformat() != snapshot:
        raise ValueError("Expected snapshot_date in YYYY-MM-DD format")
    layers = information.get("layers")
    if layers is None:
        layers = []
    if (not isinstance(layers, list) or len(layers) > 64 or len(set(layers)) != len(layers)
            or (information["archive"] and not layers)
            or any(not re.fullmatch(r"[A-Za-z0-9_-]{1,64}", layer) for layer in layers)):
        raise ValueError("Invalid package layers")
    if type(information["tile_count"]) is not int or not 0 <= information["tile_count"] < 2**64:
        raise ValueError("Invalid tile count")


def catalog_key(release):
    return f"releases/{release}.json"


def validate_catalog(catalog):
    if (catalog.get("schema") not in (CATALOG_SCHEMA, LEGACY_CATALOG_SCHEMA)
            or catalog.get("layout") != LAYOUT or any(type(value) is not int for value in catalog["layout"].values())):
        raise ValueError("Unsupported catalog schema/layout")
    if catalog.get("status") != "validated-candidate":
        raise ValueError("Base catalog is not validated")
    if (not RELEASE_IDENTIFIER.fullmatch(catalog["release"])
            or not all(FINGERPRINT.fullmatch(catalog[field]) for field in ("engine", "compatibility"))):
        raise ValueError("Invalid release identifier or fingerprint")
    coverage = catalog["coverage"]
    if not isinstance(coverage, list) or not coverage or "overview" in coverage or len(coverage) != len(set(coverage)):
        raise ValueError("Empty or duplicate coverage packages")
    if set(catalog["packages"]) != set(coverage) | {"overview"}:
        raise ValueError("Catalog does not cover every planned package and overview")
    for package, information in catalog["packages"].items():
        if information["package"] != package:
            raise ValueError("Catalog package identity mismatch")
        if not RELEASE_IDENTIFIER.fullmatch(information["revision"]):
            raise ValueError("Invalid package revision")
        if information["compatibility"] != catalog["compatibility"]:
            raise ValueError("Incompatible profiles/auxiliary data in one release")
        validate_package_metadata(information)
        if package == "overview":
            if information["bounds"] != OVERVIEW_BOUNDS or information.get("seams") not in (None, {}):
                raise ValueError("Invalid overview bounds or seams")
        else:
            grid_zoom, column, row = parse_identifier(package)
            if grid_zoom != LAYOUT["grid_zoom"] or identifier(grid_zoom, column, row) != package:
                raise ValueError("Package belongs to a different ownership grid")
            if information["bounds"] != bounds(tile_rectangle(package, grid_zoom), grid_zoom):
                raise ValueError("Package ownership bounds changed")
            expected_neighbors = set(neighbors(package)) & set(coverage)
            if set(information["seams"]) != expected_neighbors:
                raise ValueError(f"Missing boundary evidence: {package}")
            for neighbor, evidence in information["seams"].items():
                if (not FINGERPRINT.fullmatch(evidence["sha256"]) or type(evidence["tiles"]) is not int
                        or evidence["tiles"] != seam_tile_count(*sorted((package, neighbor)))):
                    raise ValueError("Malformed boundary evidence")
        expected_range = (0, LAYOUT["detail_minzoom"] - 1) if package == "overview" else (
            LAYOUT["detail_minzoom"], LAYOUT["maxzoom"])
        if (any(type(information[field]) is not int for field in ("minzoom", "maxzoom"))
                or (information["minzoom"], information["maxzoom"]) != expected_range):
            raise ValueError("Package zoom ownership changed")
        archive = information["archive"]
        if information["tile_count"] == 0:
            if archive is not None:
                raise ValueError("Empty package must not point to an archive")
        elif (not archive or archive["key"] != f"packages/{information['revision']}/{package}.pmtiles"
              or not FINGERPRINT.fullmatch(archive["sha256"]) or type(archive["bytes"]) is not int
              or not 127 <= archive["bytes"] < 2**63):
            raise ValueError("Invalid immutable archive reference")
    conflicts = seam_conflicts(catalog["packages"], coverage)
    if conflicts:
        raise ValueError("Catalog has incompatible borders: " + format_conflicts(conflicts))


def seam_conflicts(packages, coverage):
    result = []
    for package in sorted(coverage):
        if package not in packages:
            continue
        for neighbor in neighbors(package):
            if neighbor not in coverage or neighbor not in packages or neighbor <= package:
                continue
            first = packages[package]["seams"].get(neighbor)
            second = packages[neighbor]["seams"].get(package)
            if first is None or second is None or first != second:
                result.append((package, neighbor))
    return result


def format_conflicts(conflicts):
    return ", ".join(f"{first} <-> {second}" for first, second in conflicts)


def required_neighbors(conflicts, rebuilt):
    required = set()
    for first, second in conflicts:
        if first in rebuilt and second in rebuilt:
            raise ValueError(f"Two freshly built packages disagree: {first}, {second}; inspect inputs/profile determinism")
        required.update({first, second} - set(rebuilt))
    return sorted(required)
