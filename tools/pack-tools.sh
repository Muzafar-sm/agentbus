#!/bin/sh
# Builds AgentBus's tools bundle for each release platform, the tools that
# wall/tools.lock names, in build/tools/<os>_<arch>/agentbus-tools/<bundle>,
# which goreleaser puts in each tarball as libexec/agentbus-tools/<bundle>
# and the Homebrew formula installs. Each bundle is checked against its line
# in the lock, by the same function agentbus checks it with
# (go run ./tools/toolsum).
#
#   tools/pack-tools.sh          build the four bundles and check them (a release: goreleaser runs this)
#   tools/pack-tools.sh -print   build them and print their lock lines, to put in wall/tools.lock
#   tools/pack-tools.sh [-print] darwin_arm64 ...   only the platforms named
#
# Every download is checked by its sha256 in the lock. Node.js is the
# official build from nodejs.org, and only bin/node and LICENSE are taken,
# unchanged. srt is npm ci of packaging/srt, run with the downloaded Node.js
# of this machine, with no install scripts and no bin links. On Linux,
# ripgrep is its upstream static build, and bwrap and socat are built static
# from source in the lock's Alpine image
# (tools/linux-tools.sh), one container per arch, so a Linux bundle needs
# docker (an amd64 one on an arm64 machine runs emulated). Downloads are kept
# in build/tools-cache (AGENTBUS_TOOLS_CACHE). It needs curl, tar, xz, go,
# docker for Linux, and shasum or sha256sum.
#
# It also gathers the corresponding source of the GPL and LGPL tools in the
# bundles, for the release to publish beside them (.goreleaser.yaml):
# build/tools-source/upstream/ holds bubblewrap's and socat's source, each
# checked by its sha256 in the lock, and
# build/tools-source/agentbus-tools-build.tar.gz holds our own scripts that
# build the bundles (this one, linux-tools.sh, the lock and the licence texts
# kept in wall/licenses). None of the tools carries a patch of ours.
set -eu

root=$(cd "$(dirname "$0")/.." && pwd)
lock="$root/wall/tools.lock"
out="$root/build/tools"
cache=${AGENTBUS_TOOLS_CACHE:-$root/build/tools-cache}
platforms="darwin_arm64 darwin_amd64 linux_arm64 linux_amd64"

print=no
if [ "${1:-}" = -print ]; then
	print=yes
	shift
fi
if [ $# -gt 0 ]; then
	for p in "$@"; do
		case " $platforms " in
		*" $p "*) ;;
		*)
			echo "usage: tools/pack-tools.sh [-print] [$platforms]" >&2
			exit 2
			;;
		esac
	done
	platforms="$*"
fi

fail() {
	echo "pack-tools: $*" >&2
	exit 1
}

sha256() {
	if command -v sha256sum >/dev/null 2>&1; then
		sha256sum "$1" | awk '{ print $1 }'
	else
		shasum -a 256 "$1" | awk '{ print $1 }'
	fi
}

# lockline prints the value of the lock's line named $1.
lockline() {
	v=$(awk -v k="$1" '$1 == k { print $2 }' "$lock")
	[ -n "$v" ] || fail "no $1 line in $lock"
	echo "$v"
}
bundle=$(lockline bundle)
node_version=$(lockline node)

