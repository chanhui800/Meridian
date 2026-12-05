#!/usr/bin/env bash
set -euo pipefail

REPO_ROOT=$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)
TEST_ROOT=$(mktemp -d)
NGINX_CONTAINER=''
BACKEND_PID=''
cleanup() {
    if [ -n "$NGINX_CONTAINER" ]; then docker rm -f "$NGINX_CONTAINER" >/dev/null 2>&1 || true; fi
    if [ -n "$BACKEND_PID" ]; then kill "$BACKEND_PID" >/dev/null 2>&1 || true; wait "$BACKEND_PID" 2>/dev/null || true; fi
    rm -rf -- "$TEST_ROOT"
}
trap cleanup EXIT

read -r BACKEND_PORT FRONTEND_PORT < <(python3 - <<'PY'
import socket
ports = []
for _ in range(2):
    sock = socket.socket()
    sock.bind(('127.0.0.1', 0))
    ports.append(sock.getsockname()[1])
    sock.close()
print(*ports)
PY
)
wait_tcp_ready() {
    local port="$1" label="$2" attempts="${3:-50}"
    for ((i = 0; i < attempts; i++)); do
        if python3 -c "import socket, sys; s = socket.create_connection(('127.0.0.1', int(sys.argv[1])), 0.2); s.close()" "$port" 2>/dev/null; then
            return 0
        fi
        sleep 0.1
    done
    printf 'Timed out waiting for %s on 127.0.0.1:%s\n' "$label" "$port" >&2
    return 1
}

node "$REPO_ROOT/tests/fixtures/nginx_http2_backend.js" "$BACKEND_PORT" >"$TEST_ROOT/backend.log" 2>&1 &
BACKEND_PID=$!
if ! wait_tcp_ready "$BACKEND_PORT" "backend fixture"; then
    cat "$TEST_ROOT/backend.log" >&2 || true
    exit 1
fi
openssl req -x509 -newkey rsa:2048 -nodes -days 1 -subj '/CN=localhost' \
    -addext 'subjectAltName=DNS:localhost' \
    -keyout "$TEST_ROOT/panel.key" -out "$TEST_ROOT/panel.crt" >/dev/null 2>&1

export MERIDIAN_INSTALL_DIR="$TEST_ROOT/bin"
export MERIDIAN_DATA_DIR="$TEST_ROOT/data"
export MERIDIAN_BACKUP_DIR="$TEST_ROOT/backups"
export MERIDIAN_NGINX_ROOT="$TEST_ROOT/nginx"
export MERIDIAN_NGINX_CONFIG="$TEST_ROOT/nginx/conf.d/meridian-panel.conf"
# shellcheck disable=SC1091
source "$REPO_ROOT/install.sh"
as_root() { "$@"; }
nginx() {
    if [ "$#" -eq 1 ] && [ "$1" = -v ]; then
        printf 'nginx version: nginx/%s\n' "$NGINX_TEST_VERSION" >&2
        return 0
    fi
    return 1
}

for NGINX_TEST_VERSION in 1.24.0 1.26.3; do
    IMAGE="nginx:${NGINX_TEST_VERSION}-alpine"
    NGINX_CONTAINER="meridian-nginx-h2-${NGINX_TEST_VERSION//./-}-$$"
    docker pull "$IMAGE" >/dev/null

    generated="$TEST_ROOT/panel-${NGINX_TEST_VERSION}.generated.conf"
    tls_source="$TEST_ROOT/panel-${NGINX_TEST_VERSION}.tls.conf"
    migrated="$TEST_ROOT/panel-${NGINX_TEST_VERSION}.migrated.conf"
    final_conf="$TEST_ROOT/panel-${NGINX_TEST_VERSION}.conf"
    write_panel_nginx_config panel.example.test "$BACKEND_PORT" "$generated"
    awk -v certificate="$TEST_ROOT/panel.crt" -v key="$TEST_ROOT/panel.key" '
        $0 == "    listen 80;" { print "    listen 443 ssl;"; next }
        $0 == "    listen [::]:80;" { print "    listen [::]:443 ssl ipv6only=on;"; next }
        $0 == "    server_name panel.example.test;" {
            print
            print "    ssl_certificate " certificate ";"
            print "    ssl_certificate_key " key ";"
            next
        }
        { print }
    ' "$generated" > "$tls_source"
    prepare_managed_nginx_http2 "$tls_source" "$migrated"
    awk -v port="$FRONTEND_PORT" '
        $1 == "listen" && $2 == "443" { $2=port }
        $1 == "listen" && $2 == "[::]:443" { next }
        $1 == "ssl_certificate" { $2="/fixtures/panel.crt;" }
        $1 == "ssl_certificate_key" { $2="/fixtures/panel.key;" }
        { print }
    ' "$migrated" > "$final_conf"
    cat > "$TEST_ROOT/nginx-${NGINX_TEST_VERSION}.conf" <<'NGINX'
events { worker_connections 128; }
http {
    include /etc/nginx/mime.types;
    default_type application/octet-stream;
    include /etc/nginx/conf.d/meridian-panel.conf;
}
NGINX

    docker run -d --rm --name "$NGINX_CONTAINER" --network host \
        -v "$TEST_ROOT/nginx-${NGINX_TEST_VERSION}.conf:/etc/nginx/nginx.conf:ro" \
        -v "$final_conf:/etc/nginx/conf.d/meridian-panel.conf:ro" \
        -v "$TEST_ROOT/panel.crt:/fixtures/panel.crt:ro" \
        -v "$TEST_ROOT/panel.key:/fixtures/panel.key:ro" \
        "$IMAGE" >/dev/null
    docker exec "$NGINX_CONTAINER" nginx -t
    if ! wait_tcp_ready "$FRONTEND_PORT" "nginx $NGINX_TEST_VERSION"; then
        docker logs "$NGINX_CONTAINER" >&2 || true
        exit 1
    fi
    MERIDIAN_NGINX_HTTP2_ADDR="127.0.0.1:$FRONTEND_PORT" \
        MERIDIAN_NGINX_HTTP2_CA_FILE="$TEST_ROOT/panel.crt" \
        go test ./cmd/meridian -run '^TestNginxHTTP2Integration$' -count=1
    docker rm -f "$NGINX_CONTAINER" >/dev/null
    NGINX_CONTAINER=''
done

printf 'Real Nginx HTTP/2, HTTP/1.1, SSE, and WebSocket integration tests passed.\n'
