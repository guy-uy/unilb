#!/usr/bin/env bash
# Smoke test for a container image: starts it with two demo backends and
# checks the things a user would notice first. Used by CI (on every push)
# and by the release workflow (on the published image).
#
#   scripts/smoke-test.sh <image> [expected-version]
#
# Needs the demo backend image (built here if missing): unilb-demo-backend
set -euo pipefail

image=${1:?usage: smoke-test.sh <image> [expected-version]}
want_version=${2:-}
net="unilb-smoke-$$"

cleanup() {
  docker rm -f -v unilb-smoke-lb unilb-smoke-a unilb-smoke-b > /dev/null 2>&1 || true
  docker network rm "$net" > /dev/null 2>&1 || true
}
trap cleanup EXIT
fail() { echo "FAIL: $*" >&2; docker logs unilb-smoke-lb 2>&1 | tail -20 >&2 || true; exit 1; }

if ! docker image inspect unilb-demo-backend > /dev/null 2>&1; then
  docker build -q --target demo-backend -t unilb-demo-backend "$(dirname "$0")/.." > /dev/null
fi

docker network create "$net" > /dev/null
docker run -d --name unilb-smoke-a --network "$net" unilb-demo-backend -port 9001 -name a > /dev/null
docker run -d --name unilb-smoke-b --network "$net" unilb-demo-backend -port 9001 -name b > /dev/null
# No token given: the container must make one itself.
docker run -d --name unilb-smoke-lb --network "$net" -p 127.0.0.1:18080:8080 -p 127.0.0.1:19090:9090 \
  --read-only --cap-drop ALL --security-opt no-new-privileges:true \
  -e UNILB_BACKENDS="a=http://unilb-smoke-a:9001,b=http://unilb-smoke-b:9001" \
  --mount type=volume,dst=/var/lib/unilb "$image" > /dev/null

echo "waiting for the container to report healthy..."
for _ in $(seq 1 30); do
  status=$(docker inspect unilb-smoke-lb --format '{{.State.Health.Status}}')
  [ "$status" = healthy ] && break
  [ "$(docker inspect unilb-smoke-lb --format '{{.State.Running}}')" = true ] || fail "container exited"
  sleep 1
done
[ "$status" = healthy ] || fail "not healthy after 30 s (status: $status)"

# 1. Traffic is spread over both backends.
seen=$(for _ in $(seq 1 10); do curl -fsS http://127.0.0.1:18080/; done | sort -u | wc -l)
[ "$seen" -eq 2 ] || fail "traffic reached $seen backend(s), want 2"

# 2. Readiness, version, and the admin token.
curl -fsS http://127.0.0.1:19090/readyz > /dev/null || fail "/readyz"
if [ -n "$want_version" ]; then
  health=$(curl -fsS http://127.0.0.1:19090/healthz) || fail "/healthz"
  grep -q "\"$want_version\"" <<< "$health" || fail "version is not $want_version"
fi
code=$(curl -s -o /dev/null -w '%{http_code}' http://127.0.0.1:19090/backends)
[ "$code" = 401 ] || fail "admin API without token answered $code, want 401"
token=$(docker exec unilb-smoke-lb unilb -show-token) || fail "no admin token was made"
[ "${#token}" -ge 32 ] || fail "the made token is too short"
curl -fsS -H "Authorization: Bearer $token" http://127.0.0.1:19090/backends > /dev/null || fail "admin API with token"

# 3. A backend dies: users don't notice.
docker rm -f unilb-smoke-b > /dev/null
for _ in $(seq 1 20); do
  curl -fsS -o /dev/null http://127.0.0.1:18080/ || fail "request failed after a backend died"
done

# 4. Graceful stop: exit code 0 on SIGTERM.
docker stop -t 20 unilb-smoke-lb > /dev/null
exit_code=$(docker inspect unilb-smoke-lb --format '{{.State.ExitCode}}')
[ "$exit_code" = 0 ] || fail "exit code $exit_code after SIGTERM, want 0"

echo "smoke test passed: $image"
