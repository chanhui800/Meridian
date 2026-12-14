#!/usr/bin/env bash
# shellcheck disable=SC2317,SC2329
# This file is a mock harness: the mock functions it defines are invoked
# indirectly by the sourced install.sh, which ShellCheck cannot statically
# trace, so every mock body would otherwise look unreachable.

set -euo pipefail

REPO_ROOT=$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)
bash "${REPO_ROOT}/tests/install_purge_guard_test.sh"
if [ "${MERIDIAN_INSTALL_TEST_FOCUS:-}" = purge-guard ]; then
    exit 0
fi
bash "${REPO_ROOT}/tests/install_online_update_test.sh"
bash "${REPO_ROOT}/tests/install_http2_test.sh"
TEST_ROOT=$(mktemp -d)

cleanup() {
    if [ "${EUID}" -eq 0 ] || [ "${MERIDIAN_INSTALL_TEST_FOCUS:-}" = bundled-update ] \
        || [ "${MERIDIAN_INSTALL_TEST_FOCUS:-}" = nginx ] \
        || [ "${MERIDIAN_INSTALL_TEST_FOCUS:-}" = migration ]; then
        rm -rf -- "$TEST_ROOT"
    else
        sudo rm -rf -- "$TEST_ROOT"
    fi
}
trap cleanup EXIT

export MERIDIAN_INSTALL_DIR="${TEST_ROOT}/bin"
export MERIDIAN_DATA_DIR="${TEST_ROOT}/data"
export MERIDIAN_BACKUP_DIR="${TEST_ROOT}/backups"
export MERIDIAN_SERVICE_FILE="${TEST_ROOT}/meridian.service"
export MERIDIAN_NGINX_CONFIG="${TEST_ROOT}/nginx/conf.d/meridian-panel.conf"
export MERIDIAN_NGINX_ROOT="${TEST_ROOT}/nginx"
export MERIDIAN_ASSUME_YES=1
# Exercise the legacy optional bundle path as well; production installers no
# longer store Agent binaries locally because Agents pull pinned Release assets.
export MERIDIAN_BUNDLE_AGENT_BINARIES=1

# The path is computed so this test works from an arbitrary checkout.
# shellcheck disable=SC1091
source "${REPO_ROOT}/install.sh"

# The documented curl | sudo bash form runs the script from stdin, where Bash
# leaves BASH_SOURCE as an empty array. Nounset must not abort before run_cli.
stdin_help=$(bash -s -- help < "${REPO_ROOT}/install.sh")
printf '%s' "$stdin_help" | grep -Fq 'Meridian 一键安装工具' \
    || { echo 'FAIL: stdin execution did not enter the CLI' >&2; exit 1; }

# Piped execution must read its menu choice from the controlling terminal,
# rather than the already-consumed script input. util-linux script provides a
# disposable PTY while Bash still reads the installer itself from stdin.
if command -v script >/dev/null 2>&1; then
    piped_menu=$(printf '0\n' | script -qec "bash < '${REPO_ROOT}/install.sh'" /dev/null)
    printf '%s' "$piped_menu" | grep -Fq '请选择 [0-5]:' \
        || { echo 'FAIL: piped menu was not attached to the terminal' >&2; exit 1; }
    if printf '%s' "$piped_menu" | grep -Fq '无效选项'; then
        echo 'FAIL: piped menu did not read the terminal selection' >&2
        exit 1
    fi
fi

assert_eq() {
    local expected="$1" actual="$2" label="$3"
    if [ "$expected" != "$actual" ]; then
        printf 'FAIL: %s: expected %q, got %q\n' "$label" "$expected" "$actual" >&2
        exit 1
    fi
}

assert_file() {
    [ -f "$1" ] || { printf 'FAIL: missing file %s\n' "$1" >&2; exit 1; }
}

assert_dir() {
    [ -d "$1" ] || { printf 'FAIL: missing directory %s\n' "$1" >&2; exit 1; }
}

assert_contains() {
    local file="$1" value="$2"
    grep -Fq -- "$value" "$file" || { printf 'FAIL: %s does not contain %s\n' "$file" "$value" >&2; exit 1; }
}

assert_not_contains() {
    local file="$1" value="$2"
    if grep -Fiq -- "$value" "$file"; then
        printf 'FAIL: %s unexpectedly contains %s\n' "$file" "$value" >&2
        exit 1
    fi
}

write_legacy_systemd_service() {
    cat > "$SERVICE_FILE" <<UNIT
[Unit]
Description=Meridian test service
[Service]
EnvironmentFile=${DATA_DIR}/.env
ExecStart=${INSTALL_DIR}/${BIN_NAME}
RestrictAddressFamilies=AF_UNIX AF_INET AF_INET6
UNIT
}

run_test_root_command() {
    local command_name="$1" arg
    shift
    if [ "$command_name" != install ]; then
        command "$command_name" "$@"
        return
    fi

    local install_args=()
    while [ "$#" -gt 0 ]; do
        arg="$1"
        shift
        case "$arg" in
            -o|-g)
                [ "$#" -gt 0 ] || return 1
                shift
                ;;
            *) install_args+=("$arg") ;;
        esac
    done
    command install "${install_args[@]}"
}

# Systemd migration fixtures stay user-owned. Model only the root identity,
# but keep real modes, file operations, service mocks and rollback behavior.
run_migration_root_command() {
    case "$1" in
        install) run_test_root_command "$@" ;;
        chown)
            [ "$#" -eq 3 ] && [ "$2" = "root:$ROOT_GROUP" ] || return 1
            case "$3" in
                "$INSTALL_DIR/meridian-update-helper"|"$UPDATE_SERVICE_FILE"|"$UPDATE_ACCEPT_SERVICE_FILE") return 0 ;;
                *) return 1 ;;
            esac
            ;;
        stat)
            if [ "$#" -eq 4 ] && [ "$2" = -c ] && [ "$3" = '%u:%a' ]; then
                case "$4" in
                    "$INSTALL_DIR/meridian-update-helper"|"$UPDATE_SERVICE_FILE"|"$UPDATE_ACCEPT_SERVICE_FILE")
                        local mode
                        mode=$(command stat -c %a "$4") || return 1
                        printf '0:%s\n' "$mode"
                        return
                        ;;
                esac
            fi
            "$@"
            ;;
        *) "$@" ;;
    esac
}

run_as_test_root() {
    if [ "${EUID}" -eq 0 ]; then
        command "$@"
    else
        sudo "$@"
    fi
}

run_bundled_update_failure_tests() {
    local failure_site scenario_root binary_name scenario_code
    for failure_site in meridian-agent-linux-amd64 meridian-agent-linux-arm64 meridian-agent; do
        scenario_root="${TEST_ROOT}/bundle-failure-${failure_site}"
        mkdir -p "$scenario_root/bin" "$scenario_root/data" "$scenario_root/backups" "$scenario_root/tmp"
        for binary_name in meridian meridian-agent meridian-agent-linux-amd64 meridian-agent-linux-arm64; do
            printf '#!/usr/bin/env sh\nprintf "v9.9.11\\n"\n' > "$scenario_root/bin/$binary_name"
            chmod 0755 "$scenario_root/bin/$binary_name"
        done
        printf 'JWT_SECRET=synthetic-bundle-legacy-jwt-00000000000000000000\nPORT=9090\nDB_PATH=%s/data/meridian.db\n' \
            "$scenario_root" > "$scenario_root/data/.env"
        chmod 0600 "$scenario_root/data/.env"
        printf 'previous database\n' > "$scenario_root/data/meridian.db"
        cp "$scenario_root/data/.env" "$scenario_root/env.before"
        cp "$scenario_root/data/meridian.db" "$scenario_root/db.before"
        printf '#!/usr/bin/env sh\nprintf "v9.9.12\\n"\n' > "$scenario_root/payload"
        chmod 0755 "$scenario_root/payload"
        cat > "$scenario_root/run.sh" <<'FAULT'
#!/usr/bin/env bash
set -euo pipefail
# shellcheck disable=SC1091
source "${AGENT_TEST_REPO}/install.sh"
init_privilege() { ROOT_PREFIX=(); }
is_systemd() { return 1; }
ensure_no_manual_process() { return 0; }
validate_existing_secret_configuration() { return 0; }
migrate_managed_nginx_redaction() { return 0; }
restore_data_permissions() { return 0; }
get_latest_version() { printf 'v9.9.12\n'; }
detect_platform() { printf 'linux-amd64\n'; }
prepare_data_and_config() {
    printf 'configuration changed\n' >> "${DATA_DIR}/.env"
    printf 'database changed\n' >> "${DATA_DIR}/meridian.db"
}
download() {
    if [[ "$1" == */SHA256SUMS ]]; then
        local digest
        digest=$(sha256_file "$AGENT_TEST_ROOT/payload")
        printf '%s  meridian-linux-amd64\n%s  meridian-agent-linux-amd64\n%s  meridian-agent-linux-arm64\n' \
            "$digest" "$digest" "$digest" > "$2"
    else
        cp "$AGENT_TEST_ROOT/payload" "$2"
    fi
}
as_root() {
    local operation="$1" target directories=0
    shift
    case "$operation" in
        install)
            target="${!#}"
            if [ "$target" = "$INSTALL_DIR/$AGENT_TEST_FAILURE_SITE.new" ]; then
                printf 'injected bundled Agent replacement failure\n' >&2
                return 57
            fi
            local arguments=()
            while [ "$#" -gt 0 ]; do
                case "$1" in
                    -o|-g) shift 2 ;;
                    -d) directories=1; shift ;;
                    -m) shift 2 ;;
                    *) arguments+=("$1"); shift ;;
                esac
            done
            if [ "$directories" -eq 1 ]; then
                mkdir -p "${arguments[@]}"
            else
                command install -m 0755 "${arguments[@]}"
            fi
            ;;
        chown|chmod) return 0 ;; # Identity/modes are covered by the normal Linux tests.
        *) command "$operation" "$@" ;;
    esac
}
do_update
FAULT
        scenario_code=0
        AGENT_TEST_REPO="$REPO_ROOT" AGENT_TEST_ROOT="$scenario_root" AGENT_TEST_FAILURE_SITE="$failure_site" \
            MERIDIAN_ROOT_GROUP=synthetic-test-group MERIDIAN_INSTALL_DIR="$scenario_root/bin" \
            MERIDIAN_DATA_DIR="$scenario_root/data" MERIDIAN_BACKUP_DIR="$scenario_root/backups" \
            TMPDIR="$scenario_root/tmp" bash "$scenario_root/run.sh" > "$scenario_root/run.log" 2>&1 || scenario_code=$?
        if [ "$scenario_code" -eq 0 ]; then
            fail "bundled replacement failure was swallowed: $failure_site"
        fi
        assert_contains "$scenario_root/run.log" 'injected bundled Agent replacement failure'
        for binary_name in meridian meridian-agent meridian-agent-linux-amd64 meridian-agent-linux-arm64; do
            assert_eq 'v9.9.11' "$("$scenario_root/bin/$binary_name" --version)" "partial update restores $binary_name after $failure_site fails"
        done
        cmp -s "$scenario_root/env.before" "$scenario_root/data/.env" || { echo 'FAIL: partial update did not restore configuration' >&2; exit 1; }
        cmp -s "$scenario_root/db.before" "$scenario_root/data/meridian.db" || { echo 'FAIL: partial update did not restore data' >&2; exit 1; }
    done
}

if [ "${MERIDIAN_INSTALL_TEST_FOCUS:-}" != nginx ]; then
    run_bundled_update_failure_tests
fi
if [ "${MERIDIAN_INSTALL_TEST_FOCUS:-}" = bundled-update ]; then
    echo 'bundled update fault tests passed'
    exit 0
fi

# Dynamic self-target protection snapshots local interface addresses at startup.
# Go uses a netlink route socket for that enumeration on Linux, so the hardened
# service must permit AF_NETLINK in addition to its proxy socket families.
assert_eq 'AF_UNIX AF_INET AF_INET6 AF_NETLINK' "$SYSTEMD_RESTRICT_ADDRESS_FAMILIES" \
    'systemd address families support interface discovery'

for valid in example.com panel.example.com xn--fsqu00a.xn--0zwm56d; do
    valid_domain "$valid" || { printf 'FAIL: valid domain rejected: %s\n' "$valid" >&2; exit 1; }
done
for invalid in \
    'https://example.com' 'example.com/path' 'example.com:443' '127.0.0.1' \
    '*.example.com' 'example..com' '-example.com' 'example.com-' 'localhost' \
    'example.com;touch /tmp/x' 'EXAMPLE.COM'; do
    if valid_domain "$invalid"; then
        printf 'FAIL: invalid domain accepted: %s\n' "$invalid" >&2
        exit 1
    fi
done

for unsafe_path in / /opt/ /opt/../opt /tmp//meridian; do
    if MERIDIAN_DATA_DIR="$unsafe_path" bash -c 'source "$1"; validate_data_dir' _ "${REPO_ROOT}/install.sh" >/dev/null 2>&1; then
        printf 'FAIL: unsafe data directory accepted: %s\n' "$unsafe_path" >&2
        exit 1
    fi
