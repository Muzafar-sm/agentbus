#!/bin/sh
# Installs the agentbus binary from the latest GitHub release.
#
#   curl -fsSL https://raw.githubusercontent.com/staysup/agentbus/main/install.sh | sh
#
# Settings, all optional:
#   AGENTBUS_VERSION      a version such as 0.1.0; the latest release when unset
#   AGENTBUS_INSTALL_DIR  where to put the binary; ~/.local/bin when unset
#   AGENTBUS_RELEASE_URL  the folder holding the tarball and checksums.txt, such
#                         as file:///tmp/dist for a local build; needs
#                         AGENTBUS_VERSION. The GitHub release when unset.
#
# On Linux systems that restrict unprivileged user namespaces (Ubuntu 24.04
# and later), agentbus needs an AppArmor profile for the box, the wall round a
# turn, without root. A profile is given only to a binary that only root can
# change, so it is never written for one in ~/.local/bin. Installing as root on such a system puts the binary in
# /usr/local/bin (unless AGENTBUS_INSTALL_DIR says otherwise), offers the
# profile, and names any other agentbus that would run without it:
#
#   curl -fsSL https://raw.githubusercontent.com/staysup/agentbus/main/install.sh | sudo AGENTBUS_INSTALL_DIR=/usr/local/bin sh
#
# AGENTBUS_APPARMOR=yes or no answers its question without asking. For a
# binary already in such a folder, the profile alone:
#
#   curl -fsSL https://raw.githubusercontent.com/staysup/agentbus/main/install.sh | sudo sh -s apparmor /usr/local/bin/agentbus
#
# To take it away: sudo apparmor_parser -R /etc/apparmor.d/agentbus && sudo rm /etc/apparmor.d/agentbus
#
# AgentBus brings its own tools: the wall around a turn's processes (srt and
# the Node.js it runs on, and on Linux bwrap, socat and ripgrep). They come in
# the release tarball, pinned, and go beside the binary as
# <install dir>/../libexec/agentbus-tools/<bundle>, where agentbus looks for
# them. Nothing needs to be installed on the machine. A release without them
# (an older AGENTBUS_VERSION) needs bwrap, socat and ripgrep on Linux: as root
# install.sh installs them; otherwise it prints the command. A missing piece
# never stops the install: the runner probes the wall and reports what is
# missing. AGENTBUS_WALL=no skips that Linux step.
#
set -eu

repo="staysup/agentbus"
dir="${AGENTBUS_INSTALL_DIR:-$HOME/.local/bin}"

say() { printf '%s\n' "$*"; }
fail() { printf 'agentbus install: %s\n' "$*" >&2; exit 1; }

# path_hint prints the line to add for this user's shell. It only prints:
# install.sh never edits a profile file.
path_hint() {
  case "$(basename "${SHELL:-}")" in
    zsh)
      say "  echo 'export PATH=\"$1:\$PATH\"' >> ~/.zshrc"
      say "  Then open a new terminal, or run: source ~/.zshrc"
      ;;
    bash)
      # Keep the tilde literal in the printed line. An expanded absolute path
      # is correct but harder to recognise and copy on another machine.
      profile='~/.bashrc'
      if [ "$(uname -s)" = Darwin ]; then profile='~/.bash_profile'; fi
      say "  echo 'export PATH=\"$1:\$PATH\"' >> $profile"
      say "  Then open a new terminal, or run: source $profile"
      ;;
    fish)
      say "  fish_add_path $1"
      ;;
    *)
      say "  Add $1 to your shell's PATH."
      ;;
  esac
}

# needs_apparmor: this system lets a program make an unprivileged user
# namespace only under an AppArmor profile that allows it.
needs_apparmor() {
  [ "$(cat /proc/sys/kernel/apparmor_restrict_unprivileged_userns 2>/dev/null)" = 1 ]
}

