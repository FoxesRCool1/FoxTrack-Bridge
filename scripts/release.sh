#!/usr/bin/env bash
# Build and publish a FoxTrack Bridge release.
#
#   scripts/release.sh v2.5.1            # test, build, then ask before merge + tag + push
#   scripts/release.sh v2.5.1 --build    # test and build only, no git changes
#
# Run it from the main checkout (not a worktree) with dev checked out and clean.
# GitHub Actions (.github/workflows/release.yml) builds every platform when the
# tag lands and publishes the release only after every file is attached; this
# script only builds the Linux headless binary for the local release checklist.
#
# Order: pull dev, move the CHANGELOG "Unreleased" notes under the new version,
# test, build, ask, then merge and tag that same tested commit. Nothing is pulled
# after the tests, so the tag can never land on code that was not tested.
set -euo pipefail

tag="${1:-}"
mode="${2:-}"
if [[ ! "$tag" =~ ^v[0-9]+\.[0-9]+\.[0-9]+$ ]]; then
  echo "usage: $0 vX.Y.Z [--build]" >&2
  exit 2
fi
version="${tag#v}"
cd "$(git rev-parse --show-toplevel)"

echo "== checks"
if [[ -n "$(git status --porcelain)" ]]; then
  echo "working tree is not clean; commit or stash first" >&2
  exit 1
fi
if [[ "$(git rev-parse --abbrev-ref HEAD)" != "dev" ]]; then
  echo "check out dev first" >&2
  exit 1
fi
if git rev-parse -q --verify "refs/tags/$tag" >/dev/null; then
  echo "tag $tag already exists" >&2
  exit 1
fi

PUBLIC_REPO="FoxesRCool1/FoxTrack-Bridge"

echo "== pull dev"
git fetch origin dev
git pull --rebase origin dev

echo "== release notes"
if scripts/changelog-notes.sh "$tag" >/dev/null 2>&1; then
  echo "CHANGELOG.md already has a '## $tag' section; the notes belong under '## Unreleased' until release" >&2
  exit 1
fi
if [[ -z "$(scripts/changelog-notes.sh Unreleased 2>/dev/null || true)" ]]; then
  echo "CHANGELOG.md has no text under '## Unreleased'; write the release notes first" >&2
  exit 1
fi
# Move the Unreleased notes under the new version and leave an empty Unreleased.
tmp="$(mktemp)"
awk -v tag="$tag" -v today="$(date +%F)" '
  !done && /^## Unreleased[[:space:]]*$/ { print; print ""; print "## " tag " - " today; done = 1; next }
  { print }
' CHANGELOG.md > "$tmp"
mv "$tmp" CHANGELOG.md
scripts/changelog-notes.sh "$tag" >/dev/null || { echo "could not read back the notes for $tag" >&2; git checkout -- CHANGELOG.md; exit 1; }
git add CHANGELOG.md
git commit -q -m "Changelog $tag"
echo "committed the $tag notes on dev (local until you confirm; undo with: git reset --hard origin/dev)"
scripts/test-changelog-notes.sh

go vet -tags headless ./...
go test -tags headless -race ./...

tested="$(git rev-parse HEAD)"

echo "== build (Linux headless, version $version)"
mkdir -p dist
go build -tags headless \
  -ldflags="-s -w -X foxtrack-bridge/version.AppVersion=${version} -X foxtrack-bridge/version.AppBuildVariant=headless" \
  -o "dist/FoxTrack-Bridge-Linux-${version}" ./cmd/foxtrack-bridge
echo "built dist/FoxTrack-Bridge-Linux-${version}"

if [[ "$mode" == "--build" ]]; then
  exit 0
fi

cat <<MSG

Before you continue, run the release checklist against
dist/FoxTrack-Bridge-Linux-${version} with your real config:
  - every printer shows on the dashboard on first load
  - a settings save keeps the printer list
  - /tailwind.css /icons.css /fonts.css /fonts/inter-latin.woff2 return 200

This will: merge dev into main, tag $tag, push main and the tag.
MSG
read -r -p "Continue? [y/N] " answer
[[ "$answer" == "y" || "$answer" == "Y" ]] || { echo "stopped, nothing pushed"; exit 1; }

# Only the commit that was just tested may be tagged.
git fetch origin dev main
if ! git merge-base --is-ancestor origin/dev HEAD; then
  echo "origin/dev moved since the tests ran; nothing pushed. Run this script again." >&2
  exit 1
fi
git push origin dev
git checkout main
git pull --ff-only origin main
git merge --no-ff dev -m "Release $tag"
if [[ "$(git rev-parse HEAD^{tree})" != "$(git rev-parse "$tested^{tree}")" ]]; then
  echo "main does not match the tested commit $tested; stopped before tagging. Fix main by hand." >&2
  exit 1
fi
git tag -a "$tag" -m "Release $tag"
git push origin main
git push origin "$tag"
git checkout dev

echo "== pushed $tag; GitHub Actions is building the release"
# The public repo gets the tag from the copy job (publish-public.yml), and then
# builds the release there. Wait for that run, up to about 10 minutes.
if command -v gh >/dev/null; then
  run=""
  for _ in $(seq 1 60); do
    run="$(gh run list --repo "$PUBLIC_REPO" --workflow release.yml --branch "$tag" --limit 1 --json databaseId -q '.[0].databaseId' 2>/dev/null || true)"
    [[ -n "$run" ]] && break
    sleep 10
  done
  if [[ -n "$run" ]]; then
    gh run watch --repo "$PUBLIC_REPO" --exit-status "$run" || echo "release build did not pass; the draft release is deleted by the workflow" >&2
  else
    echo "no release run found yet in $PUBLIC_REPO; check its Actions tab" >&2
  fi
  gh release view --repo "$PUBLIC_REPO" "$tag" || true
fi
