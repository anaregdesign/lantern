#!/usr/bin/env bash
# Resolve the measured host's performance thresholds before starting traffic.
set -euo pipefail
scenario="${1:?scenario file required}"
format="${2:?expected yaml or json}"
[[ "$format" == yaml || "$format" == json ]]

profile=apple_m3_max_docker_4cpu
expression='.'
if [[ "${LANTERN_BENCH_CPUSET:-}" == 0-3 && "$(uname -s)" == Darwin &&
      "$(uname -m)" == arm64 && "$(sysctl -n machdep.cpu.brand_string)" == "Apple M3 Max" &&
      "$(yq ".perf_profiles.$profile != null" "$scenario")" == true ]]; then
  # The generator runs natively. Three replicas share four Docker CPUs
  # within the measured 16-vCPU, 8-GiB VM.
  host="$(docker info --format '{{.OperatingSystem}}|{{.OSType}}|{{.Architecture}}|{{.NCPU}}|{{.MemTotal}}')"
  if [[ "$host" =~ ^Docker\ Desktop\|linux\|aarch64\|16\|([0-9]+)$ ]] &&
     (( BASH_REMATCH[1] >= 7 * 1024**3 && BASH_REMATCH[1] <= 8 * 1024**3 )); then
    expression=".perf_gate *= .perf_profiles.$profile | .perf_profile = \"$profile\""
  fi
fi
yq -o="$format" "$expression | del(.perf_profiles)" "$scenario"
