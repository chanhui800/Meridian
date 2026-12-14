#!/usr/bin/env bash
set -euo pipefail

repo_root=$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)
prebuilt_image=${MERIDIAN_ENTRYPOINT_TEST_IMAGE:-}
if [ -n "$prebuilt_image" ]; then
    image="$prebuilt_image"
    owns_image=0
else
    image="meridian-entrypoint-test-$$"
    owns_image=1
fi
test_root=$(mktemp -d)

cleanup() {
    if [ "$owns_image" -eq 1 ]; then
        docker image rm -f "$image" >/dev/null 2>&1 || true
    fi
    if [ -d "$test_root" ]; then
        docker run --rm -v "$test_root:/cleanup" alpine:3.24 \
            sh -c 'chmod -R 0777 /cleanup' >/dev/null 2>&1 || true
        rm -rf -- "$test_root"
    fi
}
trap cleanup EXIT INT TERM

fail_test() {
    printf 'FAIL: %s\n' "$*" >&2
    exit 1
}

read_secret() {
    local data_dir=$1 name=$2
    docker run --rm --entrypoint sh -v "$data_dir:/data:ro" "$image" -c \
        'line=$(grep -m1 "^${1}=" /data/.meridian-secrets) || exit 1; printf "%s\n" "${line#*=}"' \
        sh "$name"
}

if [ "$owns_image" -eq 1 ]; then
    docker build --build-arg VERSION=v1.8.26 -t "$image" "$repo_root" >/dev/null
fi

binary_capability=$(docker run --rm --entrypoint sh "$image" -c 'getcap /app/meridian')
printf '%s\n' "$binary_capability" | grep -Fq 'cap_net_bind_service=ep' \
    || fail_test "Meridian binary lacks CAP_NET_BIND_SERVICE: $binary_capability"

fresh_data="$test_root/fresh"
mkdir -p "$fresh_data"
first_output=$(docker run --rm -v "$fresh_data:/app/data" "$image" --version)
printf '%s\n' "$first_output" | grep -Fq 'v1.8.26' \
    || fail_test '--version was not forwarded to Meridian'
printf '%s\n' "$first_output" | grep -Fq 'Meridian 首次初始化令牌:' \
    || fail_test 'the generated setup token was not printed on first startup'

declare -a names=(JWT_SECRET UPSTREAM_HEADER_KEY DYNAMIC_ROUTE_KEY SETUP_TOKEN)
declare -a values=()
for name in "${names[@]}"; do
    value=$(read_secret "$fresh_data" "$name")
    [ "${#value}" -ge 32 ] || fail_test "$name is shorter than 32 bytes"
    values+=("$value")
