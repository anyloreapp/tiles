"""Resumable uploads of an immutable map archive using its own STS capability."""

import base64
import datetime
import fcntl
import hashlib
import json
import os
from pathlib import Path
import time
from urllib.error import HTTPError, URLError
from urllib.request import HTTPRedirectHandler, Request, build_opener
import xml.etree.ElementTree as ET

MIB = 1024 * 1024
MULTIPART_THRESHOLD = 128 * MIB


class MultipartError(Exception):
    pass


class NoRedirect(HTTPRedirectHandler):
    def redirect_request(self, *args):
        return None


def scoped_client(endpoint, session_url, region="ru-central1"):
    import botocore.session
    from botocore.config import Config

    client, expiry = None, 0
    opener = build_opener(NoRedirect())

    def get_client():
        nonlocal client, expiry
        if time.time() + 600 < expiry:
            return client
        req = Request(session_url, method="POST", data=b"", headers={
            "Content-Type": "application/x-www-form-urlencoded", "Content-Length": "0"})
        for attempt in range(4):
            try:
                with opener.open(req, timeout=30) as response:
                    credentials = ET.fromstring(response.read(32768)).find(".//{*}Credentials")
                break
            except HTTPError as error:
                if error.code not in (429, 500, 502, 503, 504) or attempt == 3:
                    raise MultipartError(f"Scoped STS request returned HTTP {error.code}") from None
            except (TimeoutError, URLError):
                if attempt == 3:
                    raise MultipartError("Cannot reach STS for this archive") from None
            time.sleep(2 ** attempt)
        if credentials is None:
            raise MultipartError("STS did not provide archive credentials")
        expiry = datetime.datetime.fromisoformat(credentials.findtext("{*}Expiration").replace("Z", "+00:00")).timestamp()
        client = botocore.session.get_session().create_client(
            "s3", endpoint_url=endpoint, region_name=region,
            aws_access_key_id=credentials.findtext("{*}AccessKeyId"),
            aws_secret_access_key=credentials.findtext("{*}SecretAccessKey"),
            aws_session_token=credentials.findtext("{*}SessionToken"),
            config=Config(signature_version="s3v4", s3={"addressing_style": "path"},
                          retries={"mode": "standard", "total_max_attempts": 6}))
        # Also supported on the VM's older botocore that lacks a modeled
        # IfNoneMatch parameter for CompleteMultipartUpload.
        def create_only(request, **kwargs):
            request.headers["If-None-Match"] = "*"
        client.meta.events.register("before-sign.s3.CompleteMultipartUpload", create_only)
        return client
    return get_client


def write_checkpoint(path, checkpoint):
    tmp = path.with_suffix(".tmp")
    with tmp.open("w") as output:
        json.dump(checkpoint, output, separators=(",", ":"))
        output.flush()
        os.fsync(output.fileno())
    tmp.replace(path)


