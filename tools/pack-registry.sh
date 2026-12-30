#!/bin/sh
# Packs the registry's packages into packages/dist, which packages/set.go
# embeds: the agents/, integrations/, policies/, tools/ and automations/
# folders of the registry repository (StaysUp/agentbus-registry), and COMMIT,
# the registry commit they came from. The files are committed here, so every
# build carries them, a source build with no network too. Each file is checked
# first with agentbus packages check, the check the API and the registry's own
# CI run, so a file this build refuses stops the pack here.
#
# --check packs nothing: it stops unless packages/dist is, byte for byte and
# commit for commit, what a pack of REF gives. A release and its dry run do
# this, so what a release carries is always the registry at its tag.
#
# At a ref, two more things must hold:
#   - the registry has every package tools/release-packages.txt names;
#   - each package copied into packages/testdata/registry for the tests (all
#     but the made-up test_* ones) is the registry's file, byte for byte.
# Neither is asked of --from: a registry of your own holds what you choose,
# but for the tools every install serves (packages/default-tools.txt).
#
#   tools/pack-registry.sh main             pack the registry at that tag or branch, then commit packages/dist
#   tools/pack-registry.sh --check v0.7.6   compare with the registry at that tag or branch (goreleaser runs this)
#   tools/pack-registry.sh --from DIR       pack DIR, a registry checkout of your own
#
# A ref is fetched from REGISTRY_REPO (default the public repository; a local
# checkout's path works too) into a temporary folder. It needs git and Go.
# This is the one way a registry package gets into the binary.
set -eu

root=$(cd "$(dirname "$0")/.." && pwd)
out="$root/packages/dist"
repo=${REGISTRY_REPO:-https://github.com/StaysUp/agentbus-registry.git}
folders="agents integrations policies tools automations"

usage() {
	echo "usage: tools/pack-registry.sh REF | --check REF | --from DIR" >&2
	exit 2
}

fail() {
	echo "pack-registry: $*" >&2
	exit 1
}

# folder_of KIND prints the registry folder of a kind's packages.
folder_of() {
	case "$1" in
	agent) echo agents ;;
	integration) echo integrations ;;
	policy) echo policies ;;
	tool) echo tools ;;
	automation) echo automations ;;
	*) return 1 ;;
	esac
}

# check_required REF fails when the registry in $src lacks a package the list
# names, and names every one it lacks.
check_required() {
	list=tools/release-packages.txt
	missing=""
	named=0
	while read -r kind name rest || [ -n "$kind" ]; do
		case "$kind" in "" | "#"*) continue ;; esac
		folder=$(folder_of "$kind") && [ -n "$name" ] && [ -z "$rest" ] ||
			fail "$list: '$kind $name${rest:+ $rest}' is not a kind and a name, such as integration github"
		named=$((named + 1))
		[ -f "$src/$folder/$name.yaml" ] || missing="$missing${missing:+, }$kind $name"
	done <"$root/$list"
	[ "$named" -gt 0 ] || fail "$list names no package"
	[ -z "$missing" ] || fail "the registry at $1 lacks packages a release must hold: $missing ($list)"
}

# check_copies REF fails when a package copied for the tests is not the
# registry's: the tests would have passed on a package that does not ship.
check_copies() {
	copies=packages/testdata/registry
	for f in $folders; do
		for copy in "$root/$copies/$f"/*.yaml; do
			name=${copy##*/}
			case "$name" in test_* | "*.yaml") continue ;; esac
			cmp -s "$copy" "$src/$f/$name" ||
				fail "$copies/$f/$name is not the file in the registry at $1: change the package in the registry, then copy it here"
		done
	done
}

# check_defaults fails when $src lacks a tool every install serves.
check_defaults() {
	while read -r name || [ -n "$name" ]; do
		case "$name" in "" | "#"*) continue ;; esac
		[ -f "$src/tools/$name.yaml" ] ||
			fail "the registry has no tools/$name.yaml, which every install serves (packages/default-tools.txt); packages/dist/tools has a copy to start from"
	done <"$root/packages/default-tools.txt"
}

[ $# -ge 1 ] || usage
check=""
if [ "$1" = --check ]; then
	check=1
	shift
	[ $# -eq 1 ] || usage
	case "$1" in -*) usage ;; esac
fi
tmp=$(mktemp -d "${TMPDIR:-/tmp}/agentbus-registry.XXXXXX")
trap 'rm -rf "$tmp"' EXIT
case "$1" in
--from)
	[ $# -eq 2 ] || usage
	# Absolute, as the check runs from the framework's folder.
	src=$(cd "$2" && pwd)
	# Its commit, when the folder is a checkout with nothing changed in it.
	commit=""
	if [ -e "$src/.git" ] && [ -z "$(git -C "$src" status --porcelain)" ]; then
		commit=$(git -C "$src" rev-parse HEAD)
	fi
	;;
-*)
	usage
	;;
*)
	[ $# -eq 1 ] || usage
	echo "pack-registry: the registry at $1 from $repo"
	# A release (v and a number) is the tag, by its full name; any other ref
	# is a branch. Named shortly, a branch v1.2.3 would win over the tag.
	case "$1" in
	v[0-9]*) ref="refs/tags/$1" ;;
	*) ref="refs/heads/$1" ;;
	esac
	if [ -d "$repo" ]; then repo=$(cd "$repo" && pwd); fi
	git init --quiet "$tmp/registry"
	git -C "$tmp/registry" fetch --quiet --depth 1 "$repo" "$ref"
	git -C "$tmp/registry" -c advice.detachedHead=false checkout --quiet --detach FETCH_HEAD
	src="$tmp/registry"
	commit=$(git -C "$src" rev-parse HEAD)
	check_required "$1"
	check_copies "$1"
	;;
esac

found=0
for f in $folders; do
	[ -d "$src/$f" ] || continue
	found=1
	# The one check, on every file of a kind's folder but the dot files. Strict:
	# a line this release would show and never apply stops the pack.
	(cd "$root" && find "$src/$f" -mindepth 1 -maxdepth 1 ! -name '.*' -exec go run ./cmd/agentbus packages check --strict {} +)
done
if [ "$found" = 0 ]; then
	fail "$src has none of $folders; is it the registry?"
fi

check_defaults

# Packed beside dist first, so a check compares and a pack replaces it whole.
new="$tmp/dist"
mkdir "$new"
echo "${commit:-none: packed from a folder that is no clean checkout}" >"$new/COMMIT"
for f in $folders; do
	[ -d "$src/$f" ] || continue
	# The glob skips the dot files; a failed copy stops the pack.
	for file in "$src/$f"/*; do
		[ -f "$file" ] || continue
		mkdir -p "$new/$f"
		cp "$file" "$new/$f/" || exit 1
	done
done
if [ -n "$check" ]; then
	diff -r "$out" "$new" >&2 ||
		fail "packages/dist is not the registry at $1: run sh tools/pack-registry.sh $1, and commit packages/dist"
	echo "pack-registry: packages/dist is the registry at $1 ($commit)"
	exit 0
fi
mkdir -p "$out"
find "$out" -mindepth 1 -maxdepth 1 -exec rm -rf {} +
cp -R "$new/." "$out/"
echo "pack-registry: packed $(find "$out" -type f ! -name COMMIT | wc -l | tr -d ' ') packages into packages/dist"
