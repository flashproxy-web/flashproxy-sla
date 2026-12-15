#!/usr/bin/env bash
# Build flashproxy-sla-dev_<version>_<arch>.deb: the DEV website (-tags dev) that
# installs beside the published flashproxy-sla package and shares no file with it:
#
#   /opt/flashproxy/sla/website-dev                    binary (go build -tags dev)
#   /opt/flashproxy/sla/web-dev/                       copy of web/
#   /opt/flashproxy/sla/website-dev.example.json       config template
#   /lib/systemd/system/sla-website-dev.service        unit, not enabled
#
# Config /opt/flashproxy/sla/website-dev.json is the operator's (not in the package).
#
#   deploy/build-deb-dev.sh [-v VERSION] [-a ARCH] [-o OUTDIR]
#
# VERSION defaults to `git describe` (v prefix dropped), ARCH to the host's dpkg arch.
set -euo pipefail

PKG=flashproxy-sla-dev
PREFIX=/opt/flashproxy/sla
UNIT=sla-website-dev.service

repo=$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)
version=
arch=
outdir=$repo/out
while getopts "v:a:o:" opt; do
  case $opt in
    v) version=$OPTARG ;;
    a) arch=$OPTARG ;;
    o) outdir=$OPTARG ;;
    *) sed -n '2,14p' "${BASH_SOURCE[0]}"; exit 2 ;;
  esac
done

cd "$repo"
command -v dpkg-deb >/dev/null || { echo "dpkg-deb not found" >&2; exit 1; }
command -v go >/dev/null || export PATH=$PATH:/usr/local/go/bin

if [[ -z $version ]]; then
  version=$(git describe --tags --always --dirty 2>/dev/null || echo 0.0.0)
  version=${version#v}
fi
[[ $version =~ ^[0-9] ]] || version=0~$version
arch=${arch:-$(dpkg --print-architecture)}
# Debian arch name (package metadata) -> Go's GOARCH/GOARM.
goarm=
case $arch in
  amd64|arm64|riscv64|s390x) goarch=$arch ;;
  i386)     goarch=386 ;;
  armhf)    goarch=arm; goarm=7 ;;   # Debian armhf baseline: ARMv7 + VFPv3-D16, hard float
  armel)    goarch=arm; goarm=5 ;;
  ppc64el)  goarch=ppc64le ;;
  mips64el) goarch=mips64le ;;
  *) echo "unsupported architecture: $arch" >&2; exit 2 ;;
esac
if [[ -n $goarm ]]; then export GOARM=$goarm; fi

stage=$(mktemp -d)
trap 'rm -rf "$stage"' EXIT
root=$stage/root
install -d -m 0755 "$root$PREFIX/web-dev" "$root/lib/systemd/system" "$root/DEBIAN"

echo "build website-dev ($arch -> GOARCH=$goarch${goarm:+ GOARM=$goarm}, -tags dev)"
CGO_ENABLED=0 GOOS=linux GOARCH=$goarch \
  go build -trimpath -tags dev -ldflags "-s -w" -o "$root$PREFIX/website-dev" ./cmd/website

cp -a web/. "$root$PREFIX/web-dev/"
install -m 0644 config/website-dev.example.json "$root$PREFIX/website-dev.example.json"
install -m 0644 "deploy/$UNIT" "$root/lib/systemd/system/$UNIT"
find "$root$PREFIX" -type d -exec chmod 0755 {} +
find "$root$PREFIX/web-dev" -type f -exec chmod 0644 {} +
chmod 0755 "$root$PREFIX/website-dev"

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

size_kb=$(du -sk --exclude=DEBIAN "$root" | cut -f1)
cat >"$root/DEBIAN/control" <<CTL
Package: $PKG
Version: $version
Architecture: $arch
Maintainer: FLASH EDGE INFORMATION TECHNOLOGY L.L.C <admin@flash.io>
Installed-Size: $size_kb
Section: net
Priority: optional
Homepage: https://github.com/flashproxy-web/flashproxy-sla
Description: FlashProxy SLA monitor, DEV website
 Test build of the status website (all-probes availability, red [DEV]
 header). Installs beside flashproxy-sla as $PREFIX/website-dev and
 web-dev/; shares no file with it.
CTL

mkdir -p "$outdir"
deb=$outdir/${PKG}_${version}_${arch}.deb
dpkg-deb --root-owner-group --build "$root" "$deb" >/dev/null
echo "built $deb"
dpkg-deb --contents "$deb"
