"""Shared IO, resource monitoring and S3 operations for the map builder."""
from contextlib import contextmanager
import base64
from functools import lru_cache
import hashlib
import json
import os
from pathlib import Path
import platform
import re
import shutil
import subprocess
import tempfile
import time
import uuid

GIBIBYTE = 1024 ** 3
LOCK_KEY = "locks/publication.json"

@contextmanager
def publication_lock(options):
    grant = os.environ.get("ANYLORE_PUBLISH_GRANT")
    owner = read_json(Path(grant))["lock"]["owner"] if grant else uuid.uuid4().hex
    body = owner.encode("ascii")
    digest = hashlib.md5(body, usedforsecurity=False)
    with tempfile.TemporaryDirectory() as directory:
        path = Path(directory) / "owner"
        path.write_bytes(body)
        key = ["--bucket", options.bucket, "--key", LOCK_KEY]
        result = aws_command(options, ["s3api", "put-object", *key, "--if-none-match", "*",
                             "--content-md5", base64.b64encode(digest.digest()).decode(), "--body", str(path)],
                             capture_output=True, text=True)
        if result.returncode:
            raise ValueError(f"Could not acquire {LOCK_KEY} ({owner}): {result.stderr.strip()}")
        try:
            yield
        finally:
            aws_command(options, ["s3api", "delete-object", *key, "--if-match", f'"{digest.hexdigest()}"'],
                        stdout=subprocess.DEVNULL).check_returncode()

def digest_file(path, algorithm="sha256"):
    digest = hashlib.new(algorithm)
    with path.open("rb") as source:
        for block in iter(lambda: source.read(8 * 1024 * 1024), b""):
            digest.update(block)
    return digest.hexdigest()

def write_json(path, value):
    temporary = path.with_name(path.name + ".partial")
    temporary.write_text(json.dumps(value, indent=2, ensure_ascii=False) + "\n")
    temporary.replace(path)

def read_json(path):
    return json.loads(path.read_text())

def run(arguments, **options):
    return subprocess.run([str(value) for value in arguments], check=True, **options)

def download(url, destination, resume=False):
    if destination.exists():
        return
    temporary = destination.with_name(destination.name + ".partial")
    arguments = ["curl", "--fail", "--location", "--retry", "5", "--connect-timeout", "30",
                 "--speed-limit", "1024", "--speed-time", "120", "--output", str(temporary)]
    if resume:
        arguments += ["--continue-at", "-"]
    require_space(destination.parent, 5)
    with subprocess.Popen(arguments + [url]) as process:
        try:
            while process.poll() is None:
                require_space(destination.parent, 5)
                try:
                    process.wait(timeout=1)
                except subprocess.TimeoutExpired:
                    pass
            if process.returncode:
                raise subprocess.CalledProcessError(process.returncode, arguments)
        finally:
            if process.poll() is None:
                process.kill()
    temporary.replace(destination)

@lru_cache(maxsize=1)
def distribution_drive():
    command = r"""$ErrorActionPreference='Stop'
$entry = Get-ChildItem HKCU:\Software\Microsoft\Windows\CurrentVersion\Lxss | Get-ItemProperty |
    Where-Object DistributionName -eq $args[0]
if (@($entry).Count -ne 1) { throw 'WSL backing volume unknown' }
$base = [Environment]::ExpandEnvironmentVariables($entry.BasePath) -replace '^\\\\\?\\',''
([IO.Path]::GetPathRoot($base)).Substring(0,1)"""
    distro = os.environ.get("WSL_DISTRO_NAME", "")
    if not re.fullmatch(r"[A-Za-z0-9_.-]+", distro):
        raise ValueError("Cannot identify WSL distribution for physical disk check")
    powershell = shutil.which("powershell.exe") or "/mnt/c/Windows/System32/WindowsPowerShell/v1.0/powershell.exe"
    drive = subprocess.check_output([powershell, "-NoProfile", "-NonInteractive", "-Command",
                                     "& { " + command + " } '" + distro + "'"], text=True, timeout=15).strip()
    if not re.fullmatch("[A-Za-z]", drive):
        raise ValueError("Cannot identify Windows volume backing WSL")
    return drive.lower()


def free_space(workspace):
    available = shutil.disk_usage(workspace).free
    if "microsoft" in platform.release().lower():
        # Compare devices so a bind mount of a Windows drive under /srv also
        # uses that drive's capacity. The distribution root lives in a VHD.
        if os.stat(workspace).st_dev == os.stat("/").st_dev:
            backing = Path("/mnt") / distribution_drive()
            if not backing.is_mount():
                raise ValueError(f"Cannot measure free space on the WSL backing volume at {backing}")
            available = min(available, shutil.disk_usage(backing).free)
    return available


