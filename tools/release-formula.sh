#!/bin/sh
# Puts a release's Homebrew formula in staysup/homebrew-tap by hand, from the
# files its release run built, when the run's formula step failed
# (RELEASING.md, "When a run stops"). It uses your own gh sign-in.
#
#   sh tools/release-formula.sh vX.Y.Z RUN_ID
#
# It stops before writing anything unless the run's files can be downloaded
# (they are kept 7 days), the formula is there and names version X.Y.Z, every
# sha256 in it is in the published release's checksums.txt, and vX.Y.Z is the
# latest release, so an older formula never replaces a newer one.
set -eu

repo=staysup/agentbus
tap=repos/staysup/homebrew-tap/contents/Formula/agentbus.rb

fail() {
	echo "release-formula: $*" >&2
	exit 1
}

[ $# -eq 2 ] || fail "usage: tools/release-formula.sh vX.Y.Z RUN_ID"
tag=$1
run=$2
case $tag in
v[0-9]*) ;;
*) fail "$tag is not a release tag such as v0.6.11" ;;
esac

dir=$(mktemp -d "${TMPDIR:-/tmp}/agentbus-formula.XXXXXX")
trap 'rm -rf "$dir"' EXIT

gh run download "$run" -R "$repo" -n release -D "$dir" ||
	fail "could not download run $run's files (a run keeps them 7 days; a slow link can stop it, so try again)"
f=$dir/agentbus.rb
[ -s "$f" ] || fail "run $run has no formula"
grep -qxF "  version \"${tag#v}\"" "$f" || fail "run $run's formula is not version ${tag#v}"

# The formula must point at the files the release published: a run re-built
# after its publish can hold a formula of other bytes.
sums=$(gh release download "$tag" -R "$repo" -p checksums.txt -O -) ||
	fail "could not read $tag's checksums.txt"
n=0
for s in $(sed -n 's/^ *sha256 "\([0-9a-f]\{64\}\)"$/\1/p' "$f"); do
	printf '%s\n' "$sums" | grep -q "^$s " || fail "the formula's sum $s is not in $tag's checksums.txt"
	n=$((n + 1))
done
[ "$n" -gt 0 ] || fail "run $run's formula names no sha256"

# The tap's revision is read before the latest-release check, so a newer
# release that lands in between makes the write a conflict, never a downgrade.
sha=$(gh api "$tap" --jq .sha) || fail "could not read the tap's formula"
[ -n "$sha" ] || fail "could not read the tap's formula"

latest=$(gh release view -R "$repo" --json tagName --jq .tagName) ||
	fail "could not read the latest release"
[ "$latest" = "$tag" ] || fail "the latest release is $latest, not $tag; the tap stays as it is"

# openssl, not base64: macOS's /usr/bin/base64 is a script that writes to
# /dev/stdout by name, which a boxed turn's wall does not allow. -A: one line.
content=$(openssl base64 -A <"$f")
[ -n "$content" ] || fail "the formula did not encode"
gh api -X PUT "$tap" \
	-f message="Brew formula update for agentbus version $tag" \
	-f content="$content" \
	-f sha="$sha" >/dev/null || fail "the tap did not take the formula"
echo "release-formula: the tap's formula is now $tag"
