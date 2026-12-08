"""Resume immutable packages, assemble a complete catalog, upload data before catalog."""

import re
import subprocess
from concurrent.futures import ThreadPoolExecutor

from map_build_common import aws_command, digest_file, publication_lock, read_json, remote_head, upload_file, write_json
from map_grid import LAYOUT
from map_release import CATALOG_SCHEMA, catalog_key, required_neighbors, seam_conflicts, validate_catalog
from map_sources import load_plan, verify_inputs


def package_directory(workspace, package):
    return workspace / "results" / "packages" / package


def read_receipt(workspace, plan, package):
    directory = package_directory(workspace, package)
    if not (directory / "package.json").exists():
        return None
    receipt = read_json(directory / "package.json")
    if receipt["revision"] != plan["release"] or receipt["package"] != package or receipt["compatibility"] != plan["compatibility"]:
        raise ValueError(f"Receipt belongs to another build: {package}")
    archive = directory / f"{package}.pmtiles"
    if receipt["archive"]:
        if archive.exists():
            if digest_file(archive) != receipt["archive"]["sha256"]:
                raise ValueError(f"Completed archive changed: {package}")
        elif not (directory / "uploaded.json").exists() or read_json(directory / "uploaded.json")["archive"] != receipt["archive"]:
            raise ValueError(f"Archive missing without a verified upload receipt: {package}")
    return receipt


def candidate_packages(workspace, plan):
    packages = read_json(workspace / "base.json")["packages"] if plan["base_sha256"] else {}
    rebuilt = set()
    for package in ["overview", *plan["coverage"]]:
        receipt = read_receipt(workspace, plan, package)
        if receipt:
            packages[package] = receipt
            rebuilt.add(package)
    return packages, rebuilt


def assemble(workspace, options):
    plan = load_plan(workspace)
    packages, rebuilt = candidate_packages(workspace, plan)
    missing = (set(plan["coverage"]) | {"overview"}) - packages.keys()
    if missing:
        raise ValueError("Release is incomplete; build: " + ",".join(sorted(missing)))
    if "overview" not in rebuilt:
        raise ValueError("Rebuild overview for this snapshot before assembling the release")
    conflicts = seam_conflicts(packages, plan["coverage"])
    if conflicts:
        required = required_neighbors(conflicts, rebuilt)
        raise ValueError("Boundary changed; rebuild packages: " + ",".join(required))
    catalog = {"schema": CATALOG_SCHEMA, "status": "validated-candidate", "release": plan["release"],
               "layout": LAYOUT, "coverage": plan["coverage"], "compatibility": plan["compatibility"],
               "engine": plan["engine"], "base_release": read_json(workspace / "base.json")["release"] if plan["base_sha256"] else None,
               "inputs": read_json(workspace / "inputs.json"), "packages": packages,
               "rebuilt": sorted(rebuilt), "pilot": read_json(workspace / "results/pilot/passed.json")}
    validate_catalog(catalog)
    if (workspace / "published.json").exists():
        if read_json(workspace / "catalog.json") != catalog:
            raise ValueError("Release was already published; create a new update workspace")
    write_json(workspace / "catalog.json", catalog)
    print(f"Ready: {workspace / 'catalog.json'}; {len(rebuilt)} rebuilt, {len(packages) - len(rebuilt)} reused.")
    return catalog


def validate_bucket(options):
    if not re.fullmatch(r"[a-z0-9][a-z0-9.-]{1,61}[a-z0-9]", options.bucket):
        raise ValueError("Pass a bucket name without s3:// or a prefix")


def register_build(workspace, plan, options):
    marker = workspace / "build-marker.json"
    base = read_json(workspace / "base.json")["release"] if plan["base_sha256"] else None
    write_json(marker, {"release": plan["release"], "base_release": base})
    upload_file(options, marker, f"builds/{plan['release']}.json")


def check_remote(options, archive):
    existing = remote_head(options, archive["key"])
    if not existing or existing.get("Metadata", {}).get("sha256") != archive["sha256"] or existing["ContentLength"] != archive["bytes"]:
        raise ValueError(f"Required S3 archive missing or different: {archive['key']}")


def upload_package(workspace, options, receipt):
    directory = package_directory(workspace, receipt["package"])
    archive = receipt["archive"]
    if archive:
        path = directory / f"{receipt['package']}.pmtiles"
        if path.exists():
            if digest_file(path) != archive["sha256"]:
                raise ValueError("Candidate archive changed after validation")
            upload_file(options, path, archive["key"])
            probe = directory / "remote-header.partial"
            try:
                response = aws_command(options, ["s3api", "get-object", "--bucket", options.bucket,
                    "--key", archive["key"], "--range", "bytes=0-16383", str(probe)], stdout=subprocess.DEVNULL)
                response.check_returncode()
                with path.open("rb") as source:
                    if probe.read_bytes() != source.read(16384):
                        raise ValueError("Remote PMTiles header differs from local archive")
            finally:
                probe.unlink(missing_ok=True)
        else:
            previous = read_json(directory / "uploaded.json")
            if previous["bucket"] != options.bucket or previous["endpoint"] != options.endpoint or previous["archive"] != archive:
                raise ValueError("Pruned archive was uploaded to a different destination")
        check_remote(options, archive)
    upload_file(options, directory / "package.json", f"packages/{receipt['revision']}/{receipt['package']}.json")
    write_json(directory / "uploaded.json", {"bucket": options.bucket, "endpoint": options.endpoint, "archive": archive})


def upload(workspace, options):
    validate_bucket(options)
    catalog = assemble(workspace, options)
    with publication_lock(options):
        publish_catalog(workspace, options, catalog)


def publish_catalog(workspace, options, catalog):
    plan = load_plan(workspace)
    if remote_head(options, f"cancelled/{plan['release']}.json"):
        raise ValueError(f"Release is marked for cancellation: {plan['release']}")
    if not (workspace / "published.json").exists():
        register_build(workspace, plan, options)
    def send_package(package):
        receipt = read_receipt(workspace, plan, package)
        upload_package(workspace, options, receipt)
        if getattr(options, "prune_uploaded", False) and receipt["archive"]:
            (package_directory(workspace, package) / f"{package}.pmtiles").unlink(missing_ok=True)

    with ThreadPoolExecutor(max_workers=3) as workers:
        list(workers.map(send_package, catalog["rebuilt"]))
        archives = (receipt["archive"] for receipt in catalog["packages"].values() if receipt["archive"])
        list(workers.map(lambda archive: check_remote(options, archive), archives))
    if getattr(options, "include_sources", False):
        locked = verify_inputs(workspace, plan)
        for name, information in locked["files"].items():
            upload_file(options, workspace / "sources" / name, information["key"])
    key = catalog_key(plan["release"])
    upload_file(options, workspace / "catalog.json", key)
    write_json(workspace / "published.json", {"key": key, "bucket": options.bucket,
               "endpoint": options.endpoint, "sha256": digest_file(workspace / "catalog.json")})
    aws_command(options, ["s3api", "delete-object", "--bucket", options.bucket,
                         "--key", f"builds/{plan['release']}.json"], stdout=subprocess.DEVNULL).check_returncode()
    print(f"Uploaded immutable candidate: s3://{options.bucket}/{key}")
    print("No active pointer or running tiles service changed. This catalog requires package-aware routing.")
