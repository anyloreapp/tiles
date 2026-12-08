#!/usr/bin/env python3
"""Build independently versioned XYZ packages and assemble seam-checked releases."""

import argparse
import datetime
import fcntl
import os
from pathlib import Path
import re
import shutil
import subprocess
import sys

from map_build_common import clear_scratch, digest_file, monitor_build, read_json, require_space, run, write_json
from map_grid import LAYOUT, RENDER_CONTEXT_TILES, bounds, identifier, tile_rectangle
from map_release import format_conflicts, required_neighbors, seam_conflicts
from map_sources import load_plan, prepare, prepare_builder, verify_inputs
from package_archive import compare_reference, cut_package, verify_reference
from publish_packages import assemble, candidate_packages, package_directory, read_receipt, upload, validate_bucket
from validate_archive import tile_coordinates


def preflight(command, options):
    required = {"prepare": ["curl", "git", "docker", "pmtiles"], "pilot": ["git", "docker", "pmtiles"],
                "build": ["git", "docker", "pmtiles"], "plan": [], "assemble": [], "upload": ["aws"]}[command]
    if getattr(options, "bucket", None):
        required.append("aws")
    missing = [program for program in required if shutil.which(program) is None]
    if missing:
        raise ValueError(f"Missing tools: {', '.join(missing)}; run bootstrap-vm.sh")
    if command in ("prepare", "pilot", "build"):
        run(["docker", "info"], stdout=subprocess.DEVNULL)
        version = subprocess.check_output(["pmtiles", "version"], text=True).strip()
        if not re.search(r"\b1\.31\.2\b", version):
            raise ValueError(f"Expected PMTiles CLI 1.31.2: {version}")
        memory = int(Path("/proc/meminfo").read_text().split("MemTotal:")[1].split()[0])
        if memory < 15 * 1024 * 1024:
            raise ValueError("This configuration needs a VM with 16 GiB RAM")


def builder_command(workspace, plan, options, image, container, job, window, minimum, maximum):
    return ["docker", "run", "--rm", "--name", container, "--network", "none", "--hostname", "localhost",
            "--user", f"{os.getuid()}:{os.getgid()}", "--memory", "14g", "--memory-swap", "14g",
            "--cpus", str(options.threads), "--entrypoint", "/bin/sh", "-e",
            f"JAVA_TOOL_OPTIONS=-Xmx{options.heap_gib}g -XX:MaxDirectMemorySize=8g",
            "-v", f"{workspace}:/data", image, "-c",
            'exec java -cp "/data/planetiler-v0.10.2/.anylore-classes:$(cat /app/jib-classpath-file)" '
            'com.onthegomap.planetiler.Main "$@"', "planetiler",
            f"--osm-path=/data/sources/{plan['source_name']}", "--download-dir=/data/sources",
            f"--output=/data/work/{job}/output.pmtiles", f"--tmpdir=/data/work/{job}/temporary",
            "--bounds=" + ",".join(map(str, window)), f"--minzoom={minimum}", f"--maxzoom={maximum}",
            "--render-maxzoom=14", "--nodemap-type=sortedtable", "--storage=mmap", "--compress-temp=true",
            "--building-merge-z13=false", "--download=false", "--download-osm-tile-weights=false",
            "--fetch-wikidata=false", "--use-wikidata=false", "--color=false", f"--threads={options.threads}",
            "--nodemap-storage=direct"]


def render(workspace, plan, options, image, job, window, minimum, maximum, directory):
    container = f"anylore-map-{plan['release']}-{job}"
    if subprocess.run(["docker", "inspect", container], capture_output=True).returncode == 0:
        raise ValueError(f"Container {container} still exists; inspect/stop it before retrying")
    scratch = clear_scratch(workspace, job)
    require_space(workspace, 30)
    command = builder_command(workspace, plan, options, image, container, job, window, minimum, maximum)
    timestamp = datetime.datetime.now().strftime("%Y%m%dT%H%M%S")
    measurement = monitor_build(command, workspace, directory / f"{job}-{timestamp}.log",
                                directory / f"{job}-{timestamp}-resources.jsonl", container)
    result = directory / f"{job}-render.pmtiles"
    (scratch / "output.pmtiles").replace(result)
    clear_scratch(workspace, job)
    return result, {"command": command, "resources": measurement}


