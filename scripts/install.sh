#!/bin/sh
# Installs UniLB on Linux or macOS.
#
#   curl -fsSL https://github.com/guy-uy/unilb/releases/latest/download/install.sh | sh
#
# On Linux it can also set up a service that starts with the machine. What
# comes after --service is what you'd type after "unilb": it goes into
# /etc/unilb/config.yaml, which is yours to edit from then on.
#
#   curl -fsSL .../install.sh | sudo sh -s -- --service localhost:3000
#   curl -fsSL .../install.sh | sudo sh -s -- --service -listen :80 -route photos.home.lan=192.168.1.20:2283
#
# Run it again to upgrade: your config and data stay. Options:
#
#   --version 0.1.0   this version instead of the latest
#   --dir DIR         where the program goes (default: /usr/local/bin, or
#                     ~/.local/bin if that isn't writable)
#   --uninstall       remove the program and the service, keep config and data
#
# The download is checked against the release's checksums before anything is
# installed. UNILB_DOWNLOAD_URL replaces the release page's address, for a
# mirror or a test.
set -eu

repo="https://github.com/guy-uy/unilb"
config=/etc/unilb/config.yaml
data=/var/lib/unilb
unit=/etc/systemd/system/unilb.service

say() { printf '%s\n' "$*"; }
die() { printf 'install.sh: %s\n' "$*" >&2; exit 1; }
have() { command -v "$1" > /dev/null 2>&1; }

fetch() { # URL FILE
  if have curl; then
    curl -fsSL --retry 3 -o "$2" "$1"
  elif have wget; then
    wget -q -O "$2" "$1"
  else
    die "needs curl or wget"
  fi
}

latest() { # the version the "latest" page points to, without the API's rate limit
  if have curl; then
    url=$(curl -fsSLI -o /dev/null -w '%{url_effective}' "$repo/releases/latest")
  else
    url=$(wget -S --spider "$repo/releases/latest" 2>&1 | sed -n 's/^ *Location: *\([^ ]*\).*/\1/p' | tail -n 1)
  fi
  case $url in
    */tag/v*) say "${url##*/tag/v}" ;;
    *) die "can't find the latest release: see $repo/releases" ;;
  esac
}

sha256() {
  if have sha256sum; then sha256sum "$1"; else shasum -a 256 "$1"; fi | cut -d ' ' -f 1
}

platform() {
  os=$(uname -s)
  arch=$(uname -m)
  case $os in
    Linux) os=linux ;;
    Darwin) os=darwin ;;
    *) die "no build for $os here (Windows: use install.ps1). With Go: go install github.com/guy-uy/unilb/cmd/unilb@latest" ;;
  esac
  case $arch in
    x86_64 | amd64) arch=amd64 ;;
    aarch64 | arm64) arch=arm64 ;;
    armv7* | armv8l) arch=armv7 ;;
    *) die "no build for $arch. With Go: go install github.com/guy-uy/unilb/cmd/unilb@latest" ;;
  esac
  say "${os}_$arch"
}

uninstall() {
  if [ -e "$unit" ]; then
    [ "$(id -u)" = 0 ] || die "the service needs root to remove: run this with sudo"
    systemctl disable --now unilb || true
    rm -f "$unit"
    systemctl daemon-reload
    say "Removed the service. Kept: $config and $data (delete them if you're done with UniLB)."
  fi
  if [ -e "$dir/unilb" ]; then
    rm -f "$dir/unilb"
    say "Removed $dir/unilb"
  else
    say "No unilb in $dir (installed elsewhere? add --dir DIR)"
  fi
}

