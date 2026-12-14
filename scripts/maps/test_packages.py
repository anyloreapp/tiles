import argparse
import copy
import gzip
import json
from pathlib import Path
import subprocess
import tempfile
import unittest
from unittest.mock import patch

from pmtiles.reader import all_tiles
from pmtiles.tile import Compression, TileType, deserialize_header, serialize_header, zxy_to_tileid
from pmtiles.writer import Writer

import build_russia
import map_build_common as common
import map_grid
import map_release
import map_sources
import package_archive
import publish_packages
from test_vm_build import building_tile


def write_archive(path, tiles, package_bounds=None):
    header = {"tile_type": TileType.MVT, "tile_compression": Compression.GZIP,
              "min_lon_e7": -1800000000, "min_lat_e7": -850000000,
              "max_lon_e7": 1800000000, "max_lat_e7": 850000000,
              "center_zoom": min(coordinate[0] for coordinate in tiles), "center_lon_e7": 0, "center_lat_e7": 0}
    if package_bounds:
        for field, value in zip(("min_lon_e7", "min_lat_e7", "max_lon_e7", "max_lat_e7"), package_bounds):
            header[field] = round(value * 10_000_000)
    with path.open("wb") as output:
        writer = Writer(output)
        for coordinate, data in sorted(tiles.items(), key=lambda item: zxy_to_tileid(*item[0])):
            writer.write_tile(zxy_to_tileid(*coordinate), gzip.compress(data, mtime=0))
        writer.finalize(header, {"vector_layers": [{"id": "building"}]})


def receipt(package, coverage, revision="old", seam="a"):
    if package == "overview":
        package_bounds, minimum, maximum = map_release.OVERVIEW_BOUNDS, 0, 7
    else:
        package_bounds = map_grid.bounds(map_grid.tile_rectangle(package, 5), 5)
        minimum, maximum = 8, 14
    return {"package": package, "revision": revision, "compatibility": "a" * 64,
            "bounds": package_bounds, "minzoom": minimum, "maxzoom": maximum, "tile_count": 0,
            "archive": None, "snapshot_date": "2026-12-01", "layers": ["building"],
            "seams": {neighbor: {"sha256": seam * 64, "tiles": map_release.seam_tile_count(*sorted((package, neighbor)))} for neighbor in (
                map_grid.neighbors(package) if package != "overview" else []) if neighbor in coverage}}


def catalog(coverage):
    return {"schema": map_release.CATALOG_SCHEMA, "layout": map_grid.LAYOUT,
            "release": "old", "engine": "b" * 64, "compatibility": "a" * 64, "status": "validated-candidate",
            "coverage": coverage, "packages": {package: receipt(package, coverage) for package in ["overview", *coverage]}}


class EngineFingerprintChecks(unittest.TestCase):
    def test_prepare_pins_canonical_calendar_date_before_download(self):
        options = argparse.Namespace(date="20261201", base=None)
        with tempfile.TemporaryDirectory() as directory, patch.object(
                map_sources, "require_space", side_effect=ValueError("stop before download")):
            workspace = Path(directory)
            for value in ("20261201", "2026-12-01"):
                options.date = value
                with self.assertRaisesRegex(ValueError, "stop before download"):
                    map_sources.prepare(workspace, options)
                self.assertEqual(common.read_json(workspace / "plan.json")["snapshot_date"], "2026-12-01")

    def test_load_plan_requires_exact_engine_fingerprint(self):
        installed = map_sources.engine_fingerprint()
        with tempfile.TemporaryDirectory() as tmp:
            workspace = Path(tmp)
            plan = {"schema": map_release.CATALOG_SCHEMA, "engine": installed, "base_sha256": None}
            common.write_json(workspace / "plan.json", plan)
            self.assertEqual(map_sources.load_plan(workspace), plan)
            with patch.object(map_sources, "engine_fingerprint", return_value="f" * 64):
                with self.assertRaisesRegex(ValueError, "Builder/profile changed"):
                    map_sources.load_plan(workspace)


