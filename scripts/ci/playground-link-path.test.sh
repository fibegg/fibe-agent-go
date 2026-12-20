#!/bin/sh
# Cross-repository regression. Pass a locally built Linux CLI for the Docker
# engine's architecture and a task-owned artifact directory. No live API needed.
set -eu
if [ "$#" -ne 2 ]; then
  echo "Usage: $0 /absolute/path/to/linux/fibe /absolute/artifact/directory" >&2
  exit 2
fi
cli_binary=$1
output_dir=$2
test -x "$cli_binary"
mkdir -p "$output_dir"
output_dir=$(cd "$output_dir" && pwd)
repo_dir=$(cd "$(dirname "$0")/../.." && pwd)
cp "$cli_binary" "$output_dir/fibe"
chmod +x "$output_dir/fibe"
docker_arch=$(docker info --format '{{.Architecture}}' 2>/dev/null || uname -m)
case "$docker_arch" in
  x86_64|amd64) go_arch=amd64 ;;
  aarch64|arm64) go_arch=arm64 ;;
  *) echo "Unsupported Docker architecture: $docker_arch" >&2; exit 1 ;;
esac
cd "$repo_dir"
CGO_ENABLED=0 GOOS=linux GOARCH="$go_arch" go build -trimpath -ldflags="-s -w" -o "$output_dir/fixture" ./cmd/playground-link-fixture
docker run --rm --network none --read-only \
  --tmpfs /app:rw,mode=755 --tmpfs /host:rw,mode=755 --tmpfs /tmp:rw,mode=1777 \
  --mount "type=bind,source=$output_dir,target=/contract,readonly" \
  --env NODE_ENV=production --env PATH=/contract:/usr/local/bin:/usr/bin:/bin \
  --workdir /app node:24-slim /contract/fixture
