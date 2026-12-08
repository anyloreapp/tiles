"""Sampled MVT object contract checks shared by the package builder."""

import gzip
import math
import re




def read_varint(data, offset):
    value = 0
    for shift in range(0, 70, 7):
        if offset >= len(data):
            raise ValueError("Truncated protobuf varint")
        current = data[offset]
        offset += 1
        value |= (current & 127) << shift
        if current < 128:
            return value, offset
    raise ValueError("Oversized protobuf varint")


def fields(data):
    offset = 0
    while offset < len(data):
        tag, offset = read_varint(data, offset)
        number, wire_type = tag >> 3, tag & 7
        if not number:
            raise ValueError("Invalid protobuf field")
        if wire_type == 0:
            value, offset = read_varint(data, offset)
        else:
            if wire_type == 2:
                length, offset = read_varint(data, offset)
            elif wire_type in (1, 5):
                length = 8 if wire_type == 1 else 4
            else:
                raise ValueError("Unsupported protobuf wire type")
            if offset + length > len(data):
                raise ValueError("Truncated protobuf field")
            value = data[offset:offset + length]
            offset += length
        yield number, value


def inspect_mvt(data, check_objects):
    """Decode the MVT attribute tables; do not mistake a key name for populated tags."""
    if data[:2] == b"\x1f\x8b":
        data = gzip.decompress(data)
    if not data:
        # A protobuf Tile with zero repeated layers serializes to zero bytes.
        return {}
    counts = {}
    for number, layer in fields(data):
        if number != 3:
            continue
        layer_fields = list(fields(layer))
        name = next(value.decode() for field, value in layer_fields if field == 1)
        features = [value for field, value in layer_fields if field == 2]
        counts[name] = len(features)
        if not check_objects or name not in ("building", "poi"):
            continue
        keys = [value.decode() for field, value in layer_fields if field == 3]
        values = [dict(fields(value)).get(1, b"") for field, value in layer_fields if field == 4]
        for feature in features:
            feature_fields = dict(fields(feature))
            tags = feature_fields.get(2, b"")
            indexes, offset = [], 0
            while offset < len(tags):
                value, offset = read_varint(tags, offset)
                indexes.append(value)
            if len(indexes) % 2:
                raise ValueError("Odd number of MVT tag indexes")
            attributes = {keys[indexes[position]]: values[indexes[position + 1]]
                          for position in range(0, len(indexes), 2)}
            source_key = attributes.get("source_key", b"")
            if not re.fullmatch(rb"osm:(node|way|relation):[1-9][0-9]*", source_key):
                raise ValueError(f"{name}: missing or invalid source_key")
            if not feature_fields.get(4):
                raise ValueError(f"{name}: empty geometry")
            if name == "building" and not (attributes.get("building") or attributes.get("building:part")):
                raise ValueError("Building has lost its original building tag")
    if not counts:
        raise ValueError("Nonempty MVT has no layers")
    return counts


def tile_coordinates(longitude, latitude, zoom):
    size = 1 << zoom
    column = min(size - 1, max(0, math.floor((longitude + 180) / 360 * size)))
    row = math.floor((1 - math.asinh(math.tan(math.radians(latitude))) / math.pi) / 2 * size)
    return column, min(size - 1, max(0, row))