def require_space(workspace, minimum_gibibytes):
    available = free_space(workspace) / GIBIBYTE
    if available < minimum_gibibytes:
        raise ValueError(f"Need {minimum_gibibytes} GiB free; only {available:.1f} GiB at {workspace}")

def clear_scratch(workspace, mode):
    scratch = workspace / "work" / mode
    # Only the builder's named scratch directory is disposable. Refuse redirected paths.
    if (workspace / "work").is_symlink() or scratch.is_symlink() or scratch.resolve() != scratch:
        raise ValueError("Refusing to clear a redirected scratch directory")
    if scratch.exists():
        shutil.rmtree(scratch)
    scratch.mkdir(parents=True)
    return scratch

def monitor_build(command, workspace, log_path, resource_path, container_name):
    started = time.monotonic()
    minimum_free = free_space(workspace)
    with log_path.open("w") as log, resource_path.open("w") as resources:
        process = subprocess.Popen(command, stdout=log, stderr=subprocess.STDOUT)
        try:
            while process.poll() is None:
                available = free_space(workspace)
                minimum_free = min(minimum_free, available)
                if available < 5 * GIBIBYTE:
                    raise ValueError("Less than 5 GiB free; stopping builder before disk exhaustion")
                statistics = subprocess.run(
                    ["docker", "stats", "--no-stream", "--format", "{{json .}}", container_name],
                    capture_output=True, text=True, timeout=15)
                resources.write(json.dumps({"elapsed_seconds": round(time.monotonic() - started),
                                            "free_bytes": available, "docker_stats": statistics.stdout.strip()}) + "\n")
                resources.flush()
                print(f"Building: {round(time.monotonic() - started)}s, {available / GIBIBYTE:.1f} GiB free; log: {log_path}", flush=True)
                for _ in range(20):
                    if process.poll() is not None:
                        break
                    time.sleep(1)
            if process.returncode:
                raise ValueError(f"Planetiler exited {process.returncode}. Inspect {log_path}; rerun build after fixing the cause")
        finally:
            if process.poll() is None:
                subprocess.run(["docker", "stop", "--time", "20", container_name],
                               stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL, timeout=30)
                process.wait(timeout=30)
    return {"elapsed_seconds": round(time.monotonic() - started), "minimum_free_bytes": minimum_free}

def aws_command(options, arguments, *, background=False, **keywords):
    command = ["aws", "--no-cli-pager", "--region", options.region]
    if options.endpoint:
        command += ["--endpoint-url", options.endpoint]
    environment = {**os.environ, "AWS_PAGER": "", "AWS_RETRY_MODE": "standard", "AWS_MAX_ATTEMPTS": "5",
                   "AWS_REQUEST_CHECKSUM_CALCULATION": "when_required",
                   "AWS_RESPONSE_CHECKSUM_VALIDATION": "when_required"}
    executor = subprocess.Popen if background else subprocess.run
    return executor(command + arguments, env=environment, **keywords)

def remote_head(options, key):
    response = aws_command(options, ["s3api", "head-object", "--bucket", options.bucket,
                                     "--key", key, "--output", "json"], capture_output=True, text=True)
    if response.returncode == 0:
        attributes = json.loads(response.stdout)
        # S3-compatible providers can return HTTP metadata names as Title-Case.
        attributes["Metadata"] = {name.lower(): value for name, value in attributes.get("Metadata", {}).items()}
        return attributes
    # Never treat permission, networking or endpoint errors as "object absent".
    if re.search(r"\((404|NoSuchKey|NotFound)\)", response.stderr):
        return None
    raise ValueError(f"Cannot check S3 object {key}: {response.stderr.strip()}")

def upload_file(options, path, key):
    checksum = digest_file(path)
    existing = remote_head(options, key)
    if existing is not None:
        if existing.get("Metadata", {}).get("sha256") != checksum or existing["ContentLength"] != path.stat().st_size:
            raise ValueError(f"S3 object differs; refusing overwrite: {key}")
    else:
        response = aws_command(options, ["s3", "cp", str(path), f"s3://{options.bucket}/{key}",
                                        "--only-show-errors", "--no-progress", "--metadata", f"sha256={checksum}"])
        response.check_returncode()
    verified = remote_head(options, key)
    if not verified or verified.get("Metadata", {}).get("sha256") != checksum or verified["ContentLength"] != path.stat().st_size:
        raise ValueError(f"S3 size/checksum metadata verification failed: {key}")
