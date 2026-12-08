#!/usr/bin/python3
"""S3 transport for a single build with per-object signed requests."""

import json
from http.client import IncompleteRead
import os
from pathlib import Path
import re
import shutil
import subprocess
import sys
import time
from urllib.error import HTTPError, URLError
from urllib.request import HTTPRedirectHandler, Request, build_opener
from multipart_upload import MULTIPART_THRESHOLD, MultipartError, upload_with_grant


class NoRedirect(HTTPRedirectHandler):
    def redirect_request(self, *args):
        return None


opener = build_opener(NoRedirect())


class TransferError(Exception):
    """Safe to display without signed URLs."""


def form_upload(form, source, checksum):
    if not re.fullmatch("[0-9a-f]{64}", checksum):
        raise TransferError("Expected a SHA-256 digest")
    if not source.is_file():
        raise TransferError("Upload source is missing")
    # curl reads the file incrementally. Signed fields go over stdin and
    # consequently do not appear in the process list or the builder log.
    fields = {**form["fields"], "x-amz-meta-sha256": checksum}
    lines = ["url = " + json.dumps(form["url"])]
    for name, value in fields.items():
        lines.append("form-string = " + json.dumps(f"{name}={value}"))
    filename = str(source.resolve()).replace("\\", "\\\\").replace('"', '\\"')
    lines.append("form = " + json.dumps(f'file=@"{filename}"'))
    result = subprocess.run(["curl", "--silent", "--output", "/dev/null", "--write-out", "%{http_code}",
                             "--connect-timeout", "15", "--max-time", "3600", "--retry", "3",
                             "--config", "-"], input="\n".join(lines) + "\n", text=True, capture_output=True)
    if result.returncode or result.stdout not in ("200", "201", "204"):
        raise TransferError(f"Object Storage upload returned HTTP {result.stdout}, curl exit {result.returncode}")


def option(args, name):
    return args[args.index(name) + 1]


def request_object(request, destination):
    for attempt in range(4):
        try:
            with opener.open(request, timeout=120) as response:
                if request.has_header("Range") and response.status != 206:
                    raise TransferError("Object Storage did not honor the requested range")
                if request.method == "HEAD":
                    print(json.dumps({"ContentLength": int(response.headers["Content-Length"]),
                                      "Metadata": {"sha256": response.headers.get("x-amz-meta-sha256", "")}}))
                elif request.method == "GET":
                    with destination.open("wb") as dest:
                        shutil.copyfileobj(response, dest)
                        if dest.tell() != int(response.headers["Content-Length"]):
                            raise IncompleteRead(b"")
                return
        except HTTPError as error:
            if error.code not in (429, 500, 502, 503, 504) or attempt == 3:
                raise
        except (TimeoutError, URLError, IncompleteRead):
            if attempt == 3:
                raise TransferError("Object Storage transfer interrupted")
        time.sleep(2 ** attempt)


def main(args):
    grant_path = Path(os.environ["ANYLORE_PUBLISH_GRANT"])
    grant = json.loads(grant_path.read_bytes())
    if option(args, "--endpoint-url").rstrip("/") != grant["endpoint"]:
        raise TransferError("Unexpected S3 endpoint")
    if "s3" in args:
        sub = args[args.index("s3") + 1:]
        if sub[0] != "cp" or not sub[2].startswith(f"s3://{grant['bucket']}/"):
            raise TransferError("Only uploads to the build bucket are supported")
        key = sub[2].split("/", 3)[3]
        metadata = option(sub, "--metadata")
        if not metadata.startswith("sha256="):
            raise TransferError("Upload requires SHA-256 metadata")
        source = Path(sub[1])
        item = grant["objects"][key]
        if "multipart" in item and source.stat().st_size >= MULTIPART_THRESHOLD:
            upload_with_grant(grant_path, grant, key, source, metadata[7:])
        else:
            form_upload(item["post"], source, metadata[7:])
        return
    sub = args[args.index("s3api") + 1:]
    if option(sub, "--bucket") != grant["bucket"]:
        raise TransferError("Unexpected S3 bucket")
    key = option(sub, "--key")
    if key == "locks/publication.json":
        lock = grant["lock"]
        if sub[0] == "put-object":
            data = Path(option(sub, "--body")).read_bytes()
            if data != lock["owner"].encode():
                raise TransferError("Unexpected lock owner")
            request = Request(lock["PUT"], data=data, method="PUT", headers={
                "If-None-Match": option(sub, "--if-none-match"), "Content-MD5": option(sub, "--content-md5")})
        elif sub[0] == "delete-object":
            request = Request(lock["DELETE"], method="DELETE", headers={"If-Match": option(sub, "--if-match")})
        else:
            raise TransferError("Unsupported lock operation")
        with opener.open(request, timeout=30):
            return
    item = grant["objects"][key]
    method = {"head-object": "HEAD", "get-object": "GET", "delete-object": "DELETE"}[sub[0]]
    headers = {"Range": option(sub, "--range")} if "--range" in sub else {}
    request_object(Request(item[method], headers=headers, method=method), Path(sub[-1]))


if __name__ == "__main__":
    try:
        main(sys.argv[1:])
    except HTTPError as error:
        sys.exit(f"Object Storage returned ({error.code})")
    except (TransferError, MultipartError) as error:
        sys.exit(str(error))
    except (KeyError, IndexError, ValueError, OSError) as error:
        # Connection errors may contain an entire signed URL.
        sys.exit(f"Grant request failed ({type(error).__name__})")
