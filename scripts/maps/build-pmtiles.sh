#!/usr/bin/env bash
set -euo pipefail

# Rebuild into a new file. Never replace the active local archive or S3 object here.
region="${1:-}"
case "$region" in
  siberia)
    source_name=siberian-fed-district-260928.osm.pbf
    expected_checksum=0fae2cfd78dc20d72a088257b3b02034
    ;;
  *)
    echo 'Usage: build-pmtiles.sh siberia' >&2
    exit 2
    ;;
esac

project_directory="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
data_directory="$project_directory/.local-map-data"
source_path="$data_directory/sources/$source_name"
source_checkout="$data_directory/planetiler-v0.10.2"
staging_path="$data_directory/work/${region}-objects.pmtiles"
output_path="$project_directory/data/${region}-next.pmtiles"

if [[ ! -f "$source_path" ]]; then
  echo "Missing source: $source_path" >&2
  exit 1
fi
printf '%s  %s\n' "$expected_checksum" "$source_path" | md5sum --check --status
if [[ -e "$staging_path" || -e "$output_path" ]]; then
  echo 'Staging or next PMTiles archive exists; refusing to overwrite it.' >&2
  exit 1
fi

mkdir -p "$data_directory/work" "$project_directory/data"
bash "$project_directory/scripts/maps/prepare-planetiler.sh" "$source_checkout"
image_reference="$(cat "$source_checkout/.anylore-image")"

docker run --rm --entrypoint /bin/sh \
  -e JAVA_TOOL_OPTIONS=-Xmx4g \
  -v "$data_directory:/data" \
  "$image_reference" \
  -c 'exec java -cp "/data/planetiler-v0.10.2/.anylore-classes:$(cat /app/jib-classpath-file)" com.onthegomap.planetiler.Main "$@"' \
  planetiler \
  --download \
  "--osm-path=/data/sources/$source_name" \
  --download-dir=/data/sources \
  "--output=/data/work/${region}-objects.pmtiles" \
  "--tmpdir=/data/work/${region}-objects" \
  --threads=6 \
  --building-merge-z13=false

mv -T "$staging_path" "$output_path"
echo "Built $output_path; validate it before deployment."
