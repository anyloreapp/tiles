import unittest
from unittest.mock import Mock

from issue_publish_grant import make_grant


class SignedBuildTests(unittest.TestCase):
    def test_full_plan_grants_writes_only_to_expected_keys_and_deletes_only_the_marker(self):
        client = Mock()
        client.meta.endpoint_url = "https://storage.yandexcloud.net"
        plan = {"release": "test", "base_sha256": None, "coverage": ["g5-24-9"]}
        grant = make_grant(client, "maps", plan, 86400)
        keys = set(grant["objects"])
        self.assertEqual(keys, {"builds/test.json", "cancelled/test.json", "releases/test.json", "packages/test/overview.json",
                                "packages/test/overview.pmtiles", "packages/test/g5-24-9.json",
                                "packages/test/g5-24-9.pmtiles"})
        self.assertEqual([k for k in keys if "DELETE" in grant["objects"][k]], ["builds/test.json"])
        self.assertEqual(set(grant["objects"]["cancelled/test.json"]), {"HEAD"})
        for call in client.generate_presigned_post.call_args_list:
            self.assertIn(call.args[1], keys)
            self.assertEqual(call.kwargs["Conditions"], [["starts-with", "$x-amz-meta-sha256", ""]])

    def test_invalid_or_partial_plan_is_rejected_before_signing(self):
        client = Mock()
        for base, coverage in [(None, ["../active"]), ("base", ["g5-24-9"])]:
            with self.assertRaises(ValueError):
                make_grant(client, "maps", {"release": "test", "base_sha256": base, "coverage": coverage}, 86400)
        client.generate_presigned_post.assert_not_called()

    def test_grant_signs_verified_sources_and_propagates_region(self):
        client = Mock()
        client.meta.endpoint_url = "https://s3.custom.example"
        plan = {"release": "test", "base_sha256": None, "coverage": ["g5-24-9"]}
        inputs = {"release": "test", "files": {
            "russia-261109.osm.pbf": {"key": "sources/test/russia-261109.osm.pbf"},
            "russia.poly": {"key": "sources/test/russia.poly"},
        }}
        grant = make_grant(client, "maps", plan, 86400, inputs=inputs, region="us-east-1")
        self.assertEqual(grant["region"], "us-east-1")
        self.assertIn("sources/test/russia-261109.osm.pbf", grant["objects"])
        self.assertIn("sources/test/russia.poly", grant["objects"])

        with self.assertRaises(ValueError):
            make_grant(client, "maps", plan, 86400, inputs={"release": "other", "files": {}})
        with self.assertRaises(ValueError):
            make_grant(client, "maps", plan, 86400, inputs={"release": "test", "files": {"../bad": {"key": "sources/test/../bad"}}})
