"""Build a tiny real archive to catch feature loss at intermediate zooms."""
from importlib.util import find_spec
from pathlib import Path
from shutil import which
from tempfile import TemporaryDirectory
import unittest

from package_archive import open_archive
from validate_archive import inspect_mvt, tile_coordinates


@unittest.skipUnless(which("tippecanoe") and which("osmium") and find_spec("shapely"),
                     "requires the city archive build tools")
class CityDetailTest(unittest.TestCase):
    def test_keeps_adjacent_objects_and_adds_new_classes_at_native_zoom(self):
        from build_krasnoyarsk_detail import build

        with TemporaryDirectory() as directory:
            root = Path(directory)
            source = root / "city.osm"
            source.write_text("""<osm version="0.6">
<node id="1" lat="56.01060" lon="92.85260"><tag k="entrance" v="yes"/></node>
<node id="2" lat="56.01061" lon="92.85260"><tag k="entrance" v="yes"/></node>
<node id="3" lat="56.01062" lon="92.85260"><tag k="natural" v="tree"/></node>
<node id="4" lat="56.01063" lon="92.85260"><tag k="natural" v="tree"/></node>
</osm>""", encoding="utf-8")
            output = root / "detail.pmtiles"
            build(source, output)
            with open_archive(output) as (reader, _):
                for zoom, expected in [(16, 0), (17, 2), (18, 2), (19, 4)]:
                    tile = reader.get(zoom, *tile_coordinates(92.85260, 56.01060, zoom))
                    self.assertEqual(inspect_mvt(tile or b"", False).get("city_detail", 0), expected, zoom)
