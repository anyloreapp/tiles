import argparse
import gzip
from pathlib import Path
import subprocess
import tempfile
import unittest
from unittest.mock import patch

import map_build_common as common
import map_sources
import validate_archive


def varint(value):
    output = bytearray()
    while value > 127:
        output.append((value & 127) | 128)
        value >>= 7
    return bytes(output + bytes([value]))


def message_field(number, value):
    return varint(number * 8 + 2) + varint(len(value)) + value


def building_tile(source_key=b"osm:way:123", attach_tags=True):
    keys = [b"source_key", b"building"]
    values = [source_key, b"yes"]
    feature = bytes([24, 1]) + message_field(4, b"\x09\x00\x00")
    if attach_tags:
        feature += message_field(2, bytes([0, 0, 1, 1]))
    layer = bytes([120, 2]) + message_field(1, b"building") + message_field(2, feature)
    for key in keys:
        layer += message_field(3, key)
    for value in values:
        layer += message_field(4, message_field(1, value))
    return message_field(3, layer)


class ArchiveChecks(unittest.TestCase):
    def test_zero_layer_message_is_empty_but_nonempty_layerless_message_is_rejected(self):
        for data in (b"", gzip.compress(b"")):
            self.assertEqual(validate_archive.inspect_mvt(data, True), {})
        with self.assertRaisesRegex(ValueError, "no layers"):
            validate_archive.inspect_mvt(b"\x08\x01", True)
        with self.assertRaises(EOFError):
            validate_archive.inspect_mvt(gzip.compress(b"")[:-2], True)

    def test_reads_real_attribute_values_from_gzipped_mvt(self):
        self.assertEqual(validate_archive.inspect_mvt(gzip.compress(building_tile()), True), {"building": 1})

    def test_unused_source_key_dictionary_entry_does_not_pass(self):
        with self.assertRaisesRegex(ValueError, "source_key"):
            validate_archive.inspect_mvt(building_tile(attach_tags=False), True)

    def test_archive_fallback_identity_is_rejected(self):
        with self.assertRaisesRegex(ValueError, "source_key"):
            validate_archive.inspect_mvt(building_tile(b"archive:russia:building:123"), True)

    def test_truncated_protobuf_is_rejected(self):
        for data in (b"\x1a\xff", building_tile()[:-1], b"\x00"):
            with self.assertRaises(ValueError):
                validate_archive.inspect_mvt(data, True)

    def test_samples_cover_both_sides_of_date_line(self):
        self.assertEqual(validate_archive.tile_coordinates(-180, 65, 14)[0], 0)
        self.assertEqual(validate_archive.tile_coordinates(180, 65, 14)[0], 16383)
        self.assertLess(validate_archive.tile_coordinates(-171.02, 65.58, 14)[0], 500)
        self.assertGreater(validate_archive.tile_coordinates(131.89, 43.12, 14)[0], 14000)


class WorkspaceChecks(unittest.TestCase):
    def test_source_drift_is_rejected(self):
        with tempfile.TemporaryDirectory() as directory:
            workspace = Path(directory)
            (workspace / "sources").mkdir()
            source = workspace / "sources" / "russia.osm.pbf"
            source.write_bytes(b"original")
            plan = {"release": "test"}
            common.write_json(workspace / "inputs.json", {**plan, "files": {
                source.name: {"sha256": common.digest_file(source)}}})
            map_sources.verify_inputs(workspace, plan)
            source.write_bytes(b"changed")
            with self.assertRaisesRegex(ValueError, "Source has changed"):
                map_sources.verify_inputs(workspace, plan)

    def test_retry_clears_only_named_scratch(self):
        with tempfile.TemporaryDirectory() as directory:
            workspace = Path(directory)
            scratch = common.clear_scratch(workspace, "pilot")
            (scratch / "incomplete.pmtiles").write_bytes(b"partial")
            saved = workspace / "russia.osm.pbf"
            saved.write_bytes(b"keep")
            common.clear_scratch(workspace, "pilot")
            self.assertFalse((scratch / "incomplete.pmtiles").exists())
            self.assertEqual(saved.read_bytes(), b"keep")

    def test_retry_never_follows_scratch_symlink(self):
        with tempfile.TemporaryDirectory() as directory, tempfile.TemporaryDirectory() as outside:
            workspace = Path(directory)
            (workspace / "work").symlink_to(outside, target_is_directory=True)
            with self.assertRaisesRegex(ValueError, "redirected"):
                common.clear_scratch(workspace, "pilot")



class UploadChecks(unittest.TestCase):
    def setUp(self):
        self.options = argparse.Namespace(bucket="new-bucket", endpoint="https://storage.example", region="test")

    def test_permission_error_is_not_treated_as_an_empty_bucket(self):
        response = subprocess.CompletedProcess([], 1, "", "An error occurred (403): Forbidden")
        with patch.object(common, "aws_command", return_value=response):
            with self.assertRaisesRegex(ValueError, "Cannot check S3"):
                common.remote_head(self.options, "object")

    def test_missing_object_can_be_uploaded(self):
        response = subprocess.CompletedProcess([], 1, "", "An error occurred (404): Not Found")
        with patch.object(common, "aws_command", return_value=response):
            self.assertIsNone(common.remote_head(self.options, "object"))

    def test_head_accepts_title_case_metadata_from_s3(self):
        response = subprocess.CompletedProcess([], 0, '{"ContentLength":8,"Metadata":{"Sha256":"digest"}}', "")
        with patch.object(common, "aws_command", return_value=response):
            self.assertEqual(common.remote_head(self.options, "object"),
                             {"ContentLength": 8, "Metadata": {"sha256": "digest"}})

    def test_resume_skips_equal_object_and_refuses_conflicting_object(self):
        with tempfile.TemporaryDirectory() as directory:
            archive = Path(directory) / "russia.pmtiles"
            archive.write_bytes(b"verified")
            existing = {"ContentLength": 8, "Metadata": {"sha256": common.digest_file(archive)}}
            with patch.object(common, "remote_head", return_value=existing), patch.object(common, "aws_command") as command:
                common.upload_file(self.options, archive, "release/russia.pmtiles")
                command.assert_not_called()
                existing["Metadata"]["sha256"] = "different"
                with self.assertRaisesRegex(ValueError, "refusing overwrite"):
                    common.upload_file(self.options, archive, "release/russia.pmtiles")
                command.assert_not_called()

    def test_upload_failure_never_creates_success_metadata(self):
        with tempfile.TemporaryDirectory() as directory:
            archive = Path(directory) / "russia.pmtiles"
            archive.write_bytes(b"verified")
            failure = subprocess.CompletedProcess([], 1)
            with patch.object(common, "remote_head", return_value=None), patch.object(common, "aws_command", return_value=failure):
                with self.assertRaises(subprocess.CalledProcessError):
                    common.upload_file(self.options, archive, "release/russia.pmtiles")



if __name__ == "__main__":
    unittest.main()