class GridChecks(unittest.TestCase):
    def test_pairs_use_only_shared_edges_and_cover_each_missing_cell_once(self):
        cells = ["g5-19-9", "g5-19-10", "g5-20-10", "g5-20-11", "g5-31-8", "g5-0-8"]
        self.assertEqual(map_grid.render_groups(reversed(cells)), [
            ("g5-0-8",), ("g5-19-10", "g5-19-9"), ("g5-20-10", "g5-20-11"), ("g5-31-8",)])
        self.assertEqual(map_grid.render_windows("g5-19-9", neighbor="g5-19-10"),
                         [map_grid.bounds((149, 69, 163, 91), 8)])
        self.assertEqual(map_grid.render_windows("g5-0-8", neighbor="g5-1-8"),
                         [map_grid.bounds(rect, 8) for rect in ((253, 61, 256, 75), (0, 61, 19, 75))])

    def test_every_detail_tile_has_exactly_one_owner(self):
        layout = {"grid_zoom": 2, "detail_minzoom": 3, "maxzoom": 5, "guard_tiles": 1}
        for zoom in range(3, 6):
            for column in range(1 << zoom):
                for row in range(1 << zoom):
                    package = map_grid.owner(zoom, column, row, layout)
                    left, top, right, bottom = map_grid.tile_rectangle(package, zoom)
                    self.assertTrue(left <= column < right and top <= row < bottom)
        self.assertEqual(map_grid.owner(2, 3, 3, layout), "overview")

    def test_seams_are_symmetric_including_date_line_and_corners(self):
        layout = {"grid_zoom": 5, "detail_minzoom": 8, "maxzoom": 10, "guard_tiles": 1}
        for first, second in [("g5-24-9", "g5-25-9"), ("g5-24-9", "g5-25-10"), ("g5-0-7", "g5-31-7")]:
            self.assertEqual(list(map_grid.seam_tiles(first, second, layout)), list(map_grid.seam_tiles(second, first, layout)))
            self.assertGreater(len(list(map_grid.seam_tiles(first, second, layout))), 0)
        columns = {column for zoom, column, row in map_grid.seam_tiles("g5-0-7", "g5-31-7", layout) if zoom == 8}
        self.assertEqual(columns, {0, 255})

    def test_date_line_halo_splits_into_two_legal_windows(self):
        windows = map_grid.render_windows("g5-0-7")
        self.assertEqual(len(windows), 2)
        self.assertTrue(all(-180 <= window[0] < window[2] <= 180 for window in windows))

    def test_render_windows_leave_context_outside_the_checked_boundary(self):
        layout = {"grid_zoom": 12, "detail_minzoom": 12, "maxzoom": 14, "guard_tiles": 2}
        first, second = "g12-3104-1275", "g12-3104-1276"
        self.assertEqual(map_grid.render_windows(first, layout), [map_grid.bounds((3101, 1272, 3108, 1279), 12)])
        self.assertEqual({row for zoom, _, row in map_grid.seam_tiles(first, second, layout) if zoom == 12},
                         {1274, 1275, 1276, 1277})

    def test_polygon_with_disconnected_parts_keeps_both_sides(self):
        with tempfile.TemporaryDirectory() as directory:
            polygon = Path(directory) / "coverage.poly"
            polygon.write_text("test\n1\n-179 64\n-178 64\n-178 65\n-179 65\nEND\n2\n178 64\n179 64\n179 65\n178 65\nEND\nEND\n")
            packages = map_grid.coverage_packages(polygon)
            self.assertTrue(any(package.startswith("g5-0-") for package in packages))
            self.assertTrue(any(package.startswith("g5-31-") for package in packages))
            self.assertFalse(any(package.startswith("g5-16-") for package in packages))

    def test_malformed_polygon_cannot_silently_drop_coverage(self):
        with tempfile.TemporaryDirectory() as directory:
            polygon = Path(directory) / "coverage.poly"
            polygon.write_text("test\n1\n179 64\n-179 64\n-179 65\n179 65\nEND\nEND\n")
            with self.assertRaisesRegex(ValueError, "180"):
                map_grid.coverage_packages(polygon)


