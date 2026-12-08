import hashlib
import json
from pathlib import Path
import tempfile
import unittest
from unittest.mock import Mock, patch
from urllib.parse import parse_qs, urlparse

from issue_publish_grant import multipart_session_url
from multipart_upload import MIB, MultipartError, part_size_for, upload


class MultipartChecks(unittest.TestCase):
    def test_size_covers_s3_maximum_and_exact_boundaries(self):
        for size in (5 * 1024**3 + 1, 640000 * MIB, 640000 * MIB + 1, 5 * 1024**4):
            part_size = part_size_for(size)
            self.assertLessEqual((size + part_size - 1) // part_size, 10000)
            self.assertGreaterEqual(part_size, 64 * MIB)
            self.assertLessEqual(part_size, 5 * 1024**3)

    def test_signed_renewal_grants_only_this_key_and_binds_empty_body(self):
        from botocore.credentials import Credentials
        url = multipart_session_url(Credentials("test", "secret"), "maps", "packages/r/c.pmtiles", 86400)
        parsed = parse_qs(urlparse(url).query)
        rule, = json.loads(parsed["Policy"][0])["Statement"]
        self.assertEqual(rule["Resource"], "arn:aws:s3:::maps/packages/r/c.pmtiles")
        self.assertEqual(set(rule["Action"]), {"s3:PutObject", "s3:ListMultipartUploadParts", "s3:AbortMultipartUpload"})
        self.assertEqual(parsed["X-Amz-SignedHeaders"], ["content-length;content-type;host"])

    def test_resume_checks_server_parts_and_preserves_final_checksum(self):
        client = Mock()
        client.create_multipart_upload.return_value = {"UploadId": "test"}
        client.upload_part.side_effect = [{"ETag": "part1"}, TimeoutError()]
        with tempfile.TemporaryDirectory() as directory, patch("multipart_upload.part_size_for", return_value=4):
            root = Path(directory)
            source = root / "archive"
            source.write_bytes(b"abcdefghij")
            sha = hashlib.sha256(source.read_bytes()).hexdigest()
            args = (lambda: client, "maps", "package", source, sha, root / "state")
            with self.assertRaises(TimeoutError):
                upload(*args, lambda: None)
            client.get_paginator.return_value.paginate.return_value = [
                {"Parts": [{"PartNumber": 1, "ETag": "part1", "Size": 4}]}]
            client.upload_part.reset_mock()
            client.upload_part.side_effect = [{"ETag": "part2"}, {"ETag": "part3"}]
            upload(*args, Mock(side_effect=[None, (10, sha)]))
            self.assertEqual([call.kwargs["PartNumber"] for call in client.upload_part.call_args_list], [2, 3])
            client.create_multipart_upload.assert_called_once_with(Bucket="maps", Key="package", Metadata={"sha256": sha})
            self.assertEqual(len(client.complete_multipart_upload.call_args.kwargs["MultipartUpload"]["Parts"]), 3)
            self.assertFalse(list((root / "state").glob("*.json")))
            with self.assertRaisesRegex(MultipartError, "overwrite"):
                upload(*args, lambda: (10, "different"))
