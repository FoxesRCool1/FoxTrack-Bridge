#!/usr/bin/env bash
# Tests scripts/changelog-notes.sh against a sample changelog. Run by test.yml.
set -euo pipefail
cd "$(dirname "$0")"
tmp="$(mktemp -d)"; trap 'rm -rf "$tmp"' EXIT
cat > "$tmp/c.md" <<'MD'
# Changelog

## Unreleased

- Dev work.

## v2.7.0 notes (never released on their own; ship in v2.5.2)

- OLD NOTES, must never be picked.

## v2.6.6 - 2026-11-24

**Printers**

- Six six.

## v2.6.5

- Six five.
MD
fail=0
check() { # name want got
  if [[ "$2" != "$3" ]]; then echo "FAIL $1: want [$2] got [$3]" >&2; fail=1; else echo "ok   $1"; fi
}
check "dated section" $'**Printers**\n\n- Six six.' "$(./changelog-notes.sh v2.6.6 "$tmp/c.md")"
check "undated section" "- Six five." "$(./changelog-notes.sh v2.6.5 "$tmp/c.md")"
check "unreleased" "- Dev work." "$(./changelog-notes.sh Unreleased "$tmp/c.md")"
check "beta falls back to unreleased" "- Dev work." "$(./changelog-notes.sh v2.7.0-beta.1 "$tmp/c.md")"
if ./changelog-notes.sh v2.7.0 "$tmp/c.md" >/dev/null 2>&1; then echo "FAIL: v2.7.0 must not match the old 'v2.7.0 notes' heading" >&2; fail=1; else echo "ok   old v2.7.0 notes heading is not a release"; fi
if ./changelog-notes.sh v9.9.9 "$tmp/c.md" >/dev/null 2>&1; then echo "FAIL: missing section must fail" >&2; fail=1; else echo "ok   missing section fails"; fi
printf '## Unreleased\n\n## v1.0.0\n- x\n' > "$tmp/e.md"
if ./changelog-notes.sh Unreleased "$tmp/e.md" >/dev/null 2>&1; then echo "FAIL: empty Unreleased must fail" >&2; fail=1; else echo "ok   empty Unreleased fails"; fi
# The real changelog: every release heading has text and the old heading is gone.
if grep -q '^## v2.7.0 notes' ../CHANGELOG.md; then echo "FAIL: old 'v2.7.0 notes' heading is back in CHANGELOG.md" >&2; fail=1; fi
./changelog-notes.sh v2.6.6 >/dev/null || fail=1
exit $fail