# node_name is nodejs.org's folder name for platform $1.
node_name() {
	os=${1%_*}
	arch=${1#*_}
	[ "$arch" = amd64 ] && arch=x64
	echo "node-v$node_version-$os-$arch"
}

# sourcesum prints the sha256 of the lock's source $1.
sourcesum() {
	v=$(awk -v f="$1" '$1 == "source" && $2 == f { print $3 }' "$lock")
	[ -n "$v" ] || fail "$1 has no source line in $lock"
	echo "$v"
}

# fetch downloads the lock's source $1 from the address $2 into the cache,
# checked, and prints its path. curl tries a download that fails to connect
# or times out five more times, since one slow host otherwise stops a release
# (#522: git.musl-libc.org, v0.7.0); it does not retry a 404.
fetch() {
	file=$1
	want=$(sourcesum "$file")
	if [ ! -f "$cache/$file" ]; then
		mkdir -p "$cache"
		curl -fsSL --retry 5 --connect-timeout 30 -o "$cache/$file.part" "$2" || fail "could not download $2"
		mv "$cache/$file.part" "$cache/$file"
	fi
	[ "$(sha256 "$cache/$file")" = "$want" ] || fail "$cache/$file does not match its sha256 in $lock"
	echo "$cache/$file"
}

# kept prints the path of the lock's source $1 that the repo keeps in
# wall/licenses instead of downloading it, checked like a download.
kept() {
	f="$root/wall/licenses/$1"
	want=$(sourcesum "$1")
	[ -f "$f" ] || fail "$f is missing"
	[ "$(sha256 "$f")" = "$want" ] || fail "$f does not match its sha256 in $lock"
	echo "$f"
}

# fetch_node fetches platform $1's Node.js.
fetch_node() {
	fetch "$(node_name "$1").tar.gz" "https://nodejs.org/dist/v$node_version/$(node_name "$1").tar.gz"
}

# linux_tools puts platform $1's ripgrep, bwrap and socat, each with its
# licence, in the bundle at $2.
linux_tools() {
	arch=${1#*_}
	[ "$arch" = amd64 ] && rarch=x86_64 || rarch=aarch64
	rg=$(lockline rg)
	name="ripgrep-$rg-$rarch-unknown-linux-musl"
	mkdir -p "$2/rg" "$2/bwrap" "$2/socat" "$tmp/$1/rg" "$tmp/$1/built"
	tar -xzf "$(fetch "$name.tar.gz" "https://github.com/BurntSushi/ripgrep/releases/download/$rg/$name.tar.gz")" -C "$tmp/$1/rg"
	for f in rg COPYING LICENSE-MIT UNLICENSE; do cp "$tmp/$1/rg/$name/$f" "$2/rg/$f"; done
	bwrap=$(lockline bwrap)
	socat=$(lockline socat)
	bsrc=$(fetch "bubblewrap-$bwrap.tar.xz" "https://github.com/containers/bubblewrap/releases/download/v$bwrap/bubblewrap-$bwrap.tar.xz")
	# dest-unreach.org's https certificate is its own; the sha256 checks it.
	ssrc=$(fetch "socat-$socat.tar.gz" "http://www.dest-unreach.org/socat/download/socat-$socat.tar.gz")
	command -v docker >/dev/null 2>&1 || fail "the $1 bundle needs docker, to build bwrap and socat"
	echo "pack-tools: bwrap $bwrap and socat $socat for $1, in $(lockline builder)"
	# Docker with the containerd image store refuses to pull one digest for a
	# second platform ("cannot overwrite digest"; GitHub's ubuntu-24.04 image
	# 20261129.29.1, 2026-12-04, building linux_amd64 after linux_arm64). The
	# builder is pinned by digest, so removing the last platform's copy first
	# changes nothing but the download.
	docker image rm "$(lockline builder)" >/dev/null 2>&1 || true
	docker run --rm --platform "linux/$arch" \
		-v "$root/tools/linux-tools.sh:/linux-tools.sh:ro" -v "$cache:/src:ro" -v "$tmp/$1/built:/out" \
		"$(lockline builder)" sh /linux-tools.sh "/src/$(basename "$bsrc")" "/src/$(basename "$ssrc")" /out "$(id -u):$(id -g)" >/dev/null ||
		fail "building bwrap and socat for $1 failed"
	cp "$tmp/$1/built/bwrap" "$2/bwrap/bwrap"
	cp "$tmp/$1/built/bwrap.COPYING" "$2/bwrap/COPYING"
	cp "$tmp/$1/built/socat" "$2/socat/socat"
	cp "$tmp/$1/built/socat.COPYING" "$2/socat/COPYING"
	# What the static builds link in: libcap (bwrap) and musl (both).
	cp "$(fetch libcap-License-2.78 'https://git.kernel.org/pub/scm/libs/libcap/libcap.git/plain/License?h=libcap-2.78')" "$2/bwrap/libcap.License"
	musl=$(kept musl-COPYRIGHT-1.2.5)
	cp "$musl" "$2/bwrap/musl.COPYRIGHT"
	cp "$musl" "$2/socat/musl.COPYRIGHT"
}

# publish_source gathers the corresponding source of the bundles' GPL and LGPL
# tools in build/tools-source, whatever platforms were asked for.
publish_source() {
	src="$root/build/tools-source"
	rm -rf "$src"
	mkdir -p "$src/upstream"
	bwrap=$(lockline bwrap)
	socat=$(lockline socat)
	cp "$(fetch "bubblewrap-$bwrap.tar.xz" "https://github.com/containers/bubblewrap/releases/download/v$bwrap/bubblewrap-$bwrap.tar.xz")" "$src/upstream/"
	cp "$(fetch "socat-$socat.tar.gz" "http://www.dest-unreach.org/socat/download/socat-$socat.tar.gz")" "$src/upstream/"
	tar -czf "$src/agentbus-tools-build.tar.gz" -C "$root" tools/pack-tools.sh tools/linux-tools.sh wall/tools.lock wall/licenses
	echo "pack-tools: source of bubblewrap and socat, and our build scripts, in $src"
}

umask 022
tmp=$(mktemp -d "${TMPDIR:-/tmp}/agentbus-pack.XXXXXX")
trap 'rm -rf "$tmp"' EXIT

case "$(uname -s)_$(uname -m)" in
Darwin_arm64) host=darwin_arm64 ;;
Darwin_x86_64) host=darwin_amd64 ;;
Linux_aarch64 | Linux_arm64) host=linux_arm64 ;;
Linux_x86_64) host=linux_amd64 ;;
*) fail "cannot build on $(uname -s) $(uname -m)" ;;
esac