done
for ((i = 0; i < ${#values[@]}; i++)); do
    for ((j = i + 1; j < ${#values[@]}; j++)); do
        [ "${values[$i]}" != "${values[$j]}" ] \
            || fail_test "${names[$i]} and ${names[$j]} are identical"
    done
done

setup_from_log=$(printf '%s\n' "$first_output" | sed -n 's/^Meridian 首次初始化令牌: //p')
[ "$setup_from_log" = "${values[3]}" ] \
    || fail_test 'the logged setup token does not match the persisted token'

mode_owner=$(docker run --rm --entrypoint sh -v "$fresh_data:/data:ro" "$image" -c \
    "stat -c '%a:%u' /data/.meridian-secrets")
[ "$mode_owner" = '600:10001' ] \
    || fail_test "secrets file mode/owner is $mode_owner, want 600:10001"
data_owner=$(docker run --rm --entrypoint sh -v "$fresh_data:/data:ro" "$image" -c \
    "stat -c '%u' /data")
[ "$data_owner" = '10001' ] \
    || fail_test "data directory owner is $data_owner, want 10001"

second_output=$(docker run --rm -v "$fresh_data:/app/data" "$image" --version)
if printf '%s\n' "$second_output" | grep -Fq 'Meridian 首次初始化令牌:'; then
    fail_test 'the setup token was printed again after it had already been persisted'
fi
for i in "${!names[@]}"; do
    [ "$(read_secret "$fresh_data" "${names[$i]}")" = "${values[$i]}" ] \
        || fail_test "${names[$i]} changed after restart"
done

explicit_data="$test_root/explicit"
mkdir -p "$explicit_data"
explicit_jwt=jwt-explicit-000000000000000000000000000000000001
explicit_upstream=upstream-explicit-00000000000000000000000000000002
explicit_dynamic=dynamic-explicit-000000000000000000000000000000003
explicit_setup=setup-explicit-0000000000000000000000000000000004
docker run --rm -v "$explicit_data:/app/data" \
    -e "JWT_SECRET=$explicit_jwt" \
    -e "UPSTREAM_HEADER_KEY=$explicit_upstream" \
    -e "DYNAMIC_ROUTE_KEY=$explicit_dynamic" \
    -e "SETUP_TOKEN=$explicit_setup" \
    "$image" --version >/dev/null
for pair in \
    "JWT_SECRET:$explicit_jwt" \
    "UPSTREAM_HEADER_KEY:$explicit_upstream" \
    "DYNAMIC_ROUTE_KEY:$explicit_dynamic" \
    "SETUP_TOKEN:$explicit_setup"; do
    name=${pair%%:*}
    expected=${pair#*:}
    [ "$(read_secret "$explicit_data" "$name")" = "$expected" ] \
        || fail_test "$name did not honor the explicit environment override"
done

b64_data="$test_root/base64-padding"
mkdir -p "$b64_data"
b64_jwt='YWJjZGVmZ2hpamtsbW5vcHFyc3R1dnd4eXowMTIzNDU='
b64_upstream='MDEyMzQ1Njc4OWFiY2RlZmdoaWprbG1ub3BxcnN0dXY=='
b64_dynamic='cXdlcnR5dWlvcGFzZGZnaGprbHp4Y3Zibm0xMjM0NTY='
b64_setup='enhmY3Zibm1hc2RmZ2hqa2xxd2VydHl1aW9wNzg5MDE=='
docker run --rm -v "$b64_data:/app/data" \
    -e "JWT_SECRET=$b64_jwt" \
    -e "UPSTREAM_HEADER_KEY=$b64_upstream" \
    -e "DYNAMIC_ROUTE_KEY=$b64_dynamic" \
    -e "SETUP_TOKEN=$b64_setup" \
    "$image" --version >/dev/null
docker run --rm -v "$b64_data:/app/data" "$image" --version >/dev/null
for pair in \
    "JWT_SECRET:$b64_jwt" \
    "UPSTREAM_HEADER_KEY:$b64_upstream" \
    "DYNAMIC_ROUTE_KEY:$b64_dynamic" \
    "SETUP_TOKEN:$b64_setup"; do
    name=${pair%%:*}
    expected=${pair#*:}
    [ "$(read_secret "$b64_data" "$name")" = "$expected" ] \
        || fail_test "$name with trailing '=' padding was truncated on round-trip"
done

shell_data="$test_root/shell"
mkdir -p "$shell_data"
docker run --rm -v "$shell_data:/app/data" "$image" sh -c \
    'test ! -e /app/data/.meridian-secrets' \
    || fail_test 'an explicit shell command unexpectedly initialized application data'

admin_data="$test_root/admin"
mkdir -p "$admin_data"
if docker run --rm -v "$admin_data:/app/data" "$image" admin >"$test_root/admin.out" 2>&1; then
    fail_test 'an incomplete admin command unexpectedly succeeded'
fi
grep -Fq 'usage: meridian admin reset-password' "$test_root/admin.out" \
    || fail_test 'the admin command was not forwarded to Meridian'

if [ -S /var/run/docker.sock ] && command -v python3 >/dev/null 2>&1; then
    socket_test_root="$test_root/socket-gid"
    mkdir -p "$socket_test_root/bin" "$socket_test_root/data"
    cat > "$socket_test_root/bin/meridian" <<'STUB'
#!/bin/sh
set -eu
[ -r /var/run/docker.sock ] && [ -w /var/run/docker.sock ]
printf '%s:%s\n' "$(id -u)" "$(id -g)" > /app/data/socket-identity
STUB
    chmod 0755 "$socket_test_root/bin/meridian"

    for socket_gid in 0 20002; do
        socket_path="$socket_test_root/docker.sock"
        python3 - "$socket_path" <<'PY'
import os
import socket
import sys

path = sys.argv[1]
try:
    os.unlink(path)
except FileNotFoundError:
    pass
listener = socket.socket(socket.AF_UNIX, socket.SOCK_STREAM)
listener.bind(path)
listener.close()
PY
        docker run --rm --entrypoint /bin/sh -v "$socket_test_root:/socket-test" \
            "$image" -c 'chown "0:$1" /socket-test/docker.sock; chmod 0660 /socket-test/docker.sock' sh "$socket_gid"
        socket_before=$(stat -c '%u:%g:%a' "$socket_path")
        if [ "$socket_gid" -eq 0 ]; then
            docker run --rm --entrypoint /bin/sh \
                -v "$socket_test_root:/socket-test" \
                -v "$socket_test_root/data:/app/data" \
                -v "$socket_path:/var/run/docker.sock" \
                "$image" -c 'cp /socket-test/bin/meridian /app/socket-probe; rm /app/meridian; mv /app/socket-probe /app/meridian; exec /usr/local/bin/docker-entrypoint.sh meridian' \
                >/dev/null
        else
            docker run --rm --entrypoint /bin/sh \
                -v "$socket_test_root:/socket-test" \
                -v "$socket_test_root/data:/app/data" \
                -v "$socket_path:/var/run/docker.sock" \
                "$image" -c 'addgroup -g 20001 docker; cp /socket-test/bin/meridian /app/socket-probe; rm /app/meridian; mv /app/socket-probe /app/meridian; exec /usr/local/bin/docker-entrypoint.sh meridian' \
                >/dev/null
        fi
        selected_identity=$(docker run --rm --entrypoint /bin/sh -v "$socket_test_root/data:/app/data:ro" \
            "$image" -c 'cat /app/data/socket-identity')
        [ "$selected_identity" = "10001:$socket_gid" ] \
            || fail_test "socket GID $socket_gid selected $selected_identity as the primary identity"
        [ "$(stat -c '%u:%g:%a' "$socket_path")" = "$socket_before" ] \
            || fail_test "socket GID $socket_gid changed the host socket ownership or permissions"
    done
    printf 'docker socket GID tests passed\n'
else
    printf 'docker socket GID integration checks skipped (requires Linux Docker socket and Python 3)\n'
fi

printf 'docker entrypoint tests passed\n'
