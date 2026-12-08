"""Versioned catalog contract and fail-closed partial-update checks."""

import re

from map_grid import LAYOUT, bounds, neighbors, parse_identifier, tile_rectangle

CATALOG_SCHEMA = "anylore-tile-packages-v1"


def catalog_key(release):
    return f"releases/{release}.json"


def validate_catalog(catalog):
    if catalog.get("schema") != CATALOG_SCHEMA or catalog.get("layout") != LAYOUT:
        raise ValueError("Unsupported catalog schema/layout; a monolithic Russia manifest cannot be used as a base")
    if catalog.get("status") != "validated-candidate":
        raise ValueError("Base catalog is not validated")
    coverage = catalog["coverage"]
    if not coverage or len(coverage) != len(set(coverage)):
        raise ValueError("Empty or duplicate coverage packages")
    if set(catalog["packages"]) != set(coverage) | {"overview"}:
        raise ValueError("Catalog does not cover every planned package and overview")
    for package, information in catalog["packages"].items():
        if information["package"] != package:
            raise ValueError("Catalog package identity mismatch")
        if not re.fullmatch(r"[a-z0-9-]+", information["revision"]):
            raise ValueError("Invalid package revision")
        if information["compatibility"] != catalog["compatibility"]:
            raise ValueError("Incompatible profiles/auxiliary data in one release")
        if package != "overview":
            grid_zoom, _, _ = parse_identifier(package)
            if grid_zoom != LAYOUT["grid_zoom"]:
                raise ValueError("Package belongs to a different ownership grid")
            if information["bounds"] != bounds(tile_rectangle(package, grid_zoom), grid_zoom):
                raise ValueError("Package ownership bounds changed")
            expected_neighbors = set(neighbors(package)) & set(coverage)
            if set(information["seams"]) != expected_neighbors:
                raise ValueError(f"Missing boundary evidence: {package}")
            for evidence in information["seams"].values():
                if not re.fullmatch(r"[a-f0-9]{64}", evidence["sha256"]) or evidence["tiles"] < 1:
                    raise ValueError("Malformed boundary evidence")
        expected_range = (0, LAYOUT["detail_minzoom"] - 1) if package == "overview" else (
            LAYOUT["detail_minzoom"], LAYOUT["maxzoom"])
        if (information["minzoom"], information["maxzoom"]) != expected_range:
            raise ValueError("Package zoom ownership changed")
        archive = information["archive"]
        if information["tile_count"] == 0:
            if archive is not None:
                raise ValueError("Empty package must not point to an archive")
        elif not archive or archive["key"] != f"packages/{information['revision']}/{package}.pmtiles" or not re.fullmatch(
                r"[a-f0-9]{64}", archive["sha256"]) or archive["bytes"] <= 0:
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