def part_size_for(size):
    return max(64, (size + 10000 * MIB - 1) // (10000 * MIB)) * MIB


def abort_if_open(client, params, upload_id):
    from botocore.exceptions import ClientError
    try:
        client.abort_multipart_upload(**params, UploadId=upload_id)
    except ClientError as error:
        if error.response["Error"]["Code"] != "NoSuchUpload":
            raise


def upload(get_client, bucket, key, source, expected_sha, state_dir, head):
    from botocore.exceptions import BotoCoreError, ClientError

    size = source.stat().st_size
    part_size = part_size_for(size)
    identity = {"bucket": bucket, "key": key, "sha256": expected_sha, "size": size, "part_size": part_size}
    state_dir.mkdir(mode=0o700, parents=True, exist_ok=True)
    checkpoint = state_dir / (hashlib.sha256(f"{bucket}/{key}".encode()).hexdigest() + ".json")
    params = {"Bucket": bucket, "Key": key}
    with checkpoint.with_suffix(".lock").open("a") as lock:
        fcntl.flock(lock, fcntl.LOCK_EX)
        state = json.loads(checkpoint.read_bytes()) if checkpoint.exists() else None
        if state is not None and state["source"] != identity:
            raise MultipartError("Incomplete upload belongs to a different archive")
        existing = head()
        if existing is not None:
            if existing != (size, expected_sha):
                raise MultipartError("Refusing to overwrite a different remote object")
            if state is not None:
                abort_if_open(get_client(), params, state["id"])
            checkpoint.unlink(missing_ok=True)
            return
        remote_parts = {}
        if state is not None:
            try:
                pages = get_client().get_paginator("list_parts").paginate(**params, UploadId=state["id"])
                remote_parts = {p["PartNumber"]: p for page in pages for p in page.get("Parts", [])}
            except ClientError as error:
                if error.response["Error"]["Code"] != "NoSuchUpload":
                    raise
                # It may have completed on a previous attempt, or expired.
                existing = head()
                if existing == (size, expected_sha):
                    checkpoint.unlink()
                    return
                if existing is not None:
                    raise MultipartError("Completed remote object differs from the source")
                state = None
        if state is None:
            upload_id = get_client().create_multipart_upload(**params, Metadata={"sha256": expected_sha})["UploadId"]
            state = {"source": identity, "id": upload_id, "parts": {}}
            write_checkpoint(checkpoint, state)
        parts, digest, reused = [], hashlib.sha256(), 0
        with source.open("rb") as input_file:
            for number in range(1, (size + part_size - 1) // part_size + 1):
                chunk = input_file.read(part_size)
                digest.update(chunk)
                md5 = hashlib.md5(chunk, usedforsecurity=False).digest()
                remote = remote_parts.get(number)
                recorded = state["parts"].get(str(number))
                if remote and remote["Size"] == len(chunk) and recorded == [md5.hex(), remote["ETag"]]:
                    etag = remote["ETag"]
                    reused += 1
                else:
                    etag = get_client().upload_part(**params, UploadId=state["id"], PartNumber=number,
                        ContentMD5=base64.b64encode(md5).decode(), Body=chunk)["ETag"]
                    state["parts"][str(number)] = [md5.hex(), etag]
                    write_checkpoint(checkpoint, state)
                parts.append({"PartNumber": number, "ETag": etag})
                del chunk
            if input_file.read(1) or digest.hexdigest() != expected_sha:
                get_client().abort_multipart_upload(**params, UploadId=state["id"])
                checkpoint.unlink()
                raise MultipartError("Local archive changed during upload")
        try:
            get_client().complete_multipart_upload(**params, UploadId=state["id"], MultipartUpload={"Parts": parts})
        except (ClientError, BotoCoreError):
            if head() != (size, expected_sha):
                raise
            # The server may have completed our upload before the connection
            # failed; a concurrent identical upload may instead have won.
            abort_if_open(get_client(), params, state["id"])
        if head() != (size, expected_sha):
            raise MultipartError("Completed multipart archive failed size/SHA-256 metadata verification")
        checkpoint.unlink(missing_ok=True)
        print(f"Multipart verified: {key}, {size} bytes, {len(parts)} parts, {reused} resumed", flush=True)


def upload_with_grant(grant_path, grant, key, source, expected_sha):
    from botocore.exceptions import BotoCoreError, ClientError

    if len(expected_sha) != 64 or any(c not in "0123456789abcdef" for c in expected_sha):
        raise MultipartError("Expected a SHA-256 digest")
    item = grant["objects"][key]
    opener = build_opener(NoRedirect())

    def head():
        try:
            with opener.open(Request(item["HEAD"], method="HEAD"), timeout=60) as response:
                return int(response.headers["Content-Length"]), response.headers.get("x-amz-meta-sha256")
        except HTTPError as error:
            if error.code == 404:
                return None
            raise MultipartError(f"Object Storage HEAD returned HTTP {error.code}") from None
    try:
        upload(scoped_client(grant["endpoint"], item["multipart"], grant.get("region", "ru-central1")),
               grant["bucket"], key, source, expected_sha, grant_path.parent / "multipart", head)
    except ClientError as error:
        raise MultipartError(f"Multipart {error.operation_name}: {error.response['Error']['Code']}") from None
    except BotoCoreError as error:
        raise MultipartError(f"Multipart transport error ({type(error).__name__})") from None
