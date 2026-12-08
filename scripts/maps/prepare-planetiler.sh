#!/usr/bin/env bash
set -euo pipefail

# Shared, pinned compiler/profile setup for the local and VM builders.
checkout_directory="${1:?Usage: prepare-planetiler.sh CHECKOUT_DIRECTORY}"
script_directory="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
profile_patch="$script_directory/openmaptiles-objects.patch"
planetiler_revision=0e5588c4a6e8c29a270a33afe8df62027d889604
profile_revision=91516fdf477915b1a985015811049b9b96c7f87e
image_reference=ghcr.io/onthegomap/planetiler@sha256:cf32202dbc001a9ab4bc11534b642b13de3798179817da8558e567a3d13dd403

if [[ ! -d "$checkout_directory/.git" ]]; then
  git clone --depth 1 --branch v0.10.2 --recurse-submodules --shallow-submodules \
    https://github.com/onthegomap/planetiler.git "$checkout_directory"
fi
[[ "$(git -C "$checkout_directory" rev-parse HEAD)" == "$planetiler_revision" ]]
git -C "$checkout_directory" submodule update --init --recursive --depth 1
[[ "$(git -C "$checkout_directory/planetiler-openmaptiles" rev-parse HEAD)" == "$profile_revision" ]]
if ! git -C "$checkout_directory/planetiler-openmaptiles" apply --reverse --check "$profile_patch" 2>/dev/null; then
  git -C "$checkout_directory/planetiler-openmaptiles" apply --check "$profile_patch"
  git -C "$checkout_directory/planetiler-openmaptiles" apply "$profile_patch"
fi

# Pin the tested 0.10.2 image, including across separate workspaces.
image_lock="$checkout_directory/.anylore-image"
if [[ ! -s "$image_lock" ]]; then
  docker pull "$image_reference"
  printf '%s\n' "$image_reference" > "$image_lock"
fi
[[ "$(cat "$image_lock")" == "$image_reference" ]]
docker image inspect "$image_reference" >/dev/null 2>&1 || docker pull "$image_reference"
docker run --rm --user "$(id -u):$(id -g)" --entrypoint /bin/sh \
  -v "$checkout_directory:/src" "$image_reference" \
  -c 'mkdir -p /src/.anylore-classes && javac -cp "$(cat /app/jib-classpath-file)" -d /src/.anylore-classes /src/planetiler-openmaptiles/src/main/java/org/openmaptiles/OpenMapTilesProfile.java /src/planetiler-openmaptiles/src/main/java/org/openmaptiles/layers/Poi.java'