# plain_path: $1 holds only the characters a profile's path may hold.
# AppArmor reads that path as a pattern, and these are never part of one.
# netjail.ProfilePathChars is the same set, and a test checks both agree.
# Spelled out, not as ranges: A-Z under a UTF-8 locale may take in ü.
plain_path() {
  case "$1" in
    "" | *[!abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789/._+-]*) return 1 ;;
  esac
}

# open_to_others prints the first of $1 and the folders above it that a
# user other than root may change: not owned by root, or writable by its
# group or others. Nothing when only root can change them. Whoever can
# change a profile's path can give its user namespaces to any program.
open_to_others() {
  p=$(readlink -f "$1" 2>/dev/null) || { printf '%s\n' "$1"; return; }
  while :; do
    s=$(stat -L -c '%u %a' "$p" 2>/dev/null) || { printf '%s\n' "$p"; return; }
    [ "${s%% *}" = 0 ] || { printf '%s\n' "$p"; return; }
    case "${s#* }" in
      *[2367]? | *[2367]) printf '%s\n' "$p"; return ;;
    esac
    [ "$p" = / ] && return
    p=$(dirname "$p")
  done
}

# other_binaries names each other agentbus that runs without the profile
# of $1 when it comes first on PATH: the one on this PATH, and the one in
# the sudo user's ~/.local/bin, the default without sudo. It names a path it
# found in quotes and never prints a command that acts on it: a path may
# hold a space or anything else a shell reads.
other_binaries() {
  others=$(command -v agentbus 2>/dev/null || true)
  if [ -n "${SUDO_USER:-}" ]; then
    home=$(getent passwd "$SUDO_USER" 2>/dev/null | cut -d: -f6)
    [ -z "$home" ] || others="$others
$home/.local/bin/agentbus"
  fi
  printf '%s\n' "$others" | while IFS= read -r o; do
    [ -n "$o" ] && [ -e "$o" ] || continue
    [ "$(readlink -f "$o" 2>/dev/null)" = "$1" ] && continue
    say "Another agentbus, at '$o', has no profile, so the wall stays off when it comes first on PATH."
    say "Remove the agentbus at '$o', or run $1 directly."
  done
}

# linux_wall_tools installs bwrap, socat and ripgrep as root with the
# system's package manager, or prints the command.
linux_wall_tools() {
  missing=
  for t in bwrap socat rg; do command -v "$t" >/dev/null 2>&1 || missing="$missing $t"; done
  [ -n "$missing" ] || return 0
  if command -v apt-get >/dev/null 2>&1; then cmd="apt-get install -y bubblewrap socat ripgrep"
  elif command -v dnf >/dev/null 2>&1; then cmd="dnf install -y bubblewrap socat ripgrep"
  elif command -v pacman >/dev/null 2>&1; then cmd="pacman -S --noconfirm bubblewrap socat ripgrep"
  else
    say "The wall needs bwrap, socat and ripgrep, missing here:$missing. Install them with your package manager."
    return 0
  fi
  if [ "$(id -u)" = 0 ]; then
    say "Installing bwrap, socat and ripgrep for the wall"
    $cmd >/dev/null || say "Could not install them; run: $cmd"
  else
    say "The wall needs bwrap, socat and ripgrep, missing here:$missing. Install them once:"
    say "  sudo $cmd"
  fi
}