class ArchiveChecks(unittest.TestCase):
    def test_reference_corrects_out_of_range_center_without_rewriting_tiles(self):
        with tempfile.TemporaryDirectory() as directory:
            raw = Path(directory) / "reference.pmtiles"
            write_archive(raw, {(8, 0, 73): building_tile()})
            contents = raw.read_bytes()
            header = deserialize_header(contents[:127])
            header["center_zoom"] = 0
            raw.write_bytes(serialize_header(header) + contents[127:])
            package_archive.verify_reference(raw)
            self.assertEqual(raw.read_bytes(), contents)

    def test_all_resumes_ready_cells_and_cuts_distant_owners_from_one_reference(self):
        ready = ["overview", "g5-19-9", "g5-19-10", "g5-24-9"]
        missing = ["g5-0-9", "g5-31-9"]
        plan = {"coverage": ready[1:] + missing, "release": "old", "snapshot_date": "old", "compatibility": "a" * 64}
        with tempfile.TemporaryDirectory() as tmp:
            root = Path(tmp)
            for package in ready:
                directory = publish_packages.package_directory(root, package)
                directory.mkdir(parents=True)
                common.write_json(directory / "package.json", receipt(package, plan["coverage"]))
            raw = root / "raw.pmtiles"
            write_archive(raw, {(8, 0, 73): building_tile(), (8, 255, 73): building_tile(b"osm:way:456"),
                                (8, 76, 73): building_tile(b"osm:way:789")})
            options = argparse.Namespace(all=True)
            with patch.object(build_russia, "continuous_reference", return_value=(raw, {})) as render:
                results = list(build_russia.build_receipts(root, plan, options, "image", ready + missing))
                self.assertEqual(render.call_count, 1)
                self.assertEqual([info["package"] for info in results], ready + missing)
                first, second = results[-2:]
                self.assertEqual((first["tile_count"], second["tile_count"]), (1, 1))
                self.assertEqual(first["seams"][missing[1]], second["seams"][missing[0]])
                self.assertTrue(raw.exists())
                retry = list(build_russia.build_receipts(root, plan, options, "image", ready + missing))
                self.assertEqual(render.call_count, 1)
                self.assertEqual([info["archive"] for info in retry], [info["archive"] for info in results])

    def test_empty_owned_tile_keeps_bytes_and_samples_the_next_populated_tile(self):
        with tempfile.TemporaryDirectory() as directory:
            root = Path(directory)
            source, dest = root / "source.pmtiles", root / "cell.pmtiles"
            layout = {"grid_zoom": 5, "detail_minzoom": 8, "maxzoom": 8, "guard_tiles": 1}
            first, second = sorted([(8, 192, 72), (8, 193, 72)], key=lambda xyz: zxy_to_tileid(*xyz))
            write_archive(source, {first: b"", second: building_tile()})
            result = package_archive.cut_package([source], dest, "g5-24-9", ["g5-24-9"], layout)
            self.assertEqual(result["tile_count"], 2)
            self.assertEqual(result["samples"][8], [{"building": 1}])
            with package_archive.open_archive(dest) as (reader, _):
                self.assertEqual(reader.get(*first), gzip.compress(b"", mtime=0))

    def test_exact_cut_excludes_halo_and_matches_reference(self):
        with tempfile.TemporaryDirectory() as directory:
            root = Path(directory)
            source = root / "source.pmtiles"
            layout = {"grid_zoom": 5, "detail_minzoom": 8, "maxzoom": 8, "guard_tiles": 1}
            packages = ["g5-24-9", "g5-25-9"]
            tiles = {(8, 199, 72): building_tile(), (8, 200, 72): building_tile(b"osm:way:456")}
            write_archive(source, tiles)
            receipts, paths = {}, {}
            for package in packages:
                paths[package] = root / f"{package}.pmtiles"
                receipts[package] = package_archive.cut_package([source], paths[package], package, packages, layout)
                with package_archive.open_archive(paths[package]) as (_, get_bytes):
                    coordinates = [coordinate for coordinate, data in all_tiles(get_bytes)]
                self.assertEqual(len(coordinates), 1)
                self.assertEqual(map_grid.owner(*coordinates[0], layout), package)
            self.assertEqual(receipts[packages[0]]["seams"][packages[1]], receipts[packages[1]]["seams"][packages[0]])
            self.assertEqual(package_archive.compare_reference([source], paths, layout), 128)

    def test_adding_previously_missing_boundary_tile_invalidates_seam(self):
        with tempfile.TemporaryDirectory() as directory:
            root = Path(directory)
            old, new = root / "old.pmtiles", root / "new.pmtiles"
            first, second = "g5-24-9", "g5-25-9"
            layout = {"grid_zoom": 5, "detail_minzoom": 8, "maxzoom": 8, "guard_tiles": 1}
            write_archive(old, {(8, 199, 72): building_tile()})
            write_archive(new, {(8, 199, 72): building_tile(), (8, 200, 72): building_tile(b"osm:way:456")})
            with package_archive.open_archive(old) as (old_reader, _), package_archive.open_archive(new) as (new_reader, _):
                old_fingerprint = package_archive.border_fingerprints([old_reader], first, [first, second], layout)
                new_fingerprint = package_archive.border_fingerprints([new_reader], first, [first, second], layout)
            self.assertNotEqual(old_fingerprint, new_fingerprint)

    def test_empty_package_is_explicit_and_keeps_boundary_evidence(self):
        with tempfile.TemporaryDirectory() as directory:
            root = Path(directory)
            source, destination = root / "source.pmtiles", root / "empty.pmtiles"
            write_archive(source, {(8, 200, 72): building_tile()})
            layout = {"grid_zoom": 5, "detail_minzoom": 8, "maxzoom": 8, "guard_tiles": 1}
            result = package_archive.cut_package([source], destination, "g5-24-9", ["g5-24-9", "g5-25-9"], layout)
            self.assertEqual(result["tile_count"], 0)
            self.assertFalse(destination.exists())
            self.assertIn("g5-25-9", result["seams"])

    def test_gzip_timestamp_does_not_change_semantic_fingerprint(self):
        tile = building_tile()
        self.assertEqual(package_archive.canonical_tile(gzip.compress(tile, mtime=1)), package_archive.canonical_tile(gzip.compress(tile, mtime=2)))
        self.assertNotEqual(package_archive.canonical_tile(tile), package_archive.canonical_tile(building_tile(b"osm:way:456")))

    def test_wrapped_render_windows_do_not_duplicate_date_line_tiles(self):
        with tempfile.TemporaryDirectory() as directory:
            root = Path(directory)
            west, east = root / "west.pmtiles", root / "east.pmtiles"
            write_archive(west, {(8, 0, 56): building_tile()})
            write_archive(east, {(8, 255, 56): building_tile(b"osm:way:456")})
            layout = {"grid_zoom": 5, "detail_minzoom": 8, "maxzoom": 8, "guard_tiles": 1}
            packages = ["g5-0-7", "g5-31-7"]
            receipts = {}
            for package in packages:
                destination = root / f"{package}.pmtiles"
                receipts[package] = package_archive.cut_package([west, east], destination, package, packages, layout)
                with package_archive.open_archive(destination) as (_, get_bytes):
                    coordinates = [coordinate for coordinate, data in all_tiles(get_bytes)]
                self.assertEqual(len(coordinates), 1)
                self.assertEqual(map_grid.owner(*coordinates[0], layout), package)
            self.assertEqual(receipts[packages[0]]["seams"][packages[1]], receipts[packages[1]]["seams"][packages[0]])


