"""Cut by integer tile ownership; compare shared borders independently of MVT ordering."""

from bisect import bisect_right
from contextlib import ExitStack, contextmanager
from functools import lru_cache
import gzip
import hashlib
import json
import mmap
import subprocess
import tempfile

from pmtiles.reader import Reader, all_tiles
from pmtiles.tile import (Compression, TileType, deserialize_directory, deserialize_header, find_tile, serialize_header,
                          tileid_to_zxy, zxy_to_tileid)
from pmtiles.writer import Writer

from map_grid import bounds, neighbors, owner, parse_identifier, seam_tiles, tile_rectangle
from map_release import OVERVIEW_BOUNDS
from validate_archive import fields, inspect_mvt, read_varint


@contextmanager
def open_archive(path):
    with path.open("rb") as source, mmap.mmap(source.fileno(), 0, access=mmap.ACCESS_READ) as mapping:
        @lru_cache(maxsize=256)
        def get_bytes(offset, length):
            return mapping[offset:offset + length]
        yield Reader(get_bytes), get_bytes


def verify_reference(path):
    # Planetiler can choose a center zoom outside the output range for a wide render.
    # Normalize that display hint without changing the directory or tile payload.
    with path.open("r+b") as archive:
        header = deserialize_header(archive.read(127))
        center = max(header["min_zoom"], min(header["max_zoom"], header["center_zoom"]))
        if header["center_zoom"] != center:
            header["center_zoom"] = center
            archive.seek(0)
            archive.write(serialize_header(header))
    subprocess.run(["pmtiles", "verify", str(path)], check=True)


class ReferenceReader:
    """Reuse decoded PMTiles directories across range cuts and seam lookups."""

    def __init__(self, reader):
        self.get_bytes = reader.get_bytes
        self.header = reader.header()
        self.directory = lru_cache(maxsize=128)(self._directory)

    def _directory(self, offset, length):
        return deserialize_directory(self.get_bytes(offset, length))

    def get(self, zoom, column, row):
        tileid = zxy_to_tileid(zoom, column, row)
        offset, length = self.header["root_offset"], self.header["root_length"]
        for _ in range(4):
            entry = find_tile(self.directory(offset, length), tileid)
            if entry is None:
                return None
            if entry.run_length:
                return self.get_bytes(self.header["tile_data_offset"] + entry.offset, entry.length)
            offset, length = self.header["leaf_directory_offset"] + entry.offset, entry.length
        raise ValueError("PMTiles directory exceeds maximum depth")

    def _range(self, start, end, offset, length):
        entries = self.directory(offset, length)
        index = max(0, bisect_right(entries, start, key=lambda entry: entry.tile_id) - 1)
        for i in range(index, len(entries)):
            entry = entries[i]
            if entry.tile_id >= end:
                break
            if entry.run_length == 0:
                yield from self._range(start, end, self.header["leaf_directory_offset"] + entry.offset, entry.length)
            elif entry.tile_id + entry.run_length > start:
                data = self.get_bytes(self.header["tile_data_offset"] + entry.offset, entry.length)
                for tileid in range(max(start, entry.tile_id), min(end, entry.tile_id + entry.run_length)):
                    yield tileid_to_zxy(tileid), data

    def tiles(self, package, minimum, maximum):
        # Descendants of one Hilbert cell occupy a contiguous interval at each zoom.
        grid_zoom, column, row = parse_identifier(package)
        hilbert_index = zxy_to_tileid(grid_zoom, column, row) - zxy_to_tileid(grid_zoom, 0, 0)
        for zoom in range(minimum, maximum + 1):
            length = 1 << (2 * (zoom - grid_zoom))
            start = zxy_to_tileid(zoom, 0, 0) + hilbert_index * length
            yield from self._range(start, start + length, self.header["root_offset"], self.header["root_length"])


def canonical_tile(data):
    """Normalize dictionaries and feature/layer ordering, retaining IDs and exact geometry."""
    if not data:
        return b"[]"
    if data[:2] == b"\x1f\x8b":
        data = gzip.decompress(data)
    layers = []
    for number, layer in fields(data):
        if number != 3:
            continue
        entries = list(fields(layer))
        name = next(value.decode() for field, value in entries if field == 1)
        keys = [value.decode() for field, value in entries if field == 3]
        values = [sorted((field, value.hex() if isinstance(value, bytes) else value)
                         for field, value in fields(encoded)) for field, encoded in entries if field == 4]
        features = []
        for field, encoded in entries:
            if field != 2:
                continue
            feature = dict(fields(encoded))
            indexes, offset, tags = [], 0, feature.get(2, b"")
            while offset < len(tags):
                value, offset = read_varint(tags, offset)
                indexes.append(value)
            if len(indexes) % 2:
                raise ValueError("Odd number of MVT tag indexes")
            attributes = sorted((keys[indexes[position]], values[indexes[position + 1]])
                                for position in range(0, len(indexes), 2))
            features.append(json.dumps([feature.get(1), feature.get(3), feature.get(4, b"").hex(), attributes],
                                       separators=(",", ":"), ensure_ascii=False))
        if features:
            layers.append((name, dict(entries).get(5, 4096), sorted(features)))
    return json.dumps(sorted(layers), separators=(",", ":"), ensure_ascii=False).encode()


def read_tile(readers, coordinate):
    present = [data for reader in readers if (data := reader.get(*coordinate)) is not None]
    if not present:
        return None
    if any(canonical_tile(data) != canonical_tile(present[0]) for data in present[1:]):
        raise ValueError(f"Wrapped render windows disagree at {coordinate}")
    return present[0]