# install_tools puts AgentBus's tools bundle (pinned) from the unpacked
# release in $tmp beside the binary's folder $1, as
# $1/../libexec/agentbus-tools/<bundle>, where agentbus looks for it. Each
# bundle has a folder of its own, by its number, and no other bundle's folder
# is touched: an agentbus still running keeps its own tools under its turns.
# A bundle already there and the same is left as it is; one that differs is
# copied in under another name and then renamed, so a stopped install leaves
# the old bundle whole. It sets tools_installed, says what failed and
# returns, never fails.
tools_installed=
install_tools() {
  if [ ! -d "$tmp/libexec/agentbus-tools" ]; then
    say "agentbus $version carries no tools bundle; its wall looks for its tools on PATH."
    return 0
  fi
  # Absolute and links resolved, as agentbus finds its own folder.
  bindir=$(cd "$1" && pwd -P) || { say "Cannot read $1; the wall's tools are not installed."; return 0; }
  libexec="$(dirname "$bindir")/libexec"
  if ! mkdir -p "$libexec" 2>/dev/null || [ ! -w "$libexec" ]; then
    say "Cannot write to $libexec; the wall's tools are not installed."
    return 0
  fi
  tools="$libexec/agentbus-tools"
  if ! mkdir -p "$tools" 2>/dev/null || [ ! -w "$tools" ]; then
    say "Cannot write to $tools; the wall's tools are not installed."
    return 0
  fi
  for b in "$tmp/libexec/agentbus-tools"/*; do
    [ -d "$b" ] || continue
    n=$(basename "$b")
    dest="$tools/$n"
    if [ -d "$dest" ] && diff -r "$b" "$dest" >/dev/null 2>&1; then
      tools_installed=yes
      continue
    fi
    rm -rf "$tools/.$n.new" "$tools/.$n.old"
    if ! cp -R "$b" "$tools/.$n.new"; then
      rm -rf "$tools/.$n.new"
      say "Could not copy AgentBus's tools into $tools; they are not installed."
      return 0
    fi
    if [ -e "$dest" ]; then
      mv "$dest" "$tools/.$n.old"
    fi
    mv "$tools/.$n.new" "$dest"
    rm -rf "$tools/.$n.old"
    tools_installed=yes
  done
  [ -n "${tools_installed:-}" ] && say "Installed AgentBus's tools in $tools"
  return 0
}

# glibc says this Linux has the C library the tools are built for: glibc's
# dynamic loader is there. A musl system (Alpine) has none.
glibc() {
  case $arch in
    amd64) [ -e /lib64/ld-linux-x86-64.so.2 ] ;;
    arm64) [ -e /lib/ld-linux-aarch64.so.1 ] ;;
  esac
}

# apparmor_profile prints the profile for the binary at $1: the profile in
# packaging/apparmor/agentbus, with its path.
apparmor_profile() {
  cat <<PROFILE
# AppArmor profile for agentbus, written by its install.sh: lets it make
# user namespaces, for the box, the wall round a turn, without root. Its path
# must be one only root can change.

abi <abi/4.0>,
include <tunables/global>

profile agentbus "$1" flags=(unconfined) {
  userns,

  include if exists <local/agentbus>
}
PROFILE
}

# install_apparmor installs and loads the profile for the binary at $1, as
# root.
install_apparmor() {
  [ "$(id -u)" = 0 ] || fail "the AppArmor profile needs root: run it with sudo"
  bin=$(readlink -f "$1" 2>/dev/null) || fail "no agentbus binary at $1"
  { [ -f "$bin" ] && [ -x "$bin" ]; } || fail "no agentbus binary at $1"
  plain_path "$bin" || fail "a profile cannot name $bin: its path may hold only letters, digits and / . _ + -. Install agentbus with its profile into /usr/local/bin instead:
  curl -fsSL https://raw.githubusercontent.com/$repo/main/install.sh | sudo AGENTBUS_INSTALL_DIR=/usr/local/bin sh"
  open=$(open_to_others "$bin")
  [ -z "$open" ] || fail "a profile is given only to a binary that only root can change, and $open can be changed by another user. Install agentbus with its profile into /usr/local/bin instead:
  curl -fsSL https://raw.githubusercontent.com/$repo/main/install.sh | sudo AGENTBUS_INSTALL_DIR=/usr/local/bin sh"
  command -v apparmor_parser >/dev/null 2>&1 || fail "apparmor_parser is needed"
  [ -d /etc/apparmor.d ] || fail "/etc/apparmor.d does not exist"
  prof=$(mktemp)
  apparmor_profile "$bin" > "$prof"
  if ! apparmor_parser -Q -K "$prof" >/dev/null 2>&1; then
    rm -f "$prof"
    fail "this AppArmor cannot read the profile: it needs AppArmor 4 (Ubuntu 24.04 and later)"
  fi
  mv -f "$prof" /etc/apparmor.d/agentbus
  chmod 644 /etc/apparmor.d/agentbus
  apparmor_parser -r /etc/apparmor.d/agentbus || fail "the profile could not be loaded"
  say "Installed the AppArmor profile /etc/apparmor.d/agentbus for $bin"
}

if [ "${1:-}" = apparmor ]; then
  [ "$(uname -s)" = Linux ] || fail "AppArmor is Linux only"
  [ -n "${2:-}" ] || fail "usage: sh install.sh apparmor /path/to/agentbus"
  install_apparmor "$2"
  exit 0
fi

command -v curl >/dev/null 2>&1 || fail "curl is needed"
command -v tar >/dev/null 2>&1 || fail "tar is needed"

case "$(uname -s)" in
  Darwin) os=darwin ;;
  Linux) os=linux ;;
  *) fail "unsupported system $(uname -s); macOS and Linux only" ;;
esac

# Where AppArmor restricts user namespaces, the wall needs a profile, and a
# profile is given only to a binary only root can change: as root, the
# binary goes in /usr/local/bin, not in root's own ~/.local/bin.
if [ -z "${AGENTBUS_INSTALL_DIR:-}" ] && [ "$os" = linux ] && [ "$(id -u)" = 0 ] && needs_apparmor; then
  dir=/usr/local/bin
fi

case "$(uname -m)" in
  x86_64 | amd64) arch=amd64 ;;
  arm64 | aarch64) arch=arm64 ;;
  *) fail "unsupported machine $(uname -m); amd64 and arm64 only" ;;
esac

[ -z "${AGENTBUS_RELEASE_URL:-}" ] || [ -n "${AGENTBUS_VERSION:-}" ] || fail "AGENTBUS_RELEASE_URL needs AGENTBUS_VERSION"
if [ -n "${AGENTBUS_VERSION:-}" ]; then
  version="${AGENTBUS_VERSION#v}"
else
  # /releases/latest redirects to /releases/tag/v<version>.
  url=$(curl -fsSLI -o /dev/null -w '%{url_effective}' "https://github.com/$repo/releases/latest") ||
    fail "could not reach https://github.com/$repo/releases/latest"
  tag="${url##*/}"
  case "$tag" in
    v[0-9]*) version="${tag#v}" ;;
    *) fail "no release found at https://github.com/$repo/releases" ;;
  esac
