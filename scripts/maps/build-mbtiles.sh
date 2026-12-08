#!/usr/bin/env bash
set -euo pipefail

# Версии входных данных и инструмента закреплены, чтобы игровой индекс и плитки
# можно было воспроизвести из одного и того же снимка OSM.
region="${1:-}"
case "$region" in
  siberia)
    source_name=siberian-fed-district-260928.osm.pbf
    expected_checksum=0fae2cfd78dc20d72a088257b3b02034
    memory_limit=4g
    ;;
  *)
    echo 'Usage: build-mbtiles.sh siberia' >&2
    exit 2
    ;;
esac

project_directory="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
data_directory="$project_directory/.local-map-data"
source_path="$data_directory/sources/$source_name"
staging_path="$data_directory/work/${region}-260928.mbtiles"
output_path="$data_directory/tiles/${region}-260928.mbtiles"

if [[ ! -f "$source_path" ]]; then
  echo "Missing source: $source_path" >&2
  exit 1
fi
if [[ -e "$staging_path" || -e "$output_path" ]]; then
  echo 'Staging or published MBTiles already exists; refusing to overwrite it.' >&2
  exit 1
fi
printf '%s  %s\n' "$expected_checksum" "$source_path" | md5sum --check --status

mkdir -p "$data_directory/sources" "$data_directory/work" "$data_directory/tiles"
docker run --rm \
  -e "JAVA_TOOL_OPTIONS=-Xmx$memory_limit" \
  -v "$data_directory:/data" \
  ghcr.io/onthegomap/planetiler:0.10.2 \
  --download \
  "--osm-path=/data/sources/$source_name" \
  --download-dir=/data/sources \
  "--output=/data/work/${region}-260928.mbtiles" \
  "--tmpdir=/data/work/$region" \
  --threads=6 \
  --building-merge-z13=false

# Готовый MBTiles служит входом для отдельного PMTiles-сервиса.
mv -T "$staging_path" "$output_path"
echo "Built $output_path"
