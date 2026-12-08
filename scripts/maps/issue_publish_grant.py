"""Issue signed S3 operations for an immutable full-release plan."""

import datetime
import base64
import hashlib
import argparse
import json
import os
from pathlib import Path
import re
import uuid
from urllib.parse import urlencode
from map_build_common import LOCK_KEY


def multipart_session_url(credentials, bucket, key, lifetime, *, region="ru-central1",
                          sts_endpoint="https://sts.yandexcloud.net", role_arn="anylore-tiles-russia-publisher"):
    from botocore.auth import S3SigV4QueryAuth
    from botocore.awsrequest import AWSRequest

    policy = {"Version": "2012-10-17", "Statement": [{
        "Effect": "Allow", "Principal": "*", "Resource": f"arn:aws:s3:::{bucket}/{key}",
        "Action": ["s3:PutObject", "s3:ListMultipartUploadParts", "s3:AbortMultipartUpload"]}]}
    query = urlencode({"Action": "AssumeRole", "Version": "2011-06-15", "DurationSeconds": "43200",
                       "RoleArn": role_arn, "RoleSessionName": "anylore-multipart",
                       "Policy": json.dumps(policy, separators=(",", ":"))})
    # All role parameters are in the signed query. Signing Content-Length=0
    # also prevents a bearer from adding or overriding parameters in a POST body.
    request = AWSRequest(method="POST", url=sts_endpoint.rstrip("/") + "/?" + query,
                         headers={"Content-Type": "application/x-www-form-urlencoded", "Content-Length": "0"})
    S3SigV4QueryAuth(credentials, "sts", region, expires=lifetime).add_auth(request)
    return request.url


def make_grant(s3, bucket, plan, lifetime, probe=None, multipart_credentials=None, *, inputs=None,
               region="ru-central1", sts_endpoint="https://sts.yandexcloud.net",
               role_arn="anylore-tiles-russia-publisher"):
    release = plan["release"]
    if not re.fullmatch(r"[a-z0-9][a-z0-9-]{0,127}", release) or not plan["coverage"]:
        raise ValueError("Invalid release plan")
    if not all(re.fullmatch(r"g5-(?:[0-9]|[12][0-9]|3[01])-(?:[0-9]|[12][0-9]|3[01])", cell)
               for cell in plan["coverage"]):
        raise ValueError("Invalid detail cell")
    if plan["base_sha256"]:
        raise ValueError("Grant requires a full release plan")
    if not 1 <= lifetime <= 604800:
        raise ValueError("Invalid S3 grant lifetime")
    marker = f"builds/{release}.json"
    keys = [marker, f"releases/{release}.json"]
    source_keys = set()
    for cell in ["overview", *plan["coverage"]]:
        for extension in ("json", "pmtiles"):
            keys.append(f"packages/{release}/{cell}.{extension}")
    if inputs is not None:
        if inputs.get("release") != release or not isinstance(inputs.get("files"), dict):
            raise ValueError("Inputs lock does not match release plan")
        for filename, information in sorted(inputs["files"].items()):
            key = information.get("key") if isinstance(information, dict) else None
            if (not re.fullmatch(r"[A-Za-z0-9._-]+", filename) or filename in (".", "..")
                    or key != f"sources/{release}/{filename}"):
                raise ValueError(f"Invalid source key in inputs lock: {key}")
            keys.append(key)
            source_keys.add(key)
    if probe:
        if not re.fullmatch(r"probe-[a-f0-9]{32}", probe):
            raise ValueError("Invalid probe name")
        probe = f"packages/{release}/{probe}"
        keys.append(probe)
    objects = {}
    for key in keys:
        params = {"Bucket": bucket, "Key": key}
        methods = {"HEAD": "head_object", "GET": "get_object"}
        if key in (marker, probe):
            methods["DELETE"] = "delete_object"
        item = {method: s3.generate_presigned_url(operation, Params=params, ExpiresIn=lifetime)
                for method, operation in methods.items()}
        item["post"] = s3.generate_presigned_post(bucket, key, Conditions=[["starts-with", "$x-amz-meta-sha256", ""]],
                                                  ExpiresIn=lifetime)
        if multipart_credentials is not None and (key.endswith(".pmtiles") or key == probe or key in source_keys):
            item["multipart"] = multipart_session_url(multipart_credentials, bucket, key, lifetime,
                                                      region=region, sts_endpoint=sts_endpoint, role_arn=role_arn)
        objects[key] = item
    expires = datetime.datetime.now(datetime.timezone.utc) + datetime.timedelta(seconds=lifetime)
    cancellation = f"cancelled/{release}.json"
    objects[cancellation] = {"HEAD": s3.generate_presigned_url("head_object",
                             Params={"Bucket": bucket, "Key": cancellation}, ExpiresIn=lifetime)}
    owner = uuid.uuid4().hex
    digest = hashlib.md5(owner.encode(), usedforsecurity=False)
    params = {"Bucket": bucket, "Key": LOCK_KEY}
    lock = {"owner": owner,
            "PUT": s3.generate_presigned_url("put_object", Params={**params, "IfNoneMatch": "*",
                    "ContentMD5": base64.b64encode(digest.digest()).decode()}, ExpiresIn=lifetime),
            "DELETE": s3.generate_presigned_url("delete_object", Params={**params, "IfMatch": f'"{digest.hexdigest()}"'},
                                               ExpiresIn=lifetime)}
    return {"bucket": bucket, "release": release, "endpoint": s3.meta.endpoint_url.rstrip("/"), "region": region,
            "lock": lock, "expires": expires.isoformat(), "objects": objects, "probe": probe}


if __name__ == "__main__":
    import botocore.session
    from botocore.config import Config

    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--plan", type=Path, required=True)
    parser.add_argument("--inputs", type=Path, help="Optional inputs.json to also sign sources/<release>/* for upload --include-sources")
    parser.add_argument("--bucket", required=True)
    parser.add_argument("--endpoint", default="https://storage.yandexcloud.net")
    parser.add_argument("--region", default="ru-central1")
    parser.add_argument("--sts-endpoint", default="https://sts.yandexcloud.net")
    parser.add_argument("--role-arn", default="anylore-tiles-russia-publisher")
    parser.add_argument("--output", type=Path, required=True)
    parser.add_argument("--hours", type=int, default=144, choices=range(1, 169), metavar="1..168")
    options = parser.parse_args()
    session = botocore.session.get_session()
    s3 = session.create_client(
        "s3", region_name=options.region, endpoint_url=options.endpoint,
        config=Config(signature_version="s3v4", s3={"addressing_style": "path"}))
    inputs = json.loads(options.inputs.read_bytes()) if options.inputs else None
    grant = make_grant(s3, options.bucket, json.loads(options.plan.read_bytes()), options.hours * 3600,
                       multipart_credentials=session.get_credentials().get_frozen_credentials(),
                       inputs=inputs, region=options.region, sts_endpoint=options.sts_endpoint,
                       role_arn=options.role_arn)
    with os.fdopen(os.open(options.output, os.O_WRONLY | os.O_CREAT | os.O_EXCL, 0o600), "w") as output:
        json.dump(grant, output, separators=(",", ":"))
    print(f"Created grant for {grant['release']}, valid until {grant['expires']}")