done
if MERIDIAN_BACKUP_DIR=/var/ bash -c 'source "$1"; validate_backup_dir' _ "${REPO_ROOT}/install.sh" >/dev/null 2>&1; then
    echo 'FAIL: unsafe backup directory accepted' >&2
    exit 1
fi

# Pre-release/build suffixes must not corrupt numeric version comparison:
# v1.5.6-rc1 is patch 6, not patch 61.
version_gt v1.5.10 v1.5.6-rc1 || { echo 'FAIL: v1.5.10 must be newer than v1.5.6-rc1' >&2; exit 1; }
version_gt v1.5.6-rc1 v1.5.5 || { echo 'FAIL: v1.5.6-rc1 must be newer than v1.5.5' >&2; exit 1; }
version_gt v1.6.0-rc1 v1.5.10 || { echo 'FAIL: v1.6.0-rc1 must be newer than v1.5.10' >&2; exit 1; }
version_gt v2.0.0-beta.1 v1.9.9 || { echo 'FAIL: v2.0.0-beta.1 must be newer than v1.9.9' >&2; exit 1; }
version_gt v1.5.7 v1.5.6-rc1 || { echo 'FAIL: v1.5.7 must be newer than v1.5.6-rc1' >&2; exit 1; }
if version_gt v1.5.6-rc1 v1.5.6; then
    echo 'FAIL: v1.5.6-rc1 must not compare as newer than v1.5.6' >&2
    exit 1
fi
if version_gt v1.5.6 v1.5.6-rc1; then
    echo 'FAIL: v1.5.6 must not compare as newer than v1.5.6-rc1' >&2
    exit 1
fi
if version_gt v1.5.6+beta2 v1.5.6; then
    echo 'FAIL: v1.5.6+beta2 must not compare as newer than v1.5.6' >&2
    exit 1
fi
if version_gt v1.5.6 v1.5.6; then
    echo 'FAIL: equal versions must not compare as newer' >&2
    exit 1
fi
if version_gt v1.5.6 v1.5.10; then
    echo 'FAIL: v1.5.6 must not compare as newer than v1.5.10' >&2
    exit 1
fi

package_log="${TEST_ROOT}/package.log"
for manager in apt dnf yum apk pacman; do
    : > "$package_log"
    (
        as_root() { printf '%s\n' "$*" >> "$package_log"; }
        install_panel_packages "$manager"
    )
    assert_contains "$package_log" nginx
    assert_contains "$package_log" certbot
done

