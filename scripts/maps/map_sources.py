"""Pin one OSM snapshot, builder and auxiliary dataset for a package release."""

import datetime
import hashlib
import json
from pathlib import Path
import re
import shutil
import uuid
import zipfile

from map_build_common import digest_file, download, read_json, require_space, run, write_json
from map_engine_compatibility import accepts_engine
from map_grid import LAYOUT, coverage_packages
from map_release import CATALOG_SCHEMA, validate_catalog

SCRIPT_DIRECTORY = Path(__file__).resolve().parent
AUXILIARY_URLS = {
    "russia.poly": "https://download.geofabrik.de/russia.poly",
    "lake_centerline.shp.zip": "https://dev.maptiler.download/geodata/omt/lake_centerline.shp.zip",
    "water-polygons-split-3857.zip": "https://osmdata.openstreetmap.de/download/water-polygons-split-3857.zip",
    "natural_earth_vector.sqlite.zip": "https://dev.maptiler.download/geodata/omt/natural_earth_vector.sqlite.zip",
}
ENGINE_FILES = ("build_russia.py", "map_sources.py", "map_build_common.py", "publish_packages.py", "map_grid.py", "package_archive.py",
                "map_release.py", "validate_archive.py", "prepare-planetiler.sh", "openmaptiles-objects.patch", "requirements-vm.txt")


def fingerprint(value):
    return hashlib.sha256(json.dumps(value, sort_keys=True, separators=(",", ":")).encode()).hexdigest()


def engine_fingerprint():
    return fingerprint({name: digest_file(SCRIPT_DIRECTORY / name) for name in ENGINE_FILES})


def load_plan(workspace):
    plan = read_json(workspace / "plan.json")
    if plan.get("schema") != CATALOG_SCHEMA:
        raise ValueError("Use a new workspace; monolithic Russia workspaces are incompatible with packages")
    if not accepts_engine(plan["engine"], engine_fingerprint()):
        raise ValueError("Builder/profile changed; use a new full-release workspace")
    if plan["base_sha256"] and digest_file(workspace / "base.json") != plan["base_sha256"]:
        raise ValueError("Base catalog changed after prepare")
    return plan


def verify_inputs(workspace, plan):
    locked = read_json(workspace / "inputs.json")
    if locked["release"] != plan["release"]:
        raise ValueError("Source lock belongs to another release")
    for name, information in locked["files"].items():
        if digest_file(workspace / "sources" / name) != information["sha256"]:
            raise ValueError(f"Source has changed: {name}; restore the locked file")
    return locked


def prepare_builder(workspace):
    checkout = workspace / "planetiler-v0.10.2"
    run(["bash", SCRIPT_DIRECTORY / "prepare-planetiler.sh", checkout])
    return (checkout / ".anylore-image").read_text().strip()


def prepare(workspace, options):
    snapshot_date = datetime.date.fromisoformat(options.date)
    base = read_json(options.base) if options.base else None
    if base:
        validate_catalog(base)
        if not accepts_engine(base["engine"], engine_fingerprint()):
            raise ValueError("Base was built with another builder/profile; a partial update must use the original bundle")
    if (workspace / "plan.json").exists():
        plan = load_plan(workspace)
        if plan["snapshot_date"] != options.date:
            raise ValueError("Workspace is pinned to another date; use a new workspace")
        if base and (not (workspace / "base.json").exists() or read_json(workspace / "base.json") != base):
            raise ValueError("Workspace is pinned to another base release")
        base = read_json(workspace / "base.json") if plan["base_sha256"] else None
    else:
        if base:
            write_json(workspace / "base.json", base)
        plan = {"schema": CATALOG_SCHEMA, "layout": LAYOUT, "engine": base["engine"] if base else engine_fingerprint(),
                "snapshot_date": options.date, "source_name": f"russia-{snapshot_date:%y%m%d}.osm.pbf",
                "release": f"osm-{snapshot_date:%Y%m%d}-{uuid.uuid4().hex[:12]}",
                "base_sha256": digest_file(workspace / "base.json") if base else None}
        write_json(workspace / "plan.json", plan)
    sources = workspace / "sources"
    sources.mkdir(exist_ok=True)
    if (workspace / "inputs.json").exists():
        locked = verify_inputs(workspace, plan)
    else:
        require_space(workspace, 50)
        source_name = plan["source_name"]
        source_url = f"https://download.geofabrik.de/{source_name}"
        download(source_url + ".md5", sources / (source_name + ".md5"))
        expected = (sources / (source_name + ".md5")).read_text().split()[0]
        if not re.fullmatch("[a-fA-F0-9]{32}", expected):
            raise ValueError("Invalid Geofabrik checksum response")
        download(source_url, sources / source_name, resume=True)
        if digest_file(sources / source_name, "md5") != expected.lower():
            raise ValueError(f"PBF checksum mismatch; remove only {sources / source_name} and retry")
        for name, url in AUXILIARY_URLS.items():
            destination = sources / name
            if not destination.exists() and options.reuse_sources:
                shutil.copyfile(options.reuse_sources / name, destination)
            download(url, destination)
            if base and digest_file(destination) != base["inputs"]["files"][name]["sha256"]:
                raise ValueError(f"Auxiliary file {name} differs from base. Restore its original bytes with --reuse-sources; "
                                 "updating auxiliary data requires a full new release")
            if name.endswith(".zip"):
                with zipfile.ZipFile(destination) as archive:
                    if archive.testzip() is not None:
                        raise ValueError(f"Corrupt auxiliary ZIP: {name}")
        urls = {source_name: source_url, source_name + ".md5": source_url + ".md5", **AUXILIARY_URLS}
        locked = {"release": plan["release"], "files": {
            name: {"url": url, "bytes": (sources / name).stat().st_size, "sha256": digest_file(sources / name),
                   "key": f"sources/{plan['release']}/{name}"} for name, url in urls.items()}}
        write_json(workspace / "inputs.json", locked)
    coverage = coverage_packages(sources / "russia.poly")
    compatibility = fingerprint({"engine": plan["engine"], "layout": LAYOUT,
                                  "auxiliary": {name: locked["files"][name]["sha256"] for name in AUXILIARY_URLS}})
    if base and (base["compatibility"] != compatibility or base["coverage"] != coverage):
        raise ValueError("Base profile, auxiliary data or coverage differs; partial mixing is forbidden")
    plan.update(coverage=coverage, compatibility=compatibility)
    write_json(workspace / "plan.json", plan)
    prepare_builder(workspace)
    print(f"Prepared {len(coverage)} independent packages + overview. Next: pilot, then build --all.")
