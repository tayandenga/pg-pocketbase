#!/bin/sh
# Builds the patched PocketBase tree: the pinned upstream release with the
# _overlay files and the patches applied.
#
# Usage: scripts/setup.sh [dest]    (default: pocketbase)
set -eu

src=$(cd "$(dirname "$0")/.." && pwd)
dest=${1:-pocketbase}
version=$(cat "$src/UPSTREAM_VERSION")
commit=$(cat "$src/UPSTREAM_COMMIT")

if [ -e "$dest" ]; then
	echo "$dest already exists. Remove it first to re-setup." >&2
	exit 1
fi

git clone -q --depth 1 --branch "$version" https://github.com/pocketbase/pocketbase.git "$dest"
test "$(git -C "$dest" rev-parse HEAD)" = "$commit"
rm -rf "$dest/.git"

echo "Removing files replaced by build-tag pairs..."
rm -f "$dest/core/db_table.go"

echo "Applying _overlay files..."
cp -R "$src"/_overlay/* "$dest/"
# the sources are read-only when this runs from the Go module cache
chmod -R u+w "$dest"

echo "Applying patches..."
find "$src/patches" -name '*.patch' -type f | sort | while read -r p; do
	rel=${p#"$src/patches/"}
	patch -s -p0 "$dest/${rel%.patch}" < "$p" || exit 1
done

echo "Adding overlay dependencies to $dest/go.mod..."
# versions follow the overlay's go.mod so both modules resolve the same code
for m in github.com/getsentry/sentry-go github.com/jackc/pgx/v5; do
	v=$(awk -v m="$m" '$1==m {print $2}' "$src/go.mod")
	test -n "$v" || { echo "missing $m in go.mod" >&2; exit 1; }
	(cd "$dest" && GOWORK=off go mod edit -require="$m@$v")
done
(cd "$dest" && GOWORK=off go mod tidy)

echo "Setup complete. PocketBase $version with PostgreSQL _overlay."
