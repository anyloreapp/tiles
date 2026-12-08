"""Stage a verified file-bucket mirror and check the public editor tile path."""

import concurrent.futures
import gzip
import hashlib
import json
import os
from pathlib import Path
import subprocess
import tempfile
import time
from urllib.parse import unquote, urlparse

from pmtiles.reader import Reader, all_tiles
from map_build_common import GIBIBYTE, aws_command, digest_file, require_space
from map_grid import owner
from map_release import catalog_key
from package_archive import open_archive
from validate_archive import tile_coordinates


def running_mirror(project):
    """Resolve the live Compose bind mount, including root compose.yaml and .env overrides."""
    candidates = [project / "compose.yml", project.parent / "compose.yaml", project.parent / "compose.yml"]
    containers = []
    for compose_file in candidates:
        if not compose_file.is_file():
            continue
        try:
            service = subprocess.run(["docker", "compose", "-f", str(compose_file), "ps", "-q", "tiles"],
                                     cwd=compose_file.parent, capture_output=True, text=True, timeout=15)
        except FileNotFoundError:
            return None
        if service.returncode == 0 and service.stdout.strip():
            containers = service.stdout.split()
            break
    if not containers:
        return None
    paths = set()
    for identifier in containers:
        template = ('{{range .Config.Env}}{{if eq (index (split . "=") 0) "TILE_BUCKET_URL"}}{{println .}}{{end}}{{end}}'
                    '{{json .Mounts}}')
        output = subprocess.check_output(["docker", "inspect", "--format", template, identifier], text=True, timeout=15)
        url, mounts = output.strip().split("\n", 1)
        bucket = urlparse(url.removeprefix("TILE_BUCKET_URL="))
        if bucket.scheme != "file":
            paths.add(None)
            continue
        directory = Path(unquote(bucket.path))
        for mount in sorted(json.loads(mounts), key=lambda item: len(item["Destination"]), reverse=True):
            dest = Path(mount["Destination"])
            if mount["Type"] == "bind" and directory.is_relative_to(dest):
                paths.add(Path(mount["Source"]) / directory.relative_to(dest))
                break
        else:
            raise ValueError("Cannot resolve the file bucket mounted by the running tiles service")
    if len(paths) != 1:
        raise ValueError("Serving replicas have different storage; synchronize each mirror before activation")
    return paths.pop()


def mirror_path(root, key):
    target = root / key
    if target.resolve() != target or not target.is_relative_to(root):
        raise ValueError(f"Unexpected mirror path: {key}")
    target.parent.mkdir(parents=True, exist_ok=True)
    return target


def atomic_copy(path, contents):
    descriptor, name = tempfile.mkstemp(dir=path.parent)
    scratch = Path(name)
    try:
        with os.fdopen(descriptor, "wb") as temporary:
            temporary.write(contents)
            temporary.flush()
            os.fsync(temporary.fileno())
        scratch.chmod(0o644)
        scratch.replace(path)
    finally:
        scratch.unlink(missing_ok=True)


def matches_archive(path, archive):
    return path.is_file() and path.stat().st_size == archive["bytes"] and digest_file(path) == archive["sha256"]


def receive_archive(response, target, archive, reserve):
    scratch = target.with_suffix(target.suffix + ".partial")
    digest = hashlib.sha256()
    try:
        scratch.unlink(missing_ok=True)
        with scratch.open("xb") as output:
            while chunk := response.stdout.read(8 * 1024 * 1024):
                if output.tell() + len(chunk) > archive["bytes"]:
                    raise ValueError(f"Transfer exceeds catalog size: {archive['key']}")
                require_space(target.parent, reserve + len(chunk) / GIBIBYTE)
                output.write(chunk)
                digest.update(chunk)
            if response.wait() or output.tell() != archive["bytes"] or digest.hexdigest() != archive["sha256"]:
                raise ValueError(f"Incomplete or changed archive: {archive['key']}")
            output.flush()
            os.fsync(output.fileno())
        scratch.chmod(0o644)
        scratch.replace(target)
    finally:
        if response.poll() is None:
            response.kill()
            response.wait()
        scratch.unlink(missing_ok=True)