class ReleaseChecks(unittest.TestCase):
    def test_partial_release_reuses_unchanged_archive_versions(self):
        coverage = ["g5-24-9", "g5-25-9", "g5-26-9"]
        base = catalog(coverage)
        for package, information in base["packages"].items():
            information["tile_count"] = 1
            information["archive"] = {"key": f"packages/old/{package}.pmtiles", "bytes": 20000, "sha256": "a" * 64}
        map_release.validate_catalog(base)
        candidate = copy.deepcopy(base)
        candidate["packages"][coverage[0]]["revision"] = "new"
        candidate["packages"][coverage[0]]["archive"]["key"] = f"packages/new/{coverage[0]}.pmtiles"
        map_release.validate_catalog(candidate)
        self.assertEqual(candidate["packages"][coverage[1]], base["packages"][coverage[1]])

    def test_changed_boundary_requires_neighbor_and_then_stops_at_stable_frontier(self):
        coverage = ["g5-24-9", "g5-25-9", "g5-26-9"]
        candidate = catalog(coverage)
        candidate["packages"][coverage[0]]["seams"][coverage[1]]["sha256"] = "b" * 64
        conflicts = map_release.seam_conflicts(candidate["packages"], coverage)
        self.assertEqual(map_release.required_neighbors(conflicts, {coverage[0]}), [coverage[1]])
        with self.assertRaisesRegex(ValueError, "incompatible borders"):
            map_release.validate_catalog(candidate)
        candidate["packages"][coverage[1]]["seams"][coverage[0]]["sha256"] = "b" * 64
        map_release.validate_catalog(candidate)
        self.assertEqual(candidate["packages"][coverage[2]]["revision"], "old")

    def test_two_new_packages_disagreeing_is_a_hard_failure(self):
        with self.assertRaisesRegex(ValueError, "freshly built"):
            map_release.required_neighbors([("g5-24-9", "g5-25-9")], {"g5-24-9", "g5-25-9"})

    def test_missing_package_and_profile_mixing_are_rejected(self):
        candidate = catalog(["g5-24-9", "g5-25-9"])
        candidate["packages"]["g5-24-9"]["compatibility"] = "different-profile"
        with self.assertRaisesRegex(ValueError, "Incompatible"):
            map_release.validate_catalog(candidate)
        del candidate["packages"]["g5-24-9"]
        with self.assertRaisesRegex(ValueError, "every planned"):
            map_release.validate_catalog(candidate)

    def test_assemble_requires_all_packages_then_preserves_old_neighbor(self):
        with tempfile.TemporaryDirectory() as directory:
            workspace = Path(directory)
            coverage = ["g5-24-9", "g5-25-9"]
            plan = {"release": "new", "base_sha256": "locked", "compatibility": "a" * 64, "coverage": coverage, "engine": "b" * 64}
            common.write_json(workspace / "base.json", catalog(coverage))
            common.write_json(workspace / "inputs.json", {"files": {}})
            (workspace / "results/pilot").mkdir(parents=True)
            common.write_json(workspace / "results/pilot/passed.json", {"passed": True})
            for package in ("overview", coverage[0]):
                destination = publish_packages.package_directory(workspace, package)
                destination.mkdir(parents=True)
                common.write_json(destination / "package.json", receipt(package, coverage, revision="new"))
            with patch.object(publish_packages, "load_plan", return_value=plan), patch("builtins.print"):
                result = publish_packages.assemble(workspace, argparse.Namespace())
                self.assertEqual(result["rebuilt"], [coverage[0], "overview"])
                self.assertEqual(result["packages"][coverage[1]]["revision"], "old")
                plan["base_sha256"] = None
                with self.assertRaisesRegex(ValueError, "incomplete"):
                    publish_packages.assemble(workspace, argparse.Namespace())

    def test_build_reads_full_source_but_bounds_output_and_keeps_zoom14_contract(self):
        command = build_russia.builder_command(Path("/srv/maps"), {"source_name": "russia.osm.pbf"},
            argparse.Namespace(threads=6, heap_gib=8), "image", "test", "g5-24-9-0", [90, 55, 101, 62], 8, 14)
        self.assertIn("--osm-path=/data/sources/russia.osm.pbf", command)
        self.assertIn("--bounds=90,55,101,62", command)
        self.assertIn("--building-merge-z13=false", command)
        self.assertEqual(command[command.index("--network") + 1], "none")

    def test_update_loop_expands_only_until_unchanged_frontier(self):
        with tempfile.TemporaryDirectory() as directory:
            workspace = Path(directory)
            coverage = ["g5-24-9", "g5-25-9", "g5-26-9"]
            plan = {"coverage": coverage, "compatibility": "a" * 64, "source_name": "new.osm.pbf"}
            (workspace / "results/pilot").mkdir(parents=True)
            common.write_json(workspace / "results/pilot/passed.json", {"compatibility": "a" * 64, "source_sha256": "source"})
            candidates, rebuilt, calls = catalog(coverage)["packages"], set(), []

            def fake_build(workspace, plan, image, package, rendered, attempts, **options):
                calls.append(package)
                candidates[package] = receipt(package, coverage, revision="new")
                if package == coverage[0]:
                    candidates[package]["seams"][coverage[1]]["sha256"] = "b" * 64
                if package == coverage[1]:
                    candidates[package]["seams"][coverage[0]]["sha256"] = "b" * 64
                rebuilt.add(package)
                return candidates[package]

            options = argparse.Namespace(all=False, packages=coverage[0], bucket=None, prune_uploaded=False, expand_neighbors=True)
            with patch.object(build_russia, "load_plan", return_value=plan), \
                 patch.object(build_russia, "verify_inputs", return_value={"files":{"new.osm.pbf":{"sha256":"source"}}}), \
                 patch.object(build_russia, "prepare_builder", return_value="image"), \
                 patch.object(build_russia, "render", return_value=(workspace / "overview", {})), \
                 patch.object(Path, "unlink"), \
                 patch.object(build_russia, "continuous_reference", return_value=(workspace / "reference", {})), \
                 patch.object(build_russia, "finish_package", side_effect=fake_build), \
                 patch.object(build_russia, "candidate_packages", side_effect=lambda *arguments: (candidates, rebuilt)), patch("builtins.print"):
                build_russia.build(workspace, options)
            self.assertEqual(calls, ["overview", coverage[0], coverage[1]])
            self.assertEqual(candidates[coverage[2]]["revision"], "old")


