#!/usr/bin/env bash
# Run independent lifecycle diagnostics in separate Linux cgroups and ext4 volumes.
set -euo pipefail

case "${1:-all}" in
  embedded|managed|all) suite="${1:-all}" ;;
  -h|--help)
    printf '%s\n' 'Usage: lifecycle_scale.sh [embedded|managed|all]' \
      'Set LIFECYCLE_SCALE_OUTPUT to keep results in a chosen parent directory.' \
      'LIFECYCLE_SCALE_IMAGE selects the Linux image used to execute the Go tests.' \
      'LIFECYCLE_SCALE_ARCH selects arm64 or amd64 (default arm64).'
    exit 0
    ;;
  *) printf '%s\n' 'Expected embedded, managed or all' >&2; exit 2 ;;
esac

repo="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd -P)"
cd "$repo"
output_parent="${LIFECYCLE_SCALE_OUTPUT:-${TMPDIR:-/tmp}}"
mkdir -p "$output_parent"
output="$(mktemp -d "$(cd "$output_parent" && pwd -P)/lantern-lifecycle-scale.XXXXXX")"
arch="${LIFECYCLE_SCALE_ARCH:-arm64}"
image="${LIFECYCLE_SCALE_IMAGE:-golang:1.27.4-bookworm}"
case "$arch" in
  arm64|amd64) ;;
  *) printf '%s\n' 'Expected arm64 or amd64' >&2; exit 2 ;;
esac
if ! docker image inspect "$image" >/dev/null 2>&1; then
  docker pull --platform "linux/$arch" "$image"
fi
image_id="$(docker image inspect --format '{{.Id}}' "$image")"
{
  printf 'source=%s\ntree=%s\nlinux_image=%s\narch=%s\n' \
    "$(git rev-parse HEAD)" "$(git rev-parse 'HEAD^{tree}')" "$image_id" "$arch"
  go version
  printf '%s\n' 'Working tree changes (empty for an exact commit build):'
  git status --porcelain
} > "$output/provenance.txt"
printf 'Lifecycle diagnostics in %s\n' "$output"

run_cell() {
  local binary="$1" test_name="$2" cell="$3"
  docker run --rm --platform "linux/$arch" --cpus=2 --memory=768m --memory-swap=768m \
    --mount "type=bind,src=$output,dst=/proof,readonly" \
    --mount type=volume,target=/scale \
    -e TMPDIR=/scale -e LANTERN_TEST_LIFECYCLE_SCALE=1 \
    "$image_id" sh -ec '
      uname -srmo
      printf "cpu.max="; cat /sys/fs/cgroup/cpu.max
      printf "memory.max="; cat /sys/fs/cgroup/memory.max
      printf "memory.swap.max="; cat /sys/fs/cgroup/memory.swap.max
      findmnt --target /scale --noheadings --output FSTYPE,MAJ:MIN
      "/proof/$1" -test.run "^$2$/^$3$" -test.v -test.count=1 -test.timeout=10m
    ' sh "$binary" "$test_name" "$cell" 2>&1 | tee "$output/$cell.log"
}

if [[ "$suite" == embedded || "$suite" == all ]]; then
  CGO_ENABLED=0 GOOS=linux GOARCH="$arch" go test -c -o "$output/embedded.test" ./server/internal/dataruntime
  for cell in receipt-16 receipt-2048 origin-128 origin-1024; do
    run_cell embedded.test TestEmbeddedFixedBudgetLifecycleScale "$cell"
  done
fi
if [[ "$suite" == managed || "$suite" == all ]]; then
  CGO_ENABLED=0 GOOS=linux GOARCH="$arch" go test -c -o "$output/managed.test" ./tests/integration
  for cell in graph-16 graph-1024 source-16 source-1024 vertex-d4-16 vertex-d4-1024; do
    run_cell managed.test TestManagedReceiptLifecycleScale_RealConnectWire "$cell"
  done
fi