mkdir -p "$(dirname -- "$NGINX_CONFIG")"
generated_nginx="${TEST_ROOT}/generated-nginx.conf"
nginx_http2_syntax() { printf 'listen\n'; }
write_panel_nginx_config panel.example.com 19090 "$generated_nginx"
assert_contains "$generated_nginx" "$NGINX_MARKER"
assert_contains "$generated_nginx" 'proxy_pass http://127.0.0.1:19090;'
# The dollar sign is intentionally literal Nginx syntax.
# shellcheck disable=SC2016
assert_contains "$generated_nginx" 'proxy_set_header Upgrade $http_upgrade;'
assert_contains "$generated_nginx" 'proxy_buffering off;'
assert_contains "$generated_nginx" 'client_max_body_size 1m;'
assert_contains "$generated_nginx" 'location = /api/backup/restore {'
assert_contains "$generated_nginx" 'client_max_body_size 260m;'
assert_contains "$generated_nginx" 'location = /api/site-icon-pack {'
assert_contains "$generated_nginx" 'location = /api/site-icon-packs {'
# The dollar sign anchors the numeric item route in literal Nginx syntax.
# shellcheck disable=SC2016
assert_contains "$generated_nginx" 'location ~ ^/api/site-icon-packs/[0-9]+$ {'
assert_eq '3' "$(grep -Fc 'client_max_body_size 4160k;' "$generated_nginx")" 'bounded icon upload routes'
# Every upload route keeps the normalized proxy identity and streaming policy.
# shellcheck disable=SC2016
awk '
    /^[[:space:]]*location (= \/api\/(backup\/restore|site-icon-pack|site-icon-packs)|~ \^\/api\/site-icon-packs\/\[0-9\]\+\$) \{/ {
        upload=1
        routes++
        request_streaming=0
        response_streaming=0
        real_ip=0
        forwarded_for=0
        forwarded_proto=0
        backend=0
    }
    upload && $0 == "        proxy_request_buffering off;" { request_streaming++ }
    upload && $0 == "        proxy_buffering off;" { response_streaming++ }
    upload && $0 == "        proxy_set_header X-Real-IP $remote_addr;" { real_ip++ }
    upload && $0 == "        proxy_set_header X-Forwarded-For $remote_addr;" { forwarded_for++ }
    upload && $0 == "        proxy_set_header X-Forwarded-Proto $scheme;" { forwarded_proto++ }
    upload && $0 == "        proxy_pass http://127.0.0.1:19090;" { backend++ }
    upload && $0 == "    }" {
        if (request_streaming != 1 || response_streaming != 1 || real_ip != 1 || forwarded_for != 1 || forwarded_proto != 1 || backend != 1) invalid=1
        upload=0
    }
    END { if (routes != 4 || upload || invalid) exit 1 }
' "$generated_nginx" || { echo 'FAIL: upload route lost proxy identity or streaming policy' >&2; exit 1; }
# shellcheck disable=SC2016
assert_contains "$generated_nginx" 'map $uri $meridian_log_path {'
assert_contains "$generated_nginx" '~^/_meridian/d/ /_meridian/d/[REDACTED];'
# shellcheck disable=SC2016
assert_contains "$generated_nginx" '"$request_method $meridian_log_path $server_protocol"'
# shellcheck disable=SC2016
assert_not_contains "$generated_nginx" '$request_uri'
# shellcheck disable=SC2016
assert_not_contains "$generated_nginx" '$http_referer'
for forbidden in 50001 target_url playback '/emby' '/Items/' 'System/Info'; do
    assert_not_contains "$generated_nginx" "$forbidden"
done


write_legacy_managed_nginx() {
    mkdir -p "$(dirname -- "$NGINX_CONFIG")"
    printf '%s\n' "$NGINX_MARKER" > "$NGINX_CONFIG"
    cat >> "$NGINX_CONFIG" <<'LEGACYNGINX'
map $http_upgrade $meridian_connection_upgrade {
    default upgrade;
    '' close;
}

server {
    listen 443 ssl; # managed by Certbot
    server_name panel.example.com;
    ssl_certificate /etc/letsencrypt/live/panel.example.com/fullchain.pem; # managed by Certbot
    ssl_certificate_key /etc/letsencrypt/live/panel.example.com/privkey.pem; # managed by Certbot
    include /etc/letsencrypt/options-ssl-nginx.conf; # managed by Certbot
    ssl_dhparam /etc/letsencrypt/ssl-dhparams.pem; # managed by Certbot
    ssl_protocols TLSv1.2 TLSv1.3;
    add_header Strict-Transport-Security "max-age=63072000" always;

    location / {
        proxy_pass http://127.0.0.1:9090;
        proxy_set_header Host $host;
    }
}

server {
    if ($host = panel.example.com) {
        return 301 https://$host$request_uri;
    } # managed by Certbot
    listen 80;
    server_name panel.example.com;
    return 404; # managed by Certbot
}
LEGACYNGINX
}

# A marker-owned v1.7/Certbot configuration is migrated in place. TLS and
# arbitrary Certbot-owned directives survive, every server gets the redacted
# access log, and running maintenance again is byte-for-byte idempotent.
nginx_migration_log="${TEST_ROOT}/nginx-migration-validation.log"
: > "$nginx_migration_log"
write_legacy_managed_nginx
if ! (
    as_root() { run_test_root_command "$@"; }
    nginx_test_and_reload() { printf 'validate\n' >> "$nginx_migration_log"; }
    migrate_managed_nginx_redaction
); then
    echo 'FAIL: managed v1.7 Nginx migration failed' >&2
    exit 1
fi
assert_contains "$NGINX_CONFIG" "$NGINX_REDACTION_MARKER"
# The dollar signs below are literal Nginx syntax.
# shellcheck disable=SC2016
assert_contains "$NGINX_CONFIG" 'map $uri $meridian_log_path {'
assert_contains "$NGINX_CONFIG" '~^/_meridian/d/ /_meridian/d/[REDACTED];'
# shellcheck disable=SC2016
assert_contains "$NGINX_CONFIG" '"$request_method $meridian_log_path $server_protocol"'
assert_contains "$NGINX_CONFIG" 'large_client_header_buffers 4 32k;'
assert_contains "$NGINX_CONFIG" 'client_max_body_size 260m;'
assert_eq '3' "$(grep -Fc 'client_max_body_size 4160k;' "$NGINX_CONFIG")" 'migrated icon upload routes'
assert_eq '2' "$(grep -Fc 'access_log /var/log/nginx/meridian_access.log meridian_redacted;' "$NGINX_CONFIG")" \
    'redacted access log count'
assert_contains "$NGINX_CONFIG" 'ssl_certificate /etc/letsencrypt/live/panel.example.com/fullchain.pem; # managed by Certbot'
assert_contains "$NGINX_CONFIG" 'ssl_certificate_key /etc/letsencrypt/live/panel.example.com/privkey.pem; # managed by Certbot'
assert_contains "$NGINX_CONFIG" 'include /etc/letsencrypt/options-ssl-nginx.conf; # managed by Certbot'
assert_contains "$NGINX_CONFIG" 'ssl_protocols TLSv1.2 TLSv1.3;'
assert_contains "$NGINX_CONFIG" 'add_header Strict-Transport-Security "max-age=63072000" always;'
assert_eq '1' "$(grep -c '^validate$' "$nginx_migration_log")" 'migration validation count'
migrated_nginx_hash=$(sha256_file "$NGINX_CONFIG")
(
    as_root() { run_test_root_command "$@"; }
    nginx_test_and_reload() { printf 'validate\n' >> "$nginx_migration_log"; }
    migrate_managed_nginx_redaction
)
assert_eq "$migrated_nginx_hash" "$(sha256_file "$NGINX_CONFIG")" 'idempotent Nginx migration'
assert_eq '1' "$(grep -c '^validate$' "$nginx_migration_log")" 'idempotent migration skips reload'

# Complete-looking redaction components are still rejected before any rewrite
# or reload unless the map is semantically canonical and the log_format is the
# exact safe definition. These fixtures all satisfied the former substring
# component counter.
canonical_redacted_nginx="${TEST_ROOT}/nginx-redaction-canonical.conf"
cp "$NGINX_CONFIG" "$canonical_redacted_nginx"

assert_nginx_migration_rejected_unchanged() {
    local label="$1"
    local expected="${TEST_ROOT}/nginx-${label}.expected"
    local reload_log="${TEST_ROOT}/nginx-${label}.reload"
    cp "$NGINX_CONFIG" "$expected"
    : > "$reload_log"
    if (
        as_root() { run_test_root_command "$@"; }
        nginx_test_and_reload() { printf 'unexpected\n' >> "$reload_log"; }
        migrate_managed_nginx_redaction
    ); then
        printf 'FAIL: unsafe Nginx fixture was accepted: %s\n' "$label" >&2
        exit 1
    fi
    cmp -s "$NGINX_CONFIG" "$expected" \
        || { printf 'FAIL: rejected Nginx fixture changed bytes: %s\n' "$label" >&2; exit 1; }
    [ ! -s "$reload_log" ] \
        || { printf 'FAIL: rejected Nginx fixture triggered reload: %s\n' "$label" >&2; exit 1; }
    if [ -e "${NGINX_CONFIG}.new" ] || [ -e "${NGINX_CONFIG}.restore" ]; then
        printf 'FAIL: rejected Nginx fixture left staging files: %s\n' "$label" >&2
        exit 1
    fi
}

# Already-redacted configurations from the preceding installer receive the
# bounded upload routes too, without changing their TLS or redaction state.
awk -v start="$NGINX_UPLOAD_START_MARKER" -v end="$NGINX_UPLOAD_END_MARKER" '
    $0 == start { skipping=1; next }
    $0 == end { skipping=0; next }
    !skipping { print }
' "$canonical_redacted_nginx" > "$NGINX_CONFIG"
(
    as_root() { run_test_root_command "$@"; }
    nginx_test_and_reload() { return 0; }
    migrate_managed_nginx_redaction
)
cmp -s "$canonical_redacted_nginx" "$NGINX_CONFIG" \
    || { echo 'FAIL: redacted legacy vhost did not receive the canonical upload migration' >&2; exit 1; }

awk '
    /client_max_body_size 260m;/ { sub(/260m/, "0") }
    { print }
' "$canonical_redacted_nginx" > "$NGINX_CONFIG"
assert_nginx_migration_rejected_unchanged unbounded-upload-limit

# shellcheck disable=SC2016
awk '
    $0 == "    location ~ ^/api/site-icon-packs/[0-9]+$ {" { print "    location ~ ^/api/site-icon-packs/.* {"; next }
    { print }
' "$canonical_redacted_nginx" > "$NGINX_CONFIG"
assert_nginx_migration_rejected_unchanged widened-icon-route

# shellcheck disable=SC2016
awk '
    /# Meridian bounded panel uploads/ { upload=1 }
    /# End Meridian bounded panel uploads/ { upload=0 }
    upload && /proxy_set_header X-Real-IP / { print "        proxy_set_header X-Real-IP $http_x_real_ip;"; next }
    { print }
' "$canonical_redacted_nginx" > "$NGINX_CONFIG"
assert_nginx_migration_rejected_unchanged client-controlled-proxy-identity

awk '
    $0 == "    location / {" { print "    location ^~ /api/ { client_max_body_size 0; }" }
    { print }
' "$canonical_redacted_nginx" > "$NGINX_CONFIG"
assert_nginx_migration_rejected_unchanged custom-api-location

awk '
    $0 == "    location / {" { generic=1 }
    generic && /proxy_pass / { sub(/:9090;/, ":9091;") }
    { print }
' "$canonical_redacted_nginx" > "$NGINX_CONFIG"
assert_nginx_migration_rejected_unchanged inconsistent-proxy-target

# The older connection_upgrade map name remains usable by all inserted routes.
write_legacy_managed_nginx
sed 's/meridian_connection_upgrade/connection_upgrade/g' "$NGINX_CONFIG" > "${TEST_ROOT}/nginx-old-upgrade-map.conf"
cp "${TEST_ROOT}/nginx-old-upgrade-map.conf" "$NGINX_CONFIG"
(
    as_root() { run_test_root_command "$@"; }
    nginx_test_and_reload() { return 0; }
    migrate_managed_nginx_redaction
)
# shellcheck disable=SC2016
assert_contains "$NGINX_CONFIG" 'proxy_set_header Connection $connection_upgrade;'
# shellcheck disable=SC2016
assert_not_contains "$NGINX_CONFIG" 'proxy_set_header Connection $meridian_connection_upgrade;'
old_map_hash=$(sha256_file "$NGINX_CONFIG")
(
    as_root() { run_test_root_command "$@"; }
    nginx_test_and_reload() { return 0; }
    migrate_managed_nginx_redaction
)
assert_eq "$old_map_hash" "$(sha256_file "$NGINX_CONFIG")" 'legacy map upload migration remains idempotent'

# Higher-priority upload siblings must never bypass controls attached only to
# a user-modified generic location. Reject every non-template directive before
# replacing the file or asking Nginx to validate/reload it.
# The dollar signs below are literal Nginx variables in the fixtures.
# shellcheck disable=SC2016
for generic_control in \
    'auth_basic "Restricted panel";' \
    'auth_basic_user_file /etc/nginx/panel.htpasswd;' \
    'allow 192.0.2.7;' \
    'deny all;' \
    'auth_request /authenticate;' \
    'satisfy any;' \
    'limit_except GET { deny all; }' \
    'if ($request_method = POST) { return 403; }' \
    'return 403;' \
    'rewrite ^ /authenticate last;' \
    'include /etc/nginx/panel-access.conf;' \
    'limit_req zone=panel burst=1;' \
    'proxy_set_header Authorization "";' \
    'proxy_set_header X-Real-IP $http_x_real_ip;'; do
    write_legacy_managed_nginx
    generic_control_name=${generic_control%% *}
    awk -v control="$generic_control" '
        { print }
        $0 == "    location / {" { print "        " control }
    ' "$NGINX_CONFIG" > "${TEST_ROOT}/nginx-custom-generic.conf"
    cp "${TEST_ROOT}/nginx-custom-generic.conf" "$NGINX_CONFIG"
    assert_nginx_migration_rejected_unchanged "generic-${generic_control_name}"
done

server_control_index=0
for server_control in \
    'include /etc/nginx/panel-routes.conf;' \
    'ssl_protocols TLSv1.2 TLSv1.3; include /etc/nginx/panel-routes.conf;' \
    'add_header X-Panel managed; location ~ ^/api/backup/ { deny all; }' \
    'add_header X-Panel managed#custom; location ~ ^/api/backup/ { deny all; }' \
    'add_header X-Panel "managed#custom"; location ~ ^/api/backup/ { deny all; }' \
    '"include" /etc/nginx/panel-routes.conf;' \
    'inc\lude /etc/nginx/panel-routes.conf;' \
    '"location" ~ ^/api/backup/ { deny all; }' \
    'lo\cation ~ ^/api/backup/ { deny all; }'; do
    write_legacy_managed_nginx
    server_control_index=$((server_control_index + 1))
    # Read fixture contents from a file, so awk -v does not reinterpret their
    # intentional backslash escapes before the Nginx validator sees them.
    server_control_file="${TEST_ROOT}/nginx-server-control"
    printf '%s\n' "$server_control" > "$server_control_file"
    awk -v control_file="$server_control_file" '
        BEGIN { getline control < control_file; close(control_file) }
        { print }
        $0 == "    server_name panel.example.com;" { print "    " control }
    ' "$NGINX_CONFIG" > "${TEST_ROOT}/nginx-custom-server.conf"
    cp "${TEST_ROOT}/nginx-custom-server.conf" "$NGINX_CONFIG"
    assert_nginx_migration_rejected_unchanged "server-hidden-route-${server_control_index}"
done

# A hash inside a value is not a comment. Quoted text and a comment after an
# actual token boundary must not be mistaken for active include/location rules.
for server_comment in \
    'add_header X-Panel "managed#custom; location hidden; include hidden";' \
    'add_header X-Panel managed; # location ~ ^/api/backup/ { deny all; }'; do
    write_legacy_managed_nginx
    server_control_file="${TEST_ROOT}/nginx-server-comment"
    printf '%s\n' "$server_comment" > "$server_control_file"
    awk -v control_file="$server_control_file" '
        BEGIN { getline control < control_file; close(control_file) }
        { print }
        $0 == "    server_name panel.example.com;" { print "    " control }
    ' "$NGINX_CONFIG" > "${TEST_ROOT}/nginx-comment-server.conf"
    cp "${TEST_ROOT}/nginx-comment-server.conf" "$NGINX_CONFIG"
    (
        as_root() { run_test_root_command "$@"; }
        nginx_test_and_reload() { return 0; }
        migrate_managed_nginx_redaction
    )
    assert_contains "$NGINX_CONFIG" "$server_comment"
done

unsafe_log_format="log_format meridian_redacted '\$remote_addr \"\$request_uri\"';"
awk -v unsafe="$unsafe_log_format" '
    /^log_format meridian_redacted / { print unsafe; next }
    { print }
' "$canonical_redacted_nginx" > "$NGINX_CONFIG"
assert_nginx_migration_rejected_unchanged unsafe-request-uri-log

# shellcheck disable=SC2016
awk '
    $0 == "    ~^/_meridian/d/ /_meridian/d/[REDACTED];" {
        print "    ~^/_meridian/d/ $uri;"
    }
    { print }
' "$canonical_redacted_nginx" > "$NGINX_CONFIG"
assert_nginx_migration_rejected_unchanged unsafe-earlier-map-rule

cat "$canonical_redacted_nginx" > "$NGINX_CONFIG"
cat >> "$NGINX_CONFIG" <<'AMBIGUOUSMAP'

map $request_uri $meridian_log_path {
    default $request_uri;
}
AMBIGUOUSMAP
assert_nginx_migration_rejected_unchanged extra-same-name-map

# shellcheck disable=SC2016
awk '
    $0 == "    default $uri;" { next }
    { print }
' "$canonical_redacted_nginx" > "$NGINX_CONFIG"
assert_nginx_migration_rejected_unchanged incomplete-map

# Validation/reload failure restores the exact original bytes and validates the
# restored configuration once; no partly migrated file is left behind.
write_legacy_managed_nginx
cp "$NGINX_CONFIG" "${TEST_ROOT}/nginx-migration.expected"
nginx_failure_attempt="${TEST_ROOT}/nginx-failure-attempt"
printf '0\n' > "$nginx_failure_attempt"
if (
    as_root() { run_test_root_command "$@"; }
    nginx_test_and_reload() {
        local attempt
        attempt=$(cat "$nginx_failure_attempt")
        attempt=$((attempt + 1))
        printf '%s\n' "$attempt" > "$nginx_failure_attempt"
        [ "$attempt" -ne 1 ]
    }
    migrate_managed_nginx_redaction
); then
    echo 'FAIL: Nginx validation failure unexpectedly succeeded' >&2
    exit 1
fi
cmp -s "$NGINX_CONFIG" "${TEST_ROOT}/nginx-migration.expected" \
    || { echo 'FAIL: Nginx migration rollback was not byte-exact' >&2; exit 1; }
assert_eq '2' "$(cat "$nginx_failure_attempt")" 'failed migration rollback validation count'
if [ -e "${NGINX_CONFIG}.new" ] || [ -e "${NGINX_CONFIG}.restore" ]; then
    echo 'FAIL: failed Nginx migration left staging files' >&2
    exit 1
fi

# An unowned target is never rewritten or passed to the Nginx reload path.
printf 'server { listen 443 ssl; server_name unrelated.example.com; }\n' > "$NGINX_CONFIG"
cp "$NGINX_CONFIG" "${TEST_ROOT}/nginx-unowned.expected"
: > "$nginx_migration_log"
(
    as_root() { run_test_root_command "$@"; }
    nginx_test_and_reload() { printf 'unexpected\n' >> "$nginx_migration_log"; }
    migrate_managed_nginx_redaction
)
cmp -s "$NGINX_CONFIG" "${TEST_ROOT}/nginx-unowned.expected" \
    || { echo 'FAIL: unowned Nginx config was modified by migration' >&2; exit 1; }
[ ! -s "$nginx_migration_log" ] \
    || { echo 'FAIL: unowned Nginx config triggered validation/reload' >&2; exit 1; }
conflict_file="${NGINX_ROOT}/sites-enabled/existing-panel"
mkdir -p "$(dirname -- "$conflict_file")"
printf 'server { server_name panel.example.com; }\n' > "$conflict_file"
find_domain_conflict panel.example.com || { echo 'FAIL: Nginx domain conflict was not detected' >&2; exit 1; }
assert_eq "$conflict_file" "$NGINX_CONFLICT_PATH" 'conflicting Nginx path'
rm -f -- "$conflict_file"

# Wildcard and regex server names can also claim the requested host. Regexes
# are deliberately treated as conflicts because reliably evaluating arbitrary
# Nginx regular expressions in the installer would be unsafe.
for server_name in '*.example.com' '.example.com' 'panel.*' '~^unrelated\.example\.net$'; do
    printf 'server { server_name %s; }\n' "$server_name" > "$conflict_file"
    find_domain_conflict panel.example.com || {
        printf 'FAIL: Nginx wildcard/regex conflict was not detected: %s\n' "$server_name" >&2
        exit 1
    }
    assert_eq "$conflict_file" "$NGINX_CONFLICT_PATH" "wildcard/regex conflict path: $server_name"
done
rm -f -- "$conflict_file"

printf 'server {\n  server_name\n    panel.example.com\n    www.panel.example.com;\n}\n' > "$conflict_file"
find_domain_conflict panel.example.com || { echo 'FAIL: multiline Nginx server_name conflict was not detected' >&2; exit 1; }
rm -f -- "$conflict_file"

printf 'server { server_name *.unrelated.example; }\n' > "$conflict_file"
if find_domain_conflict panel.example.com; then
    echo 'FAIL: unrelated Nginx wildcard was treated as a conflict' >&2
    exit 1
fi
rm -f -- "$conflict_file"

printf 'server { server_name unrelated.example.com; }\n' > "$NGINX_CONFIG"
if (
    as_root() { run_test_root_command "$@"; }
    is_systemd() { return 0; }
    configure_panel_domain panel.example.com ""
); then
    echo 'FAIL: unmarked Nginx target file was overwritten' >&2
    exit 1
fi
assert_contains "$NGINX_CONFIG" 'unrelated.example.com'
rm -f -- "$NGINX_CONFIG"

# Certbot failure must restore both the exact .env and the previous managed vhost.
mkdir -p "$DATA_DIR" "$(dirname -- "$NGINX_CONFIG")"
printf 'JWT_SECRET=old-test-jwt-secret-000000000000000000000000\nPORT=9090\nDB_PATH=%s/meridian.db\nPANEL_BIND_ADDR=0.0.0.0\nPANEL_DOMAIN=old.example.com\nTRUSTED_PROXY_CIDRS=10.0.0.0/8\n' \
    "$DATA_DIR" > "${DATA_DIR}/.env"
printf '%s\nserver { server_name old.example.com; }\n' "$NGINX_MARKER" > "$NGINX_CONFIG"
cp "${DATA_DIR}/.env" "${TEST_ROOT}/env.expected"
cp "$NGINX_CONFIG" "${TEST_ROOT}/nginx.expected"
certbot_log="${TEST_ROOT}/certbot.log"
if (
    as_root() {
        if [ "$1" = certbot ]; then
            printf '%s\n' "$*" > "$certbot_log"
            return 1
        fi
        run_test_root_command "$@"
    }
    is_systemd() { return 0; }
    install_panel_dependencies() { return 0; }
    start_nginx() { return 0; }
    nginx_test_and_reload() { return 0; }
    restart_meridian_and_health() { return 0; }
    install_env_file() { cp "$1" "$(env_file_path)"; }
    configure_panel_domain panel.example.com ""
); then
    echo 'FAIL: Certbot failure unexpectedly succeeded' >&2
    exit 1
fi
cmp -s "${DATA_DIR}/.env" "${TEST_ROOT}/env.expected" || { echo 'FAIL: .env was not restored after Certbot failure' >&2; exit 1; }
cmp -s "$NGINX_CONFIG" "${TEST_ROOT}/nginx.expected" || { echo 'FAIL: Nginx config was not restored after Certbot failure' >&2; exit 1; }
assert_contains "$certbot_log" '--nginx'
assert_contains "$certbot_log" '--redirect'
assert_contains "$certbot_log" 'panel.example.com'
assert_contains "$certbot_log" '--register-unsafely-without-email'

# A successful domain transaction binds only the panel to loopback and trusts only
# the loopback proxy additions; site listener configuration is never consulted.
if ! (
    as_root() {
        if [ "$1" = certbot ]; then
            return 0
        fi
        run_test_root_command "$@"
    }
    is_systemd() { return 0; }
    install_panel_dependencies() { return 0; }
    start_nginx() { return 0; }
    nginx_test_and_reload() { return 0; }
    restart_meridian_and_health() { return 0; }
    install_env_file() { cp "$1" "$(env_file_path)"; }
    configure_panel_domain panel.example.com admin@example.com
); then
    echo 'FAIL: mocked domain configuration failed' >&2
    exit 1
fi
assert_eq '127.0.0.1' "$(read_env_value PANEL_BIND_ADDR)" 'panel bind address'
assert_eq 'panel.example.com' "$(read_env_value PANEL_DOMAIN)" 'panel domain'
assert_eq '127.0.0.1/32,::1/128' "$(read_env_value TRUSTED_PROXY_CIDRS)" 'trusted proxies'
assert_eq true "$(read_env_value PANEL_EXTERNAL_PROXY_ENABLED)" 'installed proxy deployment is explicit'
assert_not_contains "$NGINX_CONFIG" 50001

disable_nginx_log="${TEST_ROOT}/disable-nginx-validation.log"
disable_env_before="${TEST_ROOT}/disable-env-before"
disable_nginx_before="${TEST_ROOT}/disable-nginx-before"
cp "$(env_file_path)" "$disable_env_before"
cp "$NGINX_CONFIG" "$disable_nginx_before"
: > "$disable_nginx_log"
if (
    # Force the availability branch on every host; all validation below is
    # controlled by the helper mock, never the installed Nginx command.
    nginx() { return 1; }
    nginx_test_and_reload() {
        if [ -e "$NGINX_CONFIG" ]; then
            printf 'restored\n' >> "$disable_nginx_log"
        else
            printf 'removed\n' >> "$disable_nginx_log"
        fi
        return 1
    }
    as_root() { run_test_root_command "$@"; }
    is_systemd() { return 0; }
    restart_meridian_and_health() { return 0; }
    install_env_file() { cp "$1" "$(env_file_path)"; }
    disable_panel_domain
) >"${TEST_ROOT}/disable-nginx-failure.log" 2>&1; then
    echo 'FAIL: failed Nginx validation did not reject domain removal' >&2
    exit 1
fi
cmp -s "$(env_file_path)" "$disable_env_before" \
    || { echo 'FAIL: domain removal failure changed the environment' >&2; exit 1; }
cmp -s "$NGINX_CONFIG" "$disable_nginx_before" \
    || { echo 'FAIL: domain removal failure did not restore the Nginx config' >&2; exit 1; }
assert_eq '1' "$(grep -c '^removed$' "$disable_nginx_log")" 'failed domain removal validates after deletion'
assert_eq '1' "$(grep -c '^restored$' "$disable_nginx_log")" 'failed domain removal validates restored config'

: > "$disable_nginx_log"
(
    nginx() { return 1; }
    nginx_test_and_reload() {
        [ ! -e "$NGINX_CONFIG" ] || return 1
        printf 'removed\n' >> "$disable_nginx_log"
    }
    as_root() { run_test_root_command "$@"; }
    is_systemd() { return 0; }
    restart_meridian_and_health() { return 0; }
    install_env_file() { cp "$1" "$(env_file_path)"; }
    disable_panel_domain
)
assert_eq '1' "$(grep -c '^removed$' "$disable_nginx_log")" 'successful domain removal validates exactly once'
[ ! -e "$NGINX_CONFIG" ] || { echo 'FAIL: domain removal kept the managed Nginx config' >&2; exit 1; }
assert_eq false "$(read_env_value PANEL_EXTERNAL_PROXY_ENABLED)" 'removed proxy deployment is explicit'

if [ "${MERIDIAN_INSTALL_TEST_FOCUS:-}" = nginx ]; then
    echo 'Nginx installer tests passed'
    exit 0
fi

# Mock release downloads so install/update behavior can be tested without network.
MOCK_LATEST='v9.9.9'
get_latest_version() { printf '%s\n' "$MOCK_LATEST"; }
detect_platform() { printf 'linux-amd64\n'; }
download() {
    local url="$1" output="$2" version
    version=$(printf '%s' "$url" | awk -F/ '{print $(NF-1)}')
    if [[ "$url" == */SHA256SUMS ]]; then
        printf '%s  meridian-linux-amd64\n%s  meridian-agent-linux-amd64\n%s  meridian-agent-linux-arm64\n' \
            "$(sha256_file "${TEST_ROOT}/release-binary")" \
            "$(sha256_file "${TEST_ROOT}/release-binary")" \
            "$(sha256_file "${TEST_ROOT}/release-binary")" > "$output"
        return
    fi
    cat > "${TEST_ROOT}/release-binary" <<BINARY
#!/usr/bin/env sh
if [ "\${1:-}" = "--version" ]; then
    echo "${version}"
fi
BINARY
    chmod 0755 "${TEST_ROOT}/release-binary"
    cp "${TEST_ROOT}/release-binary" "$output"
}

# v1.8 needs AF_NETLINK to enumerate local interfaces for self-target
# protection. Update the installer-managed v1.7 unit transactionally without
# enabling a previously disabled service, and restore it byte-for-byte on rollback.
# This suite uses a user-owned temporary tree. The real ownership/ancestor
# guard is exercised independently by install_lifecycle_safety_test.sh.
validate_system_update_install_directory() { return 0; }
systemd_migration_tmp=$(mktemp -d "${TEST_ROOT}/systemd-migration.XXXXXX")
systemd_calls="${TEST_ROOT}/systemd-migration.calls"
write_legacy_systemd_service
cp "$SERVICE_FILE" "${TEST_ROOT}/legacy-systemd.before"
(
    as_root() {
        run_migration_root_command "$@"
    }
    is_systemd() { return 0; }
    systemctl() { printf '%s\n' "$*" >> "$systemd_calls"; }
    migrate_update_systemd_service "$systemd_migration_tmp"
    assert_contains "$SERVICE_FILE" 'RestrictAddressFamilies=AF_UNIX AF_INET AF_INET6 AF_NETLINK'
    if grep -Fq 'enable' "$systemd_calls"; then
        echo 'FAIL: update systemd migration changed enablement state' >&2
        exit 1
    fi
    restore_update_systemd_service
)
cmp -s "$SERVICE_FILE" "${TEST_ROOT}/legacy-systemd.before" \
    || { echo 'FAIL: systemd rollback did not restore exact prior unit' >&2; exit 1; }
[ ! -e "$UPDATE_ACCEPT_SERVICE_FILE" ] \
    || { echo 'FAIL: systemd rollback kept a newly installed acceptance unit' >&2; exit 1; }
(
    as_root() {
        run_migration_root_command "$@"
    }
    is_systemd() { return 0; }
    systemctl() { return 0; }
    migrate_update_systemd_service "$systemd_migration_tmp"
)
assert_contains "$SERVICE_FILE" 'RestrictAddressFamilies=AF_UNIX AF_INET AF_INET6 AF_NETLINK'
assert_contains "$SERVICE_FILE" "Environment=MERIDIAN_UPDATE_HELPER=${INSTALL_DIR}/meridian-update-helper"
assert_contains "$SERVICE_FILE" "Wants=${UPDATE_SERVICE_NAME}"
assert_contains "$SERVICE_FILE" "After=${UPDATE_SERVICE_NAME}"
assert_contains "$SERVICE_FILE" "Wants=${UPDATE_ACCEPT_SERVICE_NAME}"
assert_not_contains "$SERVICE_FILE" 'ExecStartPre=+'
assert_file "${INSTALL_DIR}/meridian-update-helper"
assert_file "$UPDATE_SERVICE_FILE"
assert_file "$UPDATE_ACCEPT_SERVICE_FILE"
assert_contains "$UPDATE_SERVICE_FILE" 'Type=oneshot'
assert_contains "$UPDATE_SERVICE_FILE" 'User=root'
grep -Fqx "ExecStart=${INSTALL_DIR}/meridian-update-helper ${DATA_DIR} ${INSTALL_DIR}/${BIN_NAME} ${SERVICE_USER} ${SERVICE_NAME}" "$UPDATE_SERVICE_FILE" \
    || { echo 'FAIL: apply unit does not pass the managed controller identity' >&2; exit 1; }
grep -Fqx "ExecStart=${INSTALL_DIR}/meridian-update-helper --accept ${DATA_DIR} ${INSTALL_DIR}/${BIN_NAME} ${SERVICE_USER} ${SERVICE_NAME}" "$UPDATE_ACCEPT_SERVICE_FILE" \
    || { echo 'FAIL: acceptance unit does not pass the managed controller identity' >&2; exit 1; }
grep -Fqx "After=${SERVICE_NAME%.service}.service" "$UPDATE_ACCEPT_SERVICE_FILE" \
    || { echo 'FAIL: acceptance unit does not wait for the managed controller startup' >&2; exit 1; }
assert_not_contains "$UPDATE_ACCEPT_SERVICE_FILE" 'Requires='
assert_not_contains "$UPDATE_ACCEPT_SERVICE_FILE" 'EnvironmentFile='
assert_not_contains "$UPDATE_SERVICE_FILE" 'EnvironmentFile='
assert_not_contains "$UPDATE_SERVICE_FILE" 'RemainAfterExit='
assert_eq '755' "$(stat -c %a "${INSTALL_DIR}/meridian-update-helper")" 'update helper executable mode'
assert_eq '644' "$(stat -c %a "$UPDATE_SERVICE_FILE")" 'update unit mode'
assert_eq '644' "$(stat -c %a "$UPDATE_ACCEPT_SERVICE_FILE")" 'acceptance unit mode'
helper_before=$(sha256_file "${INSTALL_DIR}/meridian-update-helper")
update_unit_before=$(sha256_file "$UPDATE_SERVICE_FILE")
accept_unit_before=$(sha256_file "$UPDATE_ACCEPT_SERVICE_FILE")
main_unit_before=$(sha256_file "$SERVICE_FILE")
(
    as_root() {
        run_migration_root_command "$@"
    }
    is_systemd() { return 0; }
    systemctl() { return 0; }
    migrate_update_systemd_service "$systemd_migration_tmp"
)
assert_eq "$helper_before" "$(sha256_file "${INSTALL_DIR}/meridian-update-helper")" 'update helper migration is idempotent'
assert_eq "$update_unit_before" "$(sha256_file "$UPDATE_SERVICE_FILE")" 'update unit migration is idempotent'
assert_eq "$accept_unit_before" "$(sha256_file "$UPDATE_ACCEPT_SERVICE_FILE")" 'acceptance unit migration is idempotent'
assert_eq "$main_unit_before" "$(sha256_file "$SERVICE_FILE")" 'main unit migration is idempotent'
cp "$SERVICE_FILE" "${TEST_ROOT}/valid-systemd.before"
sed '/^ExecStart=/d' "${TEST_ROOT}/valid-systemd.before" > "$SERVICE_FILE"
cp "$SERVICE_FILE" "${TEST_ROOT}/invalid-systemd.before"
if (
    as_root() { run_migration_root_command "$@"; }
    is_systemd() { return 0; }
    systemctl() { return 0; }
    migrate_update_systemd_service "$systemd_migration_tmp"
); then
    echo 'FAIL: systemd migration accepted a missing ExecStart anchor' >&2
    exit 1
fi
cmp -s "$SERVICE_FILE" "${TEST_ROOT}/invalid-systemd.before" \
    || { echo 'FAIL: rejected systemd migration changed the original unit' >&2; exit 1; }
cp "${TEST_ROOT}/valid-systemd.before" "$SERVICE_FILE"

# Refuse custom startup/config paths without rewriting any managed files.
for invalid_setting in ExecStart EnvironmentFile; do
    sed "s|^${invalid_setting}=.*|${invalid_setting}=/custom/path|" \
        "${TEST_ROOT}/valid-systemd.before" > "$SERVICE_FILE"
    cp "$SERVICE_FILE" "${TEST_ROOT}/custom-systemd.before"
    if (
        as_root() { run_migration_root_command "$@"; }
        is_systemd() { return 0; }
        systemctl() { return 0; }
        migrate_update_systemd_service "$systemd_migration_tmp"
    ); then
        echo "FAIL: systemd migration accepted custom ${invalid_setting}" >&2
        exit 1
    fi
    cmp -s "$SERVICE_FILE" "${TEST_ROOT}/custom-systemd.before" \
        || { echo 'FAIL: rejected custom systemd migration changed the original unit' >&2; exit 1; }
    assert_eq "$helper_before" "$(sha256_file "${INSTALL_DIR}/meridian-update-helper")" 'rejected migration preserves helper'
    assert_eq "$update_unit_before" "$(sha256_file "$UPDATE_SERVICE_FILE")" 'rejected migration preserves update unit'
    assert_eq "$accept_unit_before" "$(sha256_file "$UPDATE_ACCEPT_SERVICE_FILE")" 'rejected migration preserves acceptance unit'
done
cp "${TEST_ROOT}/valid-systemd.before" "$SERVICE_FILE"

# Replace either historical privileged ExecStartPre variant, preserving unrelated
# startup hooks and keeping the root helper outside the service environment.
for old_hook in \
    "ExecStartPre=+${INSTALL_DIR}/${BIN_NAME} --update-apply-helper ${DATA_DIR}" \
    "ExecStartPre=+${INSTALL_DIR}/meridian-update-helper ${DATA_DIR} ${INSTALL_DIR}/${BIN_NAME} ${SERVICE_USER}"; do
    printf '%s\n' "$old_hook" >> "$SERVICE_FILE"
    (
        as_root() { run_migration_root_command "$@"; }
        is_systemd() { return 0; }
        systemctl() { return 0; }
        migrate_update_systemd_service "$systemd_migration_tmp"
    )
    assert_not_contains "$SERVICE_FILE" 'ExecStartPre=+'
done

# A daemon-reload failure must restore the old main unit and auxiliary files.
write_legacy_systemd_service
cp "$SERVICE_FILE" "${TEST_ROOT}/reload-failure.before"
printf 'previous helper\n' > "${INSTALL_DIR}/meridian-update-helper"
printf 'previous update unit\n' > "$UPDATE_SERVICE_FILE"
printf 'previous acceptance unit\n' > "$UPDATE_ACCEPT_SERVICE_FILE"
(
    as_root() { run_migration_root_command "$@"; }
    is_systemd() { return 0; }
    systemctl() { return 1; }
    if migrate_update_systemd_service "$systemd_migration_tmp"; then
        echo 'FAIL: systemd migration ignored daemon-reload failure' >&2
        exit 1
    fi
    systemctl() { return 0; }
    restore_update_systemd_service
)
cmp -s "$SERVICE_FILE" "${TEST_ROOT}/reload-failure.before" \
    || { echo 'FAIL: reload failure did not restore original main unit' >&2; exit 1; }
assert_eq 'previous helper' "$(cat "${INSTALL_DIR}/meridian-update-helper")" 'reload failure restores helper'
assert_eq 'previous update unit' "$(cat "$UPDATE_SERVICE_FILE")" 'reload failure restores update unit'
assert_eq 'previous acceptance unit' "$(cat "$UPDATE_ACCEPT_SERVICE_FILE")" 'reload failure restores acceptance unit'
cp "${TEST_ROOT}/valid-systemd.before" "$SERVICE_FILE"

# Re-running update at the installed version must still migrate the managed
# service, and a failed reload must restore all files before snapshots vanish.
printf '#!/usr/bin/env sh\nprintf "%s\\n"\n' "$MOCK_LATEST" > "${INSTALL_DIR}/${BIN_NAME}"
chmod 0755 "${INSTALL_DIR}/${BIN_NAME}"
for fail_reload in 0 1; do
    write_legacy_systemd_service
    cp "$SERVICE_FILE" "${TEST_ROOT}/same-version.before"
    rm -f -- "${INSTALL_DIR}/meridian-update-helper" "$UPDATE_SERVICE_FILE" "$UPDATE_ACCEPT_SERVICE_FILE"
    (
        init_privilege() { :; }
        as_root() { run_migration_root_command "$@"; }
        is_systemd() { return 0; }
        service_is_active() { return 1; }
        get_current_version() { printf '%s\n' "$MOCK_LATEST"; }
        validate_safe_directory() { :; }
        validate_existing_secret_configuration() { :; }
        validate_data_directory_for_install() { :; }
        migrate_managed_nginx_redaction() { :; }
        systemctl() {
            case "$1" in
                stop) return 0 ;;
                show) printf 'ActiveState=inactive\nMainPID=0\nControlPID=0\n'; return 0 ;;
            esac
            if [ "$fail_reload" = 1 ] && [ ! -f "${TEST_ROOT}/reload-failed-once" ]; then
                touch "${TEST_ROOT}/reload-failed-once"
                return 1
            fi
        }
        if do_update; then
            [ "$fail_reload" = 0 ] || { echo 'FAIL: same-version update ignored failed reload' >&2; exit 1; }
            assert_file "$UPDATE_SERVICE_FILE"
            assert_file "$UPDATE_ACCEPT_SERVICE_FILE"
            assert_file "${INSTALL_DIR}/meridian-update-helper"
            assert_contains "$SERVICE_FILE" "Wants=${UPDATE_SERVICE_NAME}"
        else
            [ "$fail_reload" = 1 ] || { echo 'FAIL: same-version update migration failed' >&2; exit 1; }
            cmp -s "$SERVICE_FILE" "${TEST_ROOT}/same-version.before" \
                || { echo 'FAIL: same-version update failed to restore main unit' >&2; exit 1; }
            [ ! -e "$UPDATE_SERVICE_FILE" ] \
                || { echo 'FAIL: same-version rollback kept new update unit' >&2; exit 1; }
            [ ! -e "$UPDATE_ACCEPT_SERVICE_FILE" ] \
                || { echo 'FAIL: same-version rollback kept new acceptance unit' >&2; exit 1; }
            [ ! -e "${INSTALL_DIR}/meridian-update-helper" ] \
                || { echo 'FAIL: same-version rollback kept new helper' >&2; exit 1; }
        fi
    )
