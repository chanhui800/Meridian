#!/usr/bin/env bash
# shellcheck disable=SC2317,SC2329
set -euo pipefail

REPO_ROOT=$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)
TEST_ROOT=$(mktemp -d)
trap 'rm -rf -- "$TEST_ROOT"' EXIT
export MERIDIAN_INSTALL_DIR="${TEST_ROOT}/bin"
export MERIDIAN_DATA_DIR="${TEST_ROOT}/data"
export MERIDIAN_BACKUP_DIR="${TEST_ROOT}/backups"
export MERIDIAN_NGINX_ROOT="${TEST_ROOT}/nginx"
export MERIDIAN_NGINX_CONFIG="${TEST_ROOT}/nginx/conf.d/meridian-panel.conf"
# shellcheck disable=SC1091
source "${REPO_ROOT}/install.sh"

as_root() { "$@"; }
nginx_version=1.24.0
nginx() {
    [ "$#" -eq 1 ] && [ "$1" = -v ] || return 1
    printf 'nginx version: nginx/%s\n' "$nginx_version" >&2
}
reloads=0
nginx_test_and_reload() {
    reloads=$((reloads + 1))
    [ "${reject_candidate:-0}" != 1 ] || [ "$reloads" -gt 1 ]
}
assert_contains() { grep -Fq -- "$2" "$1" || { printf 'FAIL: missing %s\n' "$2" >&2; exit 1; }; }
assert_absent() { if grep -Fq -- "$2" "$1"; then printf 'FAIL: unexpected %s\n' "$2" >&2; exit 1; fi; }
assert_equal() { [ "$1" = "$2" ] || { printf 'FAIL: %s: expected %s got %s\n' "$3" "$1" "$2" >&2; exit 1; }; }

write_tls_fixture() {
    local generated="${TEST_ROOT}/generated.conf"
    mkdir -p "$(dirname -- "$NGINX_CONFIG")"
    write_panel_nginx_config panel.example.test 19090 "$generated"
    awk '
        /listen 80;/ { print "    listen 443 ssl; # managed by Certbot"; next }
        /listen \[::\]:80;/ { print "    listen [::]:443 ssl ipv6only=on; # managed by Certbot"; next }
        { print }
    ' "$generated" > "$NGINX_CONFIG"
}

write_single_tls_variant_fixture() {
    local variant="$1" generated="${TEST_ROOT}/generated.conf"
    mkdir -p "$(dirname -- "$NGINX_CONFIG")"
    write_panel_nginx_config panel.example.test 19090 "$generated"
    awk -v variant="$variant" '
        $0 == "    listen 80;" {
            if (variant == "quoted-listen") print "    \"listen\" 443 ssl;"
            else if (variant == "escaped-listen") print "    li\\sten 443 ssl;"
            else if (variant == "quoted-ssl") print "    listen 443 \"ssl\";"
            else if (variant == "escaped-ssl") print "    listen 443 s\\sl;"
            else if (variant == "hash-in-token") {
                print "    set $synthetic foo#bar;"
                print "    listen 443 ssl;"
            }
            else if (variant == "hash-after-variable") {
                print "    set $synthetic ${http_host}#tag;"
                print "    listen 443 ssl;"
            }
            else if (variant == "multiline-listen") {
                print "    listen 443"
                print "        ssl;"
            } else if (variant == "multiline-no-indent") {
                print "    listen"
                print "443"
                print "ssl;"
            } else if (variant == "multiline-with-comment") {
                print "    listen 443 # TLS options follow"
                print "        ssl;"
            }
            next
        }
        $0 == "    listen [::]:80;" { next }
        { print }
    ' "$generated" > "$NGINX_CONFIG"
}

