"""Build the Krasnoyarsk z15–19 pilot using the shared detail profile."""
import argparse
from pathlib import Path

from build_map_detail import build as build_detail

BOUNDS = (92.55, 55.88, 93.25, 56.18)


def build(source, output):
    build_detail(source, output, BOUNDS, name="Krasnoyarsk pedestrian details")


if __name__ == "__main__":
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("source", type=Path, help="Original Krasnoyarsk Krai OSM PBF")
    parser.add_argument("output", type=Path, help="New .pmtiles output file")
    args = parser.parse_args()
    build(args.source, args.output)
