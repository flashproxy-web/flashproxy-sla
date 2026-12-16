#!/usr/bin/env bash
# Print the version a build of this tree carries; every build path uses it
# (Makefile, build-deb.sh, the GitHub workflows) and passes it to Go with
#   -ldflags "-X github.com/flashproxy/flashproxy-status/internal/version.version=<v>"
#
#   tagged commit v1.0.5          -> 1.0.5
#   3 commits after it            -> 1.0.5-3-gabc1234
#   uncommitted or untracked files -> ...-dirty
#   no tag / no git               -> 0.0.0-<sha12>[-dirty] / 0.0.0-dev
#
# Several tags on HEAD (v1.1.0-rc.1, then v1.1.0 on the same commit): the highest
# wins, a release above its pre-releases (git describe would pick by tag type/date).
set -euo pipefail
repo=$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)
g() { git -C "$repo" "$@"; }
g rev-parse --git-dir >/dev/null 2>&1 || { echo 0.0.0-dev; exit 0; }

# Modified, staged or untracked (not ignored) files: the same rule as Go's
# vcs.modified, so the version and the revision agree on -dirty.
dirty=
[[ -z $(g status --porcelain --untracked-files=normal 2>/dev/null) ]] || dirty=-dirty
# highest <commit>: the highest v* tag on the commit, pre-releases below their release.
highest() { g -c versionsort.suffix=- tag --points-at "$1" --list 'v[0-9]*' --sort=-v:refname | head -n1; }

if d=$(g describe --tags --match 'v[0-9]*' --long 2>/dev/null); then
  # <tag>-<n>-g<sha>: the nearest tagged commit, n commits back. Its highest tag
  # names the base (describe picks among a commit's tags by type and date).
  n=${d%-g*}; n=${n##*-}
  base=$(highest "$(g rev-parse "${d%-*-g*}^{commit}")")
  if [[ $n == 0 ]]; then
    echo "${base#v}$dirty"
  else
    echo "${base#v}-$n-g$(g rev-parse --short HEAD)$dirty"
  fi
else
  echo "0.0.0-$(g rev-parse --short=12 HEAD)$dirty"
fi