def pilot(workspace, options):
    if (workspace / "published.json").exists():
        raise ValueError("Release already published; use a new workspace")
    plan = load_plan(workspace)
    locked = verify_inputs(workspace, plan)
    image = prepare_builder(workspace)
    directory = workspace / "results" / "pilot"
    directory.mkdir(parents=True, exist_ok=True)
    layout = {"grid_zoom": 12, "detail_minzoom": 12, "maxzoom": 14, "guard_tiles": LAYOUT["guard_tiles"]}
    if not -179 <= options.longitude <= 179 or not -80 <= options.latitude <= 80:
        raise ValueError("Choose an inland populated pilot location, away from the world edge")
    column, row = tile_coordinates(options.longitude, options.latitude, 12)
    packages = [identifier(12, column + horizontal, row + vertical) for horizontal in (0, 1) for vertical in (0, 1)]
    receipts, package_paths = {}, {}
    reference, _ = continuous_reference(workspace, plan, options, image)
    for package in packages:
        destination = directory / f"{package}.pmtiles"
        receipts[package] = cut_package([reference], destination, package, packages, layout, continuous=True)
        package_paths[package] = destination
    compared = compare_reference([reference], package_paths, layout)
    conflicts = seam_conflicts(receipts, packages)
    if conflicts:
        raise ValueError("Pilot boundary mismatch: " + format_conflicts(conflicts))
    objects = sum(counts.get("building", 0) + counts.get("poi", 0) for receipt in receipts.values()
                  for counts in receipt["samples"].get(14, []))
    if objects == 0:
        raise ValueError("Pilot contains no sampled buildings/POI; choose a populated location")
    write_json(directory / "passed.json", {"compatibility": plan["compatibility"], "engine": plan["engine"],
        "source_sha256": locked["files"][plan["source_name"]]["sha256"], "compared_tiles": compared,
        "packages": packages, "sampled_objects": objects, "location": [options.longitude, options.latitude]})
    print(f"Pilot passed: {compared} tiles compared to continuous reference, all 6 neighboring pairs agree.")


def finish_package(workspace, plan, image, package, rendered, attempts, *, continuous=False):
    directory = package_directory(workspace, package)
    directory.mkdir(parents=True, exist_ok=True)
    archive = directory / f"{package}.pmtiles"
    information = cut_package(rendered, archive, package, plan["coverage"], LAYOUT, continuous=continuous)
    receipt = {**information, "package": package, "revision": plan["release"], "snapshot_date": plan["snapshot_date"],
               "compatibility": plan["compatibility"], "archive": None, "builder_image": image}
    if archive.exists():
        receipt["archive"] = {"key": f"packages/{plan['release']}/{package}.pmtiles",
                              "bytes": archive.stat().st_size, "sha256": digest_file(archive)}
    write_json(directory / "attempts.json", attempts)
    write_json(directory / "package.json", receipt)
    (workspace / "catalog.json").unlink(missing_ok=True)
    return receipt


def continuous_reference(workspace, plan, options, image):
    """Use one feature-processing pass for both sides of every detail seam."""
    directory = workspace / "results" / "continuous-reference"
    directory.mkdir(parents=True, exist_ok=True)
    reference = directory / "continuous-russia-reference-render.pmtiles"
    receipt_path = directory / "reference.json"
    if receipt_path.exists():
        receipt = read_json(receipt_path)
        if (not reference.is_file() or receipt["bytes"] != reference.stat().st_size
                or receipt["release"] != plan["release"]):
            raise ValueError("Continuous reference does not match its receipt")
        return reference, receipt["attempt"]
    minimum, maximum = LAYOUT["detail_minzoom"], LAYOUT["maxzoom"]
    rectangles = [tile_rectangle(package, minimum) for package in plan["coverage"]]
    padding = LAYOUT["guard_tiles"] + RENDER_CONTEXT_TILES
    top = max(0, min(rectangle[1] for rectangle in rectangles) - padding)
    bottom = min(1 << minimum, max(rectangle[3] for rectangle in rectangles) + padding)
    window = bounds((0, top, 1 << minimum, bottom), minimum)
    reference, attempt = render(workspace, plan, options, image, "continuous-russia-reference",
                                window, minimum, maximum, directory)
    verify_reference(reference)
    write_json(receipt_path, {"release": plan["release"], "bytes": reference.stat().st_size, "attempt": attempt})
    return reference, attempt


def build_receipts(workspace, plan, options, image, pending):
    reference = None
    for package in pending:
        receipt = read_receipt(workspace, plan, package)
        if receipt is not None:
            print(f"Already built: {package}", flush=True)
            yield receipt
        elif package == "overview":
            directory = package_directory(workspace, package)
            directory.mkdir(parents=True, exist_ok=True)
            rendered, attempt = render(workspace, plan, options, image, package,
                                       [-180, -85.0511287798066, 180, 85.0511287798066],
                                       0, LAYOUT["detail_minzoom"] - 1, directory)
            receipt = finish_package(workspace, plan, image, package, [rendered], [attempt])
            rendered.unlink()
            yield receipt
        else:
            if reference is None:
                reference, attempt = continuous_reference(workspace, plan, options, image)
            yield finish_package(workspace, plan, image, package, [reference], [attempt], continuous=True)