done
cp "${TEST_ROOT}/valid-systemd.before" "$SERVICE_FILE"
rm -rf -- "$systemd_migration_tmp"

if [ "${MERIDIAN_INSTALL_TEST_FOCUS:-}" = migration ]; then
    echo 'Systemd migration installer tests passed'
    exit 0
fi

is_systemd() { return 1; }
service_is_active() { return 1; }
update_nginx_validation_log="${TEST_ROOT}/update-nginx-validation.log"
nginx_test_and_reload() { printf 'validate\n' >> "$update_nginx_validation_log"; }
DOMAIN_MODE='ask'
REQUESTED_DOMAIN=''
CERTBOT_EMAIL=''
rm -rf -- "$INSTALL_DIR" "$DATA_DIR" "$BACKUP_DIR" "$NGINX_ROOT"

if ! (do_install) >"${TEST_ROOT}/install-first.log" 2>&1; then
    cat "${TEST_ROOT}/install-first.log" >&2
    exit 1
fi
# Keep the first install isolated in a subshell, then initialize the parent
# harness's privilege prefix before it reads or edits the root-owned marker and
# configuration in the following migration tests.
init_privilege
assert_eq 'v9.9.9' "$(get_current_version)" 'first installed version'
assert_file "${INSTALL_DIR}/${AGENT_BIN_NAME}"
assert_file "${INSTALL_DIR}/${AGENT_BIN_AMD64_NAME}"
assert_file "${INSTALL_DIR}/${AGENT_BIN_ARM64_NAME}"
assert_eq 'v9.9.9' "$("${INSTALL_DIR}/${AGENT_BIN_NAME}" --version)" 'first installed Agent version'
assert_file "${DATA_DIR}/.env"
assert_eq '0.0.0.0' "$(read_env_value PANEL_BIND_ADDR)" 'fresh IP bind'
assert_eq false "$(read_env_value PANEL_EXTERNAL_PROXY_ENABLED)" 'fresh install has no external proxy deployment'
assert_eq '127.0.0.1/32,::1/128,10.0.0.0/8,172.16.0.0/12,192.168.0.0/16,fc00::/7' "$(read_env_value TRUSTED_PROXY_CIDRS)" 'fresh install trusts loopback and private proxy ranges'
upstream_header_key=$(read_env_value UPSTREAM_HEADER_KEY)
if [ "${#upstream_header_key}" -lt 32 ]; then
    echo 'FAIL: fresh install must generate UPSTREAM_HEADER_KEY' >&2
    exit 1