for nginx_version in 1.18.0 1.24.0 1.25.0 1.25.1 1.26.3 2.0.0; do
    write_tls_fixture
    reloads=0
    if ! migrate_managed_nginx_redaction >"${TEST_ROOT}/migration.log" 2>&1; then
        cat "${TEST_ROOT}/migration.log" >&2
        exit 1
    fi
    assert_equal 1 "$reloads" 'TLS migration reloads once'
    case "$nginx_version" in
        1.18.0|1.24.0|1.25.0)
            assert_contains "$NGINX_CONFIG" 'listen 443 ssl http2; # managed by Certbot'
            assert_contains "$NGINX_CONFIG" 'listen [::]:443 ssl ipv6only=on http2; # managed by Certbot'
            assert_absent "$NGINX_CONFIG" 'http2 on;'
            ;;
        *)
            assert_contains "$NGINX_CONFIG" 'listen 443 ssl; # managed by Certbot'
            assert_contains "$NGINX_CONFIG" 'listen [::]:443 ssl ipv6only=on; # managed by Certbot'
            assert_equal 1 "$(grep -Fc 'http2 on;' "$NGINX_CONFIG")" 'one HTTP2 directive per HTTPS server'
            assert_absent "$NGINX_CONFIG" ' ssl http2;'
            ;;
    esac
    # shellcheck disable=SC2016
    for preserved in 'proxy_http_version 1.1;' 'proxy_set_header Upgrade $http_upgrade;' \
        'proxy_set_header Connection $meridian_connection_upgrade;' 'proxy_buffering off;' \
        'proxy_pass http://127.0.0.1:19090;' 'location = /api/events {'; do
        assert_contains "$NGINX_CONFIG" "$preserved"
    done
    cp "$NGINX_CONFIG" "${TEST_ROOT}/before-idempotent"
    migrate_managed_nginx_redaction >"${TEST_ROOT}/migration.log" 2>&1
    cmp -s "$NGINX_CONFIG" "${TEST_ROOT}/before-idempotent" || { echo 'FAIL: HTTP2 migration is not byte-idempotent' >&2; exit 1; }
    assert_equal 1 "$reloads" 'idempotent migration skips reload'
done

nginx_version=1.24.0
migrate_managed_nginx_redaction >"${TEST_ROOT}/migration.log" 2>&1
assert_absent "$NGINX_CONFIG" 'http2 on;'
assert_contains "$NGINX_CONFIG" 'listen 443 ssl http2;'
nginx_version=1.26.3
migrate_managed_nginx_redaction >"${TEST_ROOT}/migration.log" 2>&1
assert_contains "$NGINX_CONFIG" 'http2 on;'
assert_absent "$NGINX_CONFIG" ' ssl http2;'