fi

archive="agentbus_${version}_${os}_${arch}.tar.gz"
base="${AGENTBUS_RELEASE_URL:-https://github.com/$repo/releases/download/v$version}"

tmp=$(mktemp -d)
trap 'rm -rf "$tmp"' EXIT INT TERM

say "Downloading agentbus $version for $os/$arch"
curl -fsSL -o "$tmp/$archive" "$base/$archive" || fail "could not download $base/$archive"
curl -fsSL -o "$tmp/checksums.txt" "$base/checksums.txt" || fail "could not download $base/checksums.txt"

want=$(awk -v f="$archive" '$2 == f { print $1 }' "$tmp/checksums.txt")
[ -n "$want" ] || fail "$archive is not listed in checksums.txt"
if command -v sha256sum >/dev/null 2>&1; then
  got=$(sha256sum "$tmp/$archive" | awk '{ print $1 }')
elif command -v shasum >/dev/null 2>&1; then
  got=$(shasum -a 256 "$tmp/$archive" | awk '{ print $1 }')
else
  fail "sha256sum or shasum is needed to check the download"
fi
[ "$got" = "$want" ] || fail "checksum mismatch for $archive; nothing installed"

tar -xzf "$tmp/$archive" -C "$tmp" || fail "could not unpack $archive"
[ -f "$tmp/agentbus" ] || fail "$archive holds no agentbus"