def build(workspace, options):
    if (workspace / "published.json").exists():
        raise ValueError("Release already published; use a new workspace")
    plan = load_plan(workspace)
    locked = verify_inputs(workspace, plan)
    report = read_json(workspace / "results" / "pilot" / "passed.json")
    if report["compatibility"] != plan["compatibility"] or report["source_sha256"] != locked["files"][plan["source_name"]]["sha256"]:
        raise ValueError("Pilot belongs to another source/profile; rerun pilot")
    selected = plan["coverage"] if options.all else options.packages.split(",")
    if set(selected) - (set(plan["coverage"]) | {"overview"}):
        raise ValueError("Unknown package; use plan --at LONGITUDE,LATITUDE or plan --list")
    if options.prune_uploaded and not options.bucket:
        raise ValueError("--prune-uploaded requires --bucket")
    if options.bucket:
        validate_bucket(options)
    image = prepare_builder(workspace)
    pending = ["overview", *sorted(set(selected) - {"overview"})]
    while pending:
        for _ in build_receipts(workspace, plan, options, image, pending):
            pass
        packages, rebuilt = candidate_packages(workspace, plan)
        conflicts = seam_conflicts(packages, plan["coverage"])
        if not conflicts:
            break
        pending = required_neighbors(conflicts, rebuilt)
        if not options.expand_neighbors:
            print("Boundary changed; additionally rebuild: " + ",".join(pending))
            break
        print("Expanding update to neighbors: " + ",".join(pending), flush=True)
    if options.bucket:
        upload(workspace, options)
    else:
        print("Package build completed. Run assemble to validate the complete release.")


def show_plan(workspace, options):
    plan = load_plan(workspace)
    print(f"{plan['release']}: overview z0..7 + {len(plan['coverage'])} packages z8..14, grid z5")
    if options.at:
        longitude, latitude = map(float, options.at.split(","))
        if not -180 <= longitude <= 180 or not -85.0511287 <= latitude <= 85.0511287:
            raise ValueError("Invalid longitude,latitude")
        column, row = tile_coordinates(longitude, latitude, LAYOUT["grid_zoom"])
        package = identifier(LAYOUT["grid_zoom"], column, row)
        print(package + (" (in coverage)" if package in plan["coverage"] else " (outside current coverage)"))
    if options.list:
        print("\n".join(plan["coverage"]))


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--workspace", type=Path, default=Path("/srv/anylore-map-packages"))
    commands = parser.add_subparsers(dest="command", required=True)
    preparation = commands.add_parser("prepare")
    preparation.add_argument("--date", required=True)
    preparation.add_argument("--base", type=Path, help="previous catalog.json for a partial release")
    preparation.add_argument("--reuse-sources", type=Path, help="directory with the base release's auxiliary files")
    listing = commands.add_parser("plan")
    listing.add_argument("--list", action="store_true")
    listing.add_argument("--at", help="LONGITUDE,LATITUDE")
    testing = commands.add_parser("pilot")
    testing.add_argument("--longitude", type=float, default=92.87)
    testing.add_argument("--latitude", type=float, default=56.01)
    building = commands.add_parser("build")
    selection = building.add_mutually_exclusive_group(required=True)
    selection.add_argument("--all", action="store_true")
    selection.add_argument("--packages", help="comma-separated identifiers from plan")
    building.add_argument("--expand-neighbors", action="store_true")
    building.add_argument("--prune-uploaded", action="store_true")
    for command in (testing, building):
        command.add_argument("--threads", type=int, choices=range(1, 9), default=6)
        command.add_argument("--heap-gib", type=int, choices=range(4, 11), default=8)
    commands.add_parser("assemble")
    uploading = commands.add_parser("upload")
    uploading.add_argument("--include-sources", action="store_true")
    for command in (building, uploading):
        command.add_argument("--bucket", required=command is uploading)
        command.add_argument("--endpoint", default="https://storage.yandexcloud.net")
        command.add_argument("--region", default="ru-central1")
    options = parser.parse_args()
    preflight(options.command, options)
    workspace = options.workspace.expanduser().resolve()
    if str(workspace) in ("/", "/srv", "/home", "/tmp"):
        parser.error("Use a dedicated build workspace")
    workspace.mkdir(parents=True, exist_ok=True)
    with (workspace / ".build.lock").open("w") as lock:
        try:
            fcntl.flock(lock, fcntl.LOCK_EX | fcntl.LOCK_NB)
        except BlockingIOError:
            parser.error("Another command is using this workspace")
        {"prepare": prepare, "plan": show_plan, "pilot": pilot, "build": build,
         "assemble": assemble, "upload": upload}[options.command](workspace, options)


if __name__ == "__main__":
    try:
        main()
    except (ValueError, OSError, subprocess.SubprocessError, KeyError) as error:
        print(f"ERROR: {error}", file=sys.stderr)
        sys.exit(1)
    except KeyboardInterrupt:
        print("Interrupted. Completed packages and source downloads are retained.", file=sys.stderr)
        sys.exit(130)
