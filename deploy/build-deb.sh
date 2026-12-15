#!/usr/bin/env bash
# Build flashproxy-sla_<version>_<arch>.deb: stripped binaries + web/ under /opt/flashproxy/sla.
#
#   deploy/build-deb.sh [-v VERSION] [-a ARCH] [-o OUTDIR]
#
# VERSION defaults to `git describe` (v prefix dropped), ARCH to the host's dpkg arch
# (Debian names, mapped to GOARCH; the build cross-compiles, so -a arm64 works from amd64). OUTDIR defaults to ./out.
set -euo pipefail

PKG=flashproxy-sla
PREFIX=/opt/flashproxy/sla
BINS=(origin worker website verify keygen)

repo=$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)
version=
arch=
outdir=$repo/out
while getopts "v:a:o:" opt; do
  case $opt in
    v) version=$OPTARG ;;
    a) arch=$OPTARG ;;
    o) outdir=$OPTARG ;;
    *) sed -n '2,7p' "${BASH_SOURCE[0]}"; exit 2 ;;
  esac
done

cd "$repo"
command -v dpkg-deb >/dev/null || { echo "dpkg-deb not found" >&2; exit 1; }
command -v go >/dev/null || export PATH=$PATH:/usr/local/go/bin

if [[ -z $version ]]; then
  version=$(git describe --tags --always --dirty 2>/dev/null || echo 0.0.0)
  version=${version#v}
fi
# Debian versions must start with a digit.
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
install -d -m 0755 "$root$PREFIX/web" "$root/DEBIAN"

for b in "${BINS[@]}"; do
  echo "build $b ($arch -> GOARCH=$goarch${goarm:+ GOARM=$goarm})"
  CGO_ENABLED=0 GOOS=linux GOARCH=$goarch \
    go build -trimpath -ldflags "-s -w" -o "$root$PREFIX/$b" "./cmd/$b"
done

cp -a web/. "$root$PREFIX/web/"
find "$root$PREFIX" -type d -exec chmod 0755 {} +
find "$root$PREFIX/web" -type f -exec chmod 0644 {} +
for b in "${BINS[@]}"; do chmod 0755 "$root$PREFIX/$b"; done

size_kb=$(du -sk --exclude=DEBIAN "$root" | cut -f1)
cat >"$root/DEBIAN/control" <<EOF
Package: $PKG
Version: $version
Architecture: $arch
Maintainer: FLASH EDGE INFORMATION TECHNOLOGY L.L.C <admin@flash.io>
Installed-Size: $size_kb
Section: net
Priority: optional
Homepage: https://github.com/flashproxy-web/flashproxy-sla
Description: FlashProxy SLA monitor
 Synthetic proxy probes (origin, worker, website) with a publicly
 verifiable integrity ledger. Installed under $PREFIX.
EOF

mkdir -p "$outdir"
deb=$outdir/${PKG}_${version}_${arch}.deb
dpkg-deb --root-owner-group --build "$root" "$deb" >/dev/null
echo "built $deb"
dpkg-deb --contents "$deb"
