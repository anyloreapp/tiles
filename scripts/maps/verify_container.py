"""Проверка пакетной карты на новом процессе из собранного образа."""

import gzip
import hashlib
import json
from pathlib import Path
import subprocess
import sys
import tempfile
import time
from urllib.request import urlopen

from map_release import validate_catalog
from test_packages import catalog, write_archive
from test_vm_build import building_tile


def prepare_bucket(directory):
    # У точки (0, 0) координаты в правом нижнем тайле совпадают с началом его сетки.
    candidate = catalog(["g5-16-16"])
    package = candidate["packages"]["g5-16-16"]
    archive = directory / "packages/old/g5-16-16.pmtiles"
    archive.parent.mkdir(parents=True)
    payload = building_tile()
    write_archive(archive, {(14, 8192, 8192): payload}, package["bounds"])
    package.update(tile_count=1, archive={
        "key": archive.relative_to(directory).as_posix(), "bytes": archive.stat().st_size,
        "sha256": hashlib.sha256(archive.read_bytes()).hexdigest()})
    validate_catalog(candidate)
    contents = json.dumps(candidate).encode()
    (directory / "releases").mkdir()
    (directory / "releases/old.json").write_bytes(contents)
    (directory / "active.json").write_text(json.dumps({
        "release": "old", "catalog_sha256": hashlib.sha256(contents).hexdigest()}))
    return payload


def verify_container(image):
    with tempfile.TemporaryDirectory() as name:
        directory = Path(name)
        payload = prepare_bucket(directory)
        # Контейнер работает от непривилегированного пользователя.
        directory.chmod(0o755)
        container = subprocess.check_output([
            "docker", "run", "--detach", "--read-only", "--publish", "127.0.0.1::8000",
            "--volume", f"{directory}:/data:ro", "--env", "TILE_BUCKET_URL=file:///data",
            "--env", "TILE_ACTIVE_RELEASE_KEY=active.json", "--env", "TILE_PUBLIC_URL=https://example.test/tiles",
            image], text=True).strip()
        try:
            for _ in range(30):
                if subprocess.run(["docker", "exec", container, "/tiles", "-healthcheck"],
                                  capture_output=True).returncode == 0:
                    break
                time.sleep(1)
            else:
                raise RuntimeError("Tiles healthcheck failed")
            address = subprocess.check_output(["docker", "port", container, "8000/tcp"], text=True).strip()

            def fetch(path):
                with urlopen(f"http://{address}{path}", timeout=5) as response:
                    return response.read()

            metadata = json.loads(fetch("/tiles/world"))
            template = "https://example.test/tiles/world/old/{z}/{x}/{y}.mvt"
            if metadata["release"] != "old" or metadata["tiles"] != [template]:
                raise ValueError("Unexpected active release or tile URL")
            if gzip.decompress(fetch("/tiles/world/old/14/8192/8192.mvt")) != payload:
                raise ValueError("Unexpected tile contents")
            nearby = json.loads(fetch("/objects/nearby?release=old&latitude=0&longitude=0&radius=20"))
            if nearby["release"] != "old" or [item["source_key"] for item in nearby["objects"]] != ["osm:way:123"]:
                raise ValueError(f"Unexpected search response: {nearby}")
            print("Package healthcheck, TileJSON, MVT and nearby search passed")
        except Exception:
            subprocess.run(["docker", "logs", container], check=False)
            raise
        finally:
            subprocess.run(["docker", "rm", "--force", container], check=True)


if __name__ == "__main__":
    verify_container(sys.argv[1])
