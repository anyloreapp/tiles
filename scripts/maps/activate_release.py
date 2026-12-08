"""Check, activate, or retire a published package release.

Run from a publisher with access to the serving mirror when a file bucket is used.
Finalize verifies the editor before retiring the release replaced at activation.
"""

import argparse
from concurrent.futures import ThreadPoolExecutor
from contextlib import nullcontext
from datetime import datetime, timezone
import hashlib
import json
import os
from pathlib import Path
import re
import subprocess
import tempfile

from map_build_common import aws_command, publication_lock, read_json, write_json
from map_release import catalog_key, validate_catalog
from publish_packages import check_remote, validate_bucket
from release_delivery import atomic_copy, mirror_path, running_mirror, stage_mirror, verify_serving

RELEASE_ID = re.compile(r"[a-z0-9][a-z0-9-]{0,127}")


def unique_object(pairs):
    result = {}
    for key, value in pairs:
        if key in result:
            raise ValueError(f"Duplicate JSON key: {key}")
        result[key] = value
    return result


def validate_active_key(key):
    if (not 1 <= len(key) <= 256 or not re.fullmatch(r"[A-Za-z0-9_./-]+", key)
            or any(part in ("", ".", "..") for part in key.split("/"))
            or key.split("/")[0] in ("packages", "releases", "sources", "builds", "locks", "cancelled")):
        raise ValueError("Use a separate active pointer key, for example active.json")


def download_object(options, key, destination, byte_range=None, *, with_etag=False):
    arguments = ["s3api", "get-object", "--bucket", options.bucket, "--key", key]
    if byte_range:
        arguments += ["--range", byte_range]
    if with_etag:
        result = aws_command(options, arguments + ["--output", "json", str(destination)], capture_output=True, text=True)
        result.check_returncode()
        return json.loads(result.stdout)["ETag"]
    aws_command(options, arguments + [str(destination)], stdout=subprocess.DEVNULL).check_returncode()


def activate(options):
    validate_bucket(options)
    validate_active_key(options.active_key)
    if options.catalog.stat().st_size > 16 * 1024 * 1024:
        raise ValueError("Catalog exceeds the service's 16 MiB limit")
    contents = options.catalog.read_bytes()
    catalog = json.loads(contents, object_pairs_hook=unique_object)
    validate_catalog(catalog)
    identifier = catalog["release"]
    if not RELEASE_ID.fullmatch(identifier):
        raise ValueError("Invalid release identifier")
    checksum = hashlib.sha256(contents).hexdigest()
    key = catalog_key(identifier)
    check_remote(options, {"key": key, "sha256": checksum, "bytes": len(contents)})
    if options.action != "check" and keys_under(options, f"cancelled/{identifier}.json"):
        raise ValueError(f"Release is marked for cancellation: {identifier}")
    with tempfile.TemporaryDirectory(prefix="anylore-activate-") as temporary:
        temporary = Path(temporary)
        path = temporary / "active.json"
        previous_bytes = previous_etag = None
        if options.action != "check" and options.active_key in keys_under(options, options.active_key):
            previous_etag = download_object(options, options.active_key, path, with_etag=True)
            previous_bytes = path.read_bytes()
        downloaded = temporary / "catalog.json"
        download_object(options, key, downloaded)
        if downloaded.read_bytes() != contents:
            raise ValueError("Published catalog differs from the local catalog")
        def check_package(information):
            archive = information["archive"]
            if not archive:
                return
            check_remote(options, archive)
            header = temporary / (information["package"] + ".header")
            download_object(options, archive["key"], header, "bytes=0-126")
            data = header.read_bytes()
            if len(data) != 127 or data[:8] != b"PMTiles\x03":
                raise ValueError(f"Invalid PMTiles header: {archive['key']}")
        with ThreadPoolExecutor(max_workers=3) as workers:
            list(workers.map(check_package, catalog["packages"].values()))
        pointer = {"release": identifier, "catalog_sha256": checksum}
        if options.action == "check":
            print(f"Published catalog and archive references checked: {identifier}")
            print("No active pointer changed. Check the pinned TileJSON and map before activation.")
            return pointer
        previous = json.loads(previous_bytes, object_pairs_hook=unique_object)["release"] if previous_bytes is not None else None
        mirror = getattr(options, "mirror", None)
        if mirror:
            stage_mirror(options, catalog, contents)
        if previous != identifier:
            if previous is not None and not RELEASE_ID.fullmatch(previous):
                raise ValueError("Invalid previous active release")
            write_json(options.catalog.with_name(f"activation-{identifier}.json"),
                       {"pointer": pointer, "previous": previous, "bucket": options.bucket,
                        "endpoint": options.endpoint, "active_key": options.active_key})
        path.write_text(json.dumps(pointer, indent=2) + "\n", encoding="utf-8")
        if previous != identifier:
            condition = ["--if-match", previous_etag] if previous_etag else ["--if-none-match", "*"]
            provenance = "activation-version=1" + (f",previous-release={previous}" if previous else "")
            aws_command(options, ["s3api", "put-object", "--bucket", options.bucket,
                "--key", options.active_key, "--body", str(path), "--content-type", "application/json",
                "--cache-control", "no-cache", "--metadata", provenance, *condition], stdout=subprocess.DEVNULL).check_returncode()
        readback = temporary / "readback.json"
        download_object(options, options.active_key, readback)
        if json.loads(readback.read_bytes(), object_pairs_hook=unique_object) != pointer:
            raise ValueError("Pointer readback differs; another publisher may have changed it. Inspect active.json")
        if mirror:
            atomic_copy(mirror_path(mirror.resolve(), options.active_key), readback.read_bytes())
    print(f"Active pointer published: {identifier}. Run finalize for public acceptance.")
    return pointer


