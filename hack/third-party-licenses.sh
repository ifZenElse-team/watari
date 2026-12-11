#!/usr/bin/env sh
# third-party-licenses.sh: THIRD_PARTY_LICENSES/ gets the license files of
# every third-party module built into the egress binary (by `go list -deps`),
# taken from the module cache. No external tools. CHECK=1 only checks that the
# directory in the repository is up to date.
set -eu
cd "$(dirname "$0")/.."
OUT=THIRD_PARTY_LICENSES
self=$(go list -m)
tmp=$(mktemp -d)
GOOS=linux GOARCH=amd64 CGO_ENABLED=0 go list -deps -f '{{with .Module}}{{.Path}} {{.Version}} {{.Dir}}{{end}}' ./cmd/watari | LC_ALL=C sort -u |
while read -r path ver dir; do
  [ "$path" = "$self" ] && continue
  [ -n "$dir" ] || { echo "no sources of module $path (go mod download)" >&2; exit 1; }
  dst="$tmp/$path"
  n=0
  for f in "$dir"/LICENSE* "$dir"/LICENCE* "$dir"/COPYING* "$dir"/NOTICE* "$dir"/PATENTS*; do
    [ -f "$f" ] || continue
    mkdir -p "$dst" # no empty directories: git does not store them
    cp "$f" "$dst/"
    n=$((n + 1))
  done
  [ "$n" -gt 0 ] || echo "warning: module $path has no license file in its root" >&2
  echo "$path $ver" >> "$tmp/MODULES.txt"
done
if [ "${CHECK:-}" = 1 ]; then
  if ! diff -r "$OUT" "$tmp" >/dev/null; then
    echo "$OUT is out of date: run hack/third-party-licenses.sh"
    diff -r "$OUT" "$tmp" | head -30
    rm -rf "$tmp"; exit 1
  fi
  rm -rf "$tmp"; echo "$OUT is up to date"; exit 0
fi
rm -rf "$OUT" && mv "$tmp" "$OUT"
echo "$OUT: $(wc -l < "$OUT/MODULES.txt") modules"
