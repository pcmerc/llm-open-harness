#!/usr/bin/env bash
# Checks the VERSION file against the repository's version tags and prints
# what a merge to main would do:
#
#   new vX.Y.Z        no tag names this version yet: tag-release.yml tags it
#   released vX.Y.Z   the tag exists: nothing to do
#
# It fails when VERSION isn't a version like 1.2.3 or 1.2.3-rc.1, or when it
# goes backwards: below the highest tagged version, or a pre-release of a
# version that is already released. Fetch the tags first (git fetch --tags).
set -euo pipefail
cd "$(dirname "$0")/.."

v=$(tr -d ' \t\r\n' < VERSION)
if ! [[ $v =~ ^([0-9]+)\.([0-9]+)\.([0-9]+)(-[0-9A-Za-z.-]+)?$ ]]; then
  echo "VERSION must look like 1.2.3 or 1.2.3-rc.1, got: $v" >&2
  exit 1
fi
core=${BASH_REMATCH[1]}.${BASH_REMATCH[2]}.${BASH_REMATCH[3]}
pre=${BASH_REMATCH[4]}
tag=v$v

bycore() { sort -t. -k1,1n -k2,2n -k3,3n; }
highest=$(git tag -l 'v*' | sed -nE 's/^v([0-9]+\.[0-9]+\.[0-9]+)(-[0-9A-Za-z.-]+)?$/\1/p' | bycore | tail -n 1)

if [[ -n $highest && $core != "$highest" && $(printf '%s\n%s\n' "$core" "$highest" | bycore | head -n 1) == "$core" ]]; then
  echo "VERSION $v is below the highest tagged version, $highest" >&2
  exit 1
fi
if [[ -n $pre ]] && git rev-parse -q --verify "refs/tags/v$core" > /dev/null; then
  echo "VERSION $v is a pre-release of v$core, which is already released" >&2
  exit 1
fi

if git rev-parse -q --verify "refs/tags/$tag" > /dev/null; then
  echo "released $tag"
else
  echo "new $tag"
fi