for variant in http2-off top-level-http2-off top-level-http2-on compact-top-level-http2 quoted-top-level-http2 single-quoted-http2 escaped-http2 compact-server-http2 compact-listen quoted-listen escaped-listen quoted-ssl multiline-listen hash-hidden-custom-listener variable-hidden-custom-listener legacy-ssl-on duplicate-http2 custom-listener unknown-version; do
    write_tls_fixture
    # Nginx variables in the fixture must remain literal.
    # shellcheck disable=SC2016
    case "$variant" in
        http2-off) sed '/server_name/a\    http2 off;' "$NGINX_CONFIG" > "${TEST_ROOT}/variant" ;;
        top-level-http2-off) { printf 'http2 off;\n'; cat "$NGINX_CONFIG"; } > "${TEST_ROOT}/variant" ;;
        top-level-http2-on) { printf 'http2 on;\n'; cat "$NGINX_CONFIG"; } > "${TEST_ROOT}/variant" ;;
        compact-top-level-http2) { printf 'server_tokens off; http2 off;\n'; cat "$NGINX_CONFIG"; } > "${TEST_ROOT}/variant" ;;
        quoted-top-level-http2) { printf 'server_tokens off; "http2" off;\n'; cat "$NGINX_CONFIG"; } > "${TEST_ROOT}/variant" ;;
        single-quoted-http2) { printf "server_tokens off; 'http2' off;\n"; cat "$NGINX_CONFIG"; } > "${TEST_ROOT}/variant" ;;
        escaped-http2) { printf '%s\n' 'server_tokens off; h\ttp2 off;'; cat "$NGINX_CONFIG"; } > "${TEST_ROOT}/variant" ;;
        compact-server-http2) sed '/server_name/a\    server_tokens off; http2 off;' "$NGINX_CONFIG" > "${TEST_ROOT}/variant" ;;
        compact-listen) sed '/server_name/a\    server_tokens off; listen 8443 ssl;' "$NGINX_CONFIG" > "${TEST_ROOT}/variant" ;;
        quoted-listen) sed '/server_name/a\    "listen" 8443 ssl;' "$NGINX_CONFIG" > "${TEST_ROOT}/variant" ;;
        escaped-listen) sed '/server_name/a\    li\\sten 8443 ssl;' "$NGINX_CONFIG" > "${TEST_ROOT}/variant" ;;
        quoted-ssl) sed '/server_name/a\    listen 8443 "ssl";' "$NGINX_CONFIG" > "${TEST_ROOT}/variant" ;;
        multiline-listen) sed '/server_name/a\    listen 8443\n    ssl;' "$NGINX_CONFIG" > "${TEST_ROOT}/variant" ;;
        hash-hidden-custom-listener) sed '/server_name/a\    set $synthetic foo#bar; listen 8443 ssl;' "$NGINX_CONFIG" > "${TEST_ROOT}/variant" ;;
        variable-hidden-custom-listener) sed '/server_name/a\    set $synthetic ${http_host}#tag; listen 8443 ssl;' "$NGINX_CONFIG" > "${TEST_ROOT}/variant" ;;
        legacy-ssl-on) sed -e 's/listen 443 ssl;/listen 443;/' -e 's/listen \[::\]:443 ssl ipv6only=on;/listen [::]:443 ipv6only=on;/' -e '/server_name/a\    ssl on;' "$NGINX_CONFIG" > "${TEST_ROOT}/variant" ;;
        duplicate-http2) sed '/server_name/a\    http2 on;\n    http2 on;' "$NGINX_CONFIG" > "${TEST_ROOT}/variant" ;;
        custom-listener) sed 's/listen 443 ssl;/listen 8443 ssl;/' "$NGINX_CONFIG" > "${TEST_ROOT}/variant" ;;
        unknown-version) cp "$NGINX_CONFIG" "${TEST_ROOT}/variant"; nginx_version=unknown ;;
    esac
    cp "${TEST_ROOT}/variant" "$NGINX_CONFIG"
    cp "$NGINX_CONFIG" "${TEST_ROOT}/before-rejection"
    if migrate_managed_nginx_redaction >"${TEST_ROOT}/migration.log" 2>&1; then
        printf 'FAIL: unsupported TLS configuration accepted: %s\n' "$variant" >&2
        exit 1
    fi
    cmp -s "$NGINX_CONFIG" "${TEST_ROOT}/before-rejection" || { echo 'FAIL: rejected TLS configuration was changed' >&2; exit 1; }
done

# A single non-canonical HTTPS listener must still enter the strict migration
# parser. These forms cannot be safely normalized, so they are rejected intact.
nginx_version=1.24.0
for variant in quoted-listen escaped-listen quoted-ssl escaped-ssl multiline-listen multiline-no-indent multiline-with-comment; do
    write_single_tls_variant_fixture "$variant"
    cp "$NGINX_CONFIG" "${TEST_ROOT}/before-rejection"
    if migrate_managed_nginx_redaction >"${TEST_ROOT}/migration.log" 2>&1; then
        printf 'FAIL: isolated TLS listener bypassed validation: %s\n' "$variant" >&2
        exit 1
    fi
    assert_contains "${TEST_ROOT}/migration.log" 'Nginx HTTPS 监听或协议配置含自定义、不一致或无法识别的内容，已原样保留'
    cmp -s "$NGINX_CONFIG" "${TEST_ROOT}/before-rejection" || {
        printf 'FAIL: rejected isolated TLS configuration was changed: %s\n' "$variant" >&2
        exit 1
    }