def aws_json(options, operation, *arguments):
    result = aws_command(options, ["s3api", operation, "--bucket", options.bucket, *arguments,
                                   "--output", "json"], capture_output=True, text=True)
    if result.returncode:
        raise ValueError(f"{operation} failed: {result.stderr.strip()}")
    return json.loads(result.stdout.strip() or "{}")


def keys_under(options, prefix):
    # The AWS CLI combines all pages for JSON output.
    page = aws_json(options, "list-objects-v2", "--prefix", prefix)
    return {item["Key"]: item["Size"] for item in page.get("Contents", [])}


def active_contents(options, path):
    if options.active_key not in keys_under(options, options.active_key):
        return None
    download_object(options, options.active_key, path)
    return path.read_bytes()


def catalog_objects(catalog):
    keys = set()
    for package, entry in catalog["packages"].items():
        keys.add(f"packages/{entry['revision']}/{package}.json")
        if entry["archive"]:
            keys.add(entry["archive"]["key"])
    for filename, info in catalog["inputs"]["files"].items():
        key = info["key"]
        parts = key.split("/")
        if (len(parts) != 3 or parts[0] != "sources" or not RELEASE_ID.fullmatch(parts[1])
                or parts[2] != filename or filename in ("", ".", "..")):
            raise ValueError(f"Invalid source key: {key}")
        keys.add(key)
    return keys