class PublicationChecks(unittest.TestCase):
    def test_catalog_is_uploaded_last_and_retries_preserve_unchanged_packages(self):
        with tempfile.TemporaryDirectory() as directory:
            workspace = Path(directory)
            coverage = ["g5-24-9", "g5-25-9"]
            base = catalog(coverage)
            old_key = f"packages/old/{coverage[1]}.pmtiles"
            base["packages"][coverage[1]].update(tile_count=1, archive={"key": old_key, "sha256": "a" * 64, "bytes": 300})
            common.write_json(workspace / "base.json", base)
            common.write_json(workspace / "inputs.json", {"files": {}})
            (workspace / "results/pilot").mkdir(parents=True)
            common.write_json(workspace / "results/pilot/passed.json", {"passed": True})
            for package in ("overview", coverage[0]):
                destination = publish_packages.package_directory(workspace, package)
                destination.mkdir(parents=True)
                archive = destination / f"{package}.pmtiles"
                archive.write_bytes(b"PMTiles" + b"content" * 4000)
                information = receipt(package, coverage, revision="new")
                information.update(tile_count=1, archive={"key": f"packages/new/{package}.pmtiles",
                    "sha256": common.digest_file(archive), "bytes": archive.stat().st_size})
                common.write_json(destination / "package.json", information)
            remote_objects, writes = {old_key: (b"old" * 100, "a" * 64)}, []

            def fake_aws(options, arguments, **keywords):
                if arguments[:2] == ["s3", "cp"]:
                    source = Path(arguments[2])
                    key = arguments[3].split(options.bucket + "/", 1)[1]
                    checksum = arguments[arguments.index("--metadata") + 1].removeprefix("sha256=")
                    remote_objects[key] = (source.read_bytes(), checksum)
                    writes.append(key)
                    return subprocess.CompletedProcess(arguments, 0)
                key = arguments[arguments.index("--key") + 1]
                if arguments[1] == "put-object" and key == common.LOCK_KEY:
                    self.assertIn("--if-none-match", arguments)
                    return subprocess.CompletedProcess(arguments, 0)
                if arguments[1] == "head-object":
                    if key not in remote_objects:
                        return subprocess.CompletedProcess(arguments, 1, "", "An error occurred (404): Not Found")
                    contents, checksum = remote_objects[key]
                    return subprocess.CompletedProcess(arguments, 0, json.dumps({
                        "ContentLength": len(contents), "Metadata": {"sha256": checksum}}), "")
                if arguments[1] == "get-object":
                    Path(arguments[-1]).write_bytes(remote_objects[key][0][:16384])
                    return subprocess.CompletedProcess(arguments, 0)
                if arguments[1] == "delete-object":
                    remote_objects.pop(key, None)
                    return subprocess.CompletedProcess(arguments, 0)
                self.fail(f"Unexpected AWS command: {arguments}")

            plan = {"coverage": coverage, "release": "new", "engine": "b" * 64, "compatibility": "a" * 64, "base_sha256": "locked"}
            options = argparse.Namespace(bucket="test-bucket", endpoint="https://storage.example", include_sources=False)
            with patch.object(publish_packages, "load_plan", return_value=plan), \
                 patch.object(common, "aws_command", side_effect=fake_aws), \
                 patch.object(publish_packages, "aws_command", side_effect=fake_aws), patch("builtins.print"):
                publish_packages.upload(workspace, options)
                self.assertEqual(writes[-1], "releases/new.json")
                self.assertEqual(writes[0], "builds/new.json")
                self.assertNotIn("builds/new.json", remote_objects)
                self.assertEqual(len(writes), 6)
                self.assertNotIn(old_key, writes)
                self.assertTrue((workspace / "published.json").exists())
                publish_packages.upload(workspace, options)
                self.assertEqual(len(writes), 6)

    def test_failed_upload_never_creates_pruning_receipt(self):
        with tempfile.TemporaryDirectory() as directory:
            workspace = Path(directory)
            package = "g5-24-9"
            destination = publish_packages.package_directory(workspace, package)
            destination.mkdir(parents=True)
            archive = destination / f"{package}.pmtiles"
            archive.write_bytes(b"sample")
            information = {"package": package, "revision": "new", "archive": {
                "key": f"packages/new/{package}.pmtiles", "sha256": common.digest_file(archive), "bytes": 6}}
            with patch.object(publish_packages, "upload_file", side_effect=ValueError("upload failed")):
                with self.assertRaisesRegex(ValueError, "upload failed"):
                    publish_packages.upload_package(workspace, argparse.Namespace(), information)
            self.assertTrue(archive.exists())
            self.assertFalse((destination / "uploaded.json").exists())

    def test_missing_reused_remote_archive_blocks_catalog_publication(self):
        candidate = catalog(["g5-24-9"])
        candidate["rebuilt"] = []
        candidate["packages"]["g5-24-9"]["archive"] = {"key": "packages/old/g5-24-9.pmtiles", "sha256": "a" * 64, "bytes": 20000}
        options = argparse.Namespace(bucket="new-bucket", endpoint="https://storage.example", include_sources=False)
        with patch.object(publish_packages, "assemble", return_value=candidate), patch.object(publish_packages, "load_plan", return_value={"release":"new"}), \
             patch.object(publish_packages, "remote_head", return_value=None), patch.object(publish_packages, "upload_file") as upload_file:
            with patch.object(publish_packages, "register_build"), self.assertRaisesRegex(ValueError, "missing or different"):
                publish_packages.publish_catalog(Path("/unused"), options, candidate)
            upload_file.assert_not_called()


if __name__ == "__main__":
    unittest.main()
