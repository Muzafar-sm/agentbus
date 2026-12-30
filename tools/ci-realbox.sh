#!/bin/sh
# ci-realbox: ci.yml's wall job runs every test that needs the real box, as
# the Makefile's REAL_BOX lists them, with srt on PATH and
# AGENTBUS_WALL_REQUIRED=1, so a missing srt or a wall that does not start
# fails them instead of skipping.
#
#   tools/ci-realbox.sh        (from the checkout's root, in CI only: it uses sudo)
#
# An entry is a package, whose tests all run, or package=pattern, whose
# matching tests run; those must each pass, and a skip or a pattern that
# matches nothing fails. tools/gatecheck holds every test that reads
# AGENTBUS_WALL_REQUIRED to the list, so a new one cannot be left out.
#
# Ubuntu 24.04 lets a program make the user namespace bwrap needs only under
# an AppArmor profile, so each package's test binary runs from a path only
# root can change, with the profile install.sh writes for agentbus. The
# profile names one path, so the binaries take turns at it; what a binary
# starts (agentbus, srt, bwrap) keeps the profile. Every entry runs, also
# after one failed: one run shows them all.
set -u

fail() { printf 'ci-realbox: %s\n' "$*" >&2; exit 1; }

[ "${AGENTBUS_WALL_REQUIRED:-}" = 1 ] || fail "set AGENTBUS_WALL_REQUIRED=1"
[ -n "${RUNNER_TEMP:-}" ] || fail "RUNNER_TEMP is not set: this is CI's script"
root=$(cd "$(dirname "$0")/.." && pwd -P)
cd "$root" || exit 1
entries=$(make -s --no-print-directory real-box-list) || fail "make real-box-list failed"
[ -n "$entries" ] || fail "the Makefile's REAL_BOX names no test"
out="$RUNNER_TEMP/realbox"
mkdir -p "$out" || exit 1
sudo install -d -o root -g root -m 755 /agentbus-ci || exit 1

failed=
profiled=
for e in $entries; do
	pkg=${e%%=*}
	run=
	case "$e" in *=*) run=${e#*=} ;; esac
	name=$(printf '%s' "$pkg" | tr -c 'A-Za-z0-9' _)
	printf '\n=== %s\n' "$e"
	if ! go test -c -race -tags integration -o "$out/$name.test" "$pkg"; then
		failed="$failed $e"
		continue
	fi
	sudo install -o root -g root -m 755 "$out/$name.test" /agentbus-ci/walled.test || exit 1
	if [ -z "$profiled" ]; then
		sudo sh install.sh apparmor /agentbus-ci/walled.test || exit 1
		profiled=1
	fi
	log="$out/$name.log"
	if [ -n "$run" ]; then
		(cd "$pkg" && /agentbus-ci/walled.test -test.v -test.count=1 -test.timeout=20m -test.run "$run") >"$log" 2>&1
	else
		(cd "$pkg" && /agentbus-ci/walled.test -test.v -test.count=1 -test.timeout=20m) >"$log" 2>&1
	fi
	status=$?
	cat "$log"
	if [ "$status" != 0 ]; then
		failed="$failed $e"
	elif grep -q '^testing: warning: no tests to run' "$log"; then
		printf 'ci-realbox: %s ran no test\n' "$e" >&2
		failed="$failed $e"
	elif [ -n "$run" ] && grep -q -- '--- SKIP' "$log"; then
		# A named test that needs the box never skips here.
		printf 'ci-realbox: %s skipped:\n' "$e" >&2
		grep -- '--- SKIP' "$log" >&2
		failed="$failed $e"
	fi
done
[ -z "$failed" ] || fail "failed:$failed"