def prune(options):
    retiring = options.retire
    if not RELEASE_ID.fullmatch(retiring):
        raise ValueError("Invalid release to retire")
    if aws_json(options, "get-bucket-versioning").get("Status"):
        raise ValueError("Pruning requires an unversioned bucket; deleting keys would retain historical versions")
    with tempfile.TemporaryDirectory(prefix="anylore-prune-") as temporary:
        path = Path(temporary) / "object.json"
        active_bytes = active_contents(options, path)
        pointer = json.loads(active_bytes, object_pairs_hook=unique_object) if active_bytes is not None else {}
        active = pointer.get("release")
        if active_bytes is not None and (not isinstance(active, str) or not RELEASE_ID.fullmatch(active) or active == retiring):
            raise ValueError("Cannot retire the active release or use an invalid active pointer")
        if getattr(options, "accepted", None) and options.accepted != active:
            raise ValueError("Accepted release is no longer active")
        retiring_key = catalog_key(retiring)
        catalogs = keys_under(options, "releases/")
        markers = keys_under(options, "builds/")
        own_marker = f"builds/{retiring}.json"
        if active is None and (own_marker not in markers or retiring_key in catalogs):
            raise ValueError("Before first activation only an explicitly registered unpublished build may be discarded")
        if active is not None and catalog_key(active) not in catalogs:
            raise ValueError("Active catalog missing; cleanup aborted")
        for key in markers:
            download_object(options, key, path)
            marker = json.loads(path.read_bytes(), object_pairs_hook=unique_object)
            if not RELEASE_ID.fullmatch(marker["release"]) or key != f"builds/{marker['release']}.json":
                raise ValueError(f"Invalid build marker: {key}")
            if key != own_marker and marker["base_release"] == retiring:
                raise ValueError(f"Unfinished build {marker['release']} needs base release {retiring}")
        protected = set()
        sizes = keys_under(options, f"packages/{retiring}/") | keys_under(options, f"sources/{retiring}/")
        obsolete = set(sizes)
        for key in sorted(catalogs):
            if key.endswith("/"):
                continue
            download_object(options, key, path)
            contents = path.read_bytes()
            catalog = json.loads(contents, object_pairs_hook=unique_object)
            if not RELEASE_ID.fullmatch(catalog["release"]) or catalog_key(catalog["release"]) != key:
                raise ValueError(f"Catalog identity differs from its key: {key}")
            if catalog["release"] == active and hashlib.sha256(contents).hexdigest() != pointer["catalog_sha256"]:
                raise ValueError("Active catalog checksum differs; cleanup aborted")
            validate_catalog(catalog)
            references = catalog_objects(catalog)
            if key == retiring_key:
                obsolete.update(references)
            else:
                protected.update(references)
        unreferenced = obsolete - protected
        # Inherited packages can live in earlier revisions. Count only data that
        # exists, including on a retry after a partial delete.
        for prefix in sorted({key.rsplit("/", 1)[0] + "/" for key in unreferenced - sizes.keys()}):
            sizes.update(keys_under(options, prefix))
        keys = sorted(unreferenced & sizes.keys())
        # Keep the retired catalog until the last batch succeeds. A retry can
        # then still discover keys inherited from an even older revision.
        batches = [keys[offset:offset + 1000] for offset in range(0, len(keys), 1000)]
        metadata = [key for key in (retiring_key, own_marker) if key in catalogs or key in markers]
        if metadata:
            batches.append(metadata)
        total = sum(sizes[key] for key in keys) + sum((catalogs | markers)[key] for key in metadata)
        print(f"Cleanup plan for {retiring}: {len(keys) + len(metadata)} objects, {total} bytes")
        if getattr(options, "dry_run", False):
            for key in keys + metadata:
                print(key)
            return
        for batch in batches:
            if active_contents(options, path) != active_bytes:
                raise ValueError("Active release changed; cleanup interrupted")
            path.write_text(json.dumps({"Objects": [{"Key": key} for key in batch]}))
            response = aws_json(options, "delete-objects", "--delete", path.as_uri())
            if response.get("Errors"):
                raise ValueError(f"S3 could not delete all retired objects: {response['Errors']}")
    print(f"Retired {retiring}; active release {active}; {len(keys)} obsolete data keys processed.")


def finalize(options):
    """After service/client acceptance, retire the release replaced at activation."""
    contents = options.catalog.read_bytes()
    catalog = json.loads(contents, object_pairs_hook=unique_object)
    validate_catalog(catalog)
    if not RELEASE_ID.fullmatch(catalog["release"]):
        raise ValueError("Invalid accepted release identifier")
    with tempfile.TemporaryDirectory() as directory:
        pointer = active_contents(options, Path(directory) / "active.json")
    expected = {"release": catalog["release"], "catalog_sha256": hashlib.sha256(contents).hexdigest()}
    if pointer is None or json.loads(pointer, object_pairs_hook=unique_object) != expected:
        raise ValueError("The accepted catalog must match the active pointer")
    head = aws_json(options, "head-object", "--key", options.active_key)
    metadata = {name.lower(): value for name, value in head.get("Metadata", {}).items()}
    if metadata.get("activation-version") == "1":
        previous = metadata.get("previous-release")
    else:
        # Pointers published before activation metadata used local receipts.
        activation = read_json(options.catalog.with_name(f"activation-{catalog['release']}.json"))
        if (activation["pointer"] != expected or activation["bucket"] != options.bucket
                or activation["endpoint"] != options.endpoint or activation["active_key"] != options.active_key):
            raise ValueError("Activation receipt belongs to another pointer")
        previous = activation["previous"]
    if options.mirror and read_json(options.mirror / options.active_key) != expected:
        raise ValueError("Serving mirror points at a different release")
    serving = verify_serving(options, catalog)
    options.accepted = catalog["release"]
    options.retire = previous
    if options.retire:
        prune(options)
    else:
        print("First activation; no previous release to retire")
    for key in sorted(keys_under(options, "cancelled/")):
        identifier = key.removeprefix("cancelled/").removesuffix(".json")
        if not RELEASE_ID.fullmatch(identifier) or key != f"cancelled/{identifier}.json":
            raise ValueError(f"Invalid cancellation key: {key}")
        options.retire = identifier
        cleanup_cancelled(options)
    if not options.dry_run:
        write_json(options.catalog.with_name(f"accepted-{catalog['release']}.json"), {
            "pointer": expected, "serving": serving, "accepted_at": datetime.now(timezone.utc).isoformat()})


