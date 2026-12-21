#!/usr/bin/env bash
# Tests scripts/install.sh against a release built locally (or by CI), the
# way a user would run it: install, service, upgrade, tampering, uninstall.
#
#   goreleaser release --snapshot --clean --skip=sign,sbom,docker
#   sudo scripts/install-test.sh dist
#
# It installs a real service: run it on a machine you can throw away.
# Without systemd (macOS) it only tests the program's install.
set -euo pipefail

dist=$(cd "${1:?usage: install-test.sh DIST_FOLDER}" && pwd)
install="$(cd "$(dirname "$0")" && pwd)/install.sh"
UNILB_VERSION=$(sed -n 's/.*"version":"\([^"]*\)".*/\1/p' "$dist/metadata.json")
export UNILB_VERSION UNILB_DOWNLOAD_URL="file://$dist"
work=$(mktemp -d)
trap 'rm -rf "$work"; [ -z "${app:-}" ] || kill "$app" 2> /dev/null || true' EXIT

pass() { echo "ok    $*"; }
fail() {
  echo "FAIL  $*" >&2
  if [ -d /run/systemd/system ]; then journalctl -u unilb -n 20 --no-pager >&2 || true; fi
  exit 1
}
code() { curl -s -o /dev/null -w '%{http_code}' "$@" || true; }
retry() { for _ in $(seq 1 20); do "$@" && return 0; sleep 0.5; done; return 1; }
answers() { [ "$(code "${@:2}")" = "$1" ]; }

sh "$install" --dir "$work/bin" > /dev/null
[ "$("$work/bin/unilb" -version)" = "$UNILB_VERSION" ] || fail "installed version"
pass "installs the program"

# A download that doesn't match its checksum must not be installed.
mkdir "$work/evil"
cp "$dist"/unilb_*.tar.gz "$dist/checksums.txt" "$work/evil/"
for f in "$work"/evil/*.tar.gz; do echo tampered >> "$f"; done
if UNILB_DOWNLOAD_URL="file://$work/evil" sh "$install" --dir "$work/bin2" 2> /dev/null; then fail "installed a tampered download"; fi
[ ! -e "$work/bin2/unilb" ] || fail "a tampered download left a program behind"
pass "refuses a tampered download"

[ -d /run/systemd/system ] || { echo "no systemd here: skipping the service"; exit 0; }

mkdir "$work/www" && echo hello > "$work/www/index.html"
python3 -m http.server 3900 --bind 127.0.0.1 -d "$work/www" > /dev/null 2>&1 &
app=$!
sh "$install" --service -listen :80 app=localhost:3900 > /dev/null
retry answers 200 http://127.0.0.1/ || fail "no answer on port 80"
[ "$(ps -o user= -C unilb | tr -d ' ')" = unilb ] || fail "doesn't run as its own user"
[ "$(stat -c '%U:%G %a' /etc/unilb/config.yaml)" = "root:unilb 640" ] || fail "config file permissions"
pass "service answers on port 80, as its own user"

curl -fsS -X PUT -H 'Content-Type: application/json' -d '{"weight":5}' http://127.0.0.1:9090/backends/app/weight > /dev/null
echo "# mine" >> /etc/unilb/config.yaml
sh "$install" --service > /dev/null
retry answers 200 http://127.0.0.1/ || fail "no answer after an upgrade"
grep -q '^# mine' /etc/unilb/config.yaml || fail "the upgrade replaced the config"
grep -Eq '"weight": ?5' <<< "$(curl -fsS http://127.0.0.1:9090/backends)" || fail "the upgrade lost a dashboard change"
pass "upgrade keeps the config and dashboard changes"

# Opened to the network, the dashboard locks itself.
sed -i 's/listen: "127.0.0.1:9090"/listen: ":9090"/' /etc/unilb/config.yaml
systemctl restart unilb
retry answers 401 http://127.0.0.1:9090/backends || fail "an exposed dashboard isn't locked"
answers 200 -H "Authorization: Bearer $(cat /var/lib/unilb/admin-token)" http://127.0.0.1:9090/backends || fail "the made token doesn't work"
pass "an exposed dashboard gets a token"

echo "backends: [" > /etc/unilb/config.yaml
if sh "$install" --service > /dev/null 2>&1; then fail "a broken config looked like success"; fi
pass "a broken config is reported"

sh "$install" --uninstall > /dev/null
[ ! -e /usr/local/bin/unilb ] || fail "uninstall left the program"
! systemctl is-active --quiet unilb || fail "uninstall left the service running"
[ -e /etc/unilb/config.yaml ] || fail "uninstall deleted the config"
pass "uninstall keeps config and data"