fi
jwt_secret=$(read_env_value JWT_SECRET)
dynamic_route_key=$(read_env_value DYNAMIC_ROUTE_KEY)
if [ "${#jwt_secret}" -lt 32 ] || [ "${#dynamic_route_key}" -lt 32 ]; then
    echo 'FAIL: fresh install must generate JWT_SECRET and DYNAMIC_ROUTE_KEY' >&2
    exit 1
fi
if [ "$jwt_secret" = "$upstream_header_key" ] \
    || [ "$jwt_secret" = "$dynamic_route_key" ] \
    || [ "$upstream_header_key" = "$dynamic_route_key" ]; then
    echo 'FAIL: fresh install reused a long-term secret' >&2
    exit 1
fi
for hidden_secret in "$jwt_secret" "$upstream_header_key" "$dynamic_route_key"; do
    if grep -Fq -- "$hidden_secret" "${TEST_ROOT}/install-first.log"; then
        echo 'FAIL: fresh install printed a long-term secret' >&2
        exit 1
    fi
done

proxy_config_tmp=$(mktemp -d "${TEST_ROOT}/proxy-config.XXXXXX")
cp "${DATA_DIR}/.env" "${proxy_config_tmp}/original.env"
awk -F= '$1 == "TRUSTED_PROXY_CIDRS" { print "TRUSTED_PROXY_CIDRS=192.0.2.7/32"; next } { print }' "${DATA_DIR}/.env" > "${proxy_config_tmp}/custom.env"
mv "${proxy_config_tmp}/custom.env" "${DATA_DIR}/.env"
prepare_data_and_config "$proxy_config_tmp"
assert_eq '192.0.2.7/32' "$(read_env_value TRUSTED_PROXY_CIDRS)" 'existing custom trusted proxy range is preserved'
awk -F= '$1 == "PANEL_EXTERNAL_PROXY_ENABLED" { print "PANEL_EXTERNAL_PROXY_ENABLED=true"; next } { print }' "${DATA_DIR}/.env" > "${proxy_config_tmp}/external.env"
mv "${proxy_config_tmp}/external.env" "${DATA_DIR}/.env"
prepare_data_and_config "$proxy_config_tmp"
assert_eq true "$(read_env_value PANEL_EXTERNAL_PROXY_ENABLED)" 'existing external proxy deployment is preserved'
awk -F= '$1 != "PANEL_EXTERNAL_PROXY_ENABLED" { print }' "${DATA_DIR}/.env" > "${proxy_config_tmp}/legacy.env"
mv "${proxy_config_tmp}/legacy.env" "${DATA_DIR}/.env"
prepare_data_and_config "$proxy_config_tmp"
assert_eq '' "$(read_env_value PANEL_EXTERNAL_PROXY_ENABLED)" 'legacy deployment keeps exact-peer compatibility'
awk -F= '$1 != "TRUSTED_PROXY_CIDRS" { print }' "${DATA_DIR}/.env" > "${proxy_config_tmp}/missing.env"
mv "${proxy_config_tmp}/missing.env" "${DATA_DIR}/.env"
prepare_data_and_config "$proxy_config_tmp"
assert_eq '127.0.0.1/32,::1/128,10.0.0.0/8,172.16.0.0/12,192.168.0.0/16,fc00::/7' "$(read_env_value TRUSTED_PROXY_CIDRS)" 'missing legacy trusted proxy range gets loopback and private defaults'
cp "${proxy_config_tmp}/original.env" "${DATA_DIR}/.env"

# Existing valid encryption keys are immutable; an explicitly empty legacy key
# is repaired, while ambiguous or weak non-empty values fail without rewriting
# the file.
key_test_tmp=$(mktemp -d "${TEST_ROOT}/key-test.XXXXXX")
ensure_upstream_header_key "$key_test_tmp"
assert_eq "$upstream_header_key" "$(read_env_value UPSTREAM_HEADER_KEY)" 'valid upstream header key is preserved'

awk -F= '$1 == "UPSTREAM_HEADER_KEY" { print "UPSTREAM_HEADER_KEY="; next } { print }' "${DATA_DIR}/.env" > "${key_test_tmp}/empty.env"
mv "${key_test_tmp}/empty.env" "${DATA_DIR}/.env"
ensure_upstream_header_key "$key_test_tmp"
repaired_key=$(read_env_value UPSTREAM_HEADER_KEY)
if [ "${#repaired_key}" -lt 32 ]; then
    echo 'FAIL: empty UPSTREAM_HEADER_KEY was not repaired' >&2
    exit 1
fi