def cleanup_cancelled(options):
    key = f"cancelled/{options.retire}.json"
    with tempfile.TemporaryDirectory() as directory:
        path = Path(directory) / "cancelled.json"
        download_object(options, key, path)
        marker = read_json(path)
        if marker == {"release": options.retire, "state": "cleaned"}:
            return
        if marker not in ({"release": options.retire}, {"release": options.retire, "state": "pending"}):
            raise ValueError(f"Cancellation marker differs: {key}")
        # A crash after prune's last batch can leave only the cancellation marker.
        if any(keys_under(options, prefix) for prefix in (f"builds/{options.retire}.json", catalog_key(options.retire),
                f"packages/{options.retire}/", f"sources/{options.retire}/")):
            prune(options)
        if not options.dry_run:
            write_json(path, {"release": options.retire, "state": "cleaned"})
            aws_json(options, "put-object", "--key", key, "--body", str(path))


def cancel(options):
    identifier = options.retire
    if not RELEASE_ID.fullmatch(identifier):
        raise ValueError("Invalid release to cancel")
    if options.dry_run:
        return prune(options)
    key = f"cancelled/{identifier}.json"
    with tempfile.TemporaryDirectory() as directory:
        path = Path(directory) / "object.json"
        pointer = active_contents(options, path)
        if pointer and json.loads(pointer)["release"] == identifier:
            raise ValueError("Cannot cancel the active release")
        if key not in keys_under(options, key):
            if not (keys_under(options, f"builds/{identifier}.json") or keys_under(options, catalog_key(identifier))):
                raise ValueError("No registered or published candidate to cancel")
            write_json(path, {"release": identifier, "state": "pending"})
            aws_json(options, "put-object", "--key", key, "--body", str(path), "--if-none-match", "*")
    cleanup_cancelled(options)


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("action", choices=("check", "activate", "deploy", "finalize", "prune", "cancel"))
    selection = parser.add_mutually_exclusive_group(required=True)
    selection.add_argument("--catalog", type=Path)
    selection.add_argument("--retire", metavar="RELEASE", help="Superseded or abandoned release to clean up")
    parser.add_argument("--bucket", required=True)
    parser.add_argument("--active-key", default="active.json")
    parser.add_argument("--dry-run", action="store_true", help="List cleanup keys and bytes without deleting")
    parser.add_argument("--endpoint", default="https://storage.yandexcloud.net")
    parser.add_argument("--region", default="ru-central1")
    parser.add_argument("--mirror", type=Path, default=os.environ.get("TILE_DATA_DIRECTORY"),
                        help="File bucket mounted by the running tiles service")
    parser.add_argument("--reserve-gib", type=int, default=5)
    parser.add_argument("--tilejson-url", default="https://tiles.anylore.app/tiles/world")
    parser.add_argument("--studio-url", "--editor-url", dest="studio_url", default="",
                        help="Optional studio map proxy URL (if omitted, probes verify directly via TileJSON)")
    parser.add_argument("--probe", action="append", nargs=2, type=float, metavar=("LON", "LAT"))
    parser.add_argument("--serving-timeout", type=int, default=360)
    options = parser.parse_args()
    if (options.action in ("prune", "cancel")) != bool(options.retire):
        parser.error("Use --retire with prune/cancel and --catalog with check/activate/finalize")
    if options.dry_run and options.action not in ("prune", "cancel", "finalize"):
        parser.error("--dry-run requires prune, cancel or finalize")
    if options.reserve_gib < 1 or options.serving_timeout <= 0:
        parser.error("Reserve and serving timeout must be positive")
    try:
        validate_bucket(options)
        validate_active_key(options.active_key)
        if options.action in ("activate", "deploy", "finalize"):
            live = running_mirror(Path(__file__).resolve().parents[2])
            if live and options.mirror and live.resolve() != options.mirror.resolve():
                raise ValueError(f"Configured mirror differs from running tiles mount: {live}")
            options.mirror = live or options.mirror
        with nullcontext() if options.action == "check" or options.dry_run else publication_lock(options):
            if options.action == "prune":
                prune(options)
            elif options.action == "cancel":
                cancel(options)
            elif options.action == "finalize":
                finalize(options)
            else:
                activate(options)
                if options.action == "deploy":
                    finalize(options)
    except (ValueError, KeyError, TypeError, OSError, subprocess.CalledProcessError) as error:
        parser.exit(1, f"{options.action} failed: {error}\n")


if __name__ == "__main__":
    main()
