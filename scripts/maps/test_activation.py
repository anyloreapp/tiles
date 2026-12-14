import argparse
import copy
import hashlib
import json
from pathlib import Path
import subprocess
import tempfile
import unittest
from urllib.parse import unquote, urlparse
from unittest.mock import patch

import activate_release
from test_packages import catalog


class ActivationChecks(unittest.TestCase):
    def setUp(self):
        self.temporary = tempfile.TemporaryDirectory()
        self.addCleanup(self.temporary.cleanup)
        self.path = Path(self.temporary.name) / "catalog.json"
        self.catalog = catalog(["g5-24-9"])
        self.path.write_text(json.dumps(self.catalog))
        self.options = argparse.Namespace(action="check", catalog=self.path, bucket="test-bucket",
            active_key="active.json", endpoint="https://storage.example.test", region="test", mirror=None, dry_run=False)
        self.remote = {"releases/old.json": self.path.read_bytes()}
        self.writes = []
        self.metadata = {}

    def aws(self, options, arguments, **keywords):
        if arguments[1] == "list-objects-v2":
            listing = [{"Key": key, "Size": len(value)} for key, value in self.remote.items()
                       if key.startswith(arguments[arguments.index("--prefix") + 1])]
            return subprocess.CompletedProcess(arguments, 0, json.dumps({"Contents": listing}), "")
        key = arguments[arguments.index("--key") + 1]
        if arguments[1] == "get-object":
            Path(arguments[-1]).write_bytes(self.remote[key])
            return subprocess.CompletedProcess(arguments, 0, json.dumps({"ETag": '"original"'}))
        elif arguments[1] == "head-object":
            return subprocess.CompletedProcess(arguments, 0, json.dumps({"Metadata": self.metadata.get(key, {})}), "")
        elif arguments[1] == "put-object":
            self.assertIn("--if-match" if key in self.remote else "--if-none-match", arguments)
            self.writes.append(key)
            self.metadata[key] = dict(field.split("=", 1) for field in arguments[arguments.index("--metadata") + 1].split(","))
            self.remote[key] = Path(arguments[arguments.index("--body") + 1]).read_bytes()
        else:
            self.fail(f"Unexpected AWS call: {arguments}")
        return subprocess.CompletedProcess(arguments, 0)

    def run_activation(self):
        with patch.object(activate_release, "check_remote"), patch.object(activate_release, "aws_command", side_effect=self.aws):
            return activate_release.activate(self.options)

    def test_shared_catalog_contract_before_pointer_write(self):
        contract = json.loads((Path(__file__).resolve().parents[2] / "testdata/catalog_contract.json").read_bytes())
        self.options.action = "activate"
        for example in contract["cases"]:
            with self.subTest(name=example["name"]):
                candidate = copy.deepcopy(contract["catalog"])
                current = candidate
                for field in example["path"][:-1]:
                    current = current[field]
                current[example["path"][-1]] = example["value"]
                self.path.write_text(json.dumps(candidate))
                self.remote = {"releases/old.json": self.path.read_bytes()}
                self.writes.clear()
                if example["accepted"]:
                    self.run_activation()
                    self.assertEqual(self.writes, ["active.json"])
                else:
                    with self.assertRaises(ValueError):
                        self.run_activation()
                    self.assertEqual(self.writes, [])

    def test_legacy_rollback_after_switch_to_current_schema(self):
        self.options.action = "activate"
        self.catalog["schema"] = "echoquest-tile-packages-v1"
        self.path.write_text(json.dumps(self.catalog))
        self.remote["releases/old.json"] = self.path.read_bytes()
        self.run_activation()
        latest = catalog(["g5-24-9"])
        latest["release"] = "new"
        self.path.write_text(json.dumps(latest))
        self.remote["releases/new.json"] = self.path.read_bytes()
        self.run_activation()
        self.assertEqual(self.metadata["active.json"]["previous-release"], "old")
        self.path.write_bytes(self.remote["releases/old.json"])
        self.run_activation()
        self.assertEqual(json.loads(self.remote["active.json"])["release"], "old")

    def test_finalize_stops_before_cleanup_when_inherited_archive_is_missing(self):
        self.options.action = "activate"
        package = self.catalog["packages"]["g5-24-9"]
        package.update(revision="base", tile_count=1, archive={
            "key": "packages/base/g5-24-9.pmtiles", "sha256": "a" * 64, "bytes": 200})
        self.path.write_text(json.dumps(self.catalog))
        self.remote["releases/old.json"] = self.path.read_bytes()
        self.remote["active.json"] = b'{"release":"previous","catalog_sha256":"old"}'
        self.remote[package["archive"]["key"]] = b"PMTiles\x03" + bytes(119)
        self.run_activation()
        with patch.object(activate_release, "aws_command", side_effect=self.aws), \
             patch.object(activate_release, "verify_serving", return_value={"probes": []}), \
             patch.object(activate_release, "check_remote", side_effect=ValueError("missing")) as verify, \
             patch.object(activate_release, "prune") as prune, self.assertRaisesRegex(ValueError, "missing"):
            activate_release.finalize(self.options)
        verify.assert_called_once_with(self.options, package["archive"])
        prune.assert_not_called()

    def test_check_does_not_change_any_object(self):
        self.run_activation()
        self.assertEqual(self.writes, [])

    def test_activation_writes_only_pointer_with_exact_catalog_digest(self):
        self.options.action = "activate"
        pointer = self.run_activation()
        self.assertEqual(pointer, {"release": "old", "catalog_sha256": hashlib.sha256(self.path.read_bytes()).hexdigest()})
        self.assertEqual(self.writes, ["active.json"])
        self.assertEqual(json.loads(self.remote["active.json"]), pointer)

    def test_finalize_uses_actual_previous_pointer_and_preserves_it_on_activation_retry(self):
        self.remote["active.json"] = b'{"release":"previous","catalog_sha256":"old"}'
        self.options.action = "activate"
        self.run_activation()
        self.run_activation()
        with patch.object(activate_release, "aws_command", side_effect=self.aws), \
             patch.object(activate_release, "verify_serving", return_value={"probes": []}), \
             patch.object(activate_release, "prune") as prune:
            activate_release.finalize(self.options)
            self.assertEqual(self.options.retire, "previous")
            prune.assert_called_once()

    def test_changed_remote_catalog_cannot_be_activated(self):
        self.options.action = "activate"
        self.remote["releases/old.json"] += b" "
        with self.assertRaisesRegex(ValueError, "differs"):
            self.run_activation()
        self.assertEqual(self.writes, [])

    def test_editor_mismatch_preserves_previous_release(self):
        self.options.action = "activate"
        self.remote["active.json"] = b'{"release":"previous","catalog_sha256":"old"}'
        self.run_activation()
        with patch.object(activate_release, "aws_command", side_effect=self.aws), \
             patch.object(activate_release, "verify_serving", side_effect=ValueError("wrong editor tile")), \
             patch.object(activate_release, "prune") as prune, self.assertRaisesRegex(ValueError, "wrong editor"):
            activate_release.finalize(self.options)
        prune.assert_not_called()
        self.assertFalse(self.path.with_name("accepted-old.json").exists())

    def test_missing_archive_blocks_pointer_update(self):
        self.options.action = "activate"
        with patch.object(activate_release, "check_remote", side_effect=ValueError("missing archive")):
            with self.assertRaisesRegex(ValueError, "missing archive"):
                activate_release.activate(self.options)
        self.assertEqual(self.writes, [])

    def test_invalid_range_header_blocks_pointer_update(self):
        package = self.catalog["packages"]["g5-24-9"]
        package.update(tile_count=1, archive={"key":"packages/old/g5-24-9.pmtiles", "sha256":"a"*64, "bytes":200})
        self.path.write_text(json.dumps(self.catalog))
        self.remote["releases/old.json"] = self.path.read_bytes()
        self.remote["packages/old/g5-24-9.pmtiles"] = b"invalid"
        self.options.action = "activate"
        with self.assertRaisesRegex(ValueError, "Invalid PMTiles header"):
            self.run_activation()
        self.assertEqual(self.writes, [])

    def test_pointer_cannot_overwrite_immutable_keys(self):
        for key in ("releases/old.json", "packages/old/a.pmtiles", "sources/input", "../active.json", "/active.json", "a//b"):
            with self.subTest(key=key), self.assertRaises(ValueError):
                activate_release.validate_active_key(key)

    def test_duplicate_json_keys_are_rejected(self):
        self.path.write_text('{"release":"old","release":"new"}')
        with self.assertRaisesRegex(ValueError, "Duplicate JSON key"):
            self.run_activation()