awk -F= '$1 == "UPSTREAM_HEADER_KEY" { print "UPSTREAM_HEADER_KEY=too-short"; next } { print }' "${DATA_DIR}/.env" > "${key_test_tmp}/short.env"
mv "${key_test_tmp}/short.env" "${DATA_DIR}/.env"
short_key_hash=$(sha256_file "${DATA_DIR}/.env")
if (ensure_upstream_header_key "$key_test_tmp") >"${TEST_ROOT}/short-key.log" 2>&1; then
    echo 'FAIL: short non-empty UPSTREAM_HEADER_KEY was silently replaced' >&2
    exit 1
fi
assert_eq "$short_key_hash" "$(sha256_file "${DATA_DIR}/.env")" 'short key failure preserves .env'

printf 'UPSTREAM_HEADER_KEY=%s\n' "$repaired_key" >> "${DATA_DIR}/.env"
duplicate_key_hash=$(sha256_file "${DATA_DIR}/.env")
if (ensure_upstream_header_key "$key_test_tmp") >"${TEST_ROOT}/duplicate-key.log" 2>&1; then
    echo 'FAIL: duplicate UPSTREAM_HEADER_KEY definitions were accepted' >&2
    exit 1
fi
assert_eq "$duplicate_key_hash" "$(sha256_file "${DATA_DIR}/.env")" 'duplicate key failure preserves .env'

awk -F= -v key="$repaired_key" '
    $1 == "UPSTREAM_HEADER_KEY" { if (!seen++) print "UPSTREAM_HEADER_KEY=" key; next }
    { print }
' "${DATA_DIR}/.env" > "${key_test_tmp}/restored.env"
mv "${key_test_tmp}/restored.env" "${DATA_DIR}/.env"

# prepare_data_and_config is called from if/|| contexts where Bash suppresses
# implicit errexit inside the function; every required key step must therefore
# propagate failure explicitly instead of falling through to a later success.
prepare_failure_hash=$(sha256_file "${DATA_DIR}/.env")
if (
    ensure_dynamic_route_key() { return 1; }
    prepare_data_and_config "$key_test_tmp"
) >"${TEST_ROOT}/prepare-key-failure.log" 2>&1; then
    echo 'FAIL: prepare_data_and_config swallowed DYNAMIC_ROUTE_KEY failure' >&2
    exit 1
fi
assert_eq "$prepare_failure_hash" "$(sha256_file "${DATA_DIR}/.env")" 'failed config preparation preserves .env'

MOCK_LATEST='v9.9.10'
DOMAIN_MODE='ask'
if ! (do_install) >"${TEST_ROOT}/install-existing.log" 2>&1; then
    cat "${TEST_ROOT}/install-existing.log" >&2
    exit 1
fi
assert_eq 'v9.9.9' "$(get_current_version)" 'install must not update existing installation'

write_legacy_managed_nginx
: > "$update_nginx_validation_log"
domain_env_before=$(sha256_file "${DATA_DIR}/.env")
if ! (do_update) >"${TEST_ROOT}/update.log" 2>&1; then
    cat "${TEST_ROOT}/update.log" >&2
    exit 1
fi
assert_eq 'v9.9.10' "$(get_current_version)" 'updated latest version'
assert_eq 'v9.9.9' "$($PREVIOUS_BIN --version)" 'retained previous version'
assert_eq 'v9.9.10' "$("${INSTALL_DIR}/${AGENT_BIN_NAME}" --version)" 'updated Agent version'
assert_eq 'v9.9.9' "$($PREVIOUS_AGENT_BIN --version)" 'retained previous Agent version'
assert_eq 'v9.9.10' "$("${INSTALL_DIR}/${AGENT_BIN_AMD64_NAME}" --version)" 'updated amd64 Agent version'
assert_eq 'v9.9.10' "$("${INSTALL_DIR}/${AGENT_BIN_ARM64_NAME}" --version)" 'updated arm64 Agent version'
assert_eq "$domain_env_before" "$(sha256_file "${DATA_DIR}/.env")" 'update preserves .env'
assert_dir "$BACKUP_DIR"
assert_contains "$NGINX_CONFIG" "$NGINX_REDACTION_MARKER"
assert_contains "$NGINX_CONFIG" 'ssl_protocols TLSv1.2 TLSv1.3;'
assert_eq '2' "$(grep -Fc 'access_log /var/log/nginx/meridian_access.log meridian_redacted;' "$NGINX_CONFIG")" \
    'update migration redacted access log count'
assert_eq '1' "$(grep -c '^validate$' "$update_nginx_validation_log")" 'update migration validation count'

backup_count_before=$(run_as_test_root find "$BACKUP_DIR" -maxdepth 1 -type f -name '*.tar.gz' | wc -l | tr -d '[:space:]')
if ! (do_update) >"${TEST_ROOT}/update-current.log" 2>&1; then
    cat "${TEST_ROOT}/update-current.log" >&2
    exit 1
fi
backup_count_after=$(run_as_test_root find "$BACKUP_DIR" -maxdepth 1 -type f -name '*.tar.gz' | wc -l | tr -d '[:space:]')
assert_eq "$backup_count_before" "$backup_count_after" 'latest update is a no-op'
assert_eq '1' "$(grep -c '^validate$' "$update_nginx_validation_log")" 'current update keeps migration idempotent'

# Older uninitialized installations did not have SETUP_TOKEN in .env. Updating
# one must backfill a fresh token and tell the operator that it is required.
printf 'JWT_SECRET=legacy-jwt-secret-000000000000000000000000000000\nPORT=9090\nDB_PATH=%s/meridian.db\nPANEL_BIND_ADDR=0.0.0.0\nPANEL_DOMAIN=\nTRUSTED_PROXY_CIDRS=\n' \
    "$DATA_DIR" > "${DATA_DIR}/.env"
MOCK_LATEST='v9.9.11'
if ! (do_update) >"${TEST_ROOT}/update-legacy-setup.log" 2>&1; then
    cat "${TEST_ROOT}/update-legacy-setup.log" >&2
    exit 1
fi
[ -n "$(read_env_value SETUP_TOKEN)" ] || { echo 'FAIL: legacy update did not backfill SETUP_TOKEN' >&2; exit 1; }
[ -n "$(read_env_value UPSTREAM_HEADER_KEY)" ] || { echo 'FAIL: legacy update did not backfill UPSTREAM_HEADER_KEY' >&2; exit 1; }
assert_contains "${TEST_ROOT}/update-legacy-setup.log" '初始化令牌'

# A newer installed version must never be silently downgraded.
MOCK_LATEST='v9.8.0'
if (do_update) >"${TEST_ROOT}/update-downgrade.log" 2>&1; then
    echo 'FAIL: downgrade update unexpectedly succeeded' >&2; exit 1
fi
assert_eq 'v9.9.11' "$(get_current_version)" 'downgrade attempt must keep the installed version'
assert_contains "${TEST_ROOT}/update-downgrade.log" '拒绝降级'

# A failing new release must roll back the previous binary AND the exact
# pre-update database and configuration. The mock new binary mutates the
# database before "starting", then fails the health check.
printf 'JWT_SECRET=rollback-jwt-secret-00000000000000000000000000\nPORT=9090\nDB_PATH=%s/meridian.db\nPANEL_BIND_ADDR=0.0.0.0\nPANEL_DOMAIN=\nTRUSTED_PROXY_CIDRS=\nSETUP_TOKEN=rollback-setup-token-0000000000000000000000000000\n' \
    "$DATA_DIR" > "${DATA_DIR}/.env"
printf 'pre-update-db-state\n' > "${DATA_DIR}/meridian.db"
cp "${DATA_DIR}/.env" "${TEST_ROOT}/rollback-env-before"
cp "${DATA_DIR}/meridian.db" "${TEST_ROOT}/rollback-db-before"
run_as_test_root chown 0:0 "${DATA_DIR}/.env"
run_as_test_root chmod 0640 "${DATA_DIR}/.env"
write_legacy_systemd_service
cp "$SERVICE_FILE" "${TEST_ROOT}/rollback-service-before"
# MOCK_DB_PATH must reach the mock binaries inside every subshell. Exporting
# it once at top level (instead of inside each subshell) keeps the assignment
# in the parent scope (SC2030/SC2031) and is inherited by all subshells.
export MOCK_DB_PATH="${DATA_DIR}/meridian.db"
failing_binary="${TEST_ROOT}/failing-meridian"
cat > "$failing_binary" <<'MOCKBIN'
#!/usr/bin/env bash
if [ "${1:-}" = "--version" ]; then
    echo v9.9.12
    exit 0
fi
printf 'mutated-by-failing-version\n' >> "${MOCK_DB_PATH:?}"
exit 1
MOCKBIN
chmod 0755 "$failing_binary"
if (
    # sudo cannot invoke shell functions. Keep the service boundary mocked,
    # while filesystem operations retain the real privileged behavior.
    as_root() {
        if [ "$1" = systemctl ]; then "$@"; else run_as_test_root "$@"; fi
    }
    is_systemd() { return 0; }
    service_is_active() { return 0; }
    systemctl() {
        if [ "$1" = show ]; then
            printf 'ActiveState=inactive\nMainPID=0\nControlPID=0\n'
            return 0
        fi
        case "$*" in
            *restart*) run_as_test_root env MOCK_DB_PATH="$MOCK_DB_PATH" "${INSTALL_DIR}/${BIN_NAME}" >/dev/null 2>&1 || true ;; # run the new binary like systemd would
        esac
        return 0
    }
    wait_for_health() { return 1; }
    MOCK_LATEST='v9.9.12'
    download() {
        local url="$1" output="$2"
        if [[ "$url" == */SHA256SUMS ]]; then
            printf '%s  meridian-linux-amd64\n%s  meridian-agent-linux-amd64\n%s  meridian-agent-linux-arm64\n' \
                "$(sha256_file "$failing_binary")" "$(sha256_file "$failing_binary")" "$(sha256_file "$failing_binary")" > "$output"
            return
        fi
        cp "$failing_binary" "$output"
    }
    do_update
) >"${TEST_ROOT}/update-rollback.log" 2>&1; then
    echo 'FAIL: failing update unexpectedly succeeded' >&2; exit 1
fi
assert_contains "${TEST_ROOT}/update-rollback.log" '自动回滚'
assert_eq 'v9.9.11' "$(get_current_version)" 'rollback must restore the previous binary'
assert_eq 'v9.9.11' "$("${INSTALL_DIR}/${AGENT_BIN_NAME}" --version)" 'rollback must restore the previous Agent'
assert_eq 'v9.9.11' "$("${INSTALL_DIR}/${AGENT_BIN_AMD64_NAME}" --version)" 'rollback must restore the previous amd64 Agent'
assert_eq 'v9.9.11' "$("${INSTALL_DIR}/${AGENT_BIN_ARM64_NAME}" --version)" 'rollback must restore the previous arm64 Agent'
# The restored DATA_DIR is owned by the service user (0750, db 0600,
# .env root:meridian 0640), so a non-root runner cannot read it directly.
run_as_test_root cmp -s "${DATA_DIR}/meridian.db" "${TEST_ROOT}/rollback-db-before" \
    || { echo 'FAIL: database was not restored after failed update' >&2; exit 1; }
run_as_test_root cmp -s "${DATA_DIR}/.env" "${TEST_ROOT}/rollback-env-before" \
    || { echo 'FAIL: configuration was not restored after failed update' >&2; exit 1; }
assert_contains "${TEST_ROOT}/update-rollback.log" '自动回滚'
cmp -s "$SERVICE_FILE" "${TEST_ROOT}/rollback-service-before" \
    || { echo 'FAIL: systemd unit was not restored after failed update' >&2; exit 1; }

# A missing snapshot must fail the restore without touching the live data.
# DATA_DIR is still service-user-owned (0750) after the systemd rollback
# above, so the reset must run as root; the mkdir below returns it to the
# runner.
run_as_test_root rm -rf -- "$DATA_DIR" "${TEST_ROOT}/snapshot-missing"
mkdir -p "$DATA_DIR"
printf 'live-marker\n' > "${DATA_DIR}/live.txt"
if restore_data_snapshot "${TEST_ROOT}/snapshot-missing" 2>/dev/null; then
    echo 'FAIL: restore with a missing snapshot unexpectedly succeeded' >&2; exit 1
fi
assert_file "${DATA_DIR}/live.txt"

# A snapshot without the configuration must be rejected before any swap: the
# live directory stays byte-identical and no staging residue is left behind.
rm -rf -- "${TEST_ROOT}/snapshot-noenv"
mkdir -p "${TEST_ROOT}/snapshot-noenv/data"
printf 'orphan\n' > "${TEST_ROOT}/snapshot-noenv/data/orphan.txt"
if restore_data_snapshot "${TEST_ROOT}/snapshot-noenv" 2>/dev/null; then
    echo 'FAIL: restore of a snapshot without .env unexpectedly succeeded' >&2; exit 1
fi
assert_file "${DATA_DIR}/live.txt"
[ ! -e "${TEST_ROOT}/.data.restore.$$" ] || { echo 'FAIL: staging residue after rejected restore' >&2; exit 1; }

