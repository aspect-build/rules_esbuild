#!/usr/bin/env bash
set -euo pipefail

[[ $# == 1 && $1 == /* && -x $1 ]] || {
  printf 'Usage: bash %s /absolute/path/to/patched-bazel\n' "$0" >&2
  exit 2
}
[[ $(uname -sm) == 'Darwin arm64' ]] || { echo 'Requires macOS arm64.' >&2; exit 1; }
command -v jq >/dev/null || { echo 'Requires jq for action verification.' >&2; exit 1; }

bazel=$1
workspace=$(cd "$(dirname "$0")/../.." && pwd -P)
session=$(mktemp -d "${TMPDIR:-/private/tmp}/esbuild-clone-inputs.XXXXXXXX")
mkdir -p "$session/results"
trap 'printf "Session retained: %s\n" "$session" >&2' EXIT
die() { printf 'FAIL: %s\n' "$*" >&2; exit 1; }
sha() { shasum -a 256 "$1" | cut -d ' ' -f 1; }
bazel_sha=$(sha "$bazel")
printf '%s  %s\n' "$bazel_sha" "$bazel" >"$session/results/bazel.sha256"

for arm in stock clone; do
  base="$session/$arm-ob"
  profile="$session/results/$arm.profile.gz"
  log="$session/results/$arm.log"
  flags=()
  [[ $arm == stock ]] || flags+=(--experimental_darwin_sandbox_clone_inputs)
  if ! (cd "$workspace" && "$bazel" --output_base="$base" build //examples:lib \
    --lockfile_mode=off --jobs=4 --color=no --curses=no \
    --experimental_convenience_symlinks=ignore --spawn_strategy=darwin-sandbox \
    --disk_cache= --remote_cache= --remote_executor= \
    --profile="$profile" "${flags[@]}" >"$log" 2>&1); then
    die "Stock esbuild build failed in $arm arm: $log"
  fi
  [[ -s $profile ]] || die "Missing $arm profile"
  gzip -dc "$profile" | jq -e '[.traceEvents[] | select(.cat == "action processing" and (.name | endswith(" [esbuild]")))] | length == 1' \
    >/dev/null || die "Expected one esbuild action in $arm: $profile"
  output="$base/execroot/_main/bazel-out/darwin_arm64-fastbuild/bin/examples"
  for file in lib.js lib.js.map lib_metadata.json; do
    [[ -f $output/$file ]] || die "Missing $arm output: $output/$file"
    cp "$output/$file" "$session/results/$arm-$file"
  done
  repo="$base/external/+esbuild+esbuild_darwin-arm64"
  for file in launcher.js plugins/bazel-sandbox.js; do
    [[ -f $repo/$file && ! -L $repo/$file ]] || die "Host-facing generated tool: $repo/$file"
  done
  [[ $(sha "$bazel") == "$bazel_sha" ]] || die 'Bazel binary changed during comparison'
done

for file in lib.js lib.js.map lib_metadata.json; do
  cmp -s "$session/results/stock-$file" "$session/results/clone-$file" ||
    die "Stock esbuild output differs under cloned inputs: $file"
done
printf 'Stock rules_esbuild outputs and plugin/tool files passed clone containment parity.\n'
printf 'Bazel SHA256: %s\nResults: %s\n' "$bazel_sha" "$session/results"