class PruneChecks(unittest.TestCase):
    def setUp(self):
        self.remote = {}
        self.deleted = []
        self.options = argparse.Namespace(bucket="maps", active_key="active.json", retire="old")
        for release, revisions in (("old", ("ancient", "old")), ("current", ("current", "old"))):
            data = catalog(["g5-24-9"])
            data.update(release=release, inputs={"files": {"russia.poly": {"key": f"sources/{release}/russia.poly"}}})
            for package, revision in zip(("overview", "g5-24-9"), revisions):
                prefix = f"packages/{revision}/{package}"
                data["packages"][package].update(revision=revision, tile_count=1,
                    archive={"key": prefix + ".pmtiles", "bytes": 200, "sha256": "a" * 64})
                self.remote[prefix + ".pmtiles"] = bytes(200)
                self.remote[prefix + ".json"] = b"x"
            self.remote[f"sources/{release}/russia.poly"] = b"poly"
            self.remote[f"releases/{release}.json"] = json.dumps(data).encode()
        self.remote["active.json"] = json.dumps({"release": "current",
            "catalog_sha256": hashlib.sha256(self.remote["releases/current.json"]).hexdigest()}).encode()
        self.remote["packages/pilot/overview.pmtiles"] = b"pending"
        self.fail_batch = False

    def aws(self, options, operation, *args):
        if operation == "get-bucket-versioning":
            return {}
        if operation == "list-objects-v2":
            return {"Contents": [{"Key": key, "Size": len(value)} for key, value in self.remote.items() if key.startswith(args[1])]}
        self.assertEqual(operation, "delete-objects")
        keys = json.loads(Path(unquote(urlparse(args[1]).path)).read_text())["Objects"]
        if self.fail_batch:
            self.remote.pop(keys[0]["Key"], None)
            return {"Errors": [{"Key": keys[-1]["Key"]}]}
        for entry in keys:
            self.deleted.append(entry["Key"])
            self.remote.pop(entry["Key"], None)
        return {}

    def prune(self):
        with patch.object(activate_release, "aws_json", side_effect=self.aws), patch.object(activate_release,
                "download_object", side_effect=lambda opts, key, path: path.write_bytes(self.remote[key])):
            activate_release.prune(self.options)

    def test_prune_preserves_shared_legacy_packages_and_rejects_unknown_schema(self):
        previous = json.loads(self.remote["releases/old.json"])
        previous["schema"] = "unknown"
        self.remote["releases/old.json"] = json.dumps(previous).encode()
        with self.assertRaisesRegex(ValueError, "Unsupported"):
            self.prune()
        self.assertEqual(self.deleted, [])
        previous["schema"] = "echoquest-tile-packages-v1"
        self.remote["releases/old.json"] = json.dumps(previous).encode()
        self.prune()
        self.assertIn("packages/old/g5-24-9.pmtiles", self.remote)
        self.assertNotIn("releases/old.json", self.remote)

    def cancel(self):
        def command(options, operation, *arguments):
            if operation == "put-object":
                if arguments[1] not in self.remote:
                    self.assertIn("--if-none-match", arguments)
                self.remote[arguments[1]] = Path(arguments[3]).read_bytes()
                return {}
            return self.aws(options, operation, *arguments)
        with patch.object(activate_release, "aws_json", side_effect=command), patch.object(
                activate_release, "download_object", side_effect=lambda options, key, path: path.write_bytes(self.remote[key])):
            activate_release.cancel(self.options)

    def test_cancel_first_published_candidate_is_read_only(self):
        del self.remote["active.json"]
        before = self.remote.copy()
        for dry_run in (True, False):
            self.options.dry_run = dry_run
            with self.assertRaisesRegex(ValueError, "Before first activation"):
                self.cancel()
            self.assertEqual(self.remote, before)
            self.assertEqual(self.deleted, [])

    def test_allowed_cancel_recovers_after_partial_delete(self):
        self.options.dry_run = True
        self.cancel()
        self.assertNotIn("cancelled/old.json", self.remote)
        self.options.dry_run = False
        self.fail_batch = True
        with self.assertRaisesRegex(ValueError, "could not delete"):
            self.cancel()
        self.assertEqual(json.loads(self.remote["cancelled/old.json"])["state"], "pending")
        self.fail_batch = False
        self.cancel()
        self.assertEqual(json.loads(self.remote["cancelled/old.json"])["state"], "cleaned")
        self.assertIn("packages/old/g5-24-9.pmtiles", self.remote)
        self.assertNotIn("releases/old.json", self.remote)

    def test_keeps_shared_archives_receipts_current_sources_and_unfinished_build(self):
        self.prune()
        self.assertEqual(self.deleted[-1], "releases/old.json")
        self.assertEqual(set(self.deleted), {"releases/old.json", "sources/old/russia.poly",
            "packages/ancient/overview.json", "packages/ancient/overview.pmtiles"})
        self.assertIn("packages/old/g5-24-9.pmtiles", self.remote)
        self.prune()
        self.assertEqual(len(self.deleted), 4)

    def test_preserves_references_of_another_published_candidate(self):
        candidate = json.loads(self.remote["releases/old.json"])
        candidate["release"] = "next"
        self.remote["releases/next.json"] = json.dumps(candidate).encode()
        self.prune()
        self.assertEqual(self.deleted, ["releases/old.json"])

    def test_partial_failure_keeps_retired_catalog_for_retry(self):
        self.fail_batch = True
        with self.assertRaisesRegex(ValueError, "could not delete"):
            self.prune()
        self.assertIn("releases/old.json", self.remote)
        self.fail_batch = False
        self.prune()
        self.assertNotIn("packages/ancient/overview.pmtiles", self.remote)

    def test_explicitly_discards_only_the_named_abandoned_build(self):
        self.options.retire = "pilot"
        self.prune()
        self.assertEqual(self.deleted, ["packages/pilot/overview.pmtiles"])

    def test_unpublished_build_before_first_activation_can_be_previewed_then_discarded(self):
        marker = "builds/pilot.json"
        self.remote[marker] = b'{"release":"pilot","base_release":null}'
        del self.remote["active.json"]
        self.options.retire = "pilot"
        self.options.dry_run = True
        with patch("builtins.print") as output:
            self.prune()
            total = len(self.remote[marker]) + len(b"pending")
            output.assert_any_call(f"Cleanup plan for pilot: 2 objects, {total} bytes")
        self.assertEqual(self.deleted, [])
        self.options.dry_run = False
        self.prune()
        self.assertEqual(self.deleted, ["packages/pilot/overview.pmtiles", marker])

    def test_unpublished_build_protects_its_base_catalog(self):
        self.remote["builds/next.json"] = b'{"release":"next","base_release":"old"}'
        with self.assertRaisesRegex(ValueError, "needs base"):
            self.prune()
        self.assertEqual(self.deleted, [])

    def test_active_release_and_bad_active_checksum_block_deletion(self):
        self.options.retire = "current"
        with self.assertRaisesRegex(ValueError, "active release"):
            self.prune()
        self.options.retire = "old"
        self.remote["releases/current.json"] += b" "
        with self.assertRaisesRegex(ValueError, "checksum"):
            self.prune()
        self.assertEqual(self.deleted, [])

    def test_cancelled_candidate_can_finish_cleanup_after_last_batch(self):
        self.options.retire = "pilot"
        self.options.dry_run = False
        marker = "cancelled/pilot.json"
        self.remote[marker] = b'{"release":"pilot"}'
        def aws(opts, operation, *args):
            if operation == "put-object":
                self.remote[args[1]] = Path(args[3]).read_bytes()
                return {}
            return self.aws(opts, operation, *args)
        with patch.object(activate_release, "aws_json", side_effect=aws), patch.object(activate_release,
                "download_object", side_effect=lambda opts, key, path: path.write_bytes(self.remote[key])):
            del self.remote["packages/pilot/overview.pmtiles"]
            activate_release.cleanup_cancelled(self.options)
        self.assertEqual(json.loads(self.remote[marker]), {"release": "pilot", "state": "cleaned"})
        self.assertIn("active.json", self.remote)

    def test_pointer_change_before_first_batch_blocks_deletion(self):
        pointer_reads = 0

        def download(opts, key, path):
            nonlocal pointer_reads
            if key == "active.json":
                pointer_reads += 1
                if pointer_reads == 2:
                    self.remote[key] = b'{"release":"next"}'
            path.write_bytes(self.remote[key])

        with patch.object(activate_release, "download_object", side_effect=download), \
             patch.object(activate_release, "aws_json", side_effect=self.aws), \
             self.assertRaisesRegex(ValueError, "changed"):
            activate_release.prune(self.options)
        self.assertEqual(self.deleted, [])

    def test_versioned_bucket_rejected_before_any_object_operations(self):
        with patch.object(activate_release, "aws_json", return_value={"Status": "Enabled"}) as aws, \
             self.assertRaisesRegex(ValueError, "unversioned"):
            activate_release.prune(self.options)
        aws.assert_called_once_with(self.options, "get-bucket-versioning")


if __name__ == "__main__":
    unittest.main()
