#!/bin/sh
# pip install flyke then puts the flyke CLI on the PATH on Linux and macOS.
#
#   make ui && scripts/build-wheels.sh
#
# Options (environment variables):
#   FLYKE_VERSION=0.1.0   version printed by flyke --version (default: derived from sdk/pyproject.toml)
#   OUT=dist/python             output directory
set -eu

cd "$(dirname "$0")/.."
root="$(pwd)"
out="${OUT:-dist/python}"
case "$out" in /*) ;; *) out="$root/$out" ;; esac

[ -f ui/dist/app/index.html ] || { echo "build-wheels: run 'make ui' first (the dashboard is embedded in the CLI)" >&2; exit 1; }

py_version="$(sed -n 's/^version = "\(.*\)"$/\1/p' sdk/pyproject.toml)"
# 0.1.0.dev0 (PEP 440) -> 0.1.0-dev.0 (the tag format used by GitHub releases and install.sh)
version="${FLYKE_VERSION:-$(echo "$py_version" | sed -E 's/\.?(dev|a|b|rc)([0-9]+)$/-\1.\2/')}"

stage="$(mktemp -d)"
trap 'rm -rf "$stage"' EXIT
rm -rf "$out"
mkdir -p "$out"

# Go target -> wheel platform tag(s). The binaries are static (CGO_ENABLED=0), so the Linux
# wheels work on glibc and musl distributions. Go 1.26 needs macOS 12 or newer.
targets="
linux   amd64 manylinux_2_17_x86_64.manylinux2014_x86_64.musllinux_1_1_x86_64
linux   arm64 manylinux_2_17_aarch64.manylinux2014_aarch64.musllinux_1_1_aarch64
darwin  amd64 macosx_12_0_x86_64
darwin  arm64 macosx_12_0_arm64
"

echo "$targets" | while read -r goos goarch platform; do
  [ -n "$goos" ] || continue
  bin="$stage/flyke_${goos}_${goarch}"
  echo "==> flyke $version $goos/$goarch ($platform)"
  (cd cli && CGO_ENABLED=0 GOOS="$goos" GOARCH="$goarch" go build -trimpath \
    -ldflags "-s -w -X github.com/flyke-org/flyke/cli/internal/cmd.Version=$version -X github.com/flyke-org/flyke/flyke/server.Version=$version" \
    -o "$bin" ./cmd/flyke)
  FLYKE_CLI_BINARY="$bin" FLYKE_WHEEL_PLATFORM="$platform" \
    uv build --quiet --wheel --out-dir "$out" sdk
done

echo "==> pure-Python wheel and sdist"
uv build --quiet --out-dir "$out" sdk

ls -l "$out"