install_service() { # FOLDER_WITH_UNIT [unilb arguments]
  from=$1
  shift
  # Its own user: no login, no home, owns nothing but its data.
  if ! id unilb > /dev/null 2>&1; then
    if have useradd; then
      useradd --system --user-group --no-create-home --home-dir "$data" --shell /usr/sbin/nologin unilb
    else
      die "can't create the unilb user: useradd is missing"
    fi
  fi
  install -d -m 0755 /etc/unilb
  if [ -e "$config" ]; then
    [ $# = 0 ] || say "Keeping your $config: not using the arguments after --service."
  else
    "$dir/unilb" -config "$config" -init "$@" > /dev/null
    # It may hold password hashes: readable by root and UniLB only.
    chown root:unilb "$config"
    chmod 0640 "$config"
  fi
  sed "s|/usr/local/bin/unilb|$dir/unilb|" "$from/deploy/systemd/unilb.service" > "$unit"
  chmod 0644 "$unit"
  systemctl daemon-reload
  systemctl enable unilb > /dev/null 2>&1
  systemctl restart unilb
  # A mistake in the config stops it right away: show why instead of "done".
  sleep 2
  if ! systemctl is-active --quiet unilb; then
    journalctl -u unilb -n 15 --no-pager >&2 || true
    die "the service doesn't start: fix $config, then: sudo systemctl restart unilb"
  fi
  say ""
  say "UniLB runs now, and starts with the machine."
  say "  Settings    $config (saving it applies it)"
  say "  Dashboard   http://127.0.0.1:9090, from this machine only"
  say "              from another computer: ssh -L 9090:127.0.0.1:9090 THIS_MACHINE, then the same address"
  say "  Logs        journalctl -u unilb -f"
}

main() {
  version=${UNILB_VERSION:-}
  dir=
  service=no
  remove=no
  while [ $# -gt 0 ]; do
    case $1 in
      --version) version=${2:?--version needs a value}; shift 2 ;;
      --dir) dir=${2:?--dir needs a value}; shift 2 ;;
      --uninstall) remove=yes; shift ;;
      --service) service=yes; shift; break ;; # the rest is for unilb
      *) die "unknown option $1 (see the top of this script)" ;;
    esac
  done
  if [ -z "$dir" ]; then
    dir=/usr/local/bin
    if [ "$(id -u)" != 0 ] && [ ! -w "$dir" ]; then dir=$HOME/.local/bin; fi
  fi
  if [ $remove = yes ]; then uninstall; return; fi
  if [ $service = yes ]; then
    [ "$(uname -s)" = Linux ] && [ -d /run/systemd/system ] || die "--service needs Linux with systemd"
    [ "$(id -u)" = 0 ] || die "--service needs root: ... | sudo sh -s -- --service"
  fi

  target=$(platform)
  version=${version#v}
  [ -n "$version" ] || version=$(latest)
  base=${UNILB_DOWNLOAD_URL:-$repo/releases/download/v$version}
  file=unilb_${version}_$target.tar.gz

  tmp=$(mktemp -d)
  trap 'rm -rf "$tmp"' EXIT
  say "Downloading UniLB $version ($target)..."
  fetch "$base/$file" "$tmp/$file" || die "can't download $base/$file"
  fetch "$base/checksums.txt" "$tmp/checksums.txt" || die "can't download $base/checksums.txt"
  want=$(awk -v f="$file" '$2 == f { print $1 }' "$tmp/checksums.txt")
  [ -n "$want" ] || die "$file isn't in checksums.txt: not installing"
  [ "$(sha256 "$tmp/$file")" = "$want" ] || die "$file doesn't match its checksum: not installing"

  mkdir "$tmp/unpacked"
  tar -xzf "$tmp/$file" -C "$tmp/unpacked"
  mkdir -p "$dir"
  # Copy next to the old one, then rename: works while UniLB is running.
  cp "$tmp/unpacked/unilb" "$dir/.unilb.new"
  chmod 0755 "$dir/.unilb.new"
  if ! got=$("$dir/.unilb.new" -version); then
    rm -f "$dir/.unilb.new"
    die "the program doesn't run from $dir (is that disk mounted noexec?): pick another folder with --dir"
  fi
  mv -f "$dir/.unilb.new" "$dir/unilb"
  say "Installed $dir/unilb ($got)"

  if [ $service = yes ]; then
    install_service "$tmp/unpacked" "$@"
    return
  fi
  if [ -e "$unit" ] && [ "$(id -u)" = 0 ]; then
    systemctl restart unilb
    say "Restarted the service."
    return
  fi
  case ":$PATH:" in
    *":$dir:"*) ;;
    *) say "Add it to your PATH:  export PATH=\"$dir:\$PATH\"   (put that line in ~/.profile to keep it)" ;;
  esac
  say "Try it:  unilb -demo"
}

# In a function, called on the last line: if the download of this script is
# cut short, nothing runs.
main "$@"
