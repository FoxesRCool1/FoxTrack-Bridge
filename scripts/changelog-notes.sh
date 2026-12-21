#!/usr/bin/env bash
# Prints the release notes for one version from CHANGELOG.md, without its heading.
#
#   scripts/changelog-notes.sh v2.7.0           # the "## v2.7.0 - 2026-12-01" section
#   scripts/changelog-notes.sh Unreleased       # the "## Unreleased" section
#   scripts/changelog-notes.sh v2.7.0-beta.1    # its own section, else Unreleased
#   scripts/changelog-notes.sh v2.7.0 other.md  # read another file
#
# A heading matches only as "## vX.Y.Z" or "## vX.Y.Z - YYYY-MM-DD", so a heading
# such as "## v2.7.0 notes (...)" is never mistaken for the release.
# Exits 1 with a message on stderr when the section is missing or has no text.
set -euo pipefail

want="${1:-}"
file="${2:-$(dirname "$0")/../CHANGELOG.md}"
if [[ -z "$want" ]]; then
  echo "usage: $0 <vX.Y.Z|Unreleased> [CHANGELOG.md]" >&2
  exit 2
fi

extract() {
  # $1 = heading regex (awk ERE, whole line after "## ")
  awk -v re="$1" '
    /^## / { if (on) exit; if (substr($0, 4) ~ re) { on = 1; next } }
    on { print }
  ' "$file" | sed -e :a -e '/^[[:space:]]*$/{$d;N;ba' -e '}' | sed '/./,$!d'
}

if [[ "$want" == "Unreleased" ]]; then
  body="$(extract '^Unreleased$')"
else
  ver="${want#v}"
  esc="${ver//./\\.}"
  esc="${esc//+/\\+}"
  body="$(extract "^v?${esc}( - [0-9][0-9][0-9][0-9]-[0-9][0-9]-[0-9][0-9])?\$")"
  if [[ -z "$body" && "$ver" == *-* ]]; then
    # A beta or release candidate with no section of its own ships the Unreleased notes.
    body="$(extract '^Unreleased$')"
  fi
fi

if [[ -z "$body" ]]; then
  echo "CHANGELOG.md has no text under '## $want'" >&2
  exit 1
fi
printf '%s\n' "$body"
