#!/usr/bin/env bash
# Builds the release archives and SHA256SUMS into an output directory.
#
#   scripts/build-release.sh v1.2.3 dist
#
# Builds are reproducible: static (CGO_ENABLED=0), -trimpath, no build id,
# and archives with fixed owners, order and timestamps (the commit time), so
# anyone can rebuild a tag and compare checksums.
set -euo pipefail

version=${1:?usage: build-release.sh VERSION [OUTDIR]}
out=${2:-dist}
if ! [[ $version =~ ^v[0-9]+\.[0-9]+\.[0-9]+(-[0-9A-Za-z.-]+)?$ ]]; then
  echo "version must look like v1.2.3 or v1.2.3-rc.1, got: $version" >&2
  exit 1
fi

cd "$(dirname "$0")/.."
commit=$(git rev-parse HEAD)
epoch=$(git log -1 --format=%ct HEAD)
date=$(date -u -d "@$epoch" +%Y-%m-%dT%H:%M:%SZ 2>/dev/null || date -u -r "$epoch" +%Y-%m-%dT%H:%M:%SZ)
pkg=github.com/pcmerc/llm-open-harness/internal/version
ldflags="-s -w -buildid= -X $pkg.Version=$version -X $pkg.Commit=$commit -X $pkg.Date=$date"

# binary:os/arch ...
targets=(
  harness:linux/amd64 harness:linux/arm64
  harness:darwin/amd64 harness:darwin/arm64
  harness:windows/amd64 harness:windows/arm64
  harness-server:linux/amd64 harness-server:linux/arm64
  harness-server:darwin/amd64 harness-server:darwin/arm64
  fc-agent:linux/amd64 fc-agent:linux/arm64
)

if [[ -e $out ]] && [[ -n $(ls -A "$out") ]]; then
  echo "$out exists and is not empty; remove it or pick another directory" >&2
  exit 1
fi
mkdir -p "$out"
out=$(cd "$out" && pwd)
work=$(mktemp -d)
trap 'rm -rf "$work"' EXIT

for t in "${targets[@]}"; do
  bin=${t%%:*}
  plat=${t#*:}
  goos=${plat%/*}
  goarch=${plat#*/}
  name="${bin}_${version#v}_${goos}_${goarch}"
  dir="$work/$name"
  mkdir -p "$dir"
  exe=$bin
  [[ $goos == windows ]] && exe=$bin.exe
  echo "building $name" >&2
  CGO_ENABLED=0 GOOS=$goos GOARCH=$goarch GOFLAGS=-mod=readonly \
    go build -trimpath -buildvcs=false -ldflags "$ldflags" -o "$dir/$exe" "./cmd/$bin"
  cp LICENSE README.md "$dir/"
  [[ $bin == harness-server ]] && cp harness.example.yaml "$dir/"
  find "$dir" -exec touch -h -d "@$epoch" {} + 2>/dev/null || find "$dir" -exec touch -h -t "$(date -u -r "$epoch" +%Y%m%d%H%M.%S)" {} +
  if [[ $goos == windows ]]; then
    (cd "$work" && find "$name" -print | LC_ALL=C sort | TZ=UTC zip -X -q -@ "$out/$name.zip")
  else
    tar --sort=name --mtime="@$epoch" --owner=0 --group=0 --numeric-owner \
      --pax-option=exthdr.name=%d/PaxHeaders/%f,delete=atime,delete=ctime \
      -C "$work" -cf - "$name" | gzip -n -9 > "$out/$name.tar.gz"
  fi
done

(cd "$out" && sha256sum -- *.tar.gz *.zip > SHA256SUMS)
echo "wrote $(ls "$out" | wc -l) files to $out" >&2
