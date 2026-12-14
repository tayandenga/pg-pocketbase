#!/usr/bin/env bash
# Prepares a release that applications can consume as Go modules, without
# pushing anything.
#
# The generated pocketbase/ tree is committed as a subdirectory module on a
# release commit that never reaches main, and that commit gets two local tags:
#
#   <overlay-base>-pg.<N>             the overlay   (module github.com/statewright/pg-pocketbase)
#   pocketbase/<upstream>-pg.<N>      the tree      (module github.com/pocketbase/pocketbase)
#
# With the default overlay base both tags carry the upstream version, e.g.
# "scripts/release-dist.sh 1" on PocketBase v0.40.6 makes v0.40.6-pg.1 and
# pocketbase/v0.40.6-pg.1.
#
# An application then adds two replace lines (printed at the end) pointing at
# the repository that hosts the tags.
#
# Usage: scripts/release-dist.sh <N> [overlay-base]
#   N             release number, e.g. 1
#   overlay-base  version the release number is appended to
#                 (default: the contents of UPSTREAM_VERSION)
#
# Environment:
#   RELEASE_REPO  module path of the hosting repository
#                 (default github.com/tayandenga/pg-pocketbase)
set -euo pipefail

if [ $# -lt 1 ] || ! [[ "$1" =~ ^[0-9]+$ ]]; then
	echo "usage: $0 <N> [overlay-base]" >&2
	exit 2
fi

n=$1
release_repo=${RELEASE_REPO:-github.com/tayandenga/pg-pocketbase}

root=$(git rev-parse --show-toplevel)
cd "$root"

upstream=$(cat UPSTREAM_VERSION)
overlay_base=${2:-$upstream}

if [ -n "$(git status --porcelain --untracked-files=no)" ]; then
	echo "the working tree has uncommitted changes; commit or stash them first" >&2
	exit 1
fi

overlay_tag="$overlay_base-pg.$n"
pb_version="$upstream-pg.$n"
pb_tag="pocketbase/$pb_version"
branch="release/$overlay_tag"

for ref in "refs/tags/$overlay_tag" "refs/tags/$pb_tag" "refs/heads/$branch"; do
	if git rev-parse -q --verify "$ref" >/dev/null; then
		echo "$ref already exists" >&2
		exit 1
	fi
done

base=$(git rev-parse HEAD)
work=$(mktemp -d "${TMPDIR:-/tmp}/pgpb-release.XXXXXX")
tree="$work/tree"
cleanup() {
	git -C "$root" worktree remove --force "$tree" 2>/dev/null || true
	rmdir "$work" 2>/dev/null || true
}
trap cleanup EXIT

echo "==> generating the PocketBase $upstream tree from $base"
git worktree add -q --detach "$tree" "$base"
(
	cd "$tree"
	make setup
	GOWORK=off go build -tags "postgres,no_default_driver" ./pgpb/ ./examples/basic/
	cd pocketbase
	GOWORK=off go build -tags postgres ./...
	GOWORK=off go build ./...
)

# a go.mod below pocketbase/ would make that directory a separate module and
# leave it out of the pocketbase module
nested=$(cd "$tree/pocketbase" && find . -mindepth 2 -name go.mod)
if [ -n "$nested" ]; then
	echo "nested modules in the generated tree:" >&2
	echo "$nested" >&2
	exit 1
fi

echo "==> committing the tree on $branch"
git -C "$tree" switch -q -c "$branch"
git -C "$tree" add -f pocketbase
git -C "$tree" commit -q \
	-m "chore(release): $overlay_tag with generated PocketBase $upstream" \
	-m "Adds the tree produced by make setup from $base as the module in
pocketbase/. This commit is for consumers only and never reaches main."
commit=$(git -C "$tree" rev-parse HEAD)

git tag -a "$overlay_tag" -m "pg-pocketbase $overlay_tag" "$commit"
git tag -a "$pb_tag" -m "PocketBase $upstream with the PostgreSQL overlay ($overlay_tag)" "$commit"

cat <<EOF

Prepared locally (nothing was pushed):
  commit  $commit  (branch $branch, based on $base)
  tag     $overlay_tag
  tag     $pb_tag

To publish, push the two tags (the branch is optional):
  git push <remote> refs/tags/$overlay_tag refs/tags/$pb_tag

Application go.mod:
  require github.com/statewright/pg-pocketbase $overlay_tag

  replace github.com/statewright/pg-pocketbase => $release_repo $overlay_tag
  replace github.com/pocketbase/pocketbase => $release_repo/pocketbase $pb_version

Build with: go build -tags "postgres,no_default_driver"

To undo locally:
  git tag -d $overlay_tag $pb_tag && git branch -D $branch
EOF
