#!/usr/bin/env bash
set -euo pipefail

# Run on the new Ubuntu 24.04 x86_64 VM, not on the application server.
source /etc/os-release
[[ "$ID" == ubuntu && "$VERSION_ID" == 24.04 && "$(uname -m)" == x86_64 ]] || {
  echo 'This bootstrap supports Ubuntu 24.04 x86_64.' >&2; exit 1;
}
[[ "$EUID" == 0 ]] || { echo 'Run with sudo bash bootstrap-vm.sh' >&2; exit 1; }
apt-get update
DEBIAN_FRONTEND=noninteractive apt-get install -y \
  ca-certificates curl git docker.io python3 python3-venv python3-botocore tmux unzip groff less
systemctl enable --now docker

download_directory="$(mktemp -d /tmp/anylore-map-tools.XXXXXX)"
trap '[[ "$download_directory" == /tmp/anylore-map-tools.* ]] && rm -rf -- "$download_directory"' EXIT
curl --fail --location --retry 5 --output "$download_directory/pmtiles.tar.gz" \
  https://github.com/protomaps/go-pmtiles/releases/download/v1.31.2/go-pmtiles_1.31.2_Linux_x86_64.tar.gz
printf '%s  %s\n' \
  3ed7dbf4ec2e6dfe5e25b6f70d1ffc932729f93c86db353bf514dd71010a312f \
  "$download_directory/pmtiles.tar.gz" | sha256sum --check --status
tar -xzf "$download_directory/pmtiles.tar.gz" -C "$download_directory" pmtiles
install -m 0755 "$download_directory/pmtiles" /usr/local/bin/pmtiles

# Ubuntu 24.04 does not ship awscli in its standard apt repositories.
curl --fail --location --retry 5 --output "$download_directory/awscliv2.zip" \
  https://awscli.amazonaws.com/awscli-exe-linux-x86_64-2.39.7.zip
printf '%s  %s\n' \
  707a900fde102f486d92e79f979493c747f475b9e2b94f2a42687d5d95129fb7 \
  "$download_directory/awscliv2.zip" | sha256sum --check --status
unzip -q "$download_directory/awscliv2.zip" -d "$download_directory"
if [[ -d /usr/local/aws-cli ]]; then
  "$download_directory/aws/install" --update
else
  "$download_directory/aws/install"
fi
script_directory="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
python3 -m venv "$script_directory/.venv"
"$script_directory/.venv/bin/pip" install --require-hashes --only-binary=:all: -r "$script_directory/requirements-vm.txt"
echo 'Ready. Run the builder in tmux with sudo (Docker access), as documented in VM_BUILD.md.'