# A failed swap must return non-zero and move the displaced directory back, so
# the live data directory is never lost.
rm -rf -- "$DATA_DIR" "${TEST_ROOT}/snapshot-swap-fail"
mkdir -p "$DATA_DIR" "${TEST_ROOT}/snapshot-swap-fail/data"
printf 'live-marker\n' > "${DATA_DIR}/live.txt"
printf 'JWT_SECRET=swap-jwt-secret-00000000000000000000000000000\nPORT=9090\nDB_PATH=%s/meridian.db\nPANEL_BIND_ADDR=0.0.0.0\nPANEL_DOMAIN=\nTRUSTED_PROXY_CIDRS=\n' \
    "$DATA_DIR" > "${TEST_ROOT}/snapshot-swap-fail/data/.env"
printf 'snapshot-db\n' > "${TEST_ROOT}/snapshot-swap-fail/data/meridian.db"
restore_swap_log="${TEST_ROOT}/restore-swap.log"
if (
    as_root() {
        printf '%s\n' "$*" >> "$restore_swap_log"
        if [ "$1" = "mv" ] && [ "$2" = "-f" ] && [ "$3" = "--" ] \
            && [ "$4" = "${TEST_ROOT}/.data.restore.$$" ]; then
            return 1
        fi
        command "$@"
    }
    restore_data_snapshot "${TEST_ROOT}/snapshot-swap-fail"
); then
    echo 'FAIL: restore with a failing swap unexpectedly succeeded' >&2; exit 1
fi
assert_file "${DATA_DIR}/live.txt"
assert_contains "$restore_swap_log" "mv -f -- $DATA_DIR"

# A successful restore swaps in the snapshot contents and, outside systemd,
# gives the calling user back ownership of the data directory.
rm -rf -- "$DATA_DIR" "${TEST_ROOT}/snapshot-ok"
mkdir -p "$DATA_DIR" "${TEST_ROOT}/snapshot-ok/data"
printf 'JWT_SECRET=live-jwt-secret-000000000000000000000000000000\nPORT=9090\nDB_PATH=%s/meridian.db\nPANEL_BIND_ADDR=0.0.0.0\nPANEL_DOMAIN=\nTRUSTED_PROXY_CIDRS=\n' \
    "$DATA_DIR" > "${DATA_DIR}/.env"
printf 'live-db\n' > "${DATA_DIR}/meridian.db"
printf 'live-marker\n' > "${DATA_DIR}/live.txt"
printf 'JWT_SECRET=snapshot-jwt-secret-0000000000000000000000000000\nPORT=9090\nDB_PATH=%s/meridian.db\nPANEL_BIND_ADDR=0.0.0.0\nPANEL_DOMAIN=\nTRUSTED_PROXY_CIDRS=\n' \
    "$DATA_DIR" > "${TEST_ROOT}/snapshot-ok/data/.env"
printf 'snapshot-db\n' > "${TEST_ROOT}/snapshot-ok/data/meridian.db"
printf 'snapshot-extra\n' > "${TEST_ROOT}/snapshot-ok/data/extra.txt"
(
    is_systemd() { return 1; }
    restore_data_snapshot "${TEST_ROOT}/snapshot-ok"
) || { echo 'FAIL: snapshot restore failed' >&2; exit 1; }
[ ! -e "${DATA_DIR}/live.txt" ] || { echo 'FAIL: live files survived restore' >&2; exit 1; }
assert_file "${DATA_DIR}/extra.txt"
cmp -s "${DATA_DIR}/.env" "${TEST_ROOT}/snapshot-ok/data/.env" \
    || { echo 'FAIL: .env not restored' >&2; exit 1; }
cmp -s "${DATA_DIR}/meridian.db" "${TEST_ROOT}/snapshot-ok/data/meridian.db" \
    || { echo 'FAIL: database not restored' >&2; exit 1; }
[ "$(stat -c %u "$DATA_DIR")" = "$(id -u)" ] || { echo 'FAIL: data directory owner not restored to the calling user' >&2; exit 1; }
[ "$(stat -c %a "$DATA_DIR")" = "750" ] || { echo 'FAIL: data directory mode not restored to 0750' >&2; exit 1; }

# Under systemd the restore must leave DATA_DIR traversable and owned by the
# service user, the database writable by the service user, and .env back at
# root:SERVICE_GROUP 0640, matching prepare_data_and_config.
rm -rf -- "$DATA_DIR" "${TEST_ROOT}/snapshot-systemd"
mkdir -p "$DATA_DIR" "${TEST_ROOT}/snapshot-systemd/data"
printf 'JWT_SECRET=systemd-jwt-secret-0000000000000000000000000000\nPORT=9090\nDB_PATH=%s/meridian.db\nPANEL_BIND_ADDR=0.0.0.0\nPANEL_DOMAIN=\nTRUSTED_PROXY_CIDRS=\n' \
    "$DATA_DIR" > "${DATA_DIR}/.env"
printf 'live-db\n' > "${DATA_DIR}/meridian.db"
cp "${DATA_DIR}/.env" "${TEST_ROOT}/snapshot-systemd/data/.env"
cp "${DATA_DIR}/meridian.db" "${TEST_ROOT}/snapshot-systemd/data/meridian.db"
restore_perm_log="${TEST_ROOT}/restore-perm.log"
: > "$restore_perm_log"
(
    as_root() {
        printf '%s\n' "$*" >> "$restore_perm_log"
        # This case only asserts that the chown/chmod arguments are correct;
        # actually running them as a non-root runner would EPERM. File
        # operations (cp/mv/rm/test/awk) still execute for real.
        case "$1" in
            chown|chmod) return 0 ;;
            *) command "$@" ;;
        esac
    }
    is_systemd() { return 0; }
    restore_data_snapshot "${TEST_ROOT}/snapshot-systemd"
) || { echo 'FAIL: systemd snapshot restore failed' >&2; exit 1; }
assert_contains "$restore_perm_log" "chown meridian:meridian $DATA_DIR"
assert_contains "$restore_perm_log" "chmod 0750 $DATA_DIR"
assert_contains "$restore_perm_log" "chown root:meridian ${DATA_DIR}/.env"
assert_contains "$restore_perm_log" "chmod 0640 ${DATA_DIR}/.env"
assert_contains "$restore_perm_log" "chown meridian:meridian ${DATA_DIR}/meridian.db"
assert_contains "$restore_perm_log" "chmod 0600 ${DATA_DIR}/meridian.db"

# A restore whose permission normalization fails must return non-zero (so
# UPDATE_SNAPSHOT_RESTORED stays unset and the transaction is retried or
# escalated) and must say what is broken, even though the data contents were
# already swapped in.
# The previous systemd-mode restore left DATA_DIR service-user-owned, and
# the chown failure below leaves it root-owned; both need root to reset.
run_as_test_root rm -rf -- "$DATA_DIR" "${TEST_ROOT}/snapshot-permfail"
mkdir -p "$DATA_DIR" "${TEST_ROOT}/snapshot-permfail/data"
printf 'JWT_SECRET=permfail-jwt-secret-00000000000000000000000000\nPORT=9090\nDB_PATH=%s/meridian.db\nPANEL_BIND_ADDR=0.0.0.0\nPANEL_DOMAIN=\nTRUSTED_PROXY_CIDRS=\n' \
    "$DATA_DIR" > "${DATA_DIR}/.env"
printf 'live-db\n' > "${DATA_DIR}/meridian.db"
printf 'JWT_SECRET=permfail-snapshot-secret-0000000000000000000000\nPORT=9090\nDB_PATH=%s/meridian.db\nPANEL_BIND_ADDR=0.0.0.0\nPANEL_DOMAIN=\nTRUSTED_PROXY_CIDRS=\n' \
    "$DATA_DIR" > "${TEST_ROOT}/snapshot-permfail/data/.env"
printf 'snapshot-db\n' > "${TEST_ROOT}/snapshot-permfail/data/meridian.db"
perm_fail_out="${TEST_ROOT}/restore-permfail.out"
if (
    as_root() {
        if [ "$1" = "chown" ]; then return 1; fi
        command "$@"
    }
    is_systemd() { return 0; }
    restore_data_snapshot "${TEST_ROOT}/snapshot-permfail"
) >"$perm_fail_out" 2>&1; then
    echo 'FAIL: restore with failing permission fix unexpectedly succeeded' >&2; exit 1
fi
# The swapped-in directory is still root-owned here (chown was mocked to
# fail), so the content check needs root.
run_as_test_root cmp -s "${DATA_DIR}/meridian.db" "${TEST_ROOT}/snapshot-permfail/data/meridian.db" \
    || { echo 'FAIL: database content not restored despite permission failure' >&2; exit 1; }
assert_contains "$perm_fail_out" '无法设置数据目录属主'
assert_contains "$perm_fail_out" '请手动修复'

# A restore that cannot remove the displaced directory must return non-zero,
# keep the live DATA_DIR on the restored contents, and name the residue for
# manual cleanup.
# DATA_DIR is root-owned (0700) after the permfail restore above; the reset
# must run as root, then mkdir returns it to the runner.
run_as_test_root rm -rf -- "$DATA_DIR" "${TEST_ROOT}/snapshot-oldresidue"
mkdir -p "$DATA_DIR" "${TEST_ROOT}/snapshot-oldresidue/data"
printf 'JWT_SECRET=oldresidue-jwt-secret-000000000000000000000000\nPORT=9090\nDB_PATH=%s/meridian.db\nPANEL_BIND_ADDR=0.0.0.0\nPANEL_DOMAIN=\nTRUSTED_PROXY_CIDRS=\n' \
    "$DATA_DIR" > "${DATA_DIR}/.env"
printf 'live-db\n' > "${DATA_DIR}/meridian.db"
printf 'JWT_SECRET=oldresidue-snapshot-secret-000000000000000000000\nPORT=9090\nDB_PATH=%s/meridian.db\nPANEL_BIND_ADDR=0.0.0.0\nPANEL_DOMAIN=\nTRUSTED_PROXY_CIDRS=\n' \
    "$DATA_DIR" > "${TEST_ROOT}/snapshot-oldresidue/data/.env"
printf 'snapshot-db\n' > "${TEST_ROOT}/snapshot-oldresidue/data/meridian.db"
old_residue_out="${TEST_ROOT}/restore-oldresidue.out"
if (
    as_root() {
        if [ "$1" = "rm" ]; then return 1; fi
        command "$@"
    }
    is_systemd() { return 1; }
    restore_data_snapshot "${TEST_ROOT}/snapshot-oldresidue"
) >"$old_residue_out" 2>&1; then
    echo 'FAIL: restore with uncleaned old directory unexpectedly succeeded' >&2; exit 1
fi
cmp -s "${DATA_DIR}/meridian.db" "${TEST_ROOT}/snapshot-oldresidue/data/meridian.db" \
    || { echo 'FAIL: database content not restored' >&2; exit 1; }
assert_contains "$old_residue_out" '旧数据目录残留'
assert_contains "$old_residue_out" "${TEST_ROOT}/.data.pre-restore.$$"
[ -d "${TEST_ROOT}/.data.pre-restore.$$" ] || { echo 'FAIL: displaced directory was not preserved for manual cleanup' >&2; exit 1; }

# The update transaction cleanup must remove the root-owned snapshot through
# as_root (a plain rm would silently leave root-owned files behind) and must
# say so when the cleanup itself fails.
update_tmp="${TEST_ROOT}/update-tmp"
mkdir -p "$update_tmp"
rm_log="${TEST_ROOT}/cleanup-rm.log"
(
    as_root() {
        printf '%s\n' "$*" >> "$rm_log"
        command "$@"
    }
    UPDATE_TMP_DIR="$update_tmp"
    UPDATE_TRANSACTION=0
    UPDATE_BINARY_CHANGED=0
    UPDATE_SNAPSHOT_DIR=""
    UPDATE_SNAPSHOT_RESTORED=0
    UPDATE_WAS_ACTIVE=0
    cleanup_update_transaction
)
assert_contains "$rm_log" "rm -rf -- $update_tmp"
UPDATE_TMP_DIR=""

update_tmp_fail="${TEST_ROOT}/update-tmp-fail"
mkdir -p "$update_tmp_fail"
(
    as_root() { return 1; }
    UPDATE_TMP_DIR="$update_tmp_fail"
    UPDATE_TRANSACTION=0
    UPDATE_BINARY_CHANGED=0
    UPDATE_SNAPSHOT_DIR=""
    UPDATE_SNAPSHOT_RESTORED=0
    UPDATE_WAS_ACTIVE=0
    cleanup_update_transaction
    exit 0
) >"${TEST_ROOT}/cleanup-fail.out" 2>&1
assert_contains "${TEST_ROOT}/cleanup-fail.out" '无法清理更新临时目录'
assert_contains "${TEST_ROOT}/cleanup-fail.out" "$update_tmp_fail"

# After a successful restore the exit-trap cleanup must not restore again.
restore_gate_log="${TEST_ROOT}/restore-gate.log"
update_tmp_gate="${TEST_ROOT}/update-tmp-gate"
mkdir -p "$update_tmp_gate" "${TEST_ROOT}/snapshot-gate"
(
    set +e
    as_root() {
        printf '%s\n' "$*" >> "$restore_gate_log"
        command "$@"
    }
    restore_data_snapshot() { printf 'restore-called\n' >> "$restore_gate_log"; }
    UPDATE_TMP_DIR="$update_tmp_gate"
    UPDATE_TRANSACTION=1
    UPDATE_BINARY_CHANGED=0
    UPDATE_SNAPSHOT_DIR="${TEST_ROOT}/snapshot-gate"
    UPDATE_SNAPSHOT_RESTORED=1
    UPDATE_WAS_ACTIVE=0
    false
    cleanup_update_transaction
    exit 0
) >"${TEST_ROOT}/cleanup-gate.out" 2>&1
if grep -Fq 'restore-called' "$restore_gate_log"; then
    echo 'FAIL: cleanup restored again after a successful restore' >&2; exit 1
