#!/bin/sh
# Build with Debian multiarch libraries so each binary links its own libopus ABI.
set -eu
cd "$(dirname "$0")/.."
go=${GO:-go}
version=$(cat VERSION)
printf '%s\n' "$version" | grep -Eq '^v[0-9]+\.[0-9]+$'
out=${OUT:-"$PWD/dist"}
mkdir -p "$out"
stage=$(mktemp -d)
trap 'rm -rf "$stage"' EXIT
export CGO_ENABLED=1 GOOS=linux
for arch in amd64 arm64 armhf; do
  case $arch in
    amd64) export GOARCH=amd64 CC=x86_64-linux-gnu-gcc ;;
    arm64) export GOARCH=arm64 CC=aarch64-linux-gnu-gcc ;;
    armhf) export GOARCH=arm GOARM=7 CC=arm-linux-gnueabihf-gcc ;;
  esac
  name=udp-airband-server-$version-linux-$arch
  path=$stage/$name
  mkdir -p "$path/bin" "$path/licenses" "$path/tools"
  "$go" build -mod=readonly -buildvcs=false -trimpath -ldflags="-s -w" -o "$path/bin/udp-airband-server" .
  cp README.md README.es.md VERSION CHANGELOG.md streams.example.json "$path/"
  cp tools/*.py tools/README*.md "$path/tools/"
  cp web/altcha/LICENSE.txt "$path/licenses/altcha.txt"
  cp "$("$go" env GOROOT)/LICENSE" "$path/licenses/go.txt"
  "$go" list -deps -f '{{with .Module}}{{if not .Main}}{{.Dir}}{{end}}{{end}}' . | sort -u > "$stage/modules"
  while read -r dir; do
    [ -f "$dir/LICENSE" ] || continue
    cp "$dir/LICENSE" "$path/licenses/$(basename "$dir").txt"
  done < "$stage/modules"
  chmod -R u=rwX,go=rX "$path"
  tar --sort=name --mtime=@0 --owner=0 --group=0 --numeric-owner -C "$stage" -czf "$out/$name.tar.gz" "$name"
done
cd "$out"
sha256sum "udp-airband-server-$version-linux-amd64.tar.gz" "udp-airband-server-$version-linux-arm64.tar.gz" "udp-airband-server-$version-linux-armhf.tar.gz" > SHA256SUMS