def border_fingerprints(readers, package, packages, layout):
    result = {}
    for neighbor in neighbors(package):
        if neighbor not in packages:
            continue
        digest = hashlib.sha256()
        count = 0
        for coordinate in seam_tiles(package, neighbor, layout):
            canonical = canonical_tile(read_tile(readers, coordinate))
            digest.update(json.dumps(coordinate).encode() + b":" + hashlib.sha256(canonical).digest())
            count += 1
        result[neighbor] = {"sha256": digest.hexdigest(), "tiles": count}
    return result


def cut_package(rendered_paths, destination, package, packages, layout, *, continuous=False):
    """Copy complete tiles, never crop feature geometry. Halo only contributes seam evidence."""
    with ExitStack() as stack:
        print(f"Cutting and checking {package}...", flush=True)
        sources = [stack.enter_context(open_archive(path)) for path in rendered_paths]
        readers = [reader for reader, _ in sources]
        header, metadata = readers[0].header(), readers[0].metadata()
        if header["tile_type"] != TileType.MVT or header["tile_compression"] not in (Compression.GZIP, Compression.NONE):
            raise ValueError("Expected MVT PMTiles with gzip or no tile compression")
        minimum = 0 if package == "overview" else layout["detail_minzoom"]
        maximum = layout["detail_minzoom"] - 1 if package == "overview" else layout["maxzoom"]
        owned_bounds = OVERVIEW_BOUNDS if package == "overview" else bounds(
            tile_rectangle(package, layout["grid_zoom"]), layout["grid_zoom"])
        for key, value in zip(("min_lon_e7", "min_lat_e7", "max_lon_e7", "max_lat_e7"), owned_bounds):
            header[key] = round(value * 1e7)
        header["center_zoom"] = minimum
        header["center_lon_e7"] = round((owned_bounds[0] + owned_bounds[2]) / 2 * 1e7)
        header["center_lat_e7"] = round((owned_bounds[1] + owned_bounds[3]) / 2 * 1e7)
        metadata.update(bounds=",".join(map(str, owned_bounds)), minzoom=str(minimum), maxzoom=str(maximum))
        count, samples, seen_tiles = 0, {}, set()
        output = stack.enter_context(destination.open("wb"))
        writer = Writer(output)
        # The library defaults to /tmp; keep the tile spool on the provisioned SSD.
        writer.tile_f.close()
        writer.tile_f = stack.enter_context(tempfile.TemporaryFile(dir=destination.parent))
        # Disjoint date-line windows can arrive in different Hilbert order. Writer
        # supports this and advertises clustered=false; no merge of overlapping tiles.
        if continuous:
            if len(readers) != 1 or package == "overview":
                raise ValueError("A continuous detail cut requires one reference archive")
            readers = [ReferenceReader(readers[0])]
            tile_streams = [readers[0].tiles(package, minimum, maximum)]
        else:
            tile_streams = [all_tiles(get_bytes) for _, get_bytes in sources]
        for tiles in tile_streams:
            for coordinate, data in tiles:
                zoom, column, row = coordinate
                if not minimum <= zoom <= maximum or owner(zoom, column, row, layout) != package:
                    continue
                if not count % 4096:
                    from map_build_common import require_space
                    require_space(destination.parent, 5)
                if count and not count % 65536:
                    print(f"{package}: {count} owned tiles copied", flush=True)
                tile_identifier = zxy_to_tileid(*coordinate)
                if tile_identifier in seen_tiles:
                    raise ValueError(f"Render windows overlap in owned tile {coordinate}")
                seen_tiles.add(tile_identifier)
                writer.write_tile(tile_identifier, data)
                count += 1
                if len(samples.get(zoom, ())) < (3 if zoom == 14 else 1):
                    if header["tile_compression"] == Compression.GZIP and not data.startswith(b"\x1f\x8b"):
                        raise ValueError(f"{package} {coordinate}: expected a gzip-compressed tile")
                    try:
                        counts = inspect_mvt(data, check_objects=zoom == 14)
                    except ValueError as error:
                        raise ValueError(f"{package} {coordinate}: {error}") from error
                    if not counts and zoom not in samples:
                        print(f"{package} {coordinate}: empty MVT, {len(data)} stored bytes", flush=True)
                    samples.setdefault(zoom, [])
                    if counts:
                        samples[zoom].append(counts)
        if count:
            header["center_zoom"] = min(samples)
            writer.finalize(header, metadata)
        seams = {} if package == "overview" else border_fingerprints(readers, package, packages, layout)
    if count:
        subprocess.run(["pmtiles", "verify", str(destination)], check=True)
    else:
        destination.unlink()  # Explicit empty package, never fed to the writer's nonempty finalize.
    return {"tile_count": count, "bounds": owned_bounds, "minzoom": minimum, "maxzoom": maximum,
            "layers": [layer["id"] for layer in metadata["vector_layers"]], "samples": samples, "seams": seams}


def compare_reference(reference_paths, package_paths, layout):
    """Compare EVERY pilot tile, including absent tiles, against a single larger render."""
    compared = 0
    with ExitStack() as stack:
        references = [stack.enter_context(open_archive(path))[0] for path in reference_paths]
        for package, archive in package_paths.items():
            reader = stack.enter_context(open_archive(archive))[0] if archive.exists() else None
            for zoom in range(layout["detail_minzoom"], layout["maxzoom"] + 1):
                left, top, right, bottom = tile_rectangle(package, zoom)
                for column in range(left, right):
                    for row in range(top, bottom):
                        coordinate = zoom, column, row
                        actual = reader.get(*coordinate) if reader else None
                        expected = read_tile(references, coordinate)
                        if canonical_tile(actual) != canonical_tile(expected):
                            raise ValueError(f"Pilot differs from continuous reference: {package}, {coordinate}")
                        compared += 1
    return compared
