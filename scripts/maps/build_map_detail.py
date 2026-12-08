"""Build a z15–19 detail overlay for one region from original OSM geometry."""
import argparse
import json
import os
from pathlib import Path
import subprocess
import tempfile
import textwrap

from shapely.geometry import shape

LINE_FEATURES = {
    "highway": {"footway": 15, "path": 15, "cycleway": 15, "steps": 16},
    "barrier": {"fence": 16, "wall": 16, "hedge": 16, "handrail": 18},
}
POINT_FEATURES = {
    "highway": {"crossing": 17, "street_lamp": 19},
    "barrier": {"gate": 17, "bollard": 19},
    "amenity": {"bench": 18, "bicycle_parking": 18, "drinking_water": 18, "waste_basket": 19},
    "natural": {"tree": 19},
}


def detail_feature(feature, bounds):
    geometry = feature["geometry"]
    tags = feature["properties"]
    if geometry["type"] == "Point":
        lon, lat = geometry["coordinates"][:2]
        west, south, east, north = bounds
        if not (west <= lon <= east and south <= lat <= north):
            return None
        if tags.get("entrance") and tags["entrance"] != "no":
            kind, zoom = "entrance", 17
        else:
            kind, zoom = classify(tags, POINT_FEATURES)
    elif geometry["type"] == "LineString":
        kind, zoom = classify(tags, LINE_FEATURES)
    else:
        return None
    if kind is None:
        return None
    properties = {"class": kind, "osm_id": feature["id"], "minzoom": zoom}
    if kind == "entrance" and tags.get("ref"):
        properties["ref"] = tags["ref"]
    return {"type": "Feature", "geometry": geometry, "properties": properties}


def area_features(feature, bounds):
    tags = feature["properties"]
    building = tags.get("building")
    square = tags.get("place") == "square"
    if not square and (not building or building == "no"):
        return
    polygon = shape(feature["geometry"])
    west, south, east, north = polygon.bounds
    if east < bounds[0] or north < bounds[1] or west > bounds[2] or south > bounds[3]:
        return
    civic = building in {"civic", "public", "government"} or tags.get("amenity") in {"library", "townhall"}
    kind = "square" if square else "civic_building" if civic else "building"
    # Osmium encodes areas as 2 * way ID or 2 * relation ID + 1.
    area = int(feature["id"][1:])
    identity = ("r" if area % 2 else "w") + str(area // 2)
    properties = {"class": kind, "osm_id": identity, "minzoom": 15}
    yield {"type": "Feature", "geometry": feature["geometry"], "properties": properties}
    name = tags.get("short_name:ru") or tags.get("short_name") or tags.get("name:ru") or tags.get("name")
    english_name = tags.get("short_name:en") or tags.get("name:en")
    if (name or english_name) and (square or civic):
        # Place one label inside the uncut footprint, including multipolygons with courtyards.
        anchor = polygon.representative_point()
        label = {"class": "landmark", "osm_id": identity, "minzoom": 15,
                 "label": textwrap.fill(name or english_name, 27)}
        if english_name:
            label["name:en"] = textwrap.fill(english_name, 27)
        yield {"type": "Feature", "geometry": {"type": "Point", "coordinates": [anchor.x, anchor.y]},
               "properties": label}


def classify(tags, rules):
    for key, values in rules.items():
        value = tags.get(key)
        if value in values:
            return value, values[value]
    return None, None


def build(source, output, bounds, *, name="Anylore map detail"):
    output.parent.mkdir(parents=True, exist_ok=True)
    if output.exists():
        raise FileExistsError(f"Output already exists: {output}")
    with tempfile.TemporaryDirectory(prefix=".city-detail-", dir=output.parent) as temporary:
        work = Path(temporary)
        features = work / "detail.geojsonl"
        with features.open("w", encoding="utf-8") as stream, subprocess.Popen([
            "osmium", "export", "--geometry-types=point,linestring,polygon", "--add-unique-id=type_id",
            "--index-type=sparse_mem_array", "-f", "geojsonseq", "-x", "print_record_separator=false",
            str(source),
        ], stdout=subprocess.PIPE) as export:
            for line in export.stdout:
                raw = json.loads(line)
                if raw["geometry"]["type"] in {"Polygon", "MultiPolygon"}:
                    features_to_write = area_features(raw, bounds)
                else:
                    detail = detail_feature(raw, bounds)
                    features_to_write = (detail,) if detail else ()
                for feature in features_to_write:
                    print(json.dumps(feature, ensure_ascii=False, separators=(",", ":")), file=stream)
            if export.wait() != 0:
                raise RuntimeError("OSM export failed")
        archive = work / "detail.pmtiles"
        # Apply visibility as a tile filter and keep every eligible feature at each zoom.
        visibility = ["any", *[["all", ["==", "minzoom", z], [">=", "$zoom", z]] for z in range(15, 20)]]
        subprocess.run([
            "tippecanoe", "--quiet", "-Z15", "-z19", "-B15", "-r1", "-l", "city_detail",
            "-j", json.dumps({"city_detail": visibility}),
            "--clip-bounding-box=" + ",".join(map(str, bounds)),
            "--attribution=© OpenStreetMap contributors", f"--name={name}",
            "--description=Buildings, squares and pedestrian details from OpenStreetMap, z15–19",
            "-o", archive.name, features.name,
        ], cwd=work, check=True)
        # Publish only a finished archive. Concurrent builds cannot overwrite it.
        os.link(archive, output)


def parse_bounds(value):
    try:
        west, south, east, north = map(float, value.split(","))
    except ValueError as error:
        raise argparse.ArgumentTypeError("expected west,south,east,north") from error
    if not (-180 <= west < east <= 180 and -85.05112878 <= south < north <= 85.05112878):
        raise argparse.ArgumentTypeError("expected ordered bounds within Web Mercator")
    return west, south, east, north


if __name__ == "__main__":
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("source", type=Path, help="OSM PBF extract covering the requested bounds")
    parser.add_argument("output", type=Path, help="New .pmtiles output file")
    parser.add_argument("--bounds", required=True, type=parse_bounds, metavar="WEST,SOUTH,EAST,NORTH")
    parser.add_argument("--name", default="Anylore map detail", help="Name shown in TileJSON")
    args = parser.parse_args()
    build(args.source, args.output, args.bounds, name=args.name)