if ! mkdir -p "$dir" 2>/dev/null || [ ! -w "$dir" ]; then
  fail "cannot write to $dir. Run again with AGENTBUS_INSTALL_DIR set to a folder you own, or with sudo for /usr/local/bin:
  curl -fsSL https://raw.githubusercontent.com/$repo/main/install.sh | sudo AGENTBUS_INSTALL_DIR=/usr/local/bin sh"
fi

# The tools first: a new binary checks its bundle, an old one never looks.
install_tools "$dir"
# Copy then rename, so a running agentbus is never half overwritten.
cp "$tmp/agentbus" "$dir/.agentbus.new"
chmod 755 "$dir/.agentbus.new"
mv -f "$dir/.agentbus.new" "$dir/agentbus"

say "Installed $dir/agentbus"
profiled=
if [ "$os" = linux ] && needs_apparmor; then
  say ""
  say "This system's AppArmor allows user namespaces only to a program with a profile. Without one,"
  say "agentbus cannot build the box, so turns in the box do not run. Turns with no box still run."
  # The path checked, printed and given the profile is one: the binary's
  # own, links resolved, so a command printed here is the one that passed.
  bin=$(readlink -f "$dir/agentbus" 2>/dev/null) || bin=
  if [ "$(id -u)" = 0 ] && plain_path "$bin" && [ -z "$(open_to_others "$bin")" ]; then
    answer="${AGENTBUS_APPARMOR:-}"
    if [ -z "$answer" ] && [ -r /dev/tty ]; then
      printf 'Install the AppArmor profile /etc/apparmor.d/agentbus for %s? [y/N] ' "$bin"
      read -r answer < /dev/tty || answer=
    fi
    case "$answer" in
      y | Y | yes) install_apparmor "$bin"; profiled=$bin ;;
      *) say "Not installed. To install it later, run once:"
         say "  curl -fsSL https://raw.githubusercontent.com/$repo/main/install.sh | sudo sh -s apparmor $bin" ;;
    esac
  else
    say "A profile is given only to a binary that only root can change, at a path of plain characters,"
    say "so not to $dir/agentbus."
    say "To have them, install agentbus with its profile into /usr/local/bin, once:"
    say "  curl -fsSL https://raw.githubusercontent.com/$repo/main/install.sh | sudo AGENTBUS_INSTALL_DIR=/usr/local/bin sh"
  fi
  [ -z "$profiled" ] || other_binaries "$profiled"
fi
if [ "$os" = linux ] && ! glibc; then
  say ""
  say "This system's C library is not supported: AgentBus's tools need glibc (musl, as on Alpine, is not supported)."
  say "agentbus runs, but turns in the box do not run here."
elif [ "${AGENTBUS_WALL:-yes}" != no ] && [ -z "${tools_installed:-}" ]; then
  [ "$os" != linux ] || { say ""; linux_wall_tools; }
fi
case ":$PATH:" in
  *":$dir:"*) ;;
  *)
    say "Note: $dir is not on your PATH. Add the line below, or run $dir/agentbus directly."
    path_hint "$dir"
    ;;
esac
say ""
if [ -n "$profiled" ]; then
  say "Next: $profiled up -open"
else
  # The binary just installed, by its full path, quoted for the shell: a bare
  # agentbus may be another one earlier on PATH, or none at all.
  next_dir=$(CDPATH= cd -P "$dir" && pwd -P)
  quoted_bin=$(printf '%s' "$next_dir/agentbus" | sed "s/'/'\\\\''/g")
  say "Next: '$quoted_bin' up -open"
fi
say "It opens the cockpit in your browser, signed in."
