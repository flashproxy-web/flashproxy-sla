#!/usr/bin/env bash
# Print the version a build of this tree carries; every build path uses it
# (Makefile, build-deb.sh, the GitHub workflows) and passes it to Go with
#   -ldflags "-X github.com/flashproxy/flashproxy-status/internal/version.version=<v>"
#
#   tagged commit v1.0.5          -> 1.0.5
#   3 commits after it            -> 1.0.5-3-gabc1234
#   uncommitted changes           -> ...-dirty
#   no tag / no git               -> 0.0.0-<sha12> / 0.0.0-dev
set -euo pipefail
repo=$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)
if v=$(git -C "$repo" describe --tags --match 'v[0-9]*' --dirty 2>/dev/null); then
  echo "${v#v}"
elif r=$(git -C "$repo" rev-parse --short=12 HEAD 2>/dev/null); then
  echo "0.0.0-$r"
else
  echo 0.0.0-dev
fi