fi

# A restore that fails inside cleanup must be reported with the backup
# reference and must not be silently swallowed.
restore_fail_log="${TEST_ROOT}/restore-fail.log"
update_tmp_retry="${TEST_ROOT}/update-tmp-retry"
mkdir -p "$update_tmp_retry" "${TEST_ROOT}/snapshot-retry"
(
    set +e
    as_root() {
        printf '%s\n' "$*" >> "$restore_fail_log"
        command "$@"
    }
    restore_data_snapshot() {
        printf 'restore-called\n' >> "$restore_fail_log"
        return 1
    }
    is_systemd() { return 1; }
    # The UPDATE_* values below are consumed by cleanup_update_transaction
    # (defined in install.sh), which shellcheck cannot trace; each assignment
    # carries its own local SC2034 suppression.
    # shellcheck disable=SC2034
    UPDATE_TMP_DIR="$update_tmp_retry"
    # shellcheck disable=SC2034
    UPDATE_TRANSACTION=1
    # shellcheck disable=SC2034
    UPDATE_BINARY_CHANGED=0
    # shellcheck disable=SC2034
    UPDATE_SNAPSHOT_DIR="${TEST_ROOT}/snapshot-retry"
    # shellcheck disable=SC2034
    UPDATE_SNAPSHOT_RESTORED=0
    # shellcheck disable=SC2034
    UPDATE_WAS_ACTIVE=0
    LAST_BACKUP_PATH="${TEST_ROOT}/backup.tar.gz"
    false
    cleanup_update_transaction
    exit 0
) >"${TEST_ROOT}/cleanup-restore-fail.out" 2>&1
assert_contains "${TEST_ROOT}/cleanup-restore-fail.out" '数据快照恢复失败'
assert_contains "${TEST_ROOT}/cleanup-restore-fail.out" "${TEST_ROOT}/backup.tar.gz"
grep -Fq 'restore-called' "$restore_fail_log" || { echo 'FAIL: cleanup did not attempt the restore' >&2; exit 1; }

# A failing snapshot restore during an update must not be marked as restored:
# the in-flow rollback warns, the live data directory is left alone, and the
# exit-trap cleanup retries the restore instead of skipping it.
printf 'JWT_SECRET=retry-jwt-secret-0000000000000000000000000000\nPORT=9090\nDB_PATH=%s/meridian.db\nPANEL_BIND_ADDR=0.0.0.0\nPANEL_DOMAIN=\nTRUSTED_PROXY_CIDRS=\nSETUP_TOKEN=retry-setup-token-000000000000000000000000000000\n' \
    "$DATA_DIR" > "${DATA_DIR}/.env"
printf 'pre-update-db-state\n' > "${DATA_DIR}/meridian.db"
cp "${DATA_DIR}/.env" "${TEST_ROOT}/restore-retry-env-before"
cp "${DATA_DIR}/meridian.db" "${TEST_ROOT}/restore-retry-db-before"
run_as_test_root chown 0:0 "${DATA_DIR}/.env"
run_as_test_root chmod 0640 "${DATA_DIR}/.env"
write_legacy_systemd_service
restore_attempt_file="${TEST_ROOT}/restore-attempts"
printf '0\n' > "$restore_attempt_file"
retry_failing_binary="${TEST_ROOT}/retry-failing-meridian"
cat > "$retry_failing_binary" <<'MOCKBIN'
#!/usr/bin/env bash
if [ "${1:-}" = "--version" ]; then
    echo v9.9.13
    exit 0
fi
printf 'mutated-by-retry-failing-version\n' >> "${MOCK_DB_PATH:?}"
exit 1
MOCKBIN
chmod 0755 "$retry_failing_binary"
if (
    as_root() {
        if [ "$1" = systemctl ]; then "$@"; else run_as_test_root "$@"; fi
    }
    is_systemd() { return 0; }
    service_is_active() { return 0; }
    systemctl() {
        if [ "$1" = show ]; then printf 'ActiveState=inactive\nMainPID=0\nControlPID=0\n'; fi
        return 0
    }
    wait_for_health() { return 1; }
    restore_data_snapshot() {
        local n
        n=$(cat "$restore_attempt_file")
        printf '%s\n' "$((n + 1))" > "$restore_attempt_file"
        return 1
    }
    MOCK_LATEST='v9.9.13'
    download() {
        local url="$1" output="$2"
        if [[ "$url" == */SHA256SUMS ]]; then
            printf '%s  meridian-linux-amd64\n%s  meridian-agent-linux-amd64\n%s  meridian-agent-linux-arm64\n' \
                "$(sha256_file "$retry_failing_binary")" "$(sha256_file "$retry_failing_binary")" "$(sha256_file "$retry_failing_binary")" > "$output"
            return
        fi
        cp "$retry_failing_binary" "$output"
    }
    do_update
) >"${TEST_ROOT}/update-restore-retry.log" 2>&1; then
    echo 'FAIL: failing update unexpectedly succeeded' >&2; exit 1
fi
assert_eq '2' "$(cat "$restore_attempt_file")" 'failed restore must be retried by the exit-trap cleanup'
assert_contains "${TEST_ROOT}/update-restore-retry.log" '数据快照恢复失败'
# The update's systemd path chowns DATA_DIR to the service user and .env to
# root:meridian 0640, so a non-root runner cannot compare them directly.
run_as_test_root cmp -s "${DATA_DIR}/meridian.db" "${TEST_ROOT}/restore-retry-db-before" \
    || { echo 'FAIL: live database was modified when restore failed' >&2; exit 1; }
run_as_test_root cmp -s "${DATA_DIR}/.env" "${TEST_ROOT}/restore-retry-env-before" \
    || { echo 'FAIL: live .env was modified when restore failed' >&2; exit 1; }

# Exercise the password transaction with a mock binary. The real command and
# bcrypt behavior are covered by Go tests.
# Recreate DATA_DIR as the runner's own directory: the previous systemd-mode
# tests left it owned by the service user, and the mock binary runs as the
# runner, not as root.
run_as_test_root rm -rf -- "$DATA_DIR"
mkdir -p "$DATA_DIR"
printf 'old-database-state\n' > "${DATA_DIR}/meridian.db"
printf 'JWT_SECRET=old-jwt-secret-000000000000000000000000000000\nPORT=9090\nDB_PATH=%s/meridian.db\nPANEL_BIND_ADDR=0.0.0.0\nPANEL_DOMAIN=\nTRUSTED_PROXY_CIDRS=\n' \
    "$DATA_DIR" > "${DATA_DIR}/.env"
password_mock_binary="${TEST_ROOT}/password-mock-meridian"
cat > "$password_mock_binary" <<'MOCKBIN'
#!/usr/bin/env bash
if [ "${1:-}" = "--version" ]; then
    echo v9.9.10
    exit 0
fi
if [ "${1:-}" = "admin" ] && [ "${2:-}" = "reset-password" ]; then
    IFS= read -r supplied
    [ -n "$supplied" ] || exit 1
    printf 'new-database-state\n' > "${MOCK_DB_PATH:?}"
    echo 'administrator password updated'
    exit 0
fi
exit 1
MOCKBIN
chmod 0755 "$password_mock_binary"
run_as_test_root install -m 0755 "$password_mock_binary" "${INSTALL_DIR}/${BIN_NAME}"
run_as_test_root touch "$SERVICE_FILE"

run_password_case() {
    local health_result="$1"
    init_privilege() { ROOT_PREFIX=(); }
    as_root() {
        if [ "$1" = systemctl ]; then return 0; fi
        command "$@"
    }
    stop_and_confirm_meridian_service() { return 0; }
    is_systemd() { return 0; }
    wait_for_health() { [ "$health_result" = success ]; }
    fix_database_permissions() { return 0; }
    snapshot_auth_files() {
        mkdir -p "$1"
        cp "$(env_file_path)" "$1/env"
        cp "$2" "$1/db"
    }
    archive_auth_snapshot() {
        run_as_test_root mkdir -p "$BACKUP_DIR"
        LAST_BACKUP_PATH="${BACKUP_DIR}/password-test.tar.gz"
        run_as_test_root tar -C "$1" -czf "$LAST_BACKUP_PATH" .
    }
    printf 'test-password-123\ntest-password-123\n' | do_password
}

if ! (run_password_case success) >"${TEST_ROOT}/password-success.log" 2>&1; then
    cat "${TEST_ROOT}/password-success.log" >&2
    exit 1
fi
assert_contains "${DATA_DIR}/meridian.db" 'new-database-state'
if ! grep -Fq 'JWT_SECRET=old-jwt-secret' "${DATA_DIR}/.env"; then
    echo 'FAIL: JWT secret changed during password change' >&2
    exit 1
fi
assert_contains "${TEST_ROOT}/password-success.log" '所有旧登录令牌已失效'
assert_not_contains "${TEST_ROOT}/password-success.log" 'test-password-123'

printf 'old-database-state\n' > "${DATA_DIR}/meridian.db"
printf 'JWT_SECRET=rollback-jwt-secret-0000000000000000000000000000\nPORT=9090\nDB_PATH=%s/meridian.db\nPANEL_BIND_ADDR=0.0.0.0\nPANEL_DOMAIN=\nTRUSTED_PROXY_CIDRS=\n' \
    "$DATA_DIR" > "${DATA_DIR}/.env"
cp "${DATA_DIR}/.env" "${TEST_ROOT}/password-env-before"
if (run_password_case failure) >"${TEST_ROOT}/password-failure.log" 2>&1; then
    echo 'FAIL: failed health check did not fail password transaction' >&2
    exit 1
fi
cmp -s "${DATA_DIR}/.env" "${TEST_ROOT}/password-env-before" || { echo 'FAIL: JWT config was not rolled back' >&2; exit 1; }
assert_contains "${DATA_DIR}/meridian.db" 'old-database-state'

# Uninstall removes only marked panel config and keeps data/backups by default.
mock_bin_dir="${TEST_ROOT}/mock-bin"
mkdir -p "$mock_bin_dir" "$(dirname -- "$NGINX_CONFIG")"
printf '#!/usr/bin/env sh\nexit 0\n' > "${mock_bin_dir}/nginx"
chmod 0755 "${mock_bin_dir}/nginx"
PATH="${mock_bin_dir}:$PATH"
export PATH
printf '%s\nserver { server_name panel.example.com; }\n' "$NGINX_MARKER" > "$NGINX_CONFIG"
is_systemd() { return 1; }
nginx_test_and_reload() { return 0; }
PURGE_DATA=0
do_uninstall >"${TEST_ROOT}/uninstall-keep.log" 2>&1
[ ! -e "${INSTALL_DIR}/${BIN_NAME}" ] || { echo 'FAIL: binary not removed' >&2; exit 1; }
[ ! -e "${INSTALL_DIR}/${AGENT_BIN_NAME}" ] || { echo 'FAIL: Agent binary not removed' >&2; exit 1; }
[ ! -e "$NGINX_CONFIG" ] || { echo 'FAIL: managed Nginx config not removed' >&2; exit 1; }
assert_dir "$DATA_DIR"
assert_dir "$BACKUP_DIR"

run_as_test_root install -m 0755 "${mock_bin_dir}/nginx" "${INSTALL_DIR}/${BIN_NAME}"
PURGE_DATA=1
do_uninstall >"${TEST_ROOT}/uninstall-purge.log" 2>&1
[ ! -e "$DATA_DIR" ] || { echo 'FAIL: data directory not purged' >&2; exit 1; }
assert_dir "$BACKUP_DIR"

help_text=$(usage)
for command_name in install update password uninstall; do
    printf '%s' "$help_text" | grep -q "install.sh ${command_name}"
done
for removed_command in status restart logs backup rollback; do
    if printf '%s' "$help_text" | grep -Eq "install\.sh ${removed_command}([[:space:]]|$)"; then
        printf 'FAIL: removed public command remains in help: %s\n' "$removed_command" >&2
        exit 1
    fi
    if bash "${REPO_ROOT}/install.sh" "$removed_command" >/dev/null 2>&1; then
        printf 'FAIL: removed public command is callable: %s\n' "$removed_command" >&2
        exit 1
    fi
done

menu_text=$(printf '0\n' | main_menu)
for menu_item in '1) 安装' '2) 更新到最新版' '3) 修改管理员密码' '4) 卸载（保留数据）' '5) 卸载并删除数据' '0) 退出'; do
    printf '%s' "$menu_text" | grep -Fq "$menu_item"
done
if printf '%s' "$menu_text" | grep -Eq '^  [6-9]\)'; then
    echo 'FAIL: menu exposes more than five operations' >&2
    exit 1
fi

echo 'installer tests passed'