def stage_mirror(options, catalog, contents):
    root = options.mirror.resolve(strict=True)
    reserve = options.reserve_gib
    pending = []
    for package in catalog["packages"].values():
        archive = package["archive"]
        if not archive:
            continue
        target = mirror_path(root, archive["key"])
        target.with_suffix(target.suffix + ".partial").unlink(missing_ok=True)
        if matches_archive(target, archive):
            continue
        pending.append((target, archive))
    require_space(root, reserve + (sum(a["bytes"] for _, a in pending) + len(contents)) / GIBIBYTE)
    for index, (target, archive) in enumerate(pending, 1):
        # An interrupted file is private to this invocation. Verified archives
        # stay in place and are skipped when activation is retried.
        with aws_command(options, ["s3", "cp", f"s3://{options.bucket}/{archive['key']}", "-",
                "--only-show-errors", "--no-progress"], background=True, stdout=subprocess.PIPE) as response:
            receive_archive(response, target, archive, reserve)
        print(f"Mirror {index}/{len(pending)}: {target.name}", flush=True)
    atomic_copy(mirror_path(root, catalog_key(catalog["release"])), contents)


def http_bytes(url):
    return subprocess.check_output([os.environ.get("MAP_HTTP_CURL", "curl"), "--silent", "--show-error",
        "--fail", "--retry", "2", "--retry-max-time", "40", "--max-time", "25",
        "--header", "accept-encoding: identity", url])


def uncompress(value):
    return gzip.decompress(value) if value.startswith(b"\x1f\x8b") else value


def expected_tile(options, archive, point):
    if options.mirror:
        with open_archive(options.mirror / archive["key"]) as (reader, _):
            return reader.get(*point)
    with tempfile.TemporaryDirectory() as directory:
        chunk = Path(directory) / "range"
        def read(offset, length):
            aws_command(options, ["s3api", "get-object", "--bucket", options.bucket, "--key", archive["key"],
                        "--range", f"bytes={offset}-{offset + length - 1}", str(chunk)],
                        stdout=subprocess.DEVNULL).check_returncode()
            return chunk.read_bytes()
        return Reader(read).get(*point)


def verify_serving(options, catalog):
    release = catalog["release"]
    studio = (getattr(options, "studio_url", None) or "").strip().rstrip("/")
    deadline = time.monotonic() + options.serving_timeout
    tile_template = None
    while True:
        try:
            tilejson = json.loads(http_bytes(options.tilejson_url))
            tilejson_ready = tilejson.get("release") == release
            if tilejson_ready and studio:
                studio_ready = json.loads(http_bytes(studio + "/metadata")).get("release") == release
                if studio_ready:
                    break
            elif tilejson_ready:
                templates = tilejson.get("tiles") or []
                if isinstance(templates, list) and templates and isinstance(templates[0], str):
                    tile_template = templates[0]
                    break
        except (ValueError, subprocess.CalledProcessError):
            pass
        if time.monotonic() >= deadline:
            target = "Public TileJSON and editor" if studio else "Public TileJSON"
            raise ValueError(f"{target} did not adopt {release}")
        time.sleep(3)

    def tile(point):
        z, x, y = point
        url = f"{studio}/{release}/{z}/{x}/{y}.mvt" if studio else tile_template.format(z=z, x=x, y=y)
        return uncompress(http_bytes(url))

    def sample(package):
        archive = package["archive"]
        if not archive:
            return
        with open_archive(options.mirror / archive["key"]) as (_, read):
            for point, payload in all_tiles(read):
                expected = uncompress(payload)
                if len(expected) > 4:
                    if expected != tile(point):
                        raise ValueError(f"Editor tile differs from {archive['key']} at {point}")
                    return
            raise ValueError(f"No nonempty tile in {archive['key']}")

    archives_checked = 0
    if options.mirror:
        with concurrent.futures.ThreadPoolExecutor(max_workers=3) as pool:
            list(pool.map(sample, catalog["packages"].values()))
        archives_checked = sum(bool(info["archive"]) for info in catalog["packages"].values())
    points = options.probe or [catalog["pilot"]["location"]]
    verified = []
    for longitude, latitude in points:
        zoom = catalog["layout"]["maxzoom"]
        x, y = tile_coordinates(longitude, latitude, zoom)
        package = catalog["packages"].get(owner(zoom, x, y))
        if not package or not package["archive"]:
            raise ValueError(f"Probe outside populated coverage: {longitude},{latitude}")
        actual = tile((zoom, x, y))
        if len(actual) <= 4:
            raise ValueError(f"Empty editor tile at {longitude},{latitude}")
        expected = expected_tile(options, package["archive"], (zoom, x, y))
        if not expected or uncompress(expected) != actual:
            raise ValueError(f"Editor tile differs at {longitude},{latitude}")
        verified.append({"longitude": longitude, "latitude": latitude, "tile": [zoom, x, y],
                         "bytes": len(actual), "sha256": hashlib.sha256(actual).hexdigest()})
        print(f"Editor z{zoom} {longitude},{latitude}: {len(actual)} bytes", flush=True)
    return {"tilejson": options.tilejson_url, "studio": studio or None, "editor": studio or None,
            "archives_sampled": archives_checked, "probes": verified}
