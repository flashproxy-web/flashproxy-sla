#!/usr/bin/env bash
# Build the .deb packages into OUTDIR as <package>_<version>_<arch>.deb:
#
#   flashproxy-sla       the five binaries (stripped) + web/ under /opt/flashproxy/sla
#   flashproxy-sla-dev   the DEV website (go build -tags dev) beside it, sharing no file:
#                          /opt/flashproxy/sla/website-dev               binary
#                          /opt/flashproxy/sla/web-dev/                  copy of web/
#                          /opt/flashproxy/sla/website-dev.example.json  config template
#                          /lib/systemd/system/sla-website-dev.service   unit, not enabled
#                        its config /opt/flashproxy/sla/website-dev.json is the operator's.
#
#   deploy/build-deb.sh [-p sla|sla-dev|all] [-v VERSION] [-a amd64|arm64] [-o OUTDIR]
#
# -p defaults to all, VERSION to deploy/version.sh (the git tag without its v, else
# `git describe`; the binaries carry the same version), ARCH to the host's (the
# build cross-compiles), OUTDIR to ./out.
set -euo pipefail

PREFIX=/opt/flashproxy/sla
BINS=(origin worker website verify keygen)
UNIT=sla-website-dev.service

repo=$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)
pkgs=all
version=
arch=
outdir=$repo/out
usage() { sed -n '2,16p' "${BASH_SOURCE[0]}"; exit 2; }
while getopts "p:v:a:o:" opt; do
  case $opt in
    p) pkgs=$OPTARG ;;
    v) version=$OPTARG ;;
    a) arch=$OPTARG ;;
    o) outdir=$OPTARG ;;
    *) usage ;;
  esac
done
case $pkgs in
  all) pkgs="sla sla-dev" ;;
  sla|sla-dev) ;;
  *) usage ;;
esac

cd "$repo"
command -v dpkg-deb >/dev/null || { echo "dpkg-deb not found" >&2; exit 1; }
command -v go >/dev/null || export PATH=$PATH:/usr/local/go/bin

version=${version:-$("$repo/deploy/version.sh")}
ldflags="-s -w -X github.com/flashproxy/flashproxy-status/internal/version.version=$version"
# Debian versions must start with a digit.
debversion=$version
[[ $debversion =~ ^[0-9] ]] || debversion=0~$debversion
arch=${arch:-$(dpkg --print-architecture)}
case $arch in
  amd64|arm64) ;; # Debian and Go use the same names for these two
  *) echo "unsupported architecture: $arch (amd64 or arm64)" >&2; exit 2 ;;
esac

stage=$(mktemp -d)
trap 'rm -rf "$stage"' EXIT
mkdir -p "$outdir"

gobuild() { # gobuild <out> [go build args...]
  local out=$1; shift
  CGO_ENABLED=0 GOOS=linux GOARCH=$arch go build -trimpath -ldflags "$ldflags" -o "$out" "$@"
  chmod 0755 "$out"
}

# write_control <root> <package> <description lines...>
write_control() {
  local root=$1 pkg=$2; shift 2
  local size_kb
  size_kb=$(du -sk --exclude=DEBIAN "$root" | cut -f1)
  {
    cat <<EOF
Package: $pkg
Version: $debversion
Architecture: $arch
Maintainer: FLASH EDGE INFORMATION TECHNOLOGY L.L.C <admin@flash.io>
Installed-Size: $size_kb
Section: net
Priority: optional
Homepage: https://github.com/flashproxy-web/flashproxy-sla
EOF
    printf 'Description: %s\n' "$1"; shift
    printf ' %s\n' "$@"
  } >"$root/DEBIAN/control"
}

# finish <root> <package>: modes, then dpkg-deb.
finish() {
  local root=$1 pkg=$2 deb
  find "$root$PREFIX" -type d -exec chmod 0755 {} +
  find "$root$PREFIX" -type f -path '*/web*/*' -exec chmod 0644 {} +
  deb=$outdir/${pkg}_${debversion}_${arch}.deb
  dpkg-deb --root-owner-group --build "$root" "$deb" >/dev/null
  echo "built $deb"
  dpkg-deb --contents "$deb"
}

build_sla() {
  local root=$stage/sla
  install -d -m 0755 "$root$PREFIX/web" "$root/DEBIAN"
  for b in "${BINS[@]}"; do
    echo "build $b ($arch, $version)"
    gobuild "$root$PREFIX/$b" "./cmd/$b"
  done
  cp -a web/. "$root$PREFIX/web/"
  write_control "$root" flashproxy-sla "FlashProxy SLA monitor" \
    "Synthetic proxy probes (origin, worker, website) with a publicly" \
    "verifiable integrity ledger. Installed under $PREFIX."
  finish "$root" flashproxy-sla
}

build_sla_dev() {
  local root=$stage/sla-dev
  install -d -m 0755 "$root$PREFIX/web-dev" "$root/lib/systemd/system" "$root/DEBIAN"
  echo "build website-dev ($arch, $version, -tags dev)"
  gobuild "$root$PREFIX/website-dev" -tags dev ./cmd/website
  cp -a web/. "$root$PREFIX/web-dev/"
  install -m 0644 config/website-dev.example.json "$root$PREFIX/website-dev.example.json"
  install -m 0644 "deploy/$UNIT" "$root/lib/systemd/system/$UNIT"

  # Upgrades restart the dev site only if it is running; nothing touches sla-website.
  cat >"$root/DEBIAN/postinst" <<'SH'
#!/bin/sh
set -e
if [ -d /run/systemd/system ]; then
  systemctl daemon-reload || true
  systemctl try-restart sla-website-dev.service || true
fi
SH
  cat >"$root/DEBIAN/prerm" <<'SH'
#!/bin/sh
set -e
if [ "$1" = remove ] && [ -d /run/systemd/system ]; then
  systemctl disable --now sla-website-dev.service || true
fi
SH
  cat >"$root/DEBIAN/postrm" <<'SH'
#!/bin/sh
set -e
[ -d /run/systemd/system ] && systemctl daemon-reload || true
SH
  chmod 0755 "$root/DEBIAN/postinst" "$root/DEBIAN/prerm" "$root/DEBIAN/postrm"

  write_control "$root" flashproxy-sla-dev "FlashProxy SLA monitor, DEV website" \
    "Test build of the status website (all-probes availability, red [DEV]" \
    "header). Installs beside flashproxy-sla as $PREFIX/website-dev and" \
    "web-dev/; shares no file with it."
  finish "$root" flashproxy-sla-dev
}

for p in $pkgs; do
  case $p in
    sla) build_sla ;;
    sla-dev) build_sla_dev ;;
  esac
done
