import io
import hashlib
import subprocess
import tempfile
import unittest
from pathlib import Path
from types import SimpleNamespace
from unittest.mock import Mock, patch

import map_build_common as common
import publish_packages
import release_delivery as delivery


class DeliveryChecks(unittest.TestCase):
    def test_no_s3_operations_before_complete_seam_validation(self):
        with patch.object(publish_packages, "assemble", side_effect=ValueError("incompatible borders")), \
             patch.object(publish_packages, "publication_lock") as lock, \
             self.assertRaisesRegex(ValueError, "incompatible borders"):
            publish_packages.upload(Path("/unused"), SimpleNamespace(bucket="test-bucket"))
        lock.assert_not_called()

    def test_bucket_lock_rejects_another_host_and_only_unlocks_its_own_etag(self):
        calls = []
        def aws(options, args, **kwargs):
            calls.append(args)
            failure = args[1] == "put-object" and len(calls) == 2
            return subprocess.CompletedProcess(args, int(failure), "", "PreconditionFailed" if failure else "")
        with patch.object(common, "aws_command", side_effect=aws), patch.dict("os.environ", {}, clear=True):
            with common.publication_lock(SimpleNamespace(bucket="test-bucket")):
                with self.assertRaisesRegex(ValueError, "PreconditionFailed"):
                    with common.publication_lock(SimpleNamespace(bucket="test-bucket")):
                        self.fail("second publisher acquired lock")
        self.assertEqual([args[1] for args in calls], ["put-object", "put-object", "delete-object"])
        self.assertIn("--if-none-match", calls[0])
        self.assertIn("--if-match", calls[-1])

    def test_resumed_cancelled_revision_cannot_recreate_package_data(self):
        with patch.object(publish_packages, "load_plan", return_value={"release": "abandoned"}), \
             patch.object(publish_packages, "remote_head", return_value={"ContentLength": 55}), \
             patch.object(publish_packages, "register_build") as register, \
             self.assertRaisesRegex(ValueError, "marked for cancellation"):
            publish_packages.publish_catalog(Path("/unused"), SimpleNamespace(), {})
        register.assert_not_called()

    def test_wsl_ext4_is_limited_by_host_physical_capacity(self):
        usage = [SimpleNamespace(free=800 * common.GIBIBYTE), SimpleNamespace(free=3 * common.GIBIBYTE)]
        with patch.object(common.platform, "release", return_value="microsoft-standard-WSL2"), \
             patch.object(common, "distribution_drive", return_value="c"), \
             patch.object(Path, "is_mount", return_value=True), \
             patch.object(common.shutil, "disk_usage", side_effect=usage), self.assertRaisesRegex(ValueError, "3.0 GiB"):
            common.require_space(Path("/"), 5)

    def test_bad_transfer_or_lost_reserve_cannot_replace_an_archive(self):
        data = b"candidate"
        archive = {"key": "packages/new/sample.pmtiles", "bytes": len(data),
                   "sha256": hashlib.sha256(data).hexdigest()}
        with tempfile.TemporaryDirectory() as directory:
            path = Path(directory) / "sample.pmtiles"
            path.write_bytes(b"old")
            for value, error in [(b"incomplete", None), (data, ValueError("reserve exhausted"))]:
                process = Mock(stdout=io.BytesIO(value))
                process.wait.return_value = process.poll.return_value = 0
                with patch.object(delivery, "require_space", side_effect=error), self.assertRaises(ValueError):
                    delivery.receive_archive(process, path, archive, 5)
                self.assertEqual(path.read_bytes(), b"old")
                self.assertEqual(list(path.parent.iterdir()), [path])

    def test_total_required_space_is_checked_before_any_mirror_download(self):
        archive = {"key": "packages/new/a.pmtiles", "bytes": common.GIBIBYTE, "sha256": "a" * 64}
        catalog = {"release": "new", "packages": {"a": {"archive": archive}}}
        with tempfile.TemporaryDirectory() as directory, \
             patch.object(delivery, "require_space", side_effect=ValueError("low disk")) as capacity, \
             patch.object(delivery, "aws_command") as aws, self.assertRaisesRegex(ValueError, "low disk"):
            root = Path(directory)
            delivery.stage_mirror(SimpleNamespace(mirror=root, reserve_gib=5), catalog, b"{}")
        capacity.assert_called_once_with(root, 6 + 2 / common.GIBIBYTE)
        aws.assert_not_called()

    def test_verify_serving_works_without_studio_url_using_tilejson_template(self):
        tile_bytes = b"sample-mvt-tile"
        tilejson = b'{"release":"rel-1","tiles":["https://tiles.anylore.app/tiles/world/rel-1/{z}/{x}/{y}.mvt"]}'
        catalog = {
            "release": "rel-1",
            "layout": {"grid_zoom": 5, "detail_minzoom": 8, "maxzoom": 14, "guard_tiles": 2},
            "pilot": {"location": [92.87, 56.01]},
            "packages": {"g5-24-9": {"archive": {"key": "packages/rel-1/g5-24-9.pmtiles"}}},
        }
        requested_urls = []
        def fake_http(url):
            requested_urls.append(url)
            return tilejson if url.endswith("/world") else tile_bytes

        options = SimpleNamespace(
            tilejson_url="https://tiles.anylore.app/tiles/world",
            studio_url="",
            serving_timeout=10,
            mirror=None,
            probe=None,
        )
        with patch.object(delivery, "http_bytes", side_effect=fake_http), \
             patch.object(delivery, "expected_tile", return_value=tile_bytes):
            report = delivery.verify_serving(options, catalog)
        self.assertIsNone(report["studio"])
        self.assertEqual(len(report["probes"]), 1)
        self.assertEqual(requested_urls[0], "https://tiles.anylore.app/tiles/world")
        self.assertTrue(requested_urls[1].startswith("https://tiles.anylore.app/tiles/world/rel-1/14/"))

    def test_running_mirror_falls_back_to_root_compose_yaml(self):
        with tempfile.TemporaryDirectory() as directory:
            root = Path(directory)
            tiles_dir = root / "tiles"
            tiles_dir.mkdir()
            (tiles_dir / "compose.yml").write_text("services:\n  tiles: {}\n")
            (root / "compose.yaml").write_text("services:\n  tiles: {}\n")
            data_dir = root / "tiles" / "data"
            data_dir.mkdir()

            def fake_run(cmd, cwd, **kwargs):
                if cwd == tiles_dir:
                    return subprocess.CompletedProcess(cmd, 0, "", "")
                return subprocess.CompletedProcess(cmd, 0, "container-123\n", "")

            inspect_output = (
                "TILE_BUCKET_URL=file:///data\n"
                f'[{{"Type":"bind","Source":"{data_dir}","Destination":"/data"}}]\n'
            )
            with patch.object(delivery.subprocess, "run", side_effect=fake_run), \
                 patch.object(delivery.subprocess, "check_output", return_value=inspect_output):
                found = delivery.running_mirror(tiles_dir)
            self.assertEqual(found, data_dir)
