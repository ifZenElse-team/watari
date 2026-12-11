#!/usr/bin/env bash
# changelog-check.sh [FILE]: the shape of CHANGELOG.md that the release
# workflow relies on (see CONTRIBUTING.md, "Releasing"):
#
#   - the first "## " heading is "## Unreleased" (it may be empty);
#   - every other "## " heading names one or more versions, optionally
#     followed by a date: "## v1.8.0-rc.8 — 2026-12-12", "## v1.1.1, v1.1.2";
#   - no version (and no "Unreleased") is named by two headings;
#   - every version section has at least one entry;
#   - "### " subheadings are Security, Changed, Added, Removed, Deprecated or
#     Fixed, each at most once per section.
#
# Prints every problem with its line number; exit code 1 when there is one.
set -euo pipefail

file=${1:-CHANGELOG.md}

awk '
  function fail(msg) { printf "%s:%d: %s\n", FILENAME, FNR, msg; bad = 1 }
  function close_section() {
    if (current != "" && current != "Unreleased" && !entries) {
      printf "%s:%d: section %s has no entries\n", FILENAME, start, current
      bad = 1
    }
  }
  BEGIN {
    version = "v[0-9]+\\.[0-9]+\\.[0-9]+(-[0-9A-Za-z.-]+)?"
    heading = "^## " version "(, " version ")*( — [0-9][0-9][0-9][0-9]-[0-9][0-9]-[0-9][0-9])?$"
    split("Security Changed Added Removed Deprecated Fixed", allowed, " ")
    for (i in allowed) sub_ok[allowed[i]] = 1
  }
  /^```/ { fence = !fence }
  fence { next }
  /^## / {
    close_section()
    sections++
    start = FNR
    entries = 0
    delete subs
    if (sections == 1) {
      if ($0 != "## Unreleased") fail("the first section must be \"## Unreleased\", not \"" $0 "\"")
      current = "Unreleased"
      seen["Unreleased"] = FNR
      next
    }
    if ($0 == "## Unreleased") { fail("\"## Unreleased\" again (first at line " seen["Unreleased"] ")"); current = "Unreleased"; next }
    if ($0 !~ heading) {
      fail("malformed heading \"" $0 "\" (want \"## vX.Y.Z[-rc.N] — YYYY-MM-DD\")")
      current = $0
      next
    }
    names = substr($0, 4)
    sub(/ — .*/, "", names)
    n = split(names, parts, /, /)
    current = names
    for (i = 1; i <= n; i++) {
      if (parts[i] in seen) fail(parts[i] " is named again (first at line " seen[parts[i]] ")")
      else seen[parts[i]] = FNR
    }
    next
  }
  /^### / {
    if (!sections) { fail("\"" $0 "\" before the first section"); next }
    s = substr($0, 5)
    if (!(s in sub_ok)) fail("unknown subheading \"" $0 "\" (Security, Changed, Added, Removed, Deprecated, Fixed)")
    else if (s in subs) fail("\"" $0 "\" twice in section " current)
    subs[s] = 1
    next
  }
  /^#/ && !/^# / { fail("unexpected heading level: \"" $0 "\"") }
  /^- / { entries++ }
  END {
    close_section()
    if (!sections) { printf "%s: no sections\n", FILENAME; bad = 1 }
    exit bad
  }
' "$file"
