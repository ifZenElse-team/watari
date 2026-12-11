#!/usr/bin/env bash
# changelog-section.sh NAME [FILE]: print the body of the "## ..." section of
# the changelog whose heading names NAME (a heading may list several versions:
# "## v1.1.1, v1.1.2"; anything after the name, such as a date, is allowed:
# "## v1.8.0 — 2026-12-12").
# Exit code 1 when there is no such section or it is empty (nothing but
# blank lines and "###" subheadings).
set -euo pipefail

name=${1:?usage: changelog-section.sh NAME [FILE]}
file=${2:-CHANGELOG.md}

body=$(awk -v want="$name" '
  /^## / {
    if (found) exit
    line = substr($0, 4)
    n = split(line, parts, /[ ,]+/)
    for (i = 1; i <= n; i++) if (parts[i] == want) found = 1
    next
  }
  found { print }
' "$file")

# Drop leading and trailing empty lines.
body=$(printf '%s\n' "$body" | sed -e '/./,$!d' | awk '{ lines[NR] = $0 } /[^[:space:]]/ { last = NR } END { for (i = 1; i <= last; i++) print lines[i] }')
printf '%s\n' "$body" | grep -qvE '^(###.*|[[:space:]]*)$' || exit 1
printf '%s\n' "$body"
