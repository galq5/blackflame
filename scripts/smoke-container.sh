#!/usr/bin/env bash
set -euo pipefail

IMAGE="${1:-blackflame:dev}"
PASSWORD="blackflame-smoke-password"
WORKDIR="$(mktemp -d)"
CONTAINERS=()

cleanup() {
  for container in "${CONTAINERS[@]:-}"; do
    if [ -n "$container" ]; then
      docker rm -f "$container" >/dev/null 2>&1 || true
    fi
  done
  rm -rf "$WORKDIR"
}
trap cleanup EXIT

for command in docker curl python3; do
  if ! command -v "$command" >/dev/null 2>&1; then
    echo "smoke-container: missing required command: $command" >&2
    exit 1
  fi
done

fail() {
  echo "smoke-container: $*" >&2
  exit 1
}

json_value() {
  python3 -c '
import json, sys
value = json.load(sys.stdin)
for key in sys.argv[1].split("."):
    value = value[int(key)] if key.isdigit() else value[key]
if isinstance(value, bool):
    print("true" if value else "false")
else:
    print(value)
' "$1"
}

container_port() {
  local container="$1"
  docker port "$container" 8080/tcp | head -n 1 | sed 's/.*://'
}

wait_ready() {
  local container="$1" url="$2"
  for _ in $(seq 1 60); do
    if curl -fsS "$url/readyz" >/dev/null 2>&1; then
      return 0
    fi
    sleep 0.5
  done
  docker logs "$container" >&2 || true
  fail "timed out waiting for $url/readyz"
}

login() {
  local url="$1" jar="$2"
  curl -fsS -c "$jar" -H 'Content-Type: application/json' \
    -d "{\"password\":\"$PASSWORD\"}" "$url/api/v1/auth/login"
}

http_status() {
  curl -sS -o "$WORKDIR/response.json" -w '%{http_code}' "$@"
}

# UI mode: writable SQLite, login, item creation, and export.
ui_data="$WORKDIR/ui-data"
mkdir -p "$ui_data"
chmod 0777 "$ui_data"
ui_container="blackflame-smoke-ui-$$"
docker run -d --name "$ui_container" \
  -e "BLACKFLAME_PASSWORD=$PASSWORD" \
  -v "$ui_data:/data" \
  -p 127.0.0.1::8080 \
  "$IMAGE" >/dev/null
CONTAINERS+=("$ui_container")

ui_url="http://127.0.0.1:$(container_port "$ui_container")"
wait_ready "$ui_container" "$ui_url"
[ "$(curl -fsS "$ui_url/healthz" | json_value status)" = "ok" ] || fail "UI healthz is not ok"
[ "$(curl -fsS "$ui_url/readyz" | json_value status)" = "ok" ] || fail "UI readyz is not ok"
curl -fsS "$ui_url/" | grep -q "Blackflame" || fail "UI index did not render"
[ "$(curl -fsS "$ui_url/api/v1/bootstrap" | json_value authenticated)" = "false" ] || fail "anonymous UI session was authenticated"
[ "$(curl -fsS "$ui_url/api/v1/bootstrap" | json_value readOnly)" = "false" ] || fail "UI mode is unexpectedly read-only"
[ "$(docker exec "$ui_container" id -u)" = "1000" ] || fail "container is not running as UID 1000"

ui_jar="$WORKDIR/ui.cookies"
csrf="$(login "$ui_url" "$ui_jar" | json_value csrf)"
[ -n "$csrf" ] || fail "UI login returned no CSRF token"
ui_auth_boot="$(curl -fsS -b "$ui_jar" "$ui_url/api/v1/bootstrap")"
board_id="$(printf '%s' "$ui_auth_boot" | python3 -c 'import json,sys; print(json.load(sys.stdin)["config"]["boards"][0]["id"])')"
section_id="$(printf '%s' "$ui_auth_boot" | python3 -c 'import json,sys; print(json.load(sys.stdin)["config"]["boards"][0]["sections"][0]["id"])')"
status="$(http_status -b "$ui_jar" -H 'Content-Type: application/json' -H "X-CSRF-Token: $csrf" \
  -d "{\"boardId\":$board_id,\"sectionId\":$section_id,\"kind\":\"app\",\"name\":\"Smoke App\",\"url\":\"https://example.com\",\"public\":true}" \
  "$ui_url/api/v1/items")"
[ "$status" = "201" ] || fail "UI create item returned $status: $(cat "$WORKDIR/response.json")"
curl -fsS -b "$ui_jar" "$ui_url/api/v1/export" | grep -q "Smoke App" || fail "UI export missing created item"

# GitOps mode: read-only YAML, hardened root filesystem, write rejection.
gitops_config="$WORKDIR/blackflame.yaml"
cat > "$gitops_config" <<'YAML'
version: 1
branding:
  name: Smoke GitOps
boards:
  - slug: home
    name: Home
    sections:
      - name: Apps
        items:
          - kind: app
            name: Smoke GitOps App
            url: https://example.com
YAML
gitops_checksum="$(sha256sum "$gitops_config" | awk '{print $1}')"
gitops_data="$WORKDIR/gitops-data"
mkdir -p "$gitops_data"
chmod 0777 "$gitops_data"
gitops_container="blackflame-smoke-gitops-$$"
docker run -d --name "$gitops_container" \
  --read-only --tmpfs /tmp \
  -e "BLACKFLAME_PASSWORD=$PASSWORD" \
  -v "$gitops_config:/config/blackflame.yaml:ro" \
  -v "$gitops_data:/data" \
  -p 127.0.0.1::8080 \
  "$IMAGE" serve --mode gitops --config /config/blackflame.yaml --data /data --listen :8080 >/dev/null
CONTAINERS+=("$gitops_container")

gitops_url="http://127.0.0.1:$(container_port "$gitops_container")"
wait_ready "$gitops_container" "$gitops_url"
[ "$(curl -fsS "$gitops_url/healthz" | json_value status)" = "ok" ] || fail "GitOps healthz is not ok"
gitops_boot="$(curl -fsS "$gitops_url/api/v1/bootstrap")"
[ "$(printf '%s' "$gitops_boot" | json_value readOnly)" = "true" ] || fail "GitOps mode is not read-only"
[ "$(printf '%s' "$gitops_boot" | json_value editable)" = "false" ] || fail "anonymous GitOps boot is editable"
printf '%s' "$gitops_boot" | grep -q "Smoke GitOps App" || fail "GitOps config was not loaded"

gitops_jar="$WORKDIR/gitops.cookies"
gitops_csrf="$(login "$gitops_url" "$gitops_jar" | json_value csrf)"
[ -n "$gitops_csrf" ] || fail "GitOps login returned no CSRF token"
status="$(http_status -X PATCH -b "$gitops_jar" -H 'Content-Type: application/json' -H "X-CSRF-Token: $gitops_csrf" \
  -d '{"layout":{"showHero":true}}' "$gitops_url/api/v1/settings")"
[ "$status" = "409" ] || fail "GitOps settings mutation returned $status, want 409"
[ "$(sha256sum "$gitops_config" | awk '{print $1}')" = "$gitops_checksum" ] || fail "GitOps YAML changed during smoke test"

echo "smoke-container: passed UI and GitOps checks for $IMAGE"
