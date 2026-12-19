#!/usr/bin/env sh
# third-party-licenses.sh: THIRD_PARTY_LICENSES/ gets the license files of
# every third-party module built into the watari and bannin binaries (by
# `go list -deps`), taken from the module cache. No external tools. CHECK=1
# only checks that the directory in the repository is up to date.
set -eu
cd "$(dirname "$0")/.."
OUT=THIRD_PARTY_LICENSES
self=$(go list -m)
tmp=$(mktemp -d)
# The module list goes to a file first: a failing `go list` on the left of a
# pipe would go unnoticed (sh has no pipefail) and leave an empty list, and the
# directory would be replaced with an empty one.
if ! GOOS=linux GOARCH=amd64 CGO_ENABLED=0 go list -deps \
  -f '{{with .Module}}{{.Path}} {{.Version}} {{.Dir}}{{end}}' \
  ./cmd/watari ./bannin/cmd/bannin > "$tmp/deps.txt"; then
  echo "go list failed" >&2
  rm -rf "$tmp"; exit 1
fi
LC_ALL=C sort -u "$tmp/deps.txt" > "$tmp/modules.txt"
rm -f "$tmp/deps.txt"
mods="$tmp/modules.txt"
grep -qv "^$self " "$mods" || { echo "go list found no third-party module" >&2; rm -rf "$tmp"; exit 1; }
out="$tmp/out"
mkdir "$out"
while read -r path ver dir; do
  [ "$path" = "$self" ] && continue
  [ -n "$dir" ] || { echo "no sources of module $path (go mod download)" >&2; exit 1; }
  dst="$out/$path"
  n=0
  for f in "$dir"/LICENSE* "$dir"/LICENCE* "$dir"/COPYING* "$dir"/NOTICE* "$dir"/PATENTS*; do
    [ -f "$f" ] || continue
    mkdir -p "$dst" # no empty directories: git does not store them
    cp "$f" "$dst/"
    n=$((n + 1))
  done
  [ "$n" -gt 0 ] || echo "warning: module $path has no license file in its root" >&2
  echo "$path $ver" >> "$out/MODULES.txt"
done < "$mods"
if [ "${CHECK:-}" = 1 ]; then
  if ! diff -r "$OUT" "$out" >/dev/null; then
    echo "$OUT is out of date: run hack/third-party-licenses.sh"
    diff -r "$OUT" "$out" | head -30
    rm -rf "$tmp"; exit 1
  fi
  rm -rf "$tmp"; echo "$OUT is up to date"; exit 0
fi
rm -rf "$OUT" && mv "$out" "$OUT" && rm -rf "$tmp"
echo "$OUT: $(wc -l < "$OUT/MODULES.txt") modules"