done

# A hash embedded in an unquoted Nginx value is data, not a comment; it must
# not hide the only TLS listen from the pre-scan.
write_single_tls_variant_fixture hash-in-token
nginx_version=1.24.0
migrate_managed_nginx_redaction >"${TEST_ROOT}/migration.log" 2>&1 || {
    cat "${TEST_ROOT}/migration.log" >&2
    echo 'FAIL: canonical isolated TLS listener with an unquoted hash value was rejected' >&2
    exit 1
}
assert_contains "$NGINX_CONFIG" 'listen 443 ssl http2;'

# Windows-edited Nginx files may use CRLF; the carriage return is whitespace,
# not part of the `ssl` token that decides whether HTTP/2 migration is needed.
write_tls_fixture
awk '{ sub(/\r$/, ""); printf "%s\r\n", $0 }' "$NGINX_CONFIG" > "${TEST_ROOT}/crlf-config"
mv "${TEST_ROOT}/crlf-config" "$NGINX_CONFIG"
nginx_version=1.24.0
migrate_managed_nginx_redaction >"${TEST_ROOT}/migration.log" 2>&1 || {
    cat "${TEST_ROOT}/migration.log" >&2
    echo 'FAIL: CRLF HTTPS configuration was rejected' >&2
    exit 1
}
if ! grep -Fq 'listen 443 ssl http2;' "$NGINX_CONFIG"; then
    cat "${TEST_ROOT}/migration.log" >&2
    sed -n '1,24l' "$NGINX_CONFIG" >&2
    echo 'FAIL: CRLF HTTPS configuration did not enable HTTP/2' >&2
    exit 1
fi

write_single_tls_variant_fixture hash-after-variable
migrate_managed_nginx_redaction >"${TEST_ROOT}/migration.log" 2>&1 || {
    cat "${TEST_ROOT}/migration.log" >&2
    echo 'FAIL: canonical isolated TLS listener after a braced variable was rejected' >&2
    exit 1
}
assert_contains "$NGINX_CONFIG" 'listen 443 ssl http2;'

nginx_version=1.26.3
write_tls_fixture
cp "$NGINX_CONFIG" "${TEST_ROOT}/before-rollback"
reloads=0
reject_candidate=1
if migrate_managed_nginx_redaction >"${TEST_ROOT}/migration.log" 2>&1; then
    echo 'FAIL: failed Nginx candidate unexpectedly accepted' >&2
    exit 1
fi
cmp -s "$NGINX_CONFIG" "${TEST_ROOT}/before-rollback" || { echo 'FAIL: failed HTTP2 migration did not restore exact original bytes' >&2; exit 1; }
assert_equal 2 "$reloads" 'failed candidate validates restored config'
reject_candidate=0

printf 'server { listen 443 ssl; server_name unrelated.example.test; }\n' > "$NGINX_CONFIG"
cp "$NGINX_CONFIG" "${TEST_ROOT}/before-unmanaged"
reloads=0
migrate_managed_nginx_redaction >"${TEST_ROOT}/migration.log" 2>&1
cmp -s "$NGINX_CONFIG" "${TEST_ROOT}/before-unmanaged" || { echo 'FAIL: unmanaged Nginx configuration was changed' >&2; exit 1; }
assert_equal 0 "$reloads" 'unmanaged file is never reloaded'

write_panel_nginx_config panel.example.test 19090 "$NGINX_CONFIG"
nginx_version=unknown
reloads=0
migrate_managed_nginx_redaction >"${TEST_ROOT}/migration.log" 2>&1
assert_equal 1 "$reloads" 'HTTP-only configuration keeps the existing template migration without version detection'
migrate_managed_nginx_redaction >"${TEST_ROOT}/migration.log" 2>&1
assert_equal 1 "$reloads" 'HTTP-only migration stays idempotent without version detection'
assert_absent "$NGINX_CONFIG" 'http2 on;'

echo 'Managed Nginx HTTP2 migration tests passed'