# srt, once: its packages are the same on every platform (its seccomp helper
# ships for both Linux arches inside the package).
echo "pack-tools: srt from packaging/srt, with Node.js $node_version"
tar -xzf "$(fetch_node "$host")" -C "$tmp"
hostnode="$tmp/$(node_name "$host")"
mkdir "$tmp/srt"
cp "$root/packaging/srt/package.json" "$root/packaging/srt/package-lock.json" "$tmp/srt/"
(cd "$tmp/srt" && PATH="$hostnode/bin:$PATH" "$hostnode/bin/node" "$hostnode/lib/node_modules/npm/bin/npm-cli.js" \
	ci --no-audit --no-fund --no-update-notifier --ignore-scripts --no-bin-links --omit=dev --cache "$tmp/npm-cache" >/dev/null) ||
	fail "npm ci in packaging/srt failed"

publish_source

for p in $platforms; do
	d="$out/$p/agentbus-tools/$bundle"
	rm -rf "$out/$p"
	mkdir -p "$d/node/bin" "$tmp/$p"
	name=$(node_name "$p")
	tar -xzf "$(fetch_node "$p")" -C "$tmp/$p" "$name/bin/node" "$name/LICENSE"
	cp "$tmp/$p/$name/bin/node" "$d/node/bin/node"
	cp "$tmp/$p/$name/LICENSE" "$d/node/LICENSE"
	cp -R "$tmp/srt" "$d/srt"
	case $p in linux_*) linux_tools "$p" "$d" ;; esac
	# A file beside the bundle's folder: goreleaser takes the files' longest
	# common folder off their paths, and without it that would be the
	# bundle's own, which then lands with no number in the tarball.
	printf '%s\n' "AgentBus's tools, pinned: each folder here is one bundle, by its number." \
		"THIRD_PARTY.md, beside agentbus, says what each holds and its licence." >"$out/$p/agentbus-tools/README"
	sum=$(cd "$root" && go run ./tools/toolsum "$d")
	if [ "$print" = yes ]; then
		echo "$p $sum"
		continue
	fi
	want=$(awk -v p="$p" '$1 == p { print $2 }' "$lock")
	[ -n "$want" ] || fail "$p has no line in $lock; run tools/pack-tools.sh -print"
	[ "$sum" = "$want" ] || fail "the $p bundle is $sum, but $lock says $want"
	echo "pack-tools: $p bundle $sum, as the lock says"
done
