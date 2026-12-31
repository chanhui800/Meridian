#!/usr/bin/env bash
set -euo pipefail

# Meridian one-click installer.
# Public operations are intentionally limited to install, update, password,
# and uninstall. Backups and rollback remain internal safety mechanisms.

# Output helpers are defined before every top-level validation below: the
# INSTALL_DIR guard calls fail() during environment parsing, so defining the
# helpers later would make an unsafe MERIDIAN_INSTALL_DIR die with
# "fail: command not found" instead of the intended refusal message.
RED='\033[0;31m'
GREEN='\033[0;32m'
YELLOW='\033[0;33m'
CYAN='\033[0;36m'
BOLD='\033[1m'
NC='\033[0m'

info() { printf "${CYAN}[INFO]${NC} %s\n" "$*"; }
ok() { printf "${GREEN}[OK]${NC} %s\n" "$*"; }
warn() { printf "${YELLOW}[WARN]${NC} %s\n" "$*"; }
fail() { printf "${RED}[ERROR]${NC} %s\n" "$*" >&2; exit 1; }

REPO="${MERIDIAN_REPO:-chanhui800/Meridian}"
INSTALL_DIR="${MERIDIAN_INSTALL_DIR:-/usr/local/bin}"
DATA_DIR="${MERIDIAN_DATA_DIR:-/opt/meridian}"
BACKUP_DIR="${MERIDIAN_BACKUP_DIR:-/opt/meridian-backups}"
SERVICE_FILE="${MERIDIAN_SERVICE_FILE:-/etc/systemd/system/meridian.service}"
SERVICE_NAME="${MERIDIAN_SERVICE_NAME:-meridian}"
UPDATE_SERVICE_FILE="${SERVICE_FILE%.service}-update.service"
UPDATE_SERVICE_NAME="${UPDATE_SERVICE_FILE##*/}"
UPDATE_ACCEPT_SERVICE_FILE="${SERVICE_FILE%.service}-update-accept.service"
UPDATE_ACCEPT_SERVICE_NAME="${UPDATE_ACCEPT_SERVICE_FILE##*/}"
NGINX_CONFIG="${MERIDIAN_NGINX_CONFIG:-/etc/nginx/conf.d/meridian-panel.conf}"
NGINX_ROOT="${MERIDIAN_NGINX_ROOT:-/etc/nginx}"
BIN_NAME="meridian"
AGENT_BIN_NAME="meridian-agent"
SERVICE_USER="meridian"
SERVICE_GROUP="meridian"
SYSTEMD_RESTRICT_ADDRESS_FAMILIES="AF_UNIX AF_INET AF_INET6 AF_NETLINK"
# A data directory under /home cannot coexist with ProtectHome=true: systemd
# would hide it from the sandboxed service and the install would fail its
# health check with a misleading error. Allow read-only protection instead.
case "$DATA_DIR" in
    /home/*) SYSTEMD_PROTECT_HOME="read-only" ;;
    *) SYSTEMD_PROTECT_HOME="true" ;;
esac
ROOT_GROUP="${MERIDIAN_ROOT_GROUP:-$(id -gn 0 2>/dev/null || printf 'root')}"
NGINX_MARKER="# Managed by Meridian installer - panel only"
NGINX_REDACTION_MARKER="# Meridian redacted URI access log"
NGINX_UPLOAD_START_MARKER="    # Meridian bounded panel uploads"
NGINX_UPLOAD_END_MARKER="    # End Meridian bounded panel uploads"
DATA_DIRECTORY_MARKER=".meridian-data-directory"
DATA_DIRECTORY_SIGNATURE="meridian-data-directory-v1"

is_protected_system_directory() {
    case "$1" in
        ""|/|/bin|/boot|/dev|/etc|/home|/lib|/lib64|/media|/mnt|/opt|/proc|/root|/run|/sbin|/srv|/sys|/tmp|/usr|/usr/bin|/usr/lib|/usr/lib64|/usr/libexec|/usr/local|/usr/local/bin|/usr/local/sbin|/usr/local/lib|/usr/local/share|/usr/sbin|/usr/share|/var|/var/backups|/var/cache|/var/lib|/var/local|/var/log|/var/opt|/var/run|/var/spool|/var/tmp|/Applications|/Library|/System|/Users|/Volumes|/private|/private/tmp|/private/var)
            return 0 ;;
        *) return 1 ;;
    esac
}

while [ "$INSTALL_DIR" != "/" ] && [[ "$INSTALL_DIR" == */ ]]; do INSTALL_DIR="${INSTALL_DIR%/}"; done
if is_protected_system_directory "$INSTALL_DIR" && [ "$INSTALL_DIR" != /usr/local/bin ]; then
    fail "拒绝使用不安全的安装目录: ${INSTALL_DIR:-<empty>}"
fi
case "$INSTALL_DIR" in
    *//*|*/../*|*/..|*/./*|*/.|*$'
'*)
        fail "安装目录包含不安全的路径片段: $INSTALL_DIR" ;;
esac
[[ "$INSTALL_DIR" = /* ]] || fail "安装目录必须是绝对路径: $INSTALL_DIR"
while [ "$DATA_DIR" != "/" ] && [[ "$DATA_DIR" == */ ]]; do DATA_DIR="${DATA_DIR%/}"; done
while [ "$BACKUP_DIR" != "/" ] && [[ "$BACKUP_DIR" == */ ]]; do BACKUP_DIR="${BACKUP_DIR%/}"; done

PREVIOUS_BIN="${INSTALL_DIR}/${BIN_NAME}.previous"
PREVIOUS_AGENT_BIN="${INSTALL_DIR}/${AGENT_BIN_NAME}.previous"
AGENT_BIN_AMD64_NAME="${AGENT_BIN_NAME}-linux-amd64"
AGENT_BIN_ARM64_NAME="${AGENT_BIN_NAME}-linux-arm64"
BUNDLE_AGENT_BINARIES="${MERIDIAN_BUNDLE_AGENT_BINARIES:-0}"
PREVIOUS_AGENT_BIN_AMD64="${INSTALL_DIR}/${AGENT_BIN_AMD64_NAME}.previous"
PREVIOUS_AGENT_BIN_ARM64="${INSTALL_DIR}/${AGENT_BIN_ARM64_NAME}.previous"
ASSUME_YES="${MERIDIAN_ASSUME_YES:-0}"
PURGE_DATA=0
UNINSTALL_KEEP_DATA=0
DOMAIN_MODE="ask"
REQUESTED_DOMAIN=""
CERTBOT_EMAIL=""
INITIAL_SETUP_TOKEN=""
LAST_BACKUP_PATH=""
ROOT_PREFIX=()
UPDATE_TMP_DIR=""
UPDATE_WAS_ACTIVE=0
UPDATE_BINARY_CHANGED=0
UPDATE_AGENT_CHANGED=0
UPDATE_AGENT_WAS_PRESENT=0
UPDATE_AGENT_AMD64_WAS_PRESENT=0
UPDATE_AGENT_ARM64_WAS_PRESENT=0
UPDATE_TRANSACTION=0
UPDATE_SNAPSHOT_DIR=""
UPDATE_SNAPSHOT_RESTORED=0
UPDATE_SERVICE_SNAPSHOT=""
UPDATE_SERVICE_CHANGED=0
UPDATE_HELPER_SNAPSHOT=""
UPDATE_HELPER_WAS_PRESENT=0
UPDATE_UNIT_SNAPSHOT=""
UPDATE_UNIT_WAS_PRESENT=0
UPDATE_ACCEPT_UNIT_SNAPSHOT=""
UPDATE_ACCEPT_UNIT_WAS_PRESENT=0
PASSWORD_TMP_DIR=""
PASSWORD_SNAPSHOT_DIR=""
PASSWORD_DB_PATH=""
PASSWORD_TRANSACTION=0
PANEL_WORK_DIR=""
PANEL_TRANSACTION=0
DOWNLOADED_AGENT_BINARY_AMD64=""
DOWNLOADED_AGENT_BINARY_ARM64=""
DOWNLOADED_CONTROLLER_SUFFIX=""

need_cmd() {
    command -v "$1" >/dev/null 2>&1 || fail "缺少必要命令: $1"
}

init_privilege() {
    if [ "${EUID}" -eq 0 ]; then
        ROOT_PREFIX=()
        return
    fi
    need_cmd sudo
    sudo -v
    ROOT_PREFIX=(sudo)
}

as_root() {
    "${ROOT_PREFIX[@]}" "$@"
}

is_systemd() {
    [ "$(uname -s)" = "Linux" ] && [ -d /run/systemd/system ] && command -v systemctl >/dev/null 2>&1
}

service_is_active() {
    is_systemd && systemctl is-active --quiet "$SERVICE_NAME"
}

stop_and_confirm_meridian_service() {
    local state service_name="${1:-$SERVICE_NAME}"
    # A failed stop or failed health probe does not establish that the process
    # exited. Read all three properties together before touching live files.
    as_root systemctl stop "$service_name" >/dev/null 2>&1 || true
    state=$(as_root systemctl show "$service_name" \
        --property=ActiveState --property=MainPID --property=ControlPID 2>/dev/null) || {
        warn "无法确认 Meridian 已停止；程序、数据和恢复快照已保留"
        return 1
    }
    if ! printf '%s\n' "$state" | awk -F= '
        $1=="ActiveState" { states++; state=$2 }
        $1=="MainPID" { mains++; main=$2 }
        $1=="ControlPID" { controls++; control=$2 }
        END {
            if (states!=1 || mains!=1 || controls!=1 ||
                (state!="inactive" && state!="failed") ||
                main!~/^[0-9]+$/ || control!~/^[0-9]+$/ ||
                (main+0)!=0 || (control+0)!=0) exit 1
        }'; then
        warn "Meridian 尚未确认停止；程序、数据和恢复快照已保留"
        return 1
    fi
}

stop_and_confirm_meridian_update_services() {
    # Stop health/recovery first so it cannot race a manual update or uninstall.
    if as_root test -e "$UPDATE_ACCEPT_SERVICE_FILE" || as_root test -L "$UPDATE_ACCEPT_SERVICE_FILE"; then
        stop_and_confirm_meridian_service "$UPDATE_ACCEPT_SERVICE_NAME" || return 1
    fi
    stop_and_confirm_meridian_service || return 1
    if as_root test -e "$UPDATE_SERVICE_FILE" || as_root test -L "$UPDATE_SERVICE_FILE"; then
        stop_and_confirm_meridian_service "$UPDATE_SERVICE_NAME" || return 1
    fi
    # An interrupted online transaction must be settled before manual backups
    # or replacement; the trusted helper only restores its root-owned backup.
    if as_root test -d "${INSTALL_DIR}/.meridian-update-state"; then
        as_root "${INSTALL_DIR}/meridian-update-helper" --cancel "$DATA_DIR" \
            "${INSTALL_DIR}/${BIN_NAME}" "$SERVICE_USER" "$SERVICE_NAME" || return 1
    fi
    # A queued online request would otherwise run again through Wants= on the
    # next start, potentially overwriting the manual update or its rollback.
    # shellcheck disable=SC2016
    as_root bash --noprofile --norc -c '
        [ -d "$1/update" ] || exit 0
        cd -P -- "$1/update" || exit 1
        [ "$(stat -c %u .)" = "$(id -u "$2")" ] || exit 1
        rm -f -- pending.json meridian.new
    ' meridian-cancel-update "$DATA_DIR" "$SERVICE_USER"
}

ask_yes_no() {
    local prompt="$1" default_yes="${2:-0}" answer
    if [ "$ASSUME_YES" = "1" ]; then
        return 0
    fi
    if [ "$default_yes" = "1" ]; then
        read -r -p "$(printf "${CYAN}%s [Y/n]:${NC} " "$prompt")" answer
        [[ "$answer" != "n" && "$answer" != "N" ]]
    else
        read -r -p "$(printf "${CYAN}%s [y/N]:${NC} " "$prompt")" answer
        [[ "$answer" = "y" || "$answer" = "Y" ]]
    fi
}

resolve_directory_path() {
    local candidate="$1" suffix="" component resolved
    while [ "$candidate" != / ] && [[ "$candidate" == */ ]]; do candidate="${candidate%/}"; done
    while ! as_root test -d "$candidate"; do
        if as_root test -e "$candidate" || as_root test -L "$candidate"; then return 1; fi
        [ "$candidate" != / ] || return 1
        component="${candidate##*/}"
        suffix="/${component}${suffix}"
        candidate="${candidate%/*}"
        [ -n "$candidate" ] || candidate=/
    done
    # The path is an argument to a fixed script, never interpolated into code.
    # shellcheck disable=SC2016
    resolved=$(as_root bash --noprofile --norc -c 'cd -P -- "$1" && pwd -P' meridian-path "$candidate") || return 1
    if [ "$resolved" = / ]; then printf '/%s\n' "${suffix#/}"
    else printf '%s%s\n' "$resolved" "$suffix"
    fi
}

validate_safe_directory() {
    local value="$1" label="$2" purpose="${3:-data}" resolved
    while [ "$value" != / ] && [[ "$value" == */ ]]; do value="${value%/}"; done
    [[ "$value" = /* ]] || fail "${label}必须是绝对路径: $value"
    case "$value" in
        *//*|*/../*|*/..|*/./*|*/.|*$'\n'*|*$'\r'*|*$'\t'*)
            fail "${label}包含不安全的路径片段: $value"
            ;;
    esac
    if is_protected_system_directory "$value" && { [ "$purpose" != install ] || [ "$value" != /usr/local/bin ]; }; then
        fail "拒绝使用不安全的${label}: $value"
    fi
    resolved=$(resolve_directory_path "$value") || fail "无法安全解析${label}: $value"
    if is_protected_system_directory "$resolved" && { [ "$purpose" != install ] || [ "$resolved" != /usr/local/bin ]; }; then
        fail "拒绝使用解析后不安全的${label}: $value"
    fi
}

validate_system_update_install_directory() {
    local directory="$INSTALL_DIR" metadata owner mode
    # Root executes the helper before the controller can check it. Every
    # existing ancestor must prevent an unprivileged directory replacement.
    while :; do
        if as_root test -L "$directory"; then
            warn "在线更新程序的安装路径不能包含符号链接: $directory"
            return 1
        fi
        if as_root test -e "$directory"; then
            as_root test -d "$directory" || return 1
            metadata=$(as_root stat -c '%u:%a' -- "$directory") || return 1
            owner="${metadata%%:*}"; mode="${metadata#*:}"
            if [[ ! "$mode" =~ ^[0-7]{3,4}$ ]] || [ "$owner" != 0 ] \
                || (( (8#$mode & 8#22) != 0 )); then
                warn "在线更新程序的安装路径必须由 root 拥有且禁止其他用户写入: $directory"
                return 1
            fi
        fi
        [ "$directory" != / ] || break
        directory="${directory%/*}"
        [ -n "$directory" ] || directory=/
    done
}

validate_data_dir() {
    validate_safe_directory "$DATA_DIR" "数据目录"
}

validate_backup_dir() {
    validate_safe_directory "$BACKUP_DIR" "备份目录"
}

trusted_data_identity_file() {
    local file="$1" require_root="${2:-0}" metadata owner mode
    as_root test -f "$file" || return 1
    if as_root test -L "$file"; then return 1; fi
    metadata=$(as_root stat -c '%u:%a' -- "$file" 2>/dev/null) \
        || metadata=$(as_root stat -f '%u:%Lp' "$file" 2>/dev/null) || return 1
    owner="${metadata%%:*}"; mode="${metadata#*:}"
    [[ "$owner" =~ ^[0-9]+$ && "$mode" =~ ^[0-7]{3,4}$ ]] || return 1
    [ "$require_root" = 0 ] || [ "$owner" = 0 ] || return 1
    (( (8#$mode & 8#22) == 0 ))
}

legacy_data_directory_identity() {
    local directory="$1" env_file="${1}/.env" db_path db_directory
    trusted_data_identity_file "$env_file" || return 1
    # Identify the installer's configuration without returning its JWT value.
    # Arbitrary applications with a generic JWT/PORT/DB_PATH are insufficient:
    # the default Meridian database or an exact managed unit is also required.
    # shellcheck disable=SC2016
    db_path=$(as_root awk -F= '
        function value(line, first, last) {
            sub(/^[^=]*=/, "", line)
            first=substr(line,1,1); last=substr(line,length(line),1)
            if ((first=="\"" && last=="\"") || (first=="\047" && last=="\047")) line=substr(line,2,length(line)-2)
            return line
        }
        $1=="JWT_SECRET" { jwt++; if (length(value($0))>=32) jwt_valid++ }
        $1=="PORT" { ports++; port=value($0) }
        $1=="DB_PATH" { paths++; path=value($0) }
        END {
            if (jwt!=1 || jwt_valid!=1 || ports!=1 || paths!=1 || port!~/^[0-9]+$/ || (port+0)<1 || (port+0)>65535 || path!~/^\//) exit 1
            print path
        }' "$env_file") || return 1
    validate_db_path "$db_path" || return 1
    db_directory="${db_path%/*}"; [ -n "$db_directory" ] || db_directory=/
    db_directory=$(resolve_directory_path "$db_directory") || return 1
    if [ "${db_path##*/}" = meridian.db ] && { [ "$db_directory" = "$directory" ] || [[ "$db_directory" = "$directory"/* ]]; }; then
        return 0
    fi
    trusted_data_identity_file "$SERVICE_FILE" 1 || return 1
    { as_root grep -Fqx -- "WorkingDirectory=$DATA_DIR" "$SERVICE_FILE" \
        || as_root grep -Fqx -- "WorkingDirectory=$directory" "$SERVICE_FILE"; } \
        && as_root grep -Fqx -- "ExecStart=$INSTALL_DIR/$BIN_NAME" "$SERVICE_FILE"
}

data_directory_identity() {
    local directory="$1" marker="${1}/${DATA_DIRECTORY_MARKER}"
    if as_root test -e "$marker" || as_root test -L "$marker"; then
        trusted_data_identity_file "$marker" 1 || return 1
        [ "$(as_root cat "$marker")" = "$DATA_DIRECTORY_SIGNATURE" ]
    else
        legacy_data_directory_identity "$directory"
    fi
}

validate_data_directory_for_install() {
    local resolved contents
    validate_data_dir
    if as_root test -L "$DATA_DIR"; then fail "数据目录不能是符号链接: $DATA_DIR"; fi
    as_root test -e "$DATA_DIR" || return 0
    resolved=$(resolve_directory_path "$DATA_DIR") || return 1
    data_directory_identity "$resolved" && return 0
    contents=$(as_root find "$resolved" -mindepth 1 -maxdepth 1 -print -quit) || return 1
    [ -z "$contents" ] || fail "非空数据目录无法确认为 Meridian 专用目录: $DATA_DIR"
}

ensure_data_directory_marker() {
    local expected_directory="${1:-}" resolved marker
    validate_data_dir
    if as_root test -L "$DATA_DIR"; then fail "数据目录不能是符号链接: $DATA_DIR"; fi
    resolved=$(resolve_directory_path "$DATA_DIR") || return 1
    if [ -n "$expected_directory" ] && [ "$resolved" != "$expected_directory" ]; then
        fail "数据目录真实路径在确认身份后发生变化，已中止操作"
    fi
    marker="${resolved}/${DATA_DIRECTORY_MARKER}"
    if as_root test -e "$marker" || as_root test -L "$marker"; then
        data_directory_identity "$resolved"
        return
    fi
    # noclobber creates the marker exclusively; an existing symlink or file is
    # never followed or replaced. Root ownership and 0600 are checked on reuse.
    # shellcheck disable=SC2016
    as_root bash --noprofile --norc -c 'umask 077; set -o noclobber; printf "%s\n" "$2" > "$1"' \
        meridian-data-marker "$marker" "$DATA_DIRECTORY_SIGNATURE"
}

validate_purge_data_directory() {
    local resolved
    validate_data_dir
    if as_root test -L "$DATA_DIR"; then fail "拒绝清除符号链接形式的数据目录: $DATA_DIR"; fi
    as_root test -e "$DATA_DIR" || return 0
    resolved=$(resolve_directory_path "$DATA_DIR") || return 1
    data_directory_identity "$resolved" || fail "数据目录无法确认为 Meridian 专用目录: $DATA_DIR"
    printf '%s\n' "$resolved"
}

validate_nginx_config_path() {
    case "$NGINX_CONFIG" in
        ""|/|*//*|*/../*|*/..|*/./*|*/.|*$'\n'*)
            fail "Nginx 配置路径不安全: ${NGINX_CONFIG:-<empty>}"
            ;;
    esac
    [[ "$NGINX_CONFIG" = /* ]] || fail "Nginx 配置路径必须是绝对路径: $NGINX_CONFIG"
    [ "$(basename -- "$NGINX_CONFIG")" = "meridian-panel.conf" ] \
        || fail "Nginx 配置文件名必须为 meridian-panel.conf"
}

validate_db_path() {
    local db_path="$1"
    case "$db_path" in
        ""|/|/bin|/boot|/dev|/etc|/home|/opt|/proc|/root|/run|/sbin|/srv|/sys|/tmp|/usr|/usr/local|/var|*//*|*/../*|*/..|*/./*|*/.|*$'\n'*)
            return 1
            ;;
    esac
    [[ "$db_path" = /* ]]
}

# path_has_no_symlink_components walks every parent directory component and the
# leaf path itself, returning non-zero if any component is a symbolic link.
# path_has_no_symlink_components walks every path component of an absolute path.
# Leaf paths, DATA_DIR itself, and any component inside DATA_DIR must NEVER be a
# symbolic link. Ancestor symlinks strictly above DATA_DIR (such as macOS /var ->
# private/var or Linux root-owned mount symlinks like /opt -> /mnt/opt) are only
# permitted when both the symlink itself and its parent directory are root-owned
# and the parent directory is neither group- nor world-writable.
path_has_no_symlink_components() {
    local target="$1" current="" rest part parent link_owner parent_owner parent_mode
    [[ "$target" = /* ]] || return 1
    rest="${target#/}"
    while [ -n "$rest" ]; do
        part="${rest%%/*}"
        current="${current}/${part}"
        if as_root test -L "$current"; then
            # Never allow symlinks at the leaf, at DATA_DIR, or beneath DATA_DIR.
            if [ "$current" = "$target" ] || [ "$current" = "$DATA_DIR" ]; then
                return 1
            fi
            case "$current" in
                "${DATA_DIR}"/*) return 1 ;;
            esac
            parent=$(dirname -- "$current")
            link_owner=$(as_root stat -c '%u' -- "$current" 2>/dev/null \
                || as_root stat -f '%u' "$current" 2>/dev/null || printf '')
            parent_owner=$(as_root stat -c '%u' -- "$parent" 2>/dev/null \
                || as_root stat -f '%u' "$parent" 2>/dev/null || printf '')
            parent_mode=$(as_root stat -c '%a' -- "$parent" 2>/dev/null \
                || as_root stat -f '%Lp' "$parent" 2>/dev/null || printf '')
            if [ "$link_owner" != "0" ] || [ "$parent_owner" != "0" ] || [ -z "$parent_mode" ]; then
                return 1
            fi
            if (( (8#$parent_mode & 0022) != 0 )); then
                return 1
            fi
        fi
        if [ "$rest" = "$part" ]; then
            break
        fi
        rest="${rest#*/}"
    done
    return 0
}

# trusted_env_file verifies .env is a non-symlink regular file with no symlinked
# parent directories, not group/world writable, and owned by UID 0 when running
# privileged under systemd (preventing a compromised meridian service user from
# forging DB_PATH in DATA_DIR/.env).
trusted_env_file() {
    local env_file="$1" require_root=0 effective_uid
    path_has_no_symlink_components "$env_file" || return 1
    if is_systemd; then
        effective_uid=$(as_root id -u 2>/dev/null || printf '0')
        if [ "$effective_uid" = "0" ]; then
            require_root=1
        fi
    fi
    trusted_data_identity_file "$env_file" "$require_root"
}

# validate_safe_db_path verifies db_path and its SQLite sidecars are allowed
# absolute paths with no symlinked components, and when running as root under
# systemd refuses to chown/mutate files outside DATA_DIR owned by root or any
# account other than SERVICE_USER.
validate_safe_db_path() {
    local db_path="$1" effective_uid service_uid owner suffix candidate
    validate_db_path "$db_path" || return 1
    for suffix in "" "-wal" "-shm" "-journal"; do
        candidate="${db_path}${suffix}"
        path_has_no_symlink_components "$candidate" || return 1
    done
    if is_systemd; then
        case "$db_path" in
            "$DATA_DIR"/*) ;;
            *)
                effective_uid=$(as_root id -u 2>/dev/null || printf '0')
                if [ "$effective_uid" = "0" ]; then
                    service_uid=$(as_root id -u "$SERVICE_USER" 2>/dev/null || printf '')
                    for suffix in "" "-wal" "-shm" "-journal"; do
                        candidate="${db_path}${suffix}"
                        if as_root test -e "$candidate"; then
                            owner=$(as_root stat -c '%u' -- "$candidate" 2>/dev/null \
                                || as_root stat -f '%u' "$candidate" 2>/dev/null || printf '0')
                            if [ "$owner" = "0" ]; then
                                return 1
                            fi
                            if [[ "$service_uid" =~ ^[1-9][0-9]*$ ]] && [ "$owner" != "$service_uid" ]; then
                                return 1
                            fi
                        fi
                    done
                fi
                ;;
        esac
    fi
    return 0
}

read_env_value_from_file() {
    local file="$1" key="$2"
    as_root test -f "$file" || return 0
    # shellcheck disable=SC2016
    as_root awk -F= -v wanted="$key" '$1 == wanted { sub(/^[^=]*=/, ""); print; exit }' "$file" 2>/dev/null || true
}

valid_version() {
    [[ "$1" =~ ^v[0-9]+\.[0-9]+\.[0-9]+([.-][0-9A-Za-z.-]+)?$ ]]
}

version_gt() {
    # Returns 0 (true) when $1 (vA.B.C[-suffix]) is newer than $2. The numeric
    # major.minor.patch triple decides; pre-release/build suffixes ("-rc1",
    # "+build") are stripped before parsing so v1.5.6-rc1 compares as 1.5.6,
    # not as a patch of 61.
    # shellcheck disable=SC2016
    printf '%s\n%s\n' "${1#v}" "${2#v}" | awk -F. '
        function num(s) { sub(/[-+].*$/, "", s); gsub(/[^0-9]/, "", s); return s+0 }
        NR == 1 { a1=num($1); a2=num($2); a3=num($3) }
        NR == 2 { b1=num($1); b2=num($2); b3=num($3) }
        END {
            if (a1 != b1) exit (a1 > b1) ? 0 : 1
            if (a2 != b2) exit (a2 > b2) ? 0 : 1
            exit (a3 > b3) ? 0 : 1
        }'
}

snapshot_data_dir() {
    # Byte-level copy of the data directory for automatic rollback. The update
    # flow stops the service first, so the database, WAL/SHM, and .env are
    # quiescent when this runs.
    local snapshot_dir="$1"
    validate_data_dir
    if as_root test -L "$DATA_DIR"; then
        warn "拒绝备份符号链接形式的数据目录: $DATA_DIR"
        return 1
    fi
    as_root test -d "$DATA_DIR" || return 1
    as_root install -d -o root -g "$ROOT_GROUP" -m 0700 "$snapshot_dir"
    as_root install -d -o root -g "$ROOT_GROUP" -m 0700 "${snapshot_dir}/data"
    as_root cp -a -- "$DATA_DIR"/. "${snapshot_dir}/data/"
}

restore_data_snapshot() {
    # Restores the exact pre-update data directory without ever deleting the
    # live DATA_DIR unless the replacement is already staged and verified. The
    # snapshot is first copied to a staging directory next to DATA_DIR (same
    # filesystem), checked for the configuration and database, and only then
    # swapped in with two renames. Any failure leaves the original DATA_DIR
    # untouched and returns non-zero; a partially staged copy is removed so no
    # sensitive residue survives the attempt. Post-swap cleanup (permission
    # normalization, removal of the displaced directory) is part of the
    # contract too: if either cannot be completed, the function still returns
    # non-zero so the caller keeps the transaction unrecovered for a retry or
    # manual intervention.
    local snapshot_dir="$1" staging_dir old_dir db_path data_base data_parent
    validate_data_dir
    as_root test -d "${snapshot_dir}/data" || return 1
    data_parent=$(dirname -- "$DATA_DIR")
    data_base=$(basename -- "$DATA_DIR")
    staging_dir="${data_parent}/.${data_base}.restore.$$"
    old_dir="${data_parent}/.${data_base}.pre-restore.$$"
    as_root rm -rf -- "$staging_dir" 2>/dev/null || true
    as_root rm -rf -- "$old_dir" 2>/dev/null || true
    if ! as_root cp -a -- "${snapshot_dir}/data" "$staging_dir"; then
        as_root rm -rf -- "$staging_dir" 2>/dev/null || true
        return 1
    fi
    # Verify the staged copy actually carries the configuration and database
    # before the live directory is touched.
    if as_root test -L "$DATA_DIR" \
        || ! path_has_no_symlink_components "${staging_dir}/.env" \
        || ! as_root test -f "${staging_dir}/.env"; then
        as_root rm -rf -- "$staging_dir" 2>/dev/null || true
        return 1
    fi
    db_path=$(unquote_env_value "$(read_env_value_from_file "${staging_dir}/.env" DB_PATH)")
    case "$db_path" in
        "$DATA_DIR"/*)
            if ! path_has_no_symlink_components "${staging_dir}/${db_path#"$DATA_DIR"/}" \
                || ! as_root test -f "${staging_dir}/${db_path#"$DATA_DIR"/}"; then
                as_root rm -rf -- "$staging_dir" 2>/dev/null || true
                return 1
            fi
            ;;
    esac
    if ! as_root mv -f -- "$DATA_DIR" "$old_dir"; then
        as_root rm -rf -- "$staging_dir" 2>/dev/null || true
        return 1
    fi
    if ! as_root mv -f -- "$staging_dir" "$DATA_DIR"; then
        if ! as_root mv -f -- "$old_dir" "$DATA_DIR" 2>/dev/null; then
            warn "数据目录切换失败，原数据保留在: $old_dir，请手动恢复"
        fi
        if ! as_root rm -rf -- "$staging_dir" 2>/dev/null; then
            warn "无法清理恢复暂存目录（可能含敏感数据），请手动删除: $staging_dir"
        fi
        return 1
    fi
    # Only the verified replacement is live now. The displaced directory may
    # contain secrets; failing to remove it must not read as a complete
    # restore, so this path returns non-zero and names the residue.
    if ! as_root rm -rf -- "$old_dir" 2>/dev/null; then
        warn "数据已恢复，但旧数据目录残留（可能含敏感数据），请手动删除: $old_dir"
        return 1
    fi
    # Permission normalization is part of the restore contract: a staged copy
    # arrives root:0700, and a restore that leaves the service user locked out
    # is not a successful restore. Its non-zero status propagates.
    restore_data_permissions
}

restore_env_from_snapshot() {
    # A failed full-directory restore must not leave pre-start configuration
    # backfills (for example a newly generated encryption key) in the live
    # environment. Restore just the exact pre-update .env atomically while the
    # full snapshot remains pending for the exit-trap retry/manual recovery.
    # This deliberately does not mark UPDATE_SNAPSHOT_RESTORED: database and
    # other data files may still require the complete snapshot.
    local snapshot_dir="$1" snapshot_env env_file
    snapshot_env="${snapshot_dir}/data/.env"
    env_file=$(env_file_path)
    as_root test -f "$snapshot_env" || return 1
    if as_root test -L "$snapshot_env"; then
        return 1
    fi
    as_root test -d "$DATA_DIR" || return 1
    if as_root test -L "$env_file"; then
        return 1
    fi
    install_env_file "$snapshot_env"
}

restore_update_snapshot() {
    local snapshot_dir="$1"
    if restore_data_snapshot "$snapshot_dir"; then
        UPDATE_SNAPSHOT_RESTORED=1
        return 0
    fi
    if ! restore_env_from_snapshot "$snapshot_dir"; then
        warn "完整数据快照恢复失败，且无法单独恢复更新前的 .env，请使用备份手动恢复: ${LAST_BACKUP_PATH:-<unknown>}"
    fi
    return 1
}

restore_data_permissions() {
    # Reapplies the ownership/mode contract of prepare_data_and_config after a
    # snapshot restore: the staged copy arrives as root:0700, which the
    # systemd service user cannot even traverse. The service user must be able
    # to walk DATA_DIR and write the database (WAL/SHM), while .env stays
    # root:SERVICE_GROUP 0640. Non-systemd installs keep the calling user's
    # ownership so the restored directory remains fully usable. Every required
    # step is attempted; returns non-zero when any of them failed.
    local db_path env_file failed=0
    if as_root test -L "$DATA_DIR"; then
        warn "恢复后拒绝修改符号链接形式的数据目录: $DATA_DIR"
        return 1
    fi
    env_file=$(env_file_path)
    if is_systemd; then
        as_root chown "$SERVICE_USER:$SERVICE_GROUP" "$DATA_DIR" \
            || { warn "恢复后无法设置数据目录属主 ${SERVICE_USER}:${SERVICE_GROUP}（$DATA_DIR），请手动修复"; failed=1; }
        as_root chmod 0750 "$DATA_DIR" \
            || { warn "恢复后无法设置数据目录权限 0750（$DATA_DIR），请手动修复"; failed=1; }
        if ! trusted_env_file "$env_file"; then
            warn "恢复后拒绝信任异常属主或符号链接形式的 .env: $env_file"
            return 1
        fi
        as_root chown root:"$SERVICE_GROUP" "$env_file" \
            || { warn "恢复后无法设置 .env 属主 root:${SERVICE_GROUP}，请手动修复"; failed=1; }
        as_root chmod 0640 "$env_file" \
            || { warn "恢复后无法设置 .env 权限 0640，请手动修复"; failed=1; }
        db_path=$(unquote_env_value "$(read_env_value DB_PATH)")
        [ -n "$db_path" ] || db_path="${DATA_DIR}/meridian.db"
        if ! validate_safe_db_path "$db_path"; then
            warn "恢复后拒绝修改不安全的数据库路径: $db_path"
            failed=1
        else
            fix_database_permissions "$db_path" \
                || { warn "恢复后无法设置数据库文件权限，请手动修复"; failed=1; }
        fi
    else
        as_root chown "$(id -u):$(id -g)" "$DATA_DIR" \
            || { warn "恢复后无法设置数据目录属主（$DATA_DIR），请手动修复"; failed=1; }
        as_root chmod 0750 "$DATA_DIR" \
            || { warn "恢复后无法设置数据目录权限 0750（$DATA_DIR），请手动修复"; failed=1; }
    fi
    return "$failed"
}

normalize_domain() {
    printf '%s' "$1" | tr '[:upper:]' '[:lower:]'
}

valid_domain() {
    local domain="$1" label remainder
    [ -n "$domain" ] && [ "${#domain}" -le 253 ] || return 1
    [ "$domain" = "$(normalize_domain "$domain")" ] || return 1
    [[ "$domain" != *"://"* && "$domain" != *"/"* && "$domain" != *":"* && "$domain" != *"*"* ]] || return 1
    [[ "$domain" =~ ^[a-z0-9]([a-z0-9.-]*[a-z0-9])?$ ]] || return 1
    [[ "$domain" == *.* ]] || return 1
    [[ ! "$domain" =~ ^[0-9]+(\.[0-9]+){3}$ ]] || return 1

    remainder="$domain"
    while :; do
        if [[ "$remainder" == *.* ]]; then
            label="${remainder%%.*}"
            remainder="${remainder#*.}"
        else
            label="$remainder"
            remainder=""
        fi
        [ -n "$label" ] && [ "${#label}" -le 63 ] || return 1
        [[ "$label" =~ ^[a-z0-9]([a-z0-9-]*[a-z0-9])?$ ]] || return 1
        [ -n "$remainder" ] || break
    done
    [[ "$label" =~ [a-z] ]]
}

valid_certbot_email() {
    local email="$1"
    [ -z "$email" ] && return 0
    [[ "$email" =~ ^[A-Za-z0-9][A-Za-z0-9._%+-]*@[A-Za-z0-9]([A-Za-z0-9.-]*[A-Za-z0-9])?\.[A-Za-z]{2,63}$ ]]
}

download() {
    curl --proto '=https' --proto-redir '=https' --tlsv1.2 \
        --retry 3 --retry-delay 2 --connect-timeout 15 -fsSL "$1" -o "$2"
}

sha256_file() {
    if command -v sha256sum >/dev/null 2>&1; then
        sha256sum "$1" | awk '{print $1}'
    elif command -v shasum >/dev/null 2>&1; then
        shasum -a 256 "$1" | awk '{print $1}'
    else
        fail "缺少 sha256sum 或 shasum，无法校验下载文件"
    fi
}

generate_secret() {
    if command -v openssl >/dev/null 2>&1; then
        openssl rand -hex 32
    else
        od -An -N32 -tx1 /dev/urandom | tr -d ' \n'
    fi
}

valid_portable_secret_token() {
    local value="$1"
    local LC_ALL=C
    [ -n "$value" ] || return 1
    [[ "$value" =~ ^[[:graph:]]+$ ]] || return 1
    case "$value" in
        *\'*|*\"*|*\\*) return 1 ;;
    esac
    return 0
}

generate_distinct_secret() {
    local candidate forbidden collision attempt
    for ((attempt = 1; attempt <= 32; attempt++)); do
        candidate=$(generate_secret)
        valid_portable_secret_token "$candidate" || continue
        [ "${#candidate}" -ge 32 ] || continue
        collision=0
        for forbidden in "$@"; do
            if [ -n "$forbidden" ] && [ "$candidate" = "$forbidden" ]; then
                collision=1
                break
            fi
        done
        if [ "$collision" = "0" ]; then
            printf '%s\n' "$candidate"
            return 0
        fi
    done
    fail "无法生成互不相同的安全密钥；现有配置未修改"
}

detect_platform() {
    local os arch
    os=$(uname -s | tr '[:upper:]' '[:lower:]')
    arch=$(uname -m)
    case "$os" in
        linux) os="linux" ;;
        darwin) os="darwin" ;;
        *) fail "不支持的操作系统: $os" ;;
    esac
    case "$arch" in
        x86_64|amd64) arch="amd64" ;;
        aarch64|arm64) arch="arm64" ;;
        *) fail "不支持的架构: $arch" ;;
    esac
    printf '%s-%s\n' "$os" "$arch"
}

get_latest_version() {
    curl --proto '=https' --proto-redir '=https' --tlsv1.2 --retry 3 \
        --connect-timeout 15 -fsSL "https://api.github.com/repos/${REPO}/releases/latest" 2>/dev/null \
        | grep '"tag_name"' | head -1 | sed 's/.*"tag_name": *"//;s/".*//'
}

resolve_latest_version() {
    local version
    info "获取最新 Release..." >&2
    version=$(get_latest_version) || true
    valid_version "$version" || fail "无法获取有效的最新 Release 版本: ${version:-<empty>}"
    printf '%s\n' "$version"
}

get_current_version() {
    if [ -x "${INSTALL_DIR}/${BIN_NAME}" ]; then
        "${INSTALL_DIR}/${BIN_NAME}" --version 2>/dev/null || printf '已安装（版本未知）\n'
    else
        printf '\n'
    fi
}

download_release_binary() {
    local version="$1" tmp_dir="$2" suffix asset binary_file checksum_file agent_asset agent_file
    suffix=$(detect_platform)
    DOWNLOADED_CONTROLLER_SUFFIX="$suffix"
    asset="${BIN_NAME}-${suffix}"
    binary_file="${tmp_dir}/${asset}"
    checksum_file="${tmp_dir}/SHA256SUMS"
    info "下载 Meridian ${version} (${suffix})..."
    download "https://github.com/${REPO}/releases/download/${version}/${asset}" "$binary_file" \
        || fail "二进制下载失败，请检查网络和 Release"
    download "https://github.com/${REPO}/releases/download/${version}/SHA256SUMS" "$checksum_file" \
        || fail "SHA256SUMS 下载失败；已停止安装"
    verify_download() {
        local verify_asset="$1" verify_file="$2" verify_expected verify_actual
        verify_expected=$(awk -v file="$verify_asset" '$2 == file || $2 == "*" file { print $1; exit }' "$checksum_file")
        printf '%s' "$verify_expected" | grep -Eq '^[[:xdigit:]]{64}$' \
            || fail "SHA256SUMS 中缺少 ${verify_asset} 的有效校验值"
        verify_actual=$(sha256_file "$verify_file")
        verify_expected=$(printf '%s' "$verify_expected" | tr '[:upper:]' '[:lower:]')
        verify_actual=$(printf '%s' "$verify_actual" | tr '[:upper:]' '[:lower:]')
        [ "$verify_expected" = "$verify_actual" ] || fail "${verify_asset} 下载文件 SHA-256 校验失败"
        chmod 0755 "$verify_file"
    }
    verify_download "$asset" "$binary_file"
    if [ "$BUNDLE_AGENT_BINARIES" = "1" ]; then
        for agent_asset in "$AGENT_BIN_AMD64_NAME" "$AGENT_BIN_ARM64_NAME"; do
            agent_file="${tmp_dir}/${agent_asset}"
            download "https://github.com/${REPO}/releases/download/${version}/${agent_asset}" "$agent_file" \
                || fail "${agent_asset} 下载失败；当前 Release 必须同时提供 Linux amd64/arm64 Agent"
            verify_download "$agent_asset" "$agent_file"
            if [ "$agent_asset" = "$AGENT_BIN_AMD64_NAME" ]; then
                DOWNLOADED_AGENT_BINARY_AMD64="$agent_file"
            else
                DOWNLOADED_AGENT_BINARY_ARM64="$agent_file"
            fi
        done
    fi
    DOWNLOADED_BINARY="$binary_file"
    if [ "$BUNDLE_AGENT_BINARIES" = "1" ]; then
        ok "主控与 Agent SHA-256 校验通过"
    else
        ok "主控 SHA-256 校验通过；Agent 将从版本固定的 Release 直接下载"
    fi
}

replace_installed_binary() {
    local source="$1" destination="$2"
    as_root install -o root -g "$ROOT_GROUP" -m 0755 "$source" "${destination}.new" || return 1
    as_root mv -f "${destination}.new" "$destination"
}

env_file_path() {
    printf '%s/.env\n' "$DATA_DIR"
}

read_env_value() {
    local key="$1" env_file value=""
    env_file=$(env_file_path)
    if [ -f "$env_file" ] || as_root test -f "$env_file" 2>/dev/null; then
        # $1 is an awk field reference, not a shell variable.
        # shellcheck disable=SC2016
        value=$(as_root awk -F= -v wanted="$key" '$1 == wanted { sub(/^[^=]*=/, ""); print; exit }' "$env_file" 2>/dev/null || true)
    fi
    printf '%s\n' "$value"
}

unquote_env_value() {
    local value="$1"
    case "$value" in
        \"*\") value="${value:1:${#value}-2}" ;;
        \'*\') value="${value:1:${#value}-2}" ;;
    esac
    printf '%s\n' "$value"
}

read_unique_env_secret_assignment() {
    local key="$1" env_file raw_value status
    env_file=$(env_file_path)
    # shellcheck disable=SC2016
    if raw_value=$(LC_ALL=C as_root awk -v wanted="$key" '
        {
            candidate=$0
            sub(/^[[:space:]]+/, "", candidate)
            if (candidate ~ /^export[[:space:]]+/) {
                sub(/^export[[:space:]]+/, "", candidate)
            }
            if (substr(candidate, 1, length(wanted)) != wanted) next
            remainder=substr(candidate, length(wanted) + 1)
            if (remainder != "" && substr(remainder, 1, 1) != "=" \
                    && remainder !~ /^[[:space:]]/) next
            count++
            if (substr($0, 1, length(wanted) + 1) != wanted "=") malformed=1
            if (count == 1) value=substr($0, length(wanted) + 2)
        }
        END {
            if (count == 0) exit 1
            if (count != 1 || malformed) exit 2
            print value
        }
    ' "$env_file" 2>/dev/null); then
        :
    else
        status=$?
        if [ "$status" -eq 1 ]; then
            printf '\n'
            return 0
        fi
        fail "${key} 的 EnvironmentFile 定义重复或含歧义；请保留唯一的 KEY=value 定义后重试"
    fi
    printf '%s\n' "$raw_value"
}

read_legacy_env_secret() {
    local key="$1" raw_value effective_value
    raw_value=$(read_unique_env_secret_assignment "$key") || return 1
    if [ -z "$raw_value" ]; then
        printf '\n'
        return 0
    fi

    case "$raw_value" in
        \'*\') effective_value=${raw_value:1:${#raw_value}-2} ;;
        \"*\") effective_value=${raw_value:1:${#raw_value}-2} ;;
        *\'*|*\"*)
            fail "${key} 的引号形式不完整或含歧义；现有配置未修改"
            ;;
        *) effective_value="$raw_value" ;;
    esac
    if [ -n "$effective_value" ] && ! valid_portable_secret_token "$effective_value"; then
        fail "${key} 必须是 ASCII token，或仅用一对匹配的单引号/双引号包裹该 token；现有配置未修改"
    fi
    printf '%s\n' "$effective_value"
}

read_strict_dynamic_route_key() {
    local raw_value
    raw_value=$(read_unique_env_secret_assignment DYNAMIC_ROUTE_KEY) || return 1
    if [ -n "$raw_value" ] && ! valid_portable_secret_token "$raw_value"; then
        fail "DYNAMIC_ROUTE_KEY 必须使用不带引号、反斜杠、空白或非 ASCII 字节的单行值；现有配置未修改"
    fi
    printf '%s\n' "$raw_value"
}

validate_existing_secret_configuration() {
    local jwt_secret upstream_header_key dynamic_route_key
    jwt_secret=$(read_legacy_env_secret JWT_SECRET) || return 1
    upstream_header_key=$(read_legacy_env_secret UPSTREAM_HEADER_KEY) || return 1
    dynamic_route_key=$(read_strict_dynamic_route_key) || return 1

    if [ -n "$jwt_secret" ] && [ "${#jwt_secret}" -lt 32 ]; then
        fail "现有 JWT_SECRET 少于 32 字节；现有配置未修改"
    fi
    if [ -n "$upstream_header_key" ] && [ "${#upstream_header_key}" -lt 32 ]; then
        fail "现有 UPSTREAM_HEADER_KEY 少于 32 字节；现有配置未修改"
    fi
    if [ -n "$dynamic_route_key" ] && [ "${#dynamic_route_key}" -lt 32 ]; then
        fail "现有 DYNAMIC_ROUTE_KEY 少于 32 字节；现有配置未修改"
    fi
    if [ -n "$jwt_secret" ] && [ -n "$upstream_header_key" ] \
        && [ "$jwt_secret" = "$upstream_header_key" ]; then
        fail "UPSTREAM_HEADER_KEY 必须与 JWT_SECRET 使用不同的值；现有配置未修改"
    fi
    if [ -n "$dynamic_route_key" ] && { [ "$dynamic_route_key" = "$jwt_secret" ] \
        || [ "$dynamic_route_key" = "$upstream_header_key" ]; }; then
        fail "DYNAMIC_ROUTE_KEY 必须与 JWT_SECRET 和 UPSTREAM_HEADER_KEY 使用不同的值；现有配置未修改"
    fi
}

env_has_key() {
    local key="$1" env_file
    env_file=$(env_file_path)
    # $1 is an awk field reference, not a shell variable.
    # shellcheck disable=SC2016
    as_root awk -F= -v wanted="$key" '$1 == wanted { found=1; exit } END { exit !found }' "$env_file" 2>/dev/null
}

# create_private_env_stage_dir creates a 0700 staging directory outside
# meridian-owned DATA_DIR (preferring DATA_DIR's root-owned parent for same-FS
# atomic rename) so a live meridian process cannot swap staged temp files via
# inotify symlink TOCTOU before root runs chown/chmod/cp.
create_private_env_stage_dir() {
    local env_dir="$1" parent parent_owner parent_mode stage_dir=""
    parent=$(dirname -- "$env_dir")
    if is_systemd && [ -n "$parent" ] && [ -d "$parent" ]; then
        parent_owner=$(as_root stat -c '%u' -- "$parent" 2>/dev/null \
            || as_root stat -f '%u' "$parent" 2>/dev/null || printf '')
        parent_mode=$(as_root stat -c '%a' -- "$parent" 2>/dev/null \
            || as_root stat -f '%Lp' "$parent" 2>/dev/null || printf '')
        if [ "$parent_owner" = "0" ] && [ -n "$parent_mode" ] && (( (8#$parent_mode & 0022) == 0 )); then
            stage_dir=$(as_root mktemp -d "${parent}/.meridian-env-stage.XXXXXX" 2>/dev/null || true)
        fi
    fi
    if [ -z "$stage_dir" ]; then
        stage_dir=$(as_root mktemp -d) || return 1
    fi
    as_root chmod 0700 "$stage_dir" || { as_root rm -rf -- "$stage_dir"; return 1; }
    printf '%s\n' "$stage_dir"
}

install_env_file() {
    local source_file="$1" env_file env_dir stage_dir staged_file
    env_file=$(env_file_path) || return 1
    if ! path_has_no_symlink_components "$env_file" || as_root test -L "${env_file}.new"; then
        warn "拒绝修改符号链接形式的配置文件: $env_file"
        return 1
    fi
    env_dir=$(dirname -- "$env_file")
    stage_dir=$(create_private_env_stage_dir "$env_dir") || return 1
    staged_file="${stage_dir}/.env"
    if ! as_root cp -- "$source_file" "$staged_file"; then
        as_root rm -rf -- "$stage_dir"
        return 1
    fi
    if is_systemd; then
        if ! as_root chown root:"$SERVICE_GROUP" "$staged_file" || ! as_root chmod 0640 "$staged_file"; then
            as_root rm -rf -- "$stage_dir"
            return 1
        fi
    else
        if ! as_root chown "$(id -u):$(id -g)" "$staged_file" || ! as_root chmod 0600 "$staged_file"; then
            as_root rm -rf -- "$stage_dir"
            return 1
        fi
    fi
    if ! path_has_no_symlink_components "$env_file"; then
        as_root rm -rf -- "$stage_dir"
        warn "拒绝修改符号链接形式的配置文件: $env_file"
        return 1
    fi
    if ! as_root mv -f -- "$staged_file" "$env_file"; then
        as_root rm -rf -- "$stage_dir"
        return 1
    fi
    as_root rm -rf -- "$stage_dir"
}

append_env_default() {
    local key="$1" value="$2" tmp_dir="$3" env_file tmp_file status
    env_file=$(env_file_path) || return 1
    if env_has_key "$key"; then
        return 0
    else
        status=$?
        [ "$status" -eq 1 ] || return 1
    fi
    tmp_file="${tmp_dir}/env-default-${key}"
    as_root cat "$env_file" > "$tmp_file" || return 1
    printf '%s=%s\n' "$key" "$value" >> "$tmp_file" || return 1
    chmod 0600 "$tmp_file" || return 1
    install_env_file "$tmp_file" || return 1
}

ensure_setup_token() {
    local tmp_dir="$1" env_file tmp_file existing_token
    env_file=$(env_file_path) || return 1
    existing_token=$(read_env_value SETUP_TOKEN) || return 1
    [ -z "$existing_token" ] || return 0
    INITIAL_SETUP_TOKEN=$(generate_secret) || return 1
    tmp_file="${tmp_dir}/env-setup-token"
    # $1 is an awk field reference, not a shell variable.
    # shellcheck disable=SC2016
    as_root awk -F= '$1 != "SETUP_TOKEN" { print }' "$env_file" > "$tmp_file" || return 1
    printf 'SETUP_TOKEN=%s\n' "$INITIAL_SETUP_TOKEN" >> "$tmp_file" || return 1
    chmod 0600 "$tmp_file" || return 1
    install_env_file "$tmp_file" || return 1
}

ensure_upstream_header_key() {
    local tmp_dir="$1" env_file tmp_file key_value key_length new_key jwt_secret dynamic_route_key
    env_file=$(env_file_path) || return 1
    key_value=$(read_legacy_env_secret UPSTREAM_HEADER_KEY) || return 1
    jwt_secret=$(read_legacy_env_secret JWT_SECRET) || return 1
    dynamic_route_key=$(read_strict_dynamic_route_key) || return 1

    if [ -n "$key_value" ]; then
        key_length=${#key_value}
        [ "$key_length" -ge 32 ] \
            || fail "现有 UPSTREAM_HEADER_KEY 少于 32 字节；为避免破坏已加密数据，安装器不会自动替换"
        if { [ -n "$jwt_secret" ] && [ "$key_value" = "$jwt_secret" ]; } \
            || { [ -n "$dynamic_route_key" ] && [ "$key_value" = "$dynamic_route_key" ]; }; then
            fail "UPSTREAM_HEADER_KEY 必须与 JWT_SECRET 和 DYNAMIC_ROUTE_KEY 使用不同的值；现有配置未修改"
        fi
        return 0
    fi

    new_key=$(generate_distinct_secret "$jwt_secret" "$dynamic_route_key") || return 1
    tmp_file="${tmp_dir}/env-upstream-header-key"
    # $1 is an awk field reference, not a shell variable.
    # shellcheck disable=SC2016
    as_root awk -F= '$1 != "UPSTREAM_HEADER_KEY" { print }' "$env_file" > "$tmp_file" || return 1
    printf 'UPSTREAM_HEADER_KEY=%s\n' "$new_key" >> "$tmp_file" || return 1
    chmod 0600 "$tmp_file" || return 1
    install_env_file "$tmp_file" || return 1
}

ensure_dynamic_route_key() {
    local tmp_dir="$1" env_file tmp_file key_value new_key jwt_secret upstream_header_key last_byte status
    env_file=$(env_file_path) || return 1
    validate_existing_secret_configuration || return 1
    key_value=$(read_strict_dynamic_route_key) || return 1
    [ -z "$key_value" ] || return 0

    jwt_secret=$(read_legacy_env_secret JWT_SECRET) || return 1
    upstream_header_key=$(read_legacy_env_secret UPSTREAM_HEADER_KEY) || return 1
    new_key=$(generate_distinct_secret "$jwt_secret" "$upstream_header_key") || return 1
    tmp_file="${tmp_dir}/env-dynamic-route-key"
    if env_has_key DYNAMIC_ROUTE_KEY; then
        # $1 is an awk field reference, not a shell variable.
        # shellcheck disable=SC2016
        as_root awk -F= '$1 != "DYNAMIC_ROUTE_KEY" { print }' "$env_file" > "$tmp_file" || return 1
    else
        status=$?
        [ "$status" -eq 1 ] || return 1
        # Missing-key migration is append-only: retain every existing byte and
        # add a record separator only when the final record lacked one.
        as_root cat "$env_file" > "$tmp_file" || return 1
        if as_root test -s "$env_file"; then
            last_byte=$(as_root tail -c 1 "$env_file") || return 1
            [ -z "$last_byte" ] || printf '\n' >> "$tmp_file" || return 1
        fi
    fi
    printf 'DYNAMIC_ROUTE_KEY=%s\n' "$new_key" >> "$tmp_file" || return 1
    chmod 0600 "$tmp_file" || return 1
    install_env_file "$tmp_file" || return 1
}


set_panel_env() {
    local bind_addr="$1" domain="$2" proxies="$3" tmp_dir="$4" external_proxy_enabled="$5" env_file source_env tmp_file
    env_file=$(env_file_path) || return 1
    if [ -f "${tmp_dir}/env.before" ] && ! as_root test -L "${tmp_dir}/env.before"; then
        # Prefer the pre-transaction verified snapshot so a live meridian process
        # cannot swap DATA_DIR/.env during external certbot/nginx operations.
        source_env="${tmp_dir}/env.before"
    else
        trusted_env_file "$env_file" || return 1
        source_env="$env_file"
    fi
    tmp_file="${tmp_dir}/panel.env"
    # $1 is an awk field reference, not a shell variable.
    # shellcheck disable=SC2016
    as_root awk -F= '$1 != "PANEL_BIND_ADDR" && $1 != "PANEL_DOMAIN" && $1 != "TRUSTED_PROXY_CIDRS" && $1 != "PANEL_EXTERNAL_PROXY_ENABLED" { print }' "$source_env" > "$tmp_file" || return 1
    printf 'PANEL_BIND_ADDR=%s\nPANEL_DOMAIN=%s\nTRUSTED_PROXY_CIDRS=%s\nPANEL_EXTERNAL_PROXY_ENABLED=%s\n' \
        "$bind_addr" "$domain" "$proxies" "$external_proxy_enabled" >> "$tmp_file" || return 1
    chmod 0600 "$tmp_file" || return 1
    install_env_file "$tmp_file" || return 1
}

remove_loopback_proxies() {
    local current="$1" item result="" old_ifs="$IFS"
    IFS=','
    for item in $current; do
        item=$(printf '%s' "$item" | tr -d '[:space:]')
        [ -n "$item" ] || continue
        [ "$item" = "127.0.0.1/32" ] && continue
        [ "$item" = "::1/128" ] && continue
        result="${result:+${result},}${item}"
    done
    IFS="$old_ifs"
    printf '%s\n' "$result"
}

read_config_port() {
    local configured
    configured=$(read_env_value PORT)
    if [[ "$configured" =~ ^[0-9]+$ ]] && [ "$configured" -ge 1 ] && [ "$configured" -le 65535 ]; then
        printf '%s\n' "$configured"
    else
        printf '9090\n'
    fi
}

health_url() {
    printf 'http://127.0.0.1:%s/api/auth/check\n' "$(read_config_port)"
}

wait_for_health() {
    local attempts="${1:-20}" db_path i
    # The application publishes its effective listener beside the DB. Never execute .env or
    # load deployment credentials into a shell; handle quoted path values too.
    db_path=$(unquote_env_value "$(read_env_value DB_PATH)")
    [ -n "$db_path" ] || db_path="${DATA_DIR}/meridian.db"
    validate_db_path "$db_path" || return 1
    for ((i = 1; i <= attempts; i++)); do
        # The application reads its actual panel-port marker and probes both
        # HTTPS/HTTP and loopback address families, including UI-changed ports.
        if as_root env "DB_PATH=$db_path" "${INSTALL_DIR}/${BIN_NAME}" --healthcheck >/dev/null 2>&1; then
            return 0
        fi
        sleep 1
    done
    return 1
}

ensure_service_user() {
    local nologin_shell
    nologin_shell=$(command -v nologin || true)
    nologin_shell=${nologin_shell:-/usr/sbin/nologin}
    if command -v useradd >/dev/null 2>&1; then
        getent group "$SERVICE_GROUP" >/dev/null 2>&1 || as_root groupadd --system "$SERVICE_GROUP"
        id "$SERVICE_USER" >/dev/null 2>&1 || as_root useradd --system --gid "$SERVICE_GROUP" \
            --home-dir "$DATA_DIR" --shell "$nologin_shell" --no-create-home "$SERVICE_USER"
    elif command -v adduser >/dev/null 2>&1; then
        if ! id "$SERVICE_USER" >/dev/null 2>&1; then
            as_root addgroup -S "$SERVICE_GROUP" 2>/dev/null || true
            as_root adduser -S -H -h "$DATA_DIR" -s "$nologin_shell" -G "$SERVICE_GROUP" "$SERVICE_USER"
        fi
    else
        fail "系统缺少 useradd/adduser，无法创建服务用户"
    fi
}

prepare_data_and_config() {
    local tmp_dir="$1" env_file secret upstream_header_key dynamic_route_key env_tmp
    validate_data_directory_for_install || return 1
    env_file=$(env_file_path) || return 1
    if as_root test -L "$env_file"; then
        fail "拒绝修改符号链接形式的配置文件: $env_file"
    fi
    if as_root test -e "$env_file"; then
        if ! trusted_env_file "$env_file"; then
            fail "配置文件不受信任（属主、权限或路径异常）: $env_file"
        fi
        validate_existing_secret_configuration || return 1
    fi
    if is_systemd; then
        ensure_service_user || return 1
        as_root install -d -o "$SERVICE_USER" -g "$SERVICE_GROUP" -m 0750 "$DATA_DIR" || return 1
    else
        as_root install -d -o "$(id -u)" -g "$(id -g)" -m 0750 "$DATA_DIR" || return 1
    fi

    if ! as_root test -f "$env_file"; then
        secret=$(generate_distinct_secret) || return 1
        upstream_header_key=$(generate_distinct_secret "$secret") || return 1
        dynamic_route_key=$(generate_distinct_secret "$secret" "$upstream_header_key") || return 1
        INITIAL_SETUP_TOKEN=$(generate_distinct_secret "$secret" "$upstream_header_key" "$dynamic_route_key") || return 1
        env_tmp="${tmp_dir}/meridian.env"
        printf 'JWT_SECRET=%s\nUPSTREAM_HEADER_KEY=%s\nDYNAMIC_ROUTE_KEY=%s\nSETUP_TOKEN=%s\nPORT=9090\nDB_PATH=%s/meridian.db\nPANEL_BIND_ADDR=0.0.0.0\nPANEL_DOMAIN=\nPANEL_ROUTE_DOMAIN=\nPANEL_TLS_ENABLED=false\nPANEL_EXTERNAL_PROXY_ENABLED=false\nTLS_STATE_DIR=\nPANEL_TLS_CERT_FILE=\nPANEL_TLS_KEY_FILE=\nEDGE_TLS_CERT_FILE=\nEDGE_TLS_KEY_FILE=\nTRUSTED_PROXY_CIDRS=127.0.0.1/32,::1/128,10.0.0.0/8,172.16.0.0/12,192.168.0.0/16,fc00::/7\n' \
            "$secret" "$upstream_header_key" "$dynamic_route_key" "$INITIAL_SETUP_TOKEN" "$DATA_DIR" > "$env_tmp" || return 1
        chmod 0600 "$env_tmp" || return 1
        install_env_file "$env_tmp" || return 1
        ok "已创建安全配置: $env_file"
    else
        ensure_dynamic_route_key "$tmp_dir" || return 1
        append_env_default PANEL_BIND_ADDR 0.0.0.0 "$tmp_dir" || return 1
        append_env_default PANEL_DOMAIN "" "$tmp_dir" || return 1
        append_env_default PANEL_ROUTE_DOMAIN "" "$tmp_dir" || return 1
        append_env_default PANEL_TLS_ENABLED false "$tmp_dir" || return 1
        # An empty flag keeps compatibility with legacy exact proxy peers.
        append_env_default PANEL_EXTERNAL_PROXY_ENABLED "" "$tmp_dir" || return 1
        append_env_default TLS_STATE_DIR "" "$tmp_dir" || return 1
        append_env_default PANEL_TLS_CERT_FILE "" "$tmp_dir" || return 1
        append_env_default PANEL_TLS_KEY_FILE "" "$tmp_dir" || return 1
        append_env_default EDGE_TLS_CERT_FILE "" "$tmp_dir" || return 1
        append_env_default EDGE_TLS_KEY_FILE "" "$tmp_dir" || return 1
        append_env_default TRUSTED_PROXY_CIDRS "127.0.0.1/32,::1/128,10.0.0.0/8,172.16.0.0/12,192.168.0.0/16,fc00::/7" "$tmp_dir" || return 1
        ensure_upstream_header_key "$tmp_dir" || return 1
        ensure_setup_token "$tmp_dir" || return 1
        if is_systemd; then
            # Never run path-based chown/chmod directly on live DATA_DIR/.env;
            # install_env_file already applied root:SERVICE_GROUP 0640 whenever
            # any migration modified it. Verify trust invariants instead.
            trusted_env_file "$env_file" || return 1
        fi
        info "保留现有配置: $env_file"
    fi
    ensure_data_directory_marker || return 1
}

write_system_update_helper() {
    validate_system_update_install_directory || return 1
    local tmp_dir="$1" helper_tmp="${1}/meridian-update-helper"
    # Keep the privileged entry point independent of the replaced Controller.
    # A release that predates online updating must still be able to restart.
    cat > "$helper_tmp" <<'UPDATEHELPER' || return 1
#!/bin/sh
set -eu
PATH=/usr/sbin:/usr/bin:/sbin:/bin
export PATH
umask 077

# This state lives beside the root-owned executable, never in service-writable
# staging. Keep it across restarts until an independent worker accepts health.
update_state() {
    printf '%s/.meridian-update-state\n' "$(dirname -- "$1")"
}

trusted_state() {
    [ -d "$1" ] && [ ! -L "$1" ] && [ "$(stat -c '%u:%a' "$1")" = 0:700 ]
}

restore_update() (
    executable=$1
    state=$(update_state "$executable") || exit 1
    [ -e "$state" ] || exit 0
    trusted_state "$state" || exit 1
    [ -f "$state/previous" ] && [ ! -L "$state/previous" ] || exit 1
    cp -p -- "$state/previous" "$state/restore" || exit 1
    mv -f -- "$state/restore" "$executable" || exit 1
    rm -rf -- "$state" || exit 1
)

controller_stopped() {
    systemctl show "$1" --property=ActiveState --property=MainPID --property=ControlPID \
        | awk -F= '
            $1=="ActiveState" { states++; state=$2 }
            $1=="MainPID" { mains++; main=$2 }
            $1=="ControlPID" { controls++; control=$2 }
            END { if (states!=1 || mains!=1 || controls!=1 ||
                (state!="inactive" && state!="failed") ||
                main!~/^[0-9]+$/ || control!~/^[0-9]+$/ ||
                (main+0)!=0 || (control+0)!=0) exit 1 }'
}

controller_healthy() (
    data_dir=$1
    executable=$2
    service=$3
    expected=$4
    pid=$(systemctl show "$service" --property=MainPID --value) || exit 1
    case "$pid" in ''|0|*[!0-9]*) exit 1 ;; esac
    actual=$(sha256sum "/proc/$pid/exe") || exit 1
    [ "${actual%% *}" = "$expected" ] || exit 1
    systemctl is-active --quiet "$service" || exit 1
    # Read only the DB location, never source the service's environment file.
    db_path=$(sed -n 's/^DB_PATH=//p' "$data_dir/.env" | tail -n 1) || exit 1
    case "$db_path" in
        \"*\") db_path=${db_path#\"}; db_path=${db_path%\"} ;;
        \'*\') db_path=${db_path#\'}; db_path=${db_path%\'} ;;
    esac
    [ -n "$db_path" ] || db_path="$data_dir/meridian.db"
    port=$(head -c 16 "$(dirname -- "$db_path")/panel-port") || exit 1
    case "$port" in ''|*[!0-9]*) exit 1 ;; esac
    [ "$port" -ge 1 ] && [ "$port" -le 65535 ] || exit 1
    health_file="$(dirname -- "$db_path")/panel-health"
    set -- 127.0.0.1 '[::1]'
    domain=''
    if [ -f "$health_file" ] && [ ! -L "$health_file" ]; then
        bind=$(head -c 512 "$health_file" | sed -n '1p')
        case "$bind" in
            ''|0.0.0.0|::) ;;
            ::1) set -- '[::1]' ;;
            127.*) case "$bind" in *[!0-9.]*) exit 1 ;; esac
                set -- "$bind" ;;
            *)
                # The service owns the marker. Only accept a numeric local
                # interface. The DNS name is for HTTP Host and TLS SNI only.
                case "$bind" in *[!0-9a-fA-F:.]*) exit 1 ;; esac
                ip -o addr show | awk -v ip="$bind" '{split($4,a,"/"); if (a[1]==ip) seen=1} END{exit !seen}' || exit 1
                case "$bind" in *:*) set -- "[$bind]" ;; *) set -- "$bind" ;; esac
                domain=$(head -c 512 "$health_file" | sed -n '2p')
                if [ -n "$domain" ]; then
                    [ "${#domain}" -le 253 ] || exit 1
                    printf '%s\n' "$domain" | grep -Eq '^[a-zA-Z0-9]([a-zA-Z0-9-]{0,61}[a-zA-Z0-9])?(\.[a-zA-Z0-9]([a-zA-Z0-9-]{0,61}[a-zA-Z0-9])?)*\.[a-zA-Z][a-zA-Z0-9-]{0,61}[a-zA-Z0-9]$' || exit 1
                fi
                ;;
        esac
    fi
    for scheme in https http; do
        for host in "$@"; do
            # No redirect following, proxy environment or external lookup.
            if [ -n "$domain" ]; then
                status=$(curl --noproxy '*' --proto '=http,https' --insecure -fsS \
                    --resolve "$domain:$port:$host" --connect-to "::$host:$port" --connect-timeout 1 --max-time 2 --output /dev/null \
                    --write-out '%{http_code}' "$scheme://$domain:$port/api/auth/check") || continue
            else
            status=$(curl --noproxy '*' --proto '=http,https' --insecure -fsS \
                --connect-timeout 1 --max-time 2 --output /dev/null \
                --write-out '%{http_code}' "$scheme://$host:$port/api/auth/check") || continue
            fi
            case "$status" in 2[0-9][0-9])
                [ "$(systemctl show "$service" --property=MainPID --value)" = "$pid" ] || exit 1
                actual=$(sha256sum "/proc/$pid/exe") || exit 1
                [ "${actual%% *}" = "$expected" ] || exit 1
                systemctl is-active --quiet "$service" || exit 1
                exit 0
                ;;
            esac
        done
    done
    exit 1
)

accept_update() (
    data_dir=$1
    executable=$2
    service=$4
    state=$(update_state "$executable") || exit 1
    [ -e "$state" ] || exit 0
    trusted_state "$state" || exit 1
    expected=$(cat "$state/target.sha256") || exit 1
    printf '%s\n' "$expected" | grep -Eq '^[a-fA-F0-9]{64}$' || exit 1
    attempt=0
    while [ "$attempt" -lt 10 ]; do
        if controller_healthy "$data_dir" "$executable" "$service" "$expected"; then
            sleep 1
            if controller_healthy "$data_dir" "$executable" "$service" "$expected"; then
                rm -rf -- "$state" || exit 1
                printf '%s\n' 'controller update: healthy release accepted'
                exit 0
            fi
        fi
        attempt=$((attempt + 1))
        sleep 1
    done
    # A failed stop is not proof of process exit. Do not replace a live binary
    # or erase recovery state when service-manager state cannot be established.
    systemctl --no-block stop "$service" || true
    attempt=0
    until controller_stopped "$service"; do
        attempt=$((attempt + 1))
        [ "$attempt" -lt 100 ] || exit 1
        sleep 1
    done
    restore_update "$executable" || exit 1
    systemctl reset-failed "$service" || true
    systemctl --no-block start "$service" || exit 1
    printf '%s\n' 'controller update: health failed; previous release restored; restart queued' >&2
)

apply_update() (
    data_dir=$1
    executable=$2
    service_user=$3
    state=$(update_state "$executable") || exit 1
    # Recovery owns an already installed but unaccepted transaction.
    [ ! -e "$state" ] || { trusted_state "$state"; exit "$?"; }
    [ -d "$data_dir/update" ] || exit 0
    # Pin the staging directory before reading or clearing unprivileged files.
    cd -P -- "$data_dir/update" || exit 1
    owner_uid=$(stat -c %u .) || exit 1
    service_uid=$(id -u "$service_user") || exit 1
    [ "$owner_uid" = "$service_uid" ] || exit 1
    [ -f pending.json ] && [ ! -L pending.json ] || exit 0
    version=$(head -c 4096 pending.json | sed -n 's/.*"version"[[:space:]]*:[[:space:]]*"\([^"]*\)".*/\1/p') || exit 1
    if ! printf '%s\n' "$version" | grep -Eq '^v[0-9]+\.[0-9]+\.[0-9]+$'; then
        rm -f -- pending.json meridian.new
        printf '%s\n' 'controller update: invalid pending version cleared' >&2
        exit 1
    fi
    case "$(uname -m)" in
        x86_64|amd64) asset=meridian-linux-amd64 ;;
        aarch64|arm64) asset=meridian-linux-arm64 ;;
        *) printf '%s\n' 'controller update: unsupported architecture' >&2; exit 1 ;;
    esac
    [ -f "$executable" ] && [ ! -L "$executable" ] || exit 1
    install_dir=$(dirname -- "$executable") || exit 1
    work=$(mktemp -d "$install_dir/.meridian-update.XXXXXX") || exit 1
    [ -n "$work" ] && [ -d "$work" ] || exit 1
    trap 'rm -rf -- "$work"' EXIT
    trap 'exit 1' HUP INT TERM
    base="https://github.com/chanhui800/Meridian/releases/download/$version"
    # Never trust a checksum or executable supplied by the service account.
    # Both downloads and the final verification happen in a root-only folder.
    curl --proto '=https' --proto-redir '=https' --tlsv1.2 -fsSL --connect-timeout 10 --max-time 20 \
        'https://api.github.com/repos/chanhui800/Meridian/releases/latest' -o "$work/latest.json" || exit 1
    latest=$(sed -n 's/.*"tag_name"[[:space:]]*:[[:space:]]*"\([^"]*\)".*/\1/p' "$work/latest.json" | head -n 1) || exit 1
    [ "$version" = "$latest" ] || exit 1
    curl --proto '=https' --proto-redir '=https' --tlsv1.2 -fsSL --connect-timeout 10 --max-time 45 \
        "$base/SHA256SUMS" -o "$work/SHA256SUMS" || exit 1
    expected=$(awk -v name="$asset" '$2 == name || $2 == "*" name { print $1; count++ } END { if (count != 1) exit 1 }' "$work/SHA256SUMS") || exit 1
    printf '%s\n' "$expected" | grep -Eq '^[a-fA-F0-9]{64}$' || exit 1
    curl --proto '=https' --proto-redir '=https' --tlsv1.2 -fsSL --connect-timeout 10 --max-time 90 \
        "$base/$asset" -o "$work/meridian" || exit 1
    printf '%s  %s\n' "$expected" "$work/meridian" | sha256sum -c --status || exit 1
    chmod 0755 "$work/meridian" || exit 1
    cp -p -- "$executable" "$work/previous" || exit 1
    cp -p -- "$work/previous" "$work/backup" || exit 1
    mv -f -- "$work/backup" "$executable.previous" || exit 1
    mkdir -m 0700 "$work/state" || exit 1
    mv -- "$work/previous" "$work/state/previous" || exit 1
    printf '%s\n' "$expected" > "$work/state/target.sha256" || exit 1
    # Recovery is ready. Consume the service request before publishing state
    # so an interrupted publication/swap cannot retry itself automatically
    # when recovery restarts the previous release.
    rm -f -- pending.json meridian.new || exit 1
    mv -- "$work/state" "$state" || exit 1
    mv -f -- "$work/meridian" "$executable" || exit 1
    printf 'controller update: installed %s\n' "$version"
)

if [ "${1:-}" = --accept ]; then
    shift
    [ "$#" -eq 4 ] || exit 1
    accept_update "$@"
    exit "$?"
fi
if [ "${1:-}" = --cancel ]; then
    shift
    [ "$#" -eq 4 ] || exit 1
    controller_stopped "$4" || exit 1
    restore_update "$2"
    exit "$?"
fi
if [ "$#" -ne 4 ] || ! apply_update "$@"; then
    # A failed download must leave the current executable available to start.
    printf '%s\n' 'controller update: apply failed; starting the existing binary' >&2
fi
exit 0
UPDATEHELPER
    as_root install -d -o root -g "$ROOT_GROUP" -m 0755 "$INSTALL_DIR" || return 1
    if ! as_root cmp -s "$helper_tmp" "${INSTALL_DIR}/meridian-update-helper"; then
        UPDATE_SERVICE_CHANGED=1
        as_root install -o root -g "$ROOT_GROUP" -m 0755 "$helper_tmp" "${INSTALL_DIR}/meridian-update-helper.new" || return 1
        as_root mv -f -- "${INSTALL_DIR}/meridian-update-helper.new" "${INSTALL_DIR}/meridian-update-helper" || return 1
    fi
    if [ "$(as_root stat -c '%u:%a' "${INSTALL_DIR}/meridian-update-helper")" != '0:755' ]; then
        UPDATE_SERVICE_CHANGED=1
    fi
    as_root chown root:"$ROOT_GROUP" "${INSTALL_DIR}/meridian-update-helper" || return 1
    as_root chmod 0755 "${INSTALL_DIR}/meridian-update-helper" || return 1
}

write_system_update_unit() {
    local tmp_dir="$1" unit_tmp="${1}/meridian-update.service"
    cat > "$unit_tmp" <<SVCEOF || return 1
[Unit]
Description=Apply verified Meridian controller updates
Wants=network-online.target
After=network-online.target

[Service]
Type=oneshot
User=root
Group=${ROOT_GROUP}
UMask=0077
Environment=PATH=/usr/sbin:/usr/bin:/sbin:/bin
ExecStart=${INSTALL_DIR}/meridian-update-helper ${DATA_DIR} ${INSTALL_DIR}/${BIN_NAME} ${SERVICE_USER} ${SERVICE_NAME}
TimeoutStartSec=180
NoNewPrivileges=true
PrivateTmp=true
PrivateDevices=true
ProtectSystem=strict
ProtectHome=${SYSTEMD_PROTECT_HOME}
ProtectKernelTunables=true
ProtectKernelModules=true
ProtectControlGroups=true
RestrictSUIDSGID=true
ReadWritePaths=${INSTALL_DIR} ${DATA_DIR}
SVCEOF
    if ! as_root cmp -s "$unit_tmp" "$UPDATE_SERVICE_FILE"; then
        UPDATE_SERVICE_CHANGED=1
        as_root install -o root -g "$ROOT_GROUP" -m 0644 "$unit_tmp" "$UPDATE_SERVICE_FILE" || return 1
    fi
    if [ "$(as_root stat -c '%u:%a' "$UPDATE_SERVICE_FILE")" != '0:644' ]; then
        UPDATE_SERVICE_CHANGED=1
    fi
    as_root chown root:"$ROOT_GROUP" "$UPDATE_SERVICE_FILE" || return 1
    as_root chmod 0644 "$UPDATE_SERVICE_FILE" || return 1
}

write_system_update_accept_unit() {
    local tmp_dir="$1" unit_tmp="${1}/meridian-update-accept.service" controller_unit
    controller_unit="${SERVICE_NAME%.service}.service"
    cat > "$unit_tmp" <<SVCEOF || return 1
[Unit]
Description=Accept or recover a Meridian controller update
After=${controller_unit}

[Service]
Type=oneshot
User=root
Group=${ROOT_GROUP}
UMask=0077
Environment=PATH=/usr/sbin:/usr/bin:/sbin:/bin
ExecStart=${INSTALL_DIR}/meridian-update-helper --accept ${DATA_DIR} ${INSTALL_DIR}/${BIN_NAME} ${SERVICE_USER} ${SERVICE_NAME}
# Ten pairs of bounded HTTP probes plus bounded Controller stop polling fit
# inside this independent recovery worker's lifetime.
TimeoutStartSec=300
NoNewPrivileges=true
PrivateTmp=true
PrivateDevices=true
ProtectSystem=strict
ProtectHome=${SYSTEMD_PROTECT_HOME}
ProtectKernelTunables=true
ProtectKernelModules=true
ProtectControlGroups=true
RestrictSUIDSGID=true
ReadWritePaths=${INSTALL_DIR}
SVCEOF
    if ! as_root cmp -s "$unit_tmp" "$UPDATE_ACCEPT_SERVICE_FILE"; then
        UPDATE_SERVICE_CHANGED=1
        as_root install -o root -g "$ROOT_GROUP" -m 0644 "$unit_tmp" "$UPDATE_ACCEPT_SERVICE_FILE" || return 1
    fi
    if [ "$(as_root stat -c '%u:%a' "$UPDATE_ACCEPT_SERVICE_FILE")" != '0:644' ]; then
        UPDATE_SERVICE_CHANGED=1
    fi
    as_root chown root:"$ROOT_GROUP" "$UPDATE_ACCEPT_SERVICE_FILE" || return 1
    as_root chmod 0644 "$UPDATE_ACCEPT_SERVICE_FILE" || return 1
}

write_systemd_service() {
    local tmp_dir="$1" service_tmp
    is_systemd || return 0
    write_system_update_helper "$tmp_dir" || return 1
    write_system_update_unit "$tmp_dir" || return 1
    write_system_update_accept_unit "$tmp_dir" || return 1
    service_tmp="${tmp_dir}/meridian.service"
    cat > "$service_tmp" <<SVCEOF
[Unit]
Description=Meridian Emby reverse proxy management panel
Wants=network-online.target
After=network-online.target
Wants=${UPDATE_SERVICE_NAME}
After=${UPDATE_SERVICE_NAME}
Wants=${UPDATE_ACCEPT_SERVICE_NAME}

[Service]
Type=simple
User=${SERVICE_USER}
Group=${SERVICE_GROUP}
UMask=0077
EnvironmentFile=${DATA_DIR}/.env
Environment=MERIDIAN_AGENT_BINARY=${INSTALL_DIR}/${AGENT_BIN_NAME}
Environment=MERIDIAN_DATA_DIR=${DATA_DIR}
Environment=MERIDIAN_UPDATE_HELPER=${INSTALL_DIR}/meridian-update-helper
ExecStart=${INSTALL_DIR}/${BIN_NAME}
WorkingDirectory=${DATA_DIR}
Restart=on-failure
RestartSec=5
TimeoutStartSec=180
NoNewPrivileges=true
PrivateTmp=true
PrivateDevices=true
ProtectSystem=strict
ProtectHome=${SYSTEMD_PROTECT_HOME}
ProtectHostname=true
ProtectKernelTunables=true
ProtectKernelModules=true
ProtectKernelLogs=true
ProtectControlGroups=true
RestrictNamespaces=true
RestrictSUIDSGID=true
LockPersonality=true
MemoryDenyWriteExecute=true
RestrictRealtime=true
RestrictAddressFamilies=${SYSTEMD_RESTRICT_ADDRESS_FAMILIES}
CapabilityBoundingSet=CAP_NET_BIND_SERVICE
AmbientCapabilities=CAP_NET_BIND_SERVICE
ReadWritePaths=${DATA_DIR}
LimitNOFILE=65536

[Install]
WantedBy=multi-user.target
SVCEOF
    as_root install -o root -g root -m 0644 "$service_tmp" "$SERVICE_FILE" || return 1
    as_root systemctl daemon-reload || return 1
    as_root systemctl enable "$SERVICE_NAME" >/dev/null || return 1
}

insert_line_after() {
    local file="$1" anchor_re="$2" line="$3"
    grep -Fqx -- "$line" "$file" && return 0
    awk -v anchor="$anchor_re" -v ins="$line" '
        { print }
        $0 ~ anchor && !done { print ins; done=1 }
    ' "$file" > "$file.tmp" || return 1
    mv -f "$file.tmp" "$file" || return 1
    grep -Fqx -- "$line" "$file"
}

migrate_update_systemd_service() {
    local tmp_dir="$1" service_copy service_new legacy_line current_line configured_line agent_line data_dir_line helper_line helper_env
    is_systemd || return 0
    service_copy="${tmp_dir}/meridian.service.current"
    service_new="${tmp_dir}/meridian.service.new"
    UPDATE_SERVICE_SNAPSHOT="${tmp_dir}/meridian.service.before"
    UPDATE_HELPER_SNAPSHOT="${tmp_dir}/meridian-update-helper.before"
    UPDATE_UNIT_SNAPSHOT="${tmp_dir}/meridian-update.service.before"
    UPDATE_ACCEPT_UNIT_SNAPSHOT="${tmp_dir}/meridian-update-accept.service.before"
    UPDATE_HELPER_WAS_PRESENT=0
    UPDATE_UNIT_WAS_PRESENT=0
    UPDATE_ACCEPT_UNIT_WAS_PRESENT=0
    as_root cp -p -- "$SERVICE_FILE" "$UPDATE_SERVICE_SNAPSHOT" || return 1
    as_root cp -p -- "$SERVICE_FILE" "$service_copy" || return 1
    if as_root test -e "${INSTALL_DIR}/meridian-update-helper"; then
        UPDATE_HELPER_WAS_PRESENT=1
        as_root cp -p -- "${INSTALL_DIR}/meridian-update-helper" "$UPDATE_HELPER_SNAPSHOT" || return 1
    fi
    if as_root test -e "$UPDATE_SERVICE_FILE"; then
        UPDATE_UNIT_WAS_PRESENT=1
        as_root cp -p -- "$UPDATE_SERVICE_FILE" "$UPDATE_UNIT_SNAPSHOT" || return 1
    fi
    if as_root test -e "$UPDATE_ACCEPT_SERVICE_FILE"; then
        UPDATE_ACCEPT_UNIT_WAS_PRESENT=1
        as_root cp -p -- "$UPDATE_ACCEPT_SERVICE_FILE" "$UPDATE_ACCEPT_UNIT_SNAPSHOT" || return 1
    fi
    if [ "$(grep -c '^ExecStart=' "$service_copy")" != 1 ] \
        || ! grep -Fqx "ExecStart=${INSTALL_DIR}/${BIN_NAME}" "$service_copy" \
        || [ "$(grep -c '^EnvironmentFile=' "$service_copy")" != 1 ] \
        || ! grep -Fqx "EnvironmentFile=${DATA_DIR}/.env" "$service_copy"; then
        warn "现有 systemd 启动路径或配置路径不是安装器管理的格式；拒绝自动覆盖: $SERVICE_FILE"
        return 1
    fi
    configured_line=$(grep '^RestrictAddressFamilies=' "$service_copy" || true)
    agent_line=$(grep '^Environment=MERIDIAN_AGENT_BINARY=' "$service_copy" || true)
    legacy_line='RestrictAddressFamilies=AF_UNIX AF_INET AF_INET6'
    current_line="RestrictAddressFamilies=${SYSTEMD_RESTRICT_ADDRESS_FAMILIES}"
    if [ "$configured_line" != "$current_line" ] && [ "$configured_line" != "$legacy_line" ]; then
        warn "现有 systemd 网络族配置不是安装器管理的旧格式；拒绝自动覆盖: $SERVICE_FILE"
        return 1
    fi
    if [ -n "$agent_line" ] && [ "$agent_line" != "Environment=MERIDIAN_AGENT_BINARY=${INSTALL_DIR}/${AGENT_BIN_NAME}" ]; then
        warn "现有 systemd Agent 路径不是安装器管理的格式；拒绝自动覆盖: $SERVICE_FILE"
        return 1
    fi

    data_dir_line="Environment=MERIDIAN_DATA_DIR=${DATA_DIR}"
    helper_line="ExecStartPre=+${INSTALL_DIR}/meridian-update-helper ${DATA_DIR} ${INSTALL_DIR}/${BIN_NAME} ${SERVICE_USER}"
    helper_env="Environment=MERIDIAN_UPDATE_HELPER=${INSTALL_DIR}/meridian-update-helper"

    awk -v old="ExecStartPre=+${INSTALL_DIR}/${BIN_NAME} --update-apply-helper ${DATA_DIR}" \
        -v helper="$helper_line" '$0 != old && $0 != helper' "$service_copy" > "$service_new" || return 1
    if [ "$configured_line" != "$current_line" ]; then
        sed -i "s/^RestrictAddressFamilies=.*/${current_line}/" "$service_new" || return 1
    fi
    if [ -z "$agent_line" ]; then
        insert_line_after "$service_new" '^EnvironmentFile=' "Environment=MERIDIAN_AGENT_BINARY=${INSTALL_DIR}/${AGENT_BIN_NAME}" || return 1
    fi
    insert_line_after "$service_new" '^EnvironmentFile=' "$data_dir_line" || return 1
    insert_line_after "$service_new" '^EnvironmentFile=' "$helper_env" || return 1
    insert_line_after "$service_new" '^[[]Unit[]]$' "Wants=${UPDATE_SERVICE_NAME}" || return 1
    insert_line_after "$service_new" '^[[]Unit[]]$' "After=${UPDATE_SERVICE_NAME}" || return 1
    insert_line_after "$service_new" '^[[]Unit[]]$' "Wants=${UPDATE_ACCEPT_SERVICE_NAME}" || return 1
    if ! grep -q '^TimeoutStartSec=' "$service_new"; then
        insert_line_after "$service_new" '^ExecStart=' 'TimeoutStartSec=180' || return 1
    fi

    write_system_update_helper "$tmp_dir" || return 1
    write_system_update_unit "$tmp_dir" || return 1
    write_system_update_accept_unit "$tmp_dir" || return 1

    if ! cmp -s "$service_copy" "$service_new"; then
        UPDATE_SERVICE_CHANGED=1
        as_root install -o root -g root -m 0644 "$service_new" "$SERVICE_FILE" || return 1
    fi
    if [ "$UPDATE_SERVICE_CHANGED" = 1 ]; then
        as_root systemctl daemon-reload || return 1
    fi
}

restore_update_systemd_service() {
    if [ "$UPDATE_SERVICE_CHANGED" != "1" ]; then
        return 0
    fi
    [ -n "$UPDATE_SERVICE_SNAPSHOT" ] && [ -f "$UPDATE_SERVICE_SNAPSHOT" ] || return 1
    as_root cp -p -- "$UPDATE_SERVICE_SNAPSHOT" "${SERVICE_FILE}.restore" || return 1
    as_root mv -f -- "${SERVICE_FILE}.restore" "$SERVICE_FILE" || return 1
    if [ "$UPDATE_HELPER_WAS_PRESENT" = 1 ]; then
        as_root cp -p -- "$UPDATE_HELPER_SNAPSHOT" "${INSTALL_DIR}/meridian-update-helper.restore" || return 1
        as_root mv -f -- "${INSTALL_DIR}/meridian-update-helper.restore" "${INSTALL_DIR}/meridian-update-helper" || return 1
    else
        as_root rm -f -- "${INSTALL_DIR}/meridian-update-helper" || return 1
    fi
    if [ "$UPDATE_UNIT_WAS_PRESENT" = 1 ]; then
        as_root cp -p -- "$UPDATE_UNIT_SNAPSHOT" "${UPDATE_SERVICE_FILE}.restore" || return 1
        as_root mv -f -- "${UPDATE_SERVICE_FILE}.restore" "$UPDATE_SERVICE_FILE" || return 1
    else
        as_root rm -f -- "$UPDATE_SERVICE_FILE" || return 1
    fi
    if [ "$UPDATE_ACCEPT_UNIT_WAS_PRESENT" = 1 ]; then
        as_root cp -p -- "$UPDATE_ACCEPT_UNIT_SNAPSHOT" "${UPDATE_ACCEPT_SERVICE_FILE}.restore" || return 1
        as_root mv -f -- "${UPDATE_ACCEPT_SERVICE_FILE}.restore" "$UPDATE_ACCEPT_SERVICE_FILE" || return 1
    else
        as_root rm -f -- "$UPDATE_ACCEPT_SERVICE_FILE" || return 1
    fi
    as_root systemctl daemon-reload || return 1
    UPDATE_SERVICE_CHANGED=0
}

ensure_no_manual_process() {
    local binary="${INSTALL_DIR}/${BIN_NAME}"
    if command -v pgrep >/dev/null 2>&1 && pgrep -f -- "$binary" >/dev/null 2>&1; then
        fail "检测到手动运行的 Meridian；请先停止进程再更新，以保证数据库备份一致"
    fi
}

create_backup_archive() {
    local label="$1" stamp safe_label archive archive_tmp data_parent data_base
    validate_data_dir
    validate_backup_dir
    as_root test -d "$DATA_DIR" || return 1
    need_cmd tar
    safe_label=$(printf '%s' "$label" | tr -cd 'A-Za-z0-9._-')
    [ -n "$safe_label" ] || safe_label="internal"
    stamp=$(date -u +%Y%m%dT%H%M%SZ)
    archive="${BACKUP_DIR}/${BIN_NAME}-${safe_label}-${stamp}-$$.tar.gz"
    archive_tmp="${archive}.tmp.$$"
    data_parent=$(dirname -- "$DATA_DIR")
    data_base=$(basename -- "$DATA_DIR")
    as_root install -d -o root -g "$ROOT_GROUP" -m 0700 "$BACKUP_DIR"
    if ! as_root tar -C "$data_parent" -czf "$archive_tmp" "$data_base"; then
        as_root rm -f -- "$archive_tmp"
        return 1
    fi
    as_root chmod 0600 "$archive_tmp"
    as_root mv -f "$archive_tmp" "$archive"
    LAST_BACKUP_PATH="$archive"
}

restore_previous_binary() {
    [ -f "$PREVIOUS_BIN" ] || return 1
    as_root install -o root -g "$ROOT_GROUP" -m 0755 "$PREVIOUS_BIN" "${INSTALL_DIR}/${BIN_NAME}.rollback" || return 1
    as_root mv -f "${INSTALL_DIR}/${BIN_NAME}.rollback" "${INSTALL_DIR}/${BIN_NAME}"
}

restore_previous_agent_binary() {
    if [ "$UPDATE_AGENT_WAS_PRESENT" = "1" ]; then
        [ -f "$PREVIOUS_AGENT_BIN" ] || return 1
        as_root install -o root -g "$ROOT_GROUP" -m 0755 "$PREVIOUS_AGENT_BIN" "${INSTALL_DIR}/${AGENT_BIN_NAME}.rollback" || return 1
        as_root mv -f "${INSTALL_DIR}/${AGENT_BIN_NAME}.rollback" "${INSTALL_DIR}/${AGENT_BIN_NAME}" || return 1
    else
        as_root rm -f -- "${INSTALL_DIR}/${AGENT_BIN_NAME}" || return 1
    fi
    if [ "$UPDATE_AGENT_AMD64_WAS_PRESENT" = "1" ]; then
        [ -f "$PREVIOUS_AGENT_BIN_AMD64" ] || return 1
        as_root install -o root -g "$ROOT_GROUP" -m 0755 "$PREVIOUS_AGENT_BIN_AMD64" "${INSTALL_DIR}/${AGENT_BIN_AMD64_NAME}.rollback" || return 1
        as_root mv -f "${INSTALL_DIR}/${AGENT_BIN_AMD64_NAME}.rollback" "${INSTALL_DIR}/${AGENT_BIN_AMD64_NAME}" || return 1
    else
        as_root rm -f -- "${INSTALL_DIR}/${AGENT_BIN_AMD64_NAME}" || return 1
    fi
    if [ "$UPDATE_AGENT_ARM64_WAS_PRESENT" = "1" ]; then
        [ -f "$PREVIOUS_AGENT_BIN_ARM64" ] || return 1
        as_root install -o root -g "$ROOT_GROUP" -m 0755 "$PREVIOUS_AGENT_BIN_ARM64" "${INSTALL_DIR}/${AGENT_BIN_ARM64_NAME}.rollback" || return 1
        as_root mv -f "${INSTALL_DIR}/${AGENT_BIN_ARM64_NAME}.rollback" "${INSTALL_DIR}/${AGENT_BIN_ARM64_NAME}" || return 1
    else
        as_root rm -f -- "${INSTALL_DIR}/${AGENT_BIN_ARM64_NAME}" || return 1
    fi
}

cleanup_update_transaction() {
    local exit_code=$?
    if [ "$exit_code" -ne 0 ] && [ "$UPDATE_TRANSACTION" = "1" ]; then
        warn "更新中断，正在恢复更新前的二进制和数据状态..."
        if is_systemd && ! stop_and_confirm_meridian_update_services; then
            warn "回滚已中止；恢复快照保留在: ${UPDATE_TMP_DIR:-${LAST_BACKUP_PATH:-<unknown>}}"
            return "$exit_code"
        fi
        if [ "$UPDATE_BINARY_CHANGED" = "1" ]; then
            if ! restore_previous_binary; then
                warn "主控程序恢复失败；服务保持停止，恢复快照保留在: ${UPDATE_TMP_DIR:-${LAST_BACKUP_PATH:-<unknown>}}"
                return "$exit_code"
            fi
        fi
        if [ "$UPDATE_AGENT_CHANGED" = "1" ]; then
            if ! restore_previous_agent_binary; then
                warn "Agent 程序恢复失败；服务保持停止，恢复快照保留在: ${UPDATE_TMP_DIR:-${LAST_BACKUP_PATH:-<unknown>}}"
                return "$exit_code"
            fi
        fi
        if [ -n "$UPDATE_SNAPSHOT_DIR" ] && [ -d "$UPDATE_SNAPSHOT_DIR" ] \
            && [ "$UPDATE_SNAPSHOT_RESTORED" != "1" ]; then
            if ! restore_update_snapshot "$UPDATE_SNAPSHOT_DIR"; then
                warn "数据快照恢复失败；服务保持停止，恢复快照保留在: ${UPDATE_TMP_DIR:-${LAST_BACKUP_PATH:-<unknown>}}"
                return "$exit_code"
            fi
        fi
        if ! restore_update_systemd_service; then
            warn "systemd 服务文件恢复失败，请在重启前手动恢复: $SERVICE_FILE"
            return "$exit_code"
        fi
        if is_systemd; then
            if [ "$UPDATE_WAS_ACTIVE" = "1" ]; then
                as_root systemctl restart "$SERVICE_NAME" >/dev/null 2>&1 || true
            else
                as_root systemctl stop "$SERVICE_NAME" >/dev/null 2>&1 || true
            fi
        fi
        UPDATE_TRANSACTION=0
        UPDATE_BINARY_CHANGED=0
        UPDATE_AGENT_CHANGED=0
        UPDATE_AGENT_AMD64_WAS_PRESENT=0
        UPDATE_AGENT_ARM64_WAS_PRESENT=0
    fi
    UPDATE_SERVICE_CHANGED=0
    UPDATE_SERVICE_SNAPSHOT=""
    if [ -n "$UPDATE_TMP_DIR" ] && [ -d "$UPDATE_TMP_DIR" ] && [ "$UPDATE_TMP_DIR" != "/" ]; then
        if ! as_root rm -rf -- "$UPDATE_TMP_DIR"; then
            warn "无法清理更新临时目录（可能残留敏感快照），请手动删除: $UPDATE_TMP_DIR"
        fi
    fi
    return "$exit_code"
}

abort_update_transaction() {
    trap - INT TERM
    exit 130
}

detect_package_manager() {
    local requested="${MERIDIAN_PACKAGE_MANAGER:-}"
    if [ -n "$requested" ]; then
        case "$requested" in apt|dnf|yum|apk|pacman) printf '%s\n' "$requested"; return ;; esac
        return 1
    fi
    if command -v apt-get >/dev/null 2>&1; then printf 'apt\n'
    elif command -v dnf >/dev/null 2>&1; then printf 'dnf\n'
    elif command -v yum >/dev/null 2>&1; then printf 'yum\n'
    elif command -v apk >/dev/null 2>&1; then printf 'apk\n'
    elif command -v pacman >/dev/null 2>&1; then printf 'pacman\n'
    else return 1
    fi
}

install_panel_packages() {
    local manager="$1"
    case "$manager" in
        apt)
            as_root apt-get update
            as_root env DEBIAN_FRONTEND=noninteractive apt-get install -y nginx certbot python3-certbot-nginx
            ;;
        dnf)
            as_root dnf install -y nginx certbot python3-certbot-nginx
            ;;
        yum)
            as_root yum install -y nginx certbot python3-certbot-nginx
            ;;
        apk)
            as_root apk add --no-cache nginx certbot certbot-nginx
            ;;
        pacman)
            as_root pacman -S --noconfirm --needed nginx certbot certbot-nginx
            ;;
        *) return 1 ;;
    esac
}

install_panel_dependencies() {
    local manager
    [ "$(uname -s)" != "Darwin" ] || {
        warn "macOS 不支持自动配置面板域名；请自行配置 Nginx/Caddy"
        return 1
    }
    if command -v nginx >/dev/null 2>&1 && command -v certbot >/dev/null 2>&1 \
        && certbot plugins 2>/dev/null | grep -q 'nginx'; then
        info "复用已安装的 Nginx、Certbot 和 Nginx 插件"
        return 0
    fi
    manager=$(detect_package_manager) || {
        warn "未找到受支持的包管理器（apt、dnf/yum、apk、pacman）"
        return 1
    }
    info "使用 ${manager} 安装 Nginx、Certbot 和 Nginx 插件..."
    install_panel_packages "$manager" || return 1
    command -v nginx >/dev/null 2>&1 && command -v certbot >/dev/null 2>&1
}

start_nginx() {
    if is_systemd; then
        as_root systemctl enable --now nginx
    elif command -v rc-service >/dev/null 2>&1; then
        as_root rc-update add nginx default >/dev/null 2>&1 || true
        as_root rc-service nginx start >/dev/null 2>&1 || as_root rc-service nginx restart
    else
        as_root nginx -t
        as_root nginx -s reload >/dev/null 2>&1 || as_root nginx
    fi
}

nginx_test_and_reload() {
    as_root nginx -t || return 1
    if is_systemd; then
        as_root systemctl reload nginx
    elif command -v rc-service >/dev/null 2>&1; then
        as_root rc-service nginx reload
    else
        as_root nginx -s reload
    fi
}

NGINX_CONFLICT_PATH=""
find_domain_conflict() {
    local domain="$1" file status
    NGINX_CONFLICT_PATH=""
    [ -d "$NGINX_ROOT" ] || return 1
    while IFS= read -r file; do
        [ "$file" = "$NGINX_CONFIG" ] && continue
        # AWK field references below must remain literal rather than expand in Shell.
        # shellcheck disable=SC2016
        if as_root awk -v domain="$domain" '
            function matches_server_name(name, suffix, prefix, suffix_len) {
                gsub(/^"+/, "", name)
                gsub(/"+$/, "", name)
                name = tolower(name)
                if (name == "" || name == "_") {
                    return 0
                }
                # Nginx regex names and variable-based names cannot be evaluated
                # safely here, so reject them rather than risk an override.
                if (name ~ /^~/ || index(name, "$") > 0) {
                    return 1
                }
                if (substr(name, 1, 2) == "*.") {
                    suffix = substr(name, 3)
                    suffix_len = length(suffix)
                    return length(domain) > suffix_len && \
                        substr(domain, length(domain) - suffix_len + 1) == suffix && \
                        substr(domain, length(domain) - suffix_len, 1) == "."
                }
                if (substr(name, length(name) - 1) == ".*") {
                    prefix = substr(name, 1, length(name) - 2)
                    return substr(domain, 1, length(prefix) + 1) == prefix "."
                }
                if (substr(name, 1, 1) == ".") {
                    suffix = substr(name, 2)
                    suffix_len = length(suffix)
                    return domain == suffix || (length(domain) > suffix_len && \
                        substr(domain, length(domain) - suffix_len + 1) == suffix && \
                        substr(domain, length(domain) - suffix_len, 1) == ".")
                }
                # Any other wildcard form is invalid or ambiguous in Nginx; keep
                # the installer conservative when one is encountered.
                if (index(name, "*") > 0) {
                    return 1
                }
                return name == domain
            }
            {
                line = $0
                sub(/[[:space:]]*#.*/, "", line)
                if (!collecting) {
                    if (match(line, /(^|[[:space:]])server_name([[:space:]]+|$)/)) {
                        values = substr(line, RSTART + RLENGTH)
                        collecting = 1
                    } else {
                        next
                    }
                } else {
                    values = values " " line
                }
                semicolon = index(values, ";")
                if (!semicolon) {
                    next
                }
                directive = substr(values, 1, semicolon - 1)
                collecting = 0
                count = split(directive, names, /[[:space:]]+/)
                for (name_index = 1; name_index <= count; name_index++) {
                    if (matches_server_name(names[name_index])) {
                        conflict = 1
                        exit
                    }
                }
            }
            END { exit(conflict ? 0 : 1) }
        ' "$file" 2>/dev/null; then
            NGINX_CONFLICT_PATH="$file"
            return 0
        else
            status=$?
            if [ "$status" -ne 1 ]; then
                NGINX_CONFLICT_PATH="$file"
                return 0
            fi
        fi
    done < <(as_root find "$NGINX_ROOT" -type f -print 2>/dev/null)
    return 1
}

canonical_nginx_redacted_log_format() {
    printf '%s\n' "log_format meridian_redacted '\$remote_addr - \$remote_user [\$time_local] \"\$request_method \$meridian_log_path \$server_protocol\" \$status \$body_bytes_sent';"
}

managed_nginx_marker_present() {
    local source="${1:-$NGINX_CONFIG}"
    # AWK intentionally receives a literal program; Shell must not expand it.
    # shellcheck disable=SC2016
    LC_ALL=C as_root awk -v marker="$NGINX_MARKER" '
        {
            line=$0
            sub(/\r$/, "", line)
            if (line == marker) found=1
        }
        END { exit !found }
    ' "$source"
}

validate_managed_nginx_redaction_components() {
    local source="${1:-$NGINX_CONFIG}" log_line
    log_line=$(canonical_nginx_redacted_log_format)
    # Nginx variables in the validator are literal, not Shell expressions.
    # shellcheck disable=SC2016
    LC_ALL=C as_root awk -v redaction_marker="$NGINX_REDACTION_MARKER" \
        -v log_line="$log_line" '
        function trim(value) {
            sub(/^[[:space:]]*/, "", value)
            sub(/[[:space:]]*$/, "", value)
            return value
        }
        function normalize(value) {
            value=trim(value)
            gsub(/[[:space:]]+/, " ", value)
            return value
        }
        BEGIN {
            access_line="access_log /var/log/nginx/meridian_access.log meridian_redacted;"
        }
        {
            raw=$0
            sub(/\r$/, "", raw)
            line=trim(raw)
            normalized=normalize(raw)
            if (index(raw, "$meridian_log_path") \
                    || index(raw, "meridian_redacted") \
                    || index(raw, "~^/_meridian/d/") \
                    || index(raw, "/_meridian/d/[REDACTED]") \
                    || line == redaction_marker) {
                component_seen=1
            }

            if (map_state != 0) {
                if (line == "" || line ~ /^#/) next
                if (map_state == 1 && normalized == "default $uri;") {
                    map_state=2
                    next
                }
                if (map_state == 2 \
                        && normalized == "~^/_meridian/d/ /_meridian/d/[REDACTED];") {
                    map_state=3
                    next
                }
                if (map_state == 3 && line == "}") {
                    complete_maps++
                    map_state=0
                    next
                }
                invalid=1
                next
            }

            if (normalized == "map $uri $meridian_log_path {") {
                maps++
                map_state=1
                next
            }
            if (line == log_line) {
                safe_logs++
                next
            }
            if (line == access_line) next
            if (line == redaction_marker) {
                if (raw == redaction_marker) markers++
                else invalid=1
                next
            }
            if (index(raw, "$meridian_log_path") \
                    || index(raw, "meridian_redacted") \
                    || index(raw, "~^/_meridian/d/") \
                    || index(raw, "/_meridian/d/[REDACTED]")) {
                invalid=1
            }
        }
        END {
            if (!component_seen) exit 10
            if (map_state != 0 || maps != 1 || complete_maps != 1 \
                    || safe_logs != 1 || markers > 1 || invalid) exit 1
            exit 0
        }
    ' "$source" 2>/dev/null
}

write_panel_nginx_upload_locations() {
    local port="$1" connection_variable="${2:-meridian_connection_upgrade}" location body_limit
    printf '%s\n' "$NGINX_UPLOAD_START_MARKER"
    # The dollar sign is the literal Nginx regular-expression end anchor.
    # shellcheck disable=SC2016
    for location in '= /api/backup/restore' '= /api/site-icon-pack' '= /api/site-icon-packs' \
        '~ ^/api/site-icon-packs/[0-9]+$'; do
        body_limit=4160k
        [ "$location" != '= /api/backup/restore' ] || body_limit=260m
        cat <<NGINXUPLOAD
    location ${location} {
        client_max_body_size ${body_limit};
        proxy_pass http://127.0.0.1:${port};
        proxy_http_version 1.1;
        proxy_set_header Host \$host;
        proxy_set_header X-Real-IP \$remote_addr;
        proxy_set_header X-Forwarded-For \$remote_addr;
        proxy_set_header X-Forwarded-Proto \$scheme;
        proxy_set_header Upgrade \$http_upgrade;
        proxy_set_header Connection \$${connection_variable};
        proxy_buffering off;
        proxy_request_buffering off;
        proxy_cache off;
        proxy_read_timeout 3600s;
        proxy_send_timeout 3600s;
        send_timeout 3600s;
    }

NGINXUPLOAD
    done
    printf '%s\n' "$NGINX_UPLOAD_END_MARKER"
}

migrate_managed_nginx_upload_limits() {
    local source="$1" destination="$2" work_dir="$3" port connection_variable canonical
    # Require the recognizable loopback backend throughout the managed vhost.
    # A marker alone never authorizes replacing user-defined upstream routes.
    # The dollar signs in this validator are literal awk/Nginx syntax.
    # shellcheck disable=SC2016
    port=$(LC_ALL=C as_root awk '
        /^[[:space:]]*proxy_pass[[:space:]]/ {
            line=$0
            sub(/^[[:space:]]*/, "", line)
            sub(/[[:space:]]*$/, "", line)
            if (line !~ /^proxy_pass http:\/\/127[.]0[.]0[.]1:[0-9]+;$/) {
                invalid=1
                next
            }
            sub(/^proxy_pass http:\/\/127[.]0[.]0[.]1:/, "", line)
            sub(/;$/, "", line)
            if (line + 0 < 1 || line + 0 > 65535 || (port != "" && port != line)) invalid=1
            port=line
        }
        END {
            if (invalid || port == "") exit 1
            print port
        }
    ' "$source") || {
        warn "Nginx 配置含自定义或不一致的代理目标，无法安全迁移上传限额，已原样保留"
        return 1
    }
    # v1.7 used either of these map names. Preserve the active name so adding
    # upload routes does not introduce an undefined Nginx variable.
    # shellcheck disable=SC2016
    connection_variable=$(LC_ALL=C as_root awk '
        /^[[:space:]]*map[[:space:]]+\$http_upgrade[[:space:]]/ {
            line=$0
            sub(/^[[:space:]]*/, "", line)
            sub(/[[:space:]]*$/, "", line)
            if (line == "map $http_upgrade $meridian_connection_upgrade {") name="meridian_connection_upgrade"
            else if (line == "map $http_upgrade $connection_upgrade {") name="connection_upgrade"
            else invalid=1
            maps++
        }
        END {
            if (invalid || maps != 1 || name == "") exit 1
            print name
        }
    ' "$source") || {
        warn "Nginx WebSocket 升级映射含自定义或冲突配置，已原样保留"
        return 1
    }
    canonical="${work_dir}/nginx-upload-locations"
    write_panel_nginx_upload_locations "$port" "$connection_variable" > "$canonical" || return 1
    # Compare every pre-existing upload block in full before replacing it.
    # Unknown locations could override these routes through Nginx precedence.
    # Local controls in location / are not inherited by the upload siblings,
    # so accept only the original/current template proxy directives there.
    # Reject modified templates instead of bypassing their access policy.
    # shellcheck disable=SC2016
    if ! LC_ALL=C as_root awk -v canonical="$canonical" \
        -v start_marker="$NGINX_UPLOAD_START_MARKER" -v end_marker="$NGINX_UPLOAD_END_MARKER" \
        -v port="$port" -v connection_variable="$connection_variable" '
        function trim(value) {
            sub(/^[[:space:]]*/, "", value)
            sub(/[[:space:]]*$/, "", value)
            return value
        }
        # Nginx accepts several directives on one line and quoted/escaped
        # tokens. Inspect active words throughout the line instead of trusting
        # a line-start match; comments and quoted values stay lexical tokens.
        function contains_nginx_keyword(value, keyword,    offset, character, quote, word) {
            for (offset=1; offset <= length(value); offset++) {
                character=substr(value, offset, 1)
                if (character == "\\") {
                    if (offset == length(value)) return 1
                    word=word substr(value, ++offset, 1)
                } else if (quote != "") {
                    if (character == quote) quote=""
                    else word=word character
                } else if (character == "\"" || character == single_quote) {
                    quote=character
                } else if (character == "#" && word == "") {
                    break
                } else if (character ~ /[[:space:];{}]/) {
                    if (word == keyword) return 1
                    word=""
                } else word=word character
            }
            return word == keyword
        }
        function canonical_generic_directive(value) {
            return value == canonical_pass \
                || value == "proxy_http_version 1.1;" \
                || value == "proxy_set_header Host $host;" \
                || value == "proxy_set_header X-Real-IP $remote_addr;" \
                || value == "proxy_set_header X-Forwarded-For $remote_addr;" \
                || value == "proxy_set_header X-Forwarded-Proto $scheme;" \
                || value == "proxy_set_header Upgrade $http_upgrade;" \
                || value == canonical_connection \
                || value == "proxy_buffering off;" \
                || value == "proxy_request_buffering off;" \
                || value == "proxy_cache off;" \
                || value == "proxy_read_timeout 3600s;" \
                || value == "proxy_send_timeout 3600s;" \
                || value == "send_timeout 3600s;" \
                || value == "client_max_body_size 1m;"
        }
        BEGIN {
            single_quote=sprintf("%c", 39)
            canonical_pass="proxy_pass http://127.0.0.1:" port ";"
            canonical_connection="proxy_set_header Connection $" connection_variable ";"
            while ((read_status=(getline line < canonical)) > 0) canonical_block=canonical_block line "\n"
            close(canonical)
            if (read_status < 0 || canonical_block == "") invalid=1
        }
        {
            line=trim($0)
            if (in_generic) {
                if (line == "}") {
                    if (generic_passes != 1 || generic_hosts != 1) invalid=1
                    in_generic=0
                } else if (line != "" && line !~ /^#/) {
                    if (!canonical_generic_directive(line) || generic_seen[line]++) invalid=1
                    if (line == canonical_pass) generic_passes++
                    if (line == "proxy_set_header Host $host;") generic_hosts++
                }
                print
                next
            }
            if (line == trim(start_marker)) {
                if (in_block || awaiting_location) invalid=1
                in_block=1
                block=$0 "\n"
                next
            }
            if (line == trim(end_marker)) {
                block=block $0 "\n"
                if (!in_block || block != canonical_block) invalid=1
                in_block=0
                awaiting_location=1
                next
            }
            if (in_block) {
                block=block $0 "\n"
                next
            }
            if (index(line, "Meridian bounded panel uploads")) invalid=1
            if (awaiting_location && line != "" && line != "location / {") invalid=1
            # Only Certbot ordinary TLS settings may come from another file.
            # Unknown includes can hide regex routes whose restrictions would
            # otherwise be bypassed by the new higher-priority exact routes.
            if (contains_nginx_keyword(line, "include") \
                    && line != "include /etc/letsencrypt/options-ssl-nginx.conf; # managed by Certbot") invalid=1
            if (line ~ /^client_max_body_size[[:space:]]/ && line != "client_max_body_size 1m;") invalid=1
            if (contains_nginx_keyword(line, "location")) {
                if (line == "location / {") {
                    printf "%s", canonical_block
                    generic_locations++
                    awaiting_location=0
                    in_generic=1
                    generic_passes=0
                    generic_hosts=0
                    for (seen_line in generic_seen) delete generic_seen[seen_line]
                } else if (line != "location = /api/events {") invalid=1
            }
            print
        }
        END { if (invalid || in_block || in_generic || awaiting_location || generic_locations == 0) exit 1 }
    ' "$source" > "$destination"; then
        warn "Nginx 上传路由或限额含自定义、冲突或不完整配置，已原样保留"
        return 1
    fi
}

nginx_http2_syntax() {
    local version_output major minor patch
    version_output=$(as_root nginx -v 2>&1) || {
        warn "无法读取 Nginx 版本，未修改托管 HTTPS 配置"
        return 1
    }
    if [[ "$version_output" =~ nginx/([0-9]+)\.([0-9]+)\.([0-9]+) ]]; then
        major="${BASH_REMATCH[1]}"
        minor="${BASH_REMATCH[2]}"
        patch="${BASH_REMATCH[3]}"
    else
        warn "无法识别 Nginx 版本，未修改托管 HTTPS 配置"
        return 1
    fi
    if (( major > 1 || (major == 1 && (minor > 25 || (minor == 25 && patch >= 1))) )); then
        printf 'directive\n'
    else
        printf 'listen\n'
    fi
}

nginx_tls_listener_count() {
    local source="$1"
    # AWK intentionally receives a literal program; Shell must not expand it.
    # shellcheck disable=SC2016
    LC_ALL=C as_root awk '
        function flush_word() {
            if (has_word) words[++word_count]=word
            word=""
            has_word=0
        }
        function inspect_statement(    field_index, statement_is_tls) {
            flush_word()
            if (word_count > 1 && words[1] == "ssl" && words[2] == "on") {
                legacy_ssl_on=1
            }
            if (word_count > 0 && words[1] == "listen") {
                for (field_index=2; field_index<=word_count; field_index++) {
                    if (words[field_index] == "ssl") statement_is_tls=1
                }
                if (statement_is_tls || words[2] ~ /(^|:|\])443$/) tls_listener_count++
            }
            delete words
            word_count=0
        }
        function finish_block() {
            flush_word()
            delete words
            word_count=0
        }
        BEGIN { single_quote=sprintf("%c", 39) }
        {
            sub(/\r$/, "", $0)
            for (position=1; position<=length($0); position++) {
                character=substr($0, position, 1)
                if (escaped) {
                    word=word character
                    has_word=1
                    escaped=0
                } else if (character == "\\") {
                    escaped=1
                    has_word=1
                } else if (quote != "") {
                    if (character == quote) quote=""
                    else word=word character
                    has_word=1
                } else if (character == "\"" || character == single_quote) {
                    quote=character
                    has_word=1
                } else if (character == "#" && !has_word) {
                    break
                } else if (character == "{" && variable_braces > 0) {
                    word=word character
                    variable_braces++
                } else if (character == "{" && has_word && substr(word, length(word), 1) == "$") {
                    word=word character
                    variable_braces++
                } else if (character == "}" && variable_braces > 0) {
                    word=word character
                    variable_braces--
                } else if (character == ";") {
                    inspect_statement()
                } else if (character == "{" || character == "}") {
                    finish_block()
                } else if (character ~ /[[:space:]]/) {
                    flush_word()
                } else {
                    word=word character
                    has_word=1
                }
            }
            if (escaped) escaped=0
            else if (quote != "") word=word "\n"
            else flush_word()
        }
        END {
            inspect_statement()
            if (legacy_ssl_on) {
                print "unsupported-legacy-ssl"
                exit 0
            }
            print tls_listener_count + 0
        }
    ' "$source"
}

prepare_managed_nginx_http2() {
    local source="$1" destination="$2" syntax tls_listener_count
    tls_listener_count=$(nginx_tls_listener_count "$source") || {
        warn "无法安全检查 Nginx HTTPS 监听指令，未修改托管配置"
        return 1
    }
    if ! [[ "$tls_listener_count" =~ ^[0-9]+$ ]]; then
        warn "无法安全检查 Nginx HTTPS 监听指令，未修改托管配置"
        return 1
    fi
    if [ "$tls_listener_count" = "0" ]; then
        as_root cp -- "$source" "$destination"
        return
    fi
    syntax=$(nginx_http2_syntax) || return 1
    # shellcheck disable=SC2016
    if ! LC_ALL=C as_root awk -v syntax="$syntax" -v expected_tls_listener_count="$tls_listener_count" '
        function trim(value) {
            sub(/^[[:space:]]*/, "", value)
            sub(/[[:space:]]*$/, "", value)
            return value
        }
        function command_name(value,    position, character, quote, name) {
            for (position=1; position<=length(value); position++) {
                character=substr(value, position, 1)
                if (character == "\\") {
                    name=name substr(value, ++position, 1)
                } else if (quote != "") {
                    if (character == quote) quote=""
                    else name=name character
                } else if (character == "\"" || character == single_quote) {
                    quote=character
                } else if (character ~ /[[:space:];{}#]/) {
                    break
                } else name=name character
            }
            return name
        }
        function active_line(value,    offset, character, quote, result, token, directive_start, token_active, variable_braces) {
            sub(/\r$/, "", value)
            braces=0
            protocol_commands=0
            listen_commands=0
            directive_start=1
            token_active=0
            variable_braces=0
            for (offset=1; offset<=length(value); offset++) {
                character=substr(value, offset, 1)
                if (directive_start && character !~ /[[:space:]]/ && character != "#") {
                    token=command_name(substr(value, offset))
                    if (token == "http2") protocol_commands++
                    if (token == "listen") listen_commands++
                    directive_start=0
                    token_active=1
                }
                if (character == "\\") {
                    result=result character substr(value, ++offset, 1)
                    token_active=1
                } else if (quote != "") {
                    result=result character
                    if (character == quote) quote=""
                    token_active=1
                } else if (character == "#" && !token_active) {
                    break
                } else if (character == "{" && variable_braces > 0) {
                    result=result character
                    variable_braces++
                } else if (character == "{" && token_active && substr(result, length(result), 1) == "$") {
                    result=result character
                    variable_braces++
                } else {
                    result=result character
                    if (character == "\"" || character == single_quote) quote=character
                    else if (character == "}" && variable_braces > 0) variable_braces--
                    else if (character == "{") { braces++; directive_start=1; token_active=0 }
                    else if (character == "}") { braces--; directive_start=1; token_active=0 }
                    else if (character == ";") { directive_start=1; token_active=0 }
                    else if (character ~ /[[:space:]]/) token_active=0
                    else token_active=1
                }
            }
            if (quote != "" || variable_braces != 0) invalid=1
            return trim(result)
        }
        BEGIN { single_quote=sprintf("%c", 39) }
        {
            sub(/\r$/, "", $0)
            original[NR]=$0
            line=active_line($0)
            if (protocol_commands > 0 && !(depth == 1 && in_server && line == "http2 on;" && protocol_commands == 1)) invalid=1
            if (listen_commands > 0 && !(depth == 1 && in_server && line ~ /^listen[[:space:]]/ && listen_commands == 1)) invalid=1
            if (depth == 0 && line ~ /^server[[:space:]]/) {
                if (line != "server {") invalid=1
                server++
                in_server=1
                names=0
                tls_listeners=0
                http2_directives=0
            } else if (in_server && depth == 1) {
                if (line ~ /^server_name[[:space:]]/) {
                    name=line
                    sub(/^server_name[[:space:]]+/, "", name)
                    sub(/;$/, "", name)
                    if (name !~ /^[A-Za-z0-9.-]+$/ || line !~ /;$/) invalid=1
                    name=tolower(name)
                    if (domain != "" && domain != name) invalid=1
                    domain=name
                    names++
                }
                if (line ~ /^http2([[:space:];]|$)/) {
                    if (line != "http2 on;") invalid=1
                    omit[NR]=1
                    http2_directives++
                }
                if (line ~ /^listen[[:space:]]/ && line !~ /^listen[[:space:]]+(80|\[::\]:80|0\.0\.0\.0:80|\*:80);$/) {
                    if (line !~ /;$/) invalid=1
                    directive=line
                    sub(/;$/, "", directive)
                    count=split(directive, fields, /[[:space:]]+/)
                    if (fields[2] != "443" && fields[2] != "[::]:443" \
                            && fields[2] != "0.0.0.0:443" && fields[2] != "*:443") invalid=1
                    normalized=fields[1] " " fields[2]
                    ssl_options=0
                    h2_options=0
                    for (option=3; option<=count; option++) {
                        if (fields[option] == "http2") { h2_options++; continue }
                        if (fields[option] == "ssl") ssl_options++
                        else if (fields[option] != "default_server" && fields[option] != "ipv6only=on" \
                                && fields[option] != "ipv6only=off") invalid=1
                        normalized=normalized " " fields[option]
                    }
                    if (ssl_options != 1 || h2_options > 1) invalid=1
                    if (syntax == "listen") normalized=normalized " http2"
                    match($0, /^[[:space:]]*/)
                    indent=substr($0, RSTART, RLENGTH)
                    comment=substr($0, index($0, ";")+1)
                    replacement[NR]=indent normalized ";" comment
                    if (tls_listeners == 0 && syntax == "directive") insert[NR]=indent "http2 on;"
                    tls_listeners++
                    recognized_tls_listeners++
                }
            }
            depth+=braces
            if (depth < 0) invalid=1
            if (in_server && depth == 0) {
                if (names != 1 || http2_directives > 1 \
                        || (http2_directives > 0 && tls_listeners == 0)) invalid=1
                in_server=0
            }
        }
        END {
            if (invalid || in_server || depth != 0 || server == 0 || domain == "" \
                    || recognized_tls_listeners != expected_tls_listener_count) exit 1
            for (line_number=1; line_number<=NR; line_number++) {
                if (omit[line_number]) continue
                if (line_number in replacement) print replacement[line_number]
                else print original[line_number]
                if (line_number in insert) print insert[line_number]
            }
        }
    ' "$source" > "$destination"; then
        warn "Nginx HTTPS 监听或协议配置含自定义、不一致或无法识别的内容，已原样保留"
        return 1
    fi
}

write_panel_nginx_config() {
    local domain="$1" port="$2" output="$3" log_line
    log_line=$(canonical_nginx_redacted_log_format)
    cat > "$output" <<NGINXEOF
${NGINX_MARKER}
${NGINX_REDACTION_MARKER}
map \$http_upgrade \$meridian_connection_upgrade {
    default upgrade;
    '' close;
}

map \$uri \$meridian_log_path {
    default \$uri;
    ~^/_meridian/d/ /_meridian/d/[REDACTED];
}

${log_line}

server {
    listen 80;
    listen [::]:80;
    server_name ${domain};

    client_max_body_size 1m;
    large_client_header_buffers 4 32k;
    access_log /var/log/nginx/meridian_access.log meridian_redacted;

    location = /api/events {
        proxy_pass http://127.0.0.1:${port};
        proxy_http_version 1.1;
        proxy_set_header Host \$host;
        proxy_set_header X-Real-IP \$remote_addr;
        proxy_set_header X-Forwarded-For \$remote_addr;
        proxy_set_header X-Forwarded-Proto \$scheme;
        proxy_buffering off;
        proxy_request_buffering off;
        proxy_cache off;
        gzip off;
        proxy_read_timeout 3600s;
        proxy_send_timeout 3600s;
        send_timeout 3600s;
        add_header X-Accel-Buffering no always;
    }

NGINXEOF
    write_panel_nginx_upload_locations "$port" >> "$output" || return 1
    cat >> "$output" <<NGINXEOF
    location / {
        proxy_pass http://127.0.0.1:${port};
        proxy_http_version 1.1;
        proxy_set_header Host \$host;
        proxy_set_header X-Real-IP \$remote_addr;
        proxy_set_header X-Forwarded-For \$remote_addr;
        proxy_set_header X-Forwarded-Proto \$scheme;
        proxy_set_header Upgrade \$http_upgrade;
        proxy_set_header Connection \$meridian_connection_upgrade;
        proxy_buffering off;
        proxy_request_buffering off;
        proxy_read_timeout 3600s;
        proxy_send_timeout 3600s;
        send_timeout 3600s;
    }
}
NGINXEOF
}

migrate_managed_nginx_redaction() {
    local work_dir backup migrated redacted uploads log_line redaction_state insert_definitions=0 preserve_backup=0
    log_line=$(canonical_nginx_redacted_log_format)
    validate_nginx_config_path
    as_root test -e "$NGINX_CONFIG" || return 0
    if as_root test -L "$NGINX_CONFIG" \
        || ! managed_nginx_marker_present "$NGINX_CONFIG"; then
        info "Nginx 配置不由 Meridian 安装器管理，已原样保留: $NGINX_CONFIG"
        return 0
    fi

    # Only the installer-owned v1.7 panel template is eligible; the marker by
    # itself is not permission to rewrite an unrelated file.
    # shellcheck disable=SC2016
    if { ! as_root grep -Fq 'map $http_upgrade $meridian_connection_upgrade {' "$NGINX_CONFIG" \
            && ! as_root grep -Fq 'map $http_upgrade $connection_upgrade {' "$NGINX_CONFIG"; } \
        || ! as_root grep -Fq 'proxy_pass http://127.0.0.1:' "$NGINX_CONFIG" \
        || ! as_root grep -Fq 'proxy_set_header Host $host;' "$NGINX_CONFIG"; then
        warn "Nginx 配置不匹配可识别的 Meridian v1.7 面板模板，已原样保留"
        return 1
    fi

    # Existing redaction is trusted only when its active map has exactly the
    # canonical ordered rules and its log_format is the exact safe definition.
    # Status 10 means that this recognizable v1.7 file has no redaction state
    # at all and is therefore eligible for a canonical one-time migration.
    if validate_managed_nginx_redaction_components "$NGINX_CONFIG"; then
        :
    else
        redaction_state=$?
        if [ "$redaction_state" -eq 10 ]; then
            insert_definitions=1
        else
            warn "Nginx URI 脱敏日志定义不完整、冲突或不安全，已原样保留"
            return 1
        fi
    fi

    # shellcheck disable=SC2016
    if as_root awk '
        /^[[:space:]]*access_log[[:space:]]/ {
            line=$0
            sub(/^[[:space:]]*/, "", line)
            sub(/\r$/, "", line)
            sub(/[[:space:]]*$/, "", line)
            if (line != "access_log /var/log/nginx/meridian_access.log meridian_redacted;") found=1
        }
        END { exit !found }
    ' "$NGINX_CONFIG"; then
        warn "Nginx 配置含自定义 access_log，无法保证 URI 脱敏且不会覆盖，已原样保留"
        return 1
    fi

    # shellcheck disable=SC2016
    if as_root awk '
        /^[[:space:]]*large_client_header_buffers[[:space:]]/ {
            line=$0
            sub(/^[[:space:]]*/, "", line)
            sub(/\r$/, "", line)
            sub(/[[:space:]]*$/, "", line)
            if (line != "large_client_header_buffers 4 32k;") found=1
        }
        END { exit !found }
    ' "$NGINX_CONFIG"; then
        warn "Nginx 配置含自定义 large_client_header_buffers，无法安全覆盖，已原样保留"
        return 1
    fi

    work_dir=$(mktemp -d)
    chmod 0700 "$work_dir"
    backup="${work_dir}/nginx.before"
    migrated="${work_dir}/nginx.migrated"
    redacted="${work_dir}/nginx.redacted"
    uploads="${work_dir}/nginx.uploads"
    # log_line was also used for exact validation above; migration and trust
    # therefore share a single canonical definition.
    # shellcheck disable=SC2016
    if ! as_root cp -p -- "$NGINX_CONFIG" "$backup" \
        || ! LC_ALL=C as_root awk -v marker="$NGINX_MARKER" \
            -v redaction_marker="$NGINX_REDACTION_MARKER" \
            -v insert_definitions="$insert_definitions" -v log_line="$log_line" '
            BEGIN {
                access_line="access_log /var/log/nginx/meridian_access.log meridian_redacted;"
                capability_line="large_client_header_buffers 4 32k;"
                body_line="client_max_body_size 1m;"
            }
            {
                line=$0
                sub(/\r$/, "", line)
                trimmed=line
                sub(/^[[:space:]]*/, "", trimmed)
                sub(/[[:space:]]*$/, "", trimmed)
                if (trimmed == access_line) next
                if (trimmed == capability_line) next
                if (trimmed == body_line) next
                if (line == redaction_marker) next

                print line
                if (line == marker) {
                    print redaction_marker
                    if (insert_definitions == 1) {
                        print "map $uri $meridian_log_path {"
                        print "    default $uri;"
                        print "    ~^/_meridian/d/ /_meridian/d/[REDACTED];"
                        print "}"
                        print ""
                        print log_line
                        print ""
                    }
                    saw_marker=1
                }
                if (line ~ /^[[:space:]]*server[[:space:]]*\{[[:space:]]*(#.*)?$/) {
                    match(line, /^[[:space:]]*/)
                    indent=substr($0, RSTART, RLENGTH) "    "
                    print indent access_line
                    print indent capability_line
                    print indent body_line
                    servers++
                }
            }
            END { if (!saw_marker || servers == 0) exit 42 }
        ' "$NGINX_CONFIG" > "$redacted" \
        || ! migrate_managed_nginx_upload_limits "$redacted" "$uploads" "$work_dir" \
        || ! prepare_managed_nginx_http2 "$uploads" "$migrated"; then
        as_root rm -rf -- "$work_dir"
        warn "Nginx 配置不是可识别的 Meridian v1.7 面板模板，已原样保留"
        return 1
    fi

    if as_root cmp -s -- "$NGINX_CONFIG" "$migrated"; then
        as_root rm -rf -- "$work_dir"
        return 0
    fi
    if ! as_root cp -p -- "$NGINX_CONFIG" "${NGINX_CONFIG}.new" \
        || ! as_root cp -- "$migrated" "${NGINX_CONFIG}.new" \
        || ! as_root mv -f -- "${NGINX_CONFIG}.new" "$NGINX_CONFIG"; then
        as_root rm -f -- "${NGINX_CONFIG}.new"
        as_root rm -rf -- "$work_dir"
        warn "无法原子写入 Nginx URI 脱敏配置，原配置未修改"
        return 1
    fi

    if ! nginx_test_and_reload; then
        warn "Nginx 配置检查或重载失败，正在恢复原配置"
        if ! as_root cp -p -- "$backup" "${NGINX_CONFIG}.restore" \
            || ! as_root mv -f -- "${NGINX_CONFIG}.restore" "$NGINX_CONFIG"; then
            warn "Nginx 原配置自动恢复失败，请立即从 $backup 手动恢复"
            preserve_backup=1
        else
            nginx_test_and_reload >/dev/null 2>&1 \
                || warn "Nginx 原配置已恢复，但自动重载失败"
        fi
        as_root rm -f -- "${NGINX_CONFIG}.new" "${NGINX_CONFIG}.restore"
        if [ "$preserve_backup" = "0" ]; then
            as_root rm -rf -- "$work_dir"
        fi
        return 1
    fi

    as_root rm -rf -- "$work_dir"
    ok "已更新安装器管理的 Nginx HTTP/2、URI 脱敏日志与上传限额"
}

snapshot_panel_state() {
    local work_dir="$1" env_file snap_owner effective_uid
    env_file=$(env_file_path)
    if ! trusted_env_file "$env_file"; then
        warn "配置文件不受信任（属主、权限或路径异常）: $env_file"
        return 1
    fi
    if as_root test -L "$NGINX_CONFIG"; then
        warn "拒绝读取符号链接形式的 Nginx 配置: $NGINX_CONFIG"
        return 1
    fi
    as_root cp -Pp -- "$env_file" "${work_dir}/env.before" || return 1
    if as_root test -L "${work_dir}/env.before" || ! as_root test -f "${work_dir}/env.before"; then
        as_root rm -f -- "${work_dir}/env.before"
        warn "拒绝使用异常的配置快照: $env_file"
        return 1
    fi
    if is_systemd; then
        effective_uid=$(as_root id -u 2>/dev/null || printf '0')
        if [ "$effective_uid" = "0" ]; then
            snap_owner=$(as_root stat -c '%u' -- "${work_dir}/env.before" 2>/dev/null \
                || as_root stat -f '%u' "${work_dir}/env.before" 2>/dev/null || printf '')
            if [ "$snap_owner" != "0" ]; then
                as_root rm -f -- "${work_dir}/env.before"
                warn "配置快照属主异常，已中止操作: $env_file"
                return 1
            fi
        fi
    fi
    if as_root test -f "$NGINX_CONFIG"; then
        as_root cp -Pp -- "$NGINX_CONFIG" "${work_dir}/nginx.before"
        printf '1\n' > "${work_dir}/had-nginx"
    else
        printf '0\n' > "${work_dir}/had-nginx"
    fi
}

restore_panel_state() {
    local work_dir="$1" had_nginx env_file env_dir stage_dir staged_env nginx_dir nginx_tmp
    env_file=$(env_file_path)
    had_nginx=$(cat "${work_dir}/had-nginx")
    if ! path_has_no_symlink_components "$env_file"; then
        warn "拒绝覆盖符号链接形式的配置文件: $env_file"
        return 1
    fi
    if as_root test -L "${env_file}.restore"; then
        warn "拒绝通过符号链接恢复配置文件: ${env_file}.restore"
        return 1
    fi
    env_dir=$(dirname -- "$env_file")
    stage_dir=$(create_private_env_stage_dir "$env_dir") || return 1
    staged_env="${stage_dir}/.env.restore"
    if ! as_root cp -p -- "${work_dir}/env.before" "$staged_env" || ! as_root mv -f -- "$staged_env" "$env_file"; then
        as_root rm -rf -- "$stage_dir"
        return 1
    fi
    as_root rm -rf -- "$stage_dir"
    if [ "$had_nginx" = "1" ]; then
        if ! path_has_no_symlink_components "$NGINX_CONFIG"; then
            warn "拒绝覆盖符号链接形式的 Nginx 配置: $NGINX_CONFIG"
            return 1
        fi
        if as_root test -L "${NGINX_CONFIG}.restore"; then
            warn "拒绝通过符号链接恢复 Nginx 配置: ${NGINX_CONFIG}.restore"
            return 1
        fi
        nginx_dir=$(dirname -- "$NGINX_CONFIG")
        as_root install -d -o root -g root -m 0755 "$nginx_dir" || return 1
        nginx_tmp=$(as_root mktemp "${nginx_dir}/.meridian-panel.conf.restore.XXXXXX") || return 1
        if [ -n "$nginx_tmp" ]; then
            as_root cp -p -- "${work_dir}/nginx.before" "$nginx_tmp" || { as_root rm -f -- "$nginx_tmp"; return 1; }
            as_root mv -f -- "$nginx_tmp" "$NGINX_CONFIG" || { as_root rm -f -- "$nginx_tmp"; return 1; }
        fi
    else
        if as_root test -L "$NGINX_CONFIG"; then
            warn "拒绝删除符号链接形式的 Nginx 配置: $NGINX_CONFIG"
            return 1
        fi
        as_root rm -f -- "$NGINX_CONFIG"
    fi
    if command -v nginx >/dev/null 2>&1; then
        nginx_test_and_reload >/dev/null 2>&1 || warn "Nginx 原配置已恢复，但自动重载失败"
    fi
    if is_systemd && [ -f "$SERVICE_FILE" ]; then
        as_root systemctl restart "$SERVICE_NAME" >/dev/null 2>&1 || true
    fi
}

cleanup_panel_transaction() {
    local exit_code=$?
    if [ "$PANEL_TRANSACTION" = "1" ] && [ -n "$PANEL_WORK_DIR" ]; then
        warn "面板域名配置中断，正在恢复原配置..."
        restore_panel_state "$PANEL_WORK_DIR" >/dev/null 2>&1 \
            || warn "面板配置自动恢复未完成，请检查 Nginx 和 Meridian 服务"
        PANEL_TRANSACTION=0
    fi
    if [ -n "$PANEL_WORK_DIR" ] && [ -d "$PANEL_WORK_DIR" ] && [ "$PANEL_WORK_DIR" != "/" ]; then
        as_root rm -rf -- "$PANEL_WORK_DIR"
    fi
    PANEL_WORK_DIR=""
    return "$exit_code"
}

abort_panel_transaction() {
    trap - INT TERM
    exit 130
}

begin_panel_transaction() {
    PANEL_WORK_DIR="$1"
    PANEL_TRANSACTION=1
    trap cleanup_panel_transaction EXIT
    trap abort_panel_transaction INT TERM
}

rollback_panel_transaction() {
    restore_panel_state "$PANEL_WORK_DIR" || warn "面板配置自动恢复未完成，请检查 Nginx 和 Meridian 服务"
    PANEL_TRANSACTION=0
    as_root rm -rf -- "$PANEL_WORK_DIR"
    PANEL_WORK_DIR=""
    trap - EXIT INT TERM
}

commit_panel_transaction() {
    PANEL_TRANSACTION=0
    as_root rm -rf -- "$PANEL_WORK_DIR"
    PANEL_WORK_DIR=""
    trap - EXIT INT TERM
}

restart_meridian_and_health() {
    is_systemd || return 1
    as_root systemctl restart "$SERVICE_NAME" || return 1
    wait_for_health 20
}

configure_panel_domain() {
    local domain="$1" email="$2" work_dir port proxies config_tmp env_file
    validate_nginx_config_path
    is_systemd || {
        warn "自动面板域名配置要求 Meridian 由 systemd 管理"
        return 1
    }
    valid_domain "$domain" || {
        warn "域名无效；只能填写单个标准域名，不能含协议、路径、端口、IP 或通配符"
        return 1
    }
    valid_certbot_email "$email" || { warn "证书邮箱格式无效"; return 1; }
    env_file=$(env_file_path)
    if ! trusted_env_file "$env_file"; then
        warn "配置文件不受信任（属主、权限或路径异常）: $env_file"
        return 1
    fi
    if find_domain_conflict "$domain"; then
        warn "检测到同域名的现有 Nginx 配置，拒绝覆盖: $NGINX_CONFLICT_PATH"
        return 1
    fi
    if as_root test -L "$NGINX_CONFIG"; then
        warn "拒绝覆盖符号链接形式的 Nginx 配置: $NGINX_CONFIG"
        return 1
    fi
    if as_root test -e "$NGINX_CONFIG" \
        && ! managed_nginx_marker_present "$NGINX_CONFIG"; then
        warn "Nginx 目标文件不带 Meridian 管理标记，拒绝覆盖: $NGINX_CONFIG"
        return 1
    fi

    work_dir=$(mktemp -d)
    chmod 0700 "$work_dir"
    snapshot_panel_state "$work_dir" || { rm -rf -- "$work_dir"; return 1; }
    begin_panel_transaction "$work_dir"
    if ! install_panel_dependencies || ! start_nginx; then
        warn "Nginx/Certbot 安装或启动失败，Meridian 服务保持可用"
        rollback_panel_transaction
        return 1
    fi

    port=$(read_config_port)
    config_tmp="${work_dir}/meridian-panel.conf"
    if ! write_panel_nginx_config "$domain" "$port" "$config_tmp" \
        || ! as_root install -d -o root -g root -m 0755 "$(dirname -- "$NGINX_CONFIG")" \
        || ! as_root install -o root -g root -m 0644 "$config_tmp" "${NGINX_CONFIG}.new" \
        || ! as_root mv -f "${NGINX_CONFIG}.new" "$NGINX_CONFIG" \
        || ! nginx_test_and_reload; then
        warn "Nginx 配置检查失败，正在恢复原配置"
        rollback_panel_transaction
        return 1
    fi

    local certbot_args=(--nginx -d "$domain" --cert-name "$domain" --non-interactive --agree-tos --redirect --keep-until-expiring)
    if [ -n "$email" ]; then
        certbot_args+=(--email "$email")
    else
        certbot_args+=(--register-unsafely-without-email)
    fi
    if ! as_root certbot "${certbot_args[@]}" || ! nginx_test_and_reload \
        || ! migrate_managed_nginx_redaction; then
        warn "HTTPS 证书申请或 Nginx 重载失败，正在恢复原配置"
        rollback_panel_transaction
        return 1
    fi

    proxies="127.0.0.1/32,::1/128"
    if ! set_panel_env "127.0.0.1" "$domain" "$proxies" "$work_dir" true \
        || ! restart_meridian_and_health; then
        warn "面板切换到回环地址后健康检查失败，正在恢复原配置"
        rollback_panel_transaction
        return 1
    fi

    commit_panel_transaction
    ok "面板 HTTPS 已配置: https://${domain}"
    info "反代目标固定为 127.0.0.1:${port}；未读取或修改任何播放地址和站点端口"
    return 0
}

disable_panel_domain() {
    local work_dir proxies env_file
    validate_nginx_config_path
    is_systemd || { warn "自动取消面板域名要求 Meridian 由 systemd 管理"; return 1; }
    env_file=$(env_file_path)
    if ! trusted_env_file "$env_file"; then
        warn "配置文件不受信任（属主、权限或路径异常）: $env_file"
        return 1
    fi
    if as_root test -L "$NGINX_CONFIG"; then
        warn "拒绝删除符号链接形式的 Nginx 配置: $NGINX_CONFIG"
        return 1
    fi
    work_dir=$(mktemp -d)
    chmod 0700 "$work_dir"
    snapshot_panel_state "$work_dir" || { rm -rf -- "$work_dir"; return 1; }
    begin_panel_transaction "$work_dir"
    if as_root test -f "$NGINX_CONFIG"; then
        if ! managed_nginx_marker_present "$NGINX_CONFIG"; then
            warn "Nginx 配置没有 Meridian 管理标记，拒绝删除: $NGINX_CONFIG"
            commit_panel_transaction
            return 1
        fi
        if ! as_root rm -f -- "$NGINX_CONFIG" \
            || { command -v nginx >/dev/null 2>&1 && ! nginx_test_and_reload; }; then
            warn "删除面板反代后 Nginx 检查失败，正在恢复"
            rollback_panel_transaction
            return 1
        fi
    fi
    proxies=$(remove_loopback_proxies "$(read_env_value_from_file "${work_dir}/env.before" TRUSTED_PROXY_CIDRS)")
    if ! set_panel_env "0.0.0.0" "" "$proxies" "$work_dir" false || ! restart_meridian_and_health; then
        warn "恢复 IP 访问时健康检查失败，正在恢复原配置"
        rollback_panel_transaction
        return 1
    fi
    commit_panel_transaction
    ok "已取消安装器管理的面板域名；可通过服务器IP:$(read_config_port)访问"
}

prompt_domain_choice() {
    local existing_install="$1" answer
    if [ "$DOMAIN_MODE" = "configure" ] || [ "$DOMAIN_MODE" = "disable" ]; then
        return 0
    fi
    if [ "$ASSUME_YES" = "1" ]; then
        if [ "$existing_install" = "1" ]; then
            DOMAIN_MODE="preserve"
        else
            DOMAIN_MODE="disable"
        fi
        return 0
    fi
    if ask_yes_no "是否为管理面板配置域名和 HTTPS？" 0; then
        read -r -p "请输入面板域名（不含 http://、端口或路径）: " answer
        answer=$(normalize_domain "$answer")
        valid_domain "$answer" || fail "域名格式无效"
        REQUESTED_DOMAIN="$answer"
        read -r -p "证书邮箱（可留空）: " CERTBOT_EMAIL
        valid_certbot_email "$CERTBOT_EMAIL" || fail "证书邮箱格式无效"
        DOMAIN_MODE="configure"
    else
        DOMAIN_MODE="disable"
    fi
}

apply_domain_choice() {
    local existing_install="$1"
    prompt_domain_choice "$existing_install"
    case "$DOMAIN_MODE" in
        configure)
            configure_panel_domain "$REQUESTED_DOMAIN" "$CERTBOT_EMAIL" \
                || fail "面板域名配置失败；Meridian 已恢复，重新运行 install 可重试"
            ;;
        disable)
            if [ "$existing_install" = "0" ] \
                && [ -z "$(read_env_value PANEL_DOMAIN)" ] \
                && [ "$(read_env_value PANEL_BIND_ADDR)" != "127.0.0.1" ] \
                && ! as_root test -e "$NGINX_CONFIG"; then
                info "未配置面板域名；面板继续通过服务器IP:$(read_config_port)访问"
            else
                disable_panel_domain || fail "取消面板域名失败；原配置已恢复"
            fi
            ;;
        preserve)
            migrate_managed_nginx_redaction \
                || fail "Nginx URI 脱敏日志迁移失败；原配置已恢复"
            info "未指定域名操作，保留现有面板域名与证书配置"
            ;;
        *) fail "未知域名操作模式" ;;
    esac
}

do_install() {
    local current_binary="${INSTALL_DIR}/${BIN_NAME}" current_agent="${INSTALL_DIR}/${AGENT_BIN_NAME}" current_agent_amd64="${INSTALL_DIR}/${AGENT_BIN_AMD64_NAME}" current_agent_arm64="${INSTALL_DIR}/${AGENT_BIN_ARM64_NAME}" tmp_dir version
    INITIAL_SETUP_TOKEN=""
    need_cmd curl
    need_cmd awk
    need_cmd grep
    need_cmd cmp
    need_cmd install
    need_cmd mktemp
    need_cmd sed
    need_cmd tr
    init_privilege
    validate_safe_directory "$INSTALL_DIR" "安装目录" install
    if is_systemd; then
        validate_system_update_install_directory || return 1
    fi
    validate_data_dir
    validate_backup_dir

    if [ -x "$current_binary" ]; then
        info "检测到已安装的 Meridian $(get_current_version)；install 不会执行更新"
        tmp_dir=$(mktemp -d)
        if ! prepare_data_and_config "$tmp_dir"; then
            rm -rf -- "$tmp_dir"
            return 1
        fi
        rm -rf -- "$tmp_dir"
        if [ -n "$INITIAL_SETUP_TOKEN" ]; then
            printf "  ${YELLOW}初始化令牌（仅在尚未创建管理员时需要，请立即保存）:${NC} ${BOLD}%s${NC}\n" "$INITIAL_SETUP_TOKEN"
        fi
        apply_domain_choice 1
        return 0
    fi

    version=$(resolve_latest_version)
    tmp_dir=$(mktemp -d)
    chmod 0700 "$tmp_dir"
    download_release_binary "$version" "$tmp_dir"
    if ! prepare_data_and_config "$tmp_dir"; then
        rm -rf -- "$tmp_dir"
        return 1
    fi
    write_systemd_service "$tmp_dir" || { rm -rf -- "$tmp_dir"; return 1; }
    as_root install -d -o root -g "$ROOT_GROUP" -m 0755 "$INSTALL_DIR"
    as_root install -o root -g "$ROOT_GROUP" -m 0755 "$DOWNLOADED_BINARY" "${current_binary}.new"
    as_root mv -f "${current_binary}.new" "$current_binary"
    if [ "$BUNDLE_AGENT_BINARIES" = "1" ]; then
        as_root install -o root -g "$ROOT_GROUP" -m 0755 "$DOWNLOADED_AGENT_BINARY_AMD64" "${current_agent_amd64}.new"
        as_root mv -f "${current_agent_amd64}.new" "$current_agent_amd64"
        as_root install -o root -g "$ROOT_GROUP" -m 0755 "$DOWNLOADED_AGENT_BINARY_ARM64" "${current_agent_arm64}.new"
        as_root mv -f "${current_agent_arm64}.new" "$current_agent_arm64"
        # Keep the historical single-name path for explicit legacy bundling.
        case "$DOWNLOADED_CONTROLLER_SUFFIX" in
            linux-amd64) as_root install -o root -g "$ROOT_GROUP" -m 0755 "$DOWNLOADED_AGENT_BINARY_AMD64" "${current_agent}.new"; as_root mv -f "${current_agent}.new" "$current_agent" ;;
            linux-arm64) as_root install -o root -g "$ROOT_GROUP" -m 0755 "$DOWNLOADED_AGENT_BINARY_ARM64" "${current_agent}.new"; as_root mv -f "${current_agent}.new" "$current_agent" ;;
        esac
    fi

    if is_systemd; then
        if ! as_root systemctl restart "$SERVICE_NAME" || ! wait_for_health 20; then
            as_root rm -f -- "$current_binary"
            if [ "$BUNDLE_AGENT_BINARIES" = "1" ]; then
                as_root rm -f -- "$current_agent" "$current_agent_amd64" "$current_agent_arm64"
            fi
            as_root systemctl stop "$SERVICE_NAME" >/dev/null 2>&1 || true
            rm -rf -- "$tmp_dir"
            fail "首次启动未通过健康检查；二进制已移除，数据与配置已保留"
        fi
        ok "Meridian 服务健康检查通过"
    else
        warn "未检测到 systemd；已安装二进制，但需要手动加载 ${DATA_DIR}/.env 后启动"
    fi
    rm -rf -- "$tmp_dir"

    apply_domain_choice 0
    printf '\n%s\n' "Meridian ${version} 安装完成"
    if [ -n "$(read_env_value PANEL_DOMAIN)" ]; then
        printf '  面板地址: https://%s\n' "$(read_env_value PANEL_DOMAIN)"
    else
        printf '  面板地址: http://服务器IP:%s\n' "$(read_config_port)"
    fi
    printf '  数据目录: %s\n' "$DATA_DIR"
    if [ -n "$INITIAL_SETUP_TOKEN" ]; then
        printf "  ${YELLOW}首次初始化令牌（请立即保存）:${NC} ${BOLD}%s${NC}\n" "$INITIAL_SETUP_TOKEN"
    fi
}

do_update() {
    local current_binary="${INSTALL_DIR}/${BIN_NAME}" current_agent="${INSTALL_DIR}/${AGENT_BIN_NAME}" current_agent_amd64="${INSTALL_DIR}/${AGENT_BIN_AMD64_NAME}" current_agent_arm64="${INSTALL_DIR}/${AGENT_BIN_ARM64_NAME}" current_version latest_version should_stop_after=0 tmp_dir
    INITIAL_SETUP_TOKEN=""
    UPDATE_SERVICE_SNAPSHOT=""
    UPDATE_SERVICE_CHANGED=0
    [ -x "$current_binary" ] || fail "Meridian 尚未安装，请先运行 install"
    need_cmd curl
    need_cmd tar
    need_cmd mktemp
    need_cmd awk
    need_cmd grep
    need_cmd sed
    need_cmd cmp
    init_privilege
    validate_safe_directory "$INSTALL_DIR" "安装目录" install
    if is_systemd; then
        validate_system_update_install_directory || return 1
    fi
    is_systemd && [ ! -f "$SERVICE_FILE" ] \
        && fail "找不到 Meridian systemd 服务，请重新运行 install 修复安装"
    trusted_env_file "$(env_file_path)" \
        || fail "配置文件不受信任（属主、权限或路径异常）: $(env_file_path)"
    validate_existing_secret_configuration || return 1
    validate_data_directory_for_install || return 1
    migrate_managed_nginx_redaction \
        || fail "Nginx URI 脱敏日志迁移失败；原配置已恢复"
    current_version=$(get_current_version)
    latest_version=$(resolve_latest_version)
    if [ "$current_version" = "$latest_version" ]; then
        if is_systemd; then
            # Isolate the traps so handled errors and signals both restore the
            # service before returning to an interactive installer or caller.
            (
                tmp_dir=$(mktemp -d) || exit 1
                UPDATE_TMP_DIR="$tmp_dir"
                trap cleanup_update_transaction EXIT
                trap abort_update_transaction INT TERM
                chmod 0700 "$tmp_dir" || exit 1
                UPDATE_WAS_ACTIVE=0
                if service_is_active; then UPDATE_WAS_ACTIVE=1; fi
                UPDATE_TRANSACTION=1
                stop_and_confirm_meridian_update_services || fail "无法确认 Meridian 及更新服务已停止，已中止服务迁移"
                migrate_update_systemd_service "$tmp_dir" || exit 1
                if [ "$UPDATE_WAS_ACTIVE" = 1 ]; then
                    if ! as_root systemctl restart "$SERVICE_NAME" || ! wait_for_health 20; then
                        exit 1
                    fi
                fi
                UPDATE_TRANSACTION=0
                UPDATE_SERVICE_CHANGED=0
            ) || return 1
        fi
        ok "当前已是最新版本: $latest_version"
        return 0
    fi
    if valid_version "$current_version" && version_gt "$current_version" "$latest_version"; then
        fail "已安装版本 ${current_version} 高于最新 Release ${latest_version}；拒绝降级"
    fi

    tmp_dir=$(mktemp -d)
    chmod 0700 "$tmp_dir"
    UPDATE_TMP_DIR="$tmp_dir"
    download_release_binary "$latest_version" "$tmp_dir"

    UPDATE_TRANSACTION=1
    trap cleanup_update_transaction EXIT
    trap abort_update_transaction INT TERM

    if is_systemd; then
        if service_is_active; then
            UPDATE_WAS_ACTIVE=1
        else
            should_stop_after=1
        fi
        stop_and_confirm_meridian_update_services || fail "无法确认 Meridian 及更新服务已停止，已中止更新"
    else
        ensure_no_manual_process
    fi
    trusted_env_file "$(env_file_path)" \
        || fail "停服后复检配置文件失败（属主、权限或路径异常）: $(env_file_path)"
    if ! create_backup_archive "pre-${latest_version}"; then
        fail "升级前一致性备份失败，现有程序未被替换"
    fi
    ok "升级前备份已创建: $LAST_BACKUP_PATH"

    # Byte-level snapshot for automatic rollback, taken while the service is
    # stopped and before any configuration key is added.
    UPDATE_SNAPSHOT_DIR="${tmp_dir}/data-snapshot"
    if ! snapshot_data_dir "$UPDATE_SNAPSHOT_DIR"; then
        fail "升级前数据快照失败，现有程序未被替换"
    fi

    prepare_data_and_config "$tmp_dir" || return 1
    if is_systemd; then
        migrate_update_systemd_service "$tmp_dir" || return 1
    fi

    as_root install -o root -g "$ROOT_GROUP" -m 0755 "$current_binary" "${PREVIOUS_BIN}.new"
    as_root mv -f "${PREVIOUS_BIN}.new" "$PREVIOUS_BIN"
    if [ "$BUNDLE_AGENT_BINARIES" = "1" ]; then
        if as_root test -f "$current_agent"; then
            UPDATE_AGENT_WAS_PRESENT=1
            as_root install -o root -g "$ROOT_GROUP" -m 0755 "$current_agent" "${PREVIOUS_AGENT_BIN}.new"
            as_root mv -f "${PREVIOUS_AGENT_BIN}.new" "$PREVIOUS_AGENT_BIN"
        else
            UPDATE_AGENT_WAS_PRESENT=0
            as_root rm -f -- "$PREVIOUS_AGENT_BIN"
        fi
        if as_root test -f "$current_agent_amd64"; then
            UPDATE_AGENT_AMD64_WAS_PRESENT=1
            as_root install -o root -g "$ROOT_GROUP" -m 0755 "$current_agent_amd64" "${PREVIOUS_AGENT_BIN_AMD64}.new"
            as_root mv -f "${PREVIOUS_AGENT_BIN_AMD64}.new" "$PREVIOUS_AGENT_BIN_AMD64"
        else
            UPDATE_AGENT_AMD64_WAS_PRESENT=0
            as_root rm -f -- "$PREVIOUS_AGENT_BIN_AMD64"
        fi
        if as_root test -f "$current_agent_arm64"; then
            UPDATE_AGENT_ARM64_WAS_PRESENT=1
            as_root install -o root -g "$ROOT_GROUP" -m 0755 "$current_agent_arm64" "${PREVIOUS_AGENT_BIN_ARM64}.new"
            as_root mv -f "${PREVIOUS_AGENT_BIN_ARM64}.new" "$PREVIOUS_AGENT_BIN_ARM64"
        else
            UPDATE_AGENT_ARM64_WAS_PRESENT=0
            as_root rm -f -- "$PREVIOUS_AGENT_BIN_ARM64"
        fi
    fi
    # Backups are complete. Mark the group before its first write so a failed
    # later replacement, or a signal after rename, cannot skip rollback.
    UPDATE_BINARY_CHANGED=1
    replace_installed_binary "$DOWNLOADED_BINARY" "$current_binary" || fail "主控程序替换失败"
    if [ "$BUNDLE_AGENT_BINARIES" = "1" ]; then
        UPDATE_AGENT_CHANGED=1
        replace_installed_binary "$DOWNLOADED_AGENT_BINARY_AMD64" "$current_agent_amd64" || fail "amd64 Agent 程序替换失败"
        replace_installed_binary "$DOWNLOADED_AGENT_BINARY_ARM64" "$current_agent_arm64" || fail "arm64 Agent 程序替换失败"
        case "$DOWNLOADED_CONTROLLER_SUFFIX" in
            linux-amd64) replace_installed_binary "$DOWNLOADED_AGENT_BINARY_AMD64" "$current_agent" || fail "Agent 程序替换失败" ;;
            linux-arm64) replace_installed_binary "$DOWNLOADED_AGENT_BINARY_ARM64" "$current_agent" || fail "Agent 程序替换失败" ;;
        esac
    fi

    if is_systemd; then
        if ! as_root systemctl restart "$SERVICE_NAME" || ! wait_for_health 20; then
            warn "新版本健康检查失败，正在自动回滚..."
            stop_and_confirm_meridian_update_services || fail "无法确认新版本及更新服务已停止，回滚已中止并保留恢复快照"
            restore_previous_binary || fail "回滚失败：缺少上一版本二进制，请手动恢复 ${LAST_BACKUP_PATH:-备份归档}"
            if [ "$UPDATE_AGENT_CHANGED" = "1" ]; then
                restore_previous_agent_binary || fail "回滚失败：缺少上一版本 Agent，请手动恢复 ${LAST_BACKUP_PATH:-备份归档}"
            fi
            UPDATE_BINARY_CHANGED=0
            UPDATE_AGENT_CHANGED=0
            if ! restore_update_snapshot "$UPDATE_SNAPSHOT_DIR"; then
                fail "数据快照恢复失败；服务保持停止，恢复快照保留在: $UPDATE_TMP_DIR"
            fi
            restore_update_systemd_service || fail "systemd 服务文件回滚失败，请手动恢复 ${UPDATE_SERVICE_SNAPSHOT:-原服务文件快照}"
            if ! as_root systemctl restart "$SERVICE_NAME" || ! wait_for_health 20; then
                UPDATE_TRANSACTION=0
                fail "新版本与回滚版本均未通过健康检查"
            fi
            if [ "$should_stop_after" = "1" ]; then
                as_root systemctl stop "$SERVICE_NAME" >/dev/null 2>&1 || true
            fi
            UPDATE_TRANSACTION=0
            fail "新版本启动失败，已恢复上一版本及原数据配置"
        fi
        if [ "$should_stop_after" = "1" ]; then
            as_root systemctl stop "$SERVICE_NAME"
        fi
    else
        if ! "$current_binary" --version >/dev/null 2>&1; then
            warn "新版本二进制无法执行，正在自动回滚..."
            restore_previous_binary || fail "主控程序恢复失败；恢复快照保留在: $UPDATE_TMP_DIR"
            if [ "$UPDATE_AGENT_CHANGED" = "1" ]; then
                restore_previous_agent_binary || fail "Agent 程序恢复失败；恢复快照保留在: $UPDATE_TMP_DIR"
            fi
            UPDATE_BINARY_CHANGED=0
            UPDATE_AGENT_CHANGED=0
            if ! restore_update_snapshot "$UPDATE_SNAPSHOT_DIR"; then
                fail "数据快照恢复失败；恢复快照保留在: $UPDATE_TMP_DIR"
            fi
            UPDATE_TRANSACTION=0
            fail "新版本无法执行，已恢复上一版本及原数据配置"
        fi
        warn "未检测到 systemd：已跳过自动健康检查，请手动加载 ${DATA_DIR}/.env 后启动"
    fi

    UPDATE_TRANSACTION=0
    UPDATE_BINARY_CHANGED=0
    UPDATE_SERVICE_CHANGED=0
    UPDATE_SERVICE_SNAPSHOT=""
    UPDATE_TMP_DIR=""
    UPDATE_SNAPSHOT_DIR=""
    UPDATE_SNAPSHOT_RESTORED=0
    if ! as_root rm -rf -- "$tmp_dir"; then
        warn "无法清理更新临时目录（可能残留敏感快照），请手动删除: $tmp_dir"
    fi
    trap - EXIT INT TERM
    ok "已更新到最新版本: $latest_version"
    info "现有 .env、面板域名和证书均已保留；安装器管理的 Nginx 配置已按需完成 URI 日志脱敏迁移"
    if [ -n "$INITIAL_SETUP_TOKEN" ]; then
        printf "  ${YELLOW}初始化令牌（仅在尚未创建管理员时需要，请立即保存）:${NC} ${BOLD}%s${NC}\n" "$INITIAL_SETUP_TOKEN"
    fi
}

password_byte_length() {
    LC_ALL=C printf '%s' "$1" | wc -c | tr -d '[:space:]'
}

snapshot_auth_files() {
    local snapshot_dir="$1" db_path="$2" env_file source suffix name
    env_file=$(env_file_path)
    if ! path_has_no_symlink_components "$env_file"; then
        warn "拒绝备份符号链接形式的配置文件: $env_file"
        return 1
    fi
    if ! validate_safe_db_path "$db_path"; then
        warn "拒绝备份不安全的数据库路径: $db_path"
        return 1
    fi
    as_root install -d -o root -g "$ROOT_GROUP" -m 0700 "$snapshot_dir"
    as_root cp -p -- "$env_file" "${snapshot_dir}/env"
    for suffix in "" "-wal" "-shm" "-journal"; do
        source="${db_path}${suffix}"
        name="db${suffix}"
        if ! path_has_no_symlink_components "$source"; then
            warn "拒绝备份符号链接形式的数据库文件: $source"
            return 1
        fi
        if as_root test -e "$source"; then
            as_root cp -p -- "$source" "${snapshot_dir}/${name}"
        fi
    done
}

archive_auth_snapshot() {
    local snapshot_dir="$1" stamp archive archive_tmp
    validate_backup_dir
    stamp=$(date -u +%Y%m%dT%H%M%SZ)
    archive="${BACKUP_DIR}/${BIN_NAME}-pre-password-${stamp}-$$.tar.gz"
    archive_tmp="${archive}.tmp.$$"
    as_root install -d -o root -g "$ROOT_GROUP" -m 0700 "$BACKUP_DIR"
    as_root tar -C "$snapshot_dir" -czf "$archive_tmp" . || { as_root rm -f -- "$archive_tmp"; return 1; }
    as_root chmod 0600 "$archive_tmp"
    as_root mv -f "$archive_tmp" "$archive"
    LAST_BACKUP_PATH="$archive"
}

restore_auth_snapshot() {
    local snapshot_dir="$1" db_path="$2" env_file env_dir env_tmp suffix name source target
    env_file=$(env_file_path)
    if ! path_has_no_symlink_components "$env_file"; then
        warn "拒绝覆盖符号链接形式的配置文件: $env_file"
        return 1
    fi
    if as_root test -L "${env_file}.restore"; then
        warn "拒绝通过符号链接恢复配置文件: ${env_file}.restore"
        return 1
    fi
    if ! validate_safe_db_path "$db_path"; then
        warn "拒绝恢复不安全的数据库路径: $db_path"
        return 1
    fi
    for suffix in "" "-wal" "-shm" "-journal"; do
        target="${db_path}${suffix}"
        if ! path_has_no_symlink_components "$target"; then
            warn "拒绝覆盖符号链接形式的数据库文件: $target"
            return 1
        fi
    done
    as_root rm -f -- "$db_path" "${db_path}-wal" "${db_path}-shm" "${db_path}-journal" || return 1
    for suffix in "" "-wal" "-shm" "-journal"; do
        name="db${suffix}"
        source="${snapshot_dir}/${name}"
        target="${db_path}${suffix}"
        if as_root test -e "$source"; then
            if ! path_has_no_symlink_components "$target"; then
                warn "拒绝覆盖符号链接形式的数据库文件: $target"
                return 1
            fi
            as_root rm -f -- "$target" || return 1
            as_root cp -p -- "$source" "$target" || return 1
        fi
    done
    env_dir=$(dirname -- "$env_file")
    env_tmp=$(as_root mktemp "${env_dir}/.env.restore.XXXXXX") || return 1
    if [ -n "$env_tmp" ]; then
        as_root cp -p -- "${snapshot_dir}/env" "$env_tmp" || { as_root rm -f -- "$env_tmp"; return 1; }
        as_root mv -f -- "$env_tmp" "$env_file" || { as_root rm -f -- "$env_tmp"; return 1; }
    fi
}

fix_database_permissions() {
    local db_path="$1" suffix file failed=0
    if ! validate_safe_db_path "$db_path"; then
        warn "拒绝修改不安全的数据库路径: $db_path"
        return 1
    fi
    for suffix in "" "-wal" "-shm" "-journal"; do
        file="${db_path}${suffix}"
        if ! path_has_no_symlink_components "$file"; then
            warn "拒绝修改符号链接形式的数据库文件: $file"
            failed=1
            continue
        fi
        if as_root test -e "$file"; then
            as_root chown "$SERVICE_USER:$SERVICE_GROUP" "$file" || failed=1
            as_root chmod 0600 "$file" || failed=1
        fi
    done
    return "$failed"
}

cleanup_password_transaction() {
    local exit_code=$?
    if [ "$exit_code" -ne 0 ] && [ "$PASSWORD_TRANSACTION" = "1" ] \
        && [ -n "$PASSWORD_SNAPSHOT_DIR" ] && [ -n "$PASSWORD_DB_PATH" ]; then
        warn "密码修改中断，正在恢复旧密码..."
        if ! stop_and_confirm_meridian_service; then
            warn "凭据回滚已中止；恢复快照保留在: ${PASSWORD_TMP_DIR:-${LAST_BACKUP_PATH:-<unknown>}}"
            return "$exit_code"
        fi
        if ! restore_auth_snapshot "$PASSWORD_SNAPSHOT_DIR" "$PASSWORD_DB_PATH" >/dev/null 2>&1; then
            warn "自动恢复凭据失败，请使用备份手动恢复: ${LAST_BACKUP_PATH:-<unknown>}"
        fi
        fix_database_permissions "$PASSWORD_DB_PATH" >/dev/null 2>&1 || true
        if ! as_root systemctl restart "$SERVICE_NAME" >/dev/null 2>&1 \
            || ! wait_for_health 20 >/dev/null 2>&1; then
            warn "凭据已尝试恢复，但 Meridian 未通过健康检查，请检查服务日志"
        fi
        PASSWORD_TRANSACTION=0
    fi
    if [ -n "$PASSWORD_TMP_DIR" ] && [ -d "$PASSWORD_TMP_DIR" ] && [ "$PASSWORD_TMP_DIR" != "/" ]; then
        as_root rm -rf -- "$PASSWORD_TMP_DIR"
    fi
    unset password password_again 2>/dev/null || true
    return "$exit_code"
}

abort_password_transaction() {
    trap - INT TERM
    exit 130
}

do_password() {
    local password password_again length db_path tmp_dir snapshot_dir mutated=0
    local current_binary="${INSTALL_DIR}/${BIN_NAME}"
    [ -x "$current_binary" ] || fail "Meridian 尚未安装"
    is_systemd || fail "自动修改密码要求 Meridian 由 systemd 管理"
    init_privilege
    [ -f "$SERVICE_FILE" ] || fail "找不到 Meridian systemd 服务，请重新运行 install 修复安装"
    need_cmd tar
    IFS= read -r -s -p "请输入新管理员密码（12-72 字节）: " password
    printf '\n'
    IFS= read -r -s -p "请再次输入新密码: " password_again
    printf '\n'
    [ "$password" = "$password_again" ] || { unset password password_again; fail "两次输入的密码不一致"; }
    length=$(password_byte_length "$password")
    if [ "$length" -lt 12 ] || [ "$length" -gt 72 ]; then
        unset password password_again
        fail "密码必须为 12-72 字节"
    fi

    local env_file suffix db_file
    env_file=$(env_file_path)
    trusted_env_file "$env_file" || fail "配置文件不受信任（属主、权限或路径异常）: $env_file"
    db_path=$(unquote_env_value "$(read_env_value DB_PATH)")
    [ -n "$db_path" ] || db_path="${DATA_DIR}/meridian.db"
    validate_safe_db_path "$db_path" || fail "DB_PATH 不是安全的绝对数据库路径"
    for suffix in "" "-wal" "-shm" "-journal"; do
        db_file="${db_path}${suffix}"
        path_has_no_symlink_components "$db_file" || fail "拒绝修改符号链接形式的数据库文件: $db_file"
    done
    as_root test -f "$db_path" || fail "数据库不存在: $db_path"

    tmp_dir=$(mktemp -d)
    chmod 0700 "$tmp_dir"
    snapshot_dir="${tmp_dir}/snapshot"
    PASSWORD_TMP_DIR="$tmp_dir"
    PASSWORD_SNAPSHOT_DIR="$snapshot_dir"
    PASSWORD_DB_PATH="$db_path"
    stop_and_confirm_meridian_service || fail "无法确认 Meridian 已停止，已中止密码修改"
    if ! trusted_env_file "$env_file"; then
        as_root systemctl start "$SERVICE_NAME" >/dev/null 2>&1 || true
        as_root rm -rf -- "$tmp_dir"
        unset password password_again
        fail "停服后复检配置文件失败（属主、权限或路径异常）: $env_file"
    fi
    db_path=$(unquote_env_value "$(read_env_value DB_PATH)")
    [ -n "$db_path" ] || db_path="${DATA_DIR}/meridian.db"
    if ! validate_safe_db_path "$db_path" || ! as_root test -f "$db_path"; then
        as_root systemctl start "$SERVICE_NAME" >/dev/null 2>&1 || true
        as_root rm -rf -- "$tmp_dir"
        unset password password_again
        fail "停服后复检 DB_PATH 失败，未修改任何凭据: $db_path"
    fi
    PASSWORD_DB_PATH="$db_path"
    if ! snapshot_auth_files "$snapshot_dir" "$db_path" || ! archive_auth_snapshot "$snapshot_dir"; then
        as_root systemctl start "$SERVICE_NAME" >/dev/null 2>&1 || true
        as_root rm -rf -- "$tmp_dir"
        unset password password_again
        fail "密码修改前备份失败，未修改任何凭据"
    fi
    ok "凭据备份已创建: $LAST_BACKUP_PATH"
    PASSWORD_TRANSACTION=1
    trap cleanup_password_transaction EXIT
    trap abort_password_transaction INT TERM

    if printf '%s\n' "$password" | as_root "$current_binary" admin reset-password --db "$db_path" --password-stdin; then
        mutated=1
    fi
    unset password password_again
    if [ "$mutated" != "1" ]; then
        fail "管理员密码修改失败，将自动恢复旧密码"
    fi

    if ! fix_database_permissions "$db_path" \
        || ! as_root systemctl restart "$SERVICE_NAME" || ! wait_for_health 20; then
        warn "重启或健康检查失败，正在恢复旧密码..."
        fail "密码修改失败，将自动执行凭据回滚"
    fi

    PASSWORD_TRANSACTION=0
    PASSWORD_TMP_DIR=""
    PASSWORD_SNAPSHOT_DIR=""
    PASSWORD_DB_PATH=""
    as_root rm -rf -- "$tmp_dir"
    trap - EXIT INT TERM
    ok "管理员密码已修改，所有旧登录令牌已失效"
}

remove_managed_nginx_config() {
    local tmp_dir backup
    validate_nginx_config_path
    as_root test -e "$NGINX_CONFIG" || return 0
    if as_root test -L "$NGINX_CONFIG" || ! managed_nginx_marker_present "$NGINX_CONFIG"; then
        warn "Nginx 文件不是安装器管理的普通配置，已保留: $NGINX_CONFIG"
        return 0
    fi
    command -v nginx >/dev/null 2>&1 || {
        warn "找不到 nginx，无法安全验证删除操作；配置已保留"
        return 1
    }
    tmp_dir=$(mktemp -d)
    chmod 0700 "$tmp_dir"
    backup="${tmp_dir}/nginx.before"
    as_root cp -p -- "$NGINX_CONFIG" "$backup"
    as_root rm -f -- "$NGINX_CONFIG"
    if ! nginx_test_and_reload; then
        as_root cp -p -- "$backup" "$NGINX_CONFIG"
        nginx_test_and_reload >/dev/null 2>&1 || true
        as_root rm -rf -- "$tmp_dir"
        return 1
    fi
    as_root rm -rf -- "$tmp_dir"
    ok "已移除安装器管理的面板 Nginx 配置"
}

do_uninstall() {
    local remove_data="$PURGE_DATA" purge_target="" checked_target=""
    init_privilege
    validate_safe_directory "$INSTALL_DIR" "安装目录" install
    warn "即将卸载 Meridian；Nginx、Certbot、证书和备份不会删除"
    if [ "$ASSUME_YES" != "1" ]; then
        if [ "$PURGE_DATA" = "1" ]; then
            warn "已指定 --purge，数据目录将在确认卸载后删除: $DATA_DIR"
        elif [ "$UNINSTALL_KEEP_DATA" != "1" ]; then
            if ask_yes_no "是否同时删除数据目录 ${DATA_DIR}（数据库和密钥）？" 0; then
                remove_data=1
            fi
        fi
        ask_yes_no "确认卸载 Meridian？" 0 || { info "已取消"; return 0; }
    fi

    if [ "$remove_data" = 1 ]; then
        purge_target=$(validate_purge_data_directory) || fail "数据目录安全检查失败，已中止卸载"
        # Preserve a validated legacy identity before its managed service unit
        # is removed, so external-DB installs can still pass the final check.
        if [ -n "$purge_target" ]; then
            ensure_data_directory_marker "$purge_target" || fail "无法保存已确认的数据目录身份，已中止卸载"
        fi
    fi

    if is_systemd; then
        if as_root test -e "$UPDATE_ACCEPT_SERVICE_FILE" || as_root test -L "$UPDATE_ACCEPT_SERVICE_FILE"; then
            stop_and_confirm_meridian_service "$UPDATE_ACCEPT_SERVICE_NAME" \
                || fail "无法确认 Meridian 更新验收服务已停止，已中止卸载"
        fi
        stop_and_confirm_meridian_service || fail "无法确认 Meridian 已停止，已中止卸载"
        if as_root test -e "$UPDATE_SERVICE_FILE" || as_root test -L "$UPDATE_SERVICE_FILE"; then
            stop_and_confirm_meridian_service "$UPDATE_SERVICE_NAME" \
                || fail "无法确认 Meridian 更新服务已停止，已中止卸载"
        fi
    fi
    remove_managed_nginx_config || fail "Nginx 配置无法安全移除，已中止卸载"
    if is_systemd && [ -f "$SERVICE_FILE" ]; then
        as_root systemctl disable "$SERVICE_NAME" 2>/dev/null || true
        as_root rm -f -- "$SERVICE_FILE" "$UPDATE_SERVICE_FILE" "$UPDATE_ACCEPT_SERVICE_FILE"
        as_root systemctl daemon-reload
    fi
    if as_root test -d "${INSTALL_DIR}/.meridian-update-state"; then
        # The path is fixed under the validated installation directory. Refuse
        # symlinks rather than following a substituted recovery directory.
        as_root test ! -L "${INSTALL_DIR}/.meridian-update-state" \
            || fail "更新恢复状态不能是符号链接，已中止卸载"
        as_root rm -rf -- "${INSTALL_DIR}/.meridian-update-state"
    fi
    as_root rm -f -- "${INSTALL_DIR}/${BIN_NAME}" "$PREVIOUS_BIN" \
        "${INSTALL_DIR}/meridian-update-helper" "${INSTALL_DIR}/meridian-update-helper.new" \
        "${INSTALL_DIR}/${BIN_NAME}.new" "${INSTALL_DIR}/${BIN_NAME}.rollback" \
        "${INSTALL_DIR}/${AGENT_BIN_NAME}" "$PREVIOUS_AGENT_BIN" \
        "${INSTALL_DIR}/${AGENT_BIN_NAME}.new" "${INSTALL_DIR}/${AGENT_BIN_NAME}.rollback" \
        "${INSTALL_DIR}/${AGENT_BIN_AMD64_NAME}" "$PREVIOUS_AGENT_BIN_AMD64" \
        "${INSTALL_DIR}/${AGENT_BIN_AMD64_NAME}.new" "${INSTALL_DIR}/${AGENT_BIN_AMD64_NAME}.rollback" \
        "${INSTALL_DIR}/${AGENT_BIN_ARM64_NAME}" "$PREVIOUS_AGENT_BIN_ARM64" \
        "${INSTALL_DIR}/${AGENT_BIN_ARM64_NAME}.new" "${INSTALL_DIR}/${AGENT_BIN_ARM64_NAME}.rollback"

    if [ "$remove_data" = "1" ]; then
        checked_target=$(validate_purge_data_directory) || fail "数据目录安全检查失败，已中止清除"
        [ "$checked_target" = "$purge_target" ] || fail "数据目录真实路径在卸载期间发生变化，已中止清除"
        if [ -n "$purge_target" ]; then as_root rm -rf -- "$purge_target"; fi
        if id "$SERVICE_USER" >/dev/null 2>&1 && command -v userdel >/dev/null 2>&1; then
            as_root userdel "$SERVICE_USER" 2>/dev/null || true
        fi
        if getent group "$SERVICE_GROUP" >/dev/null 2>&1 && command -v groupdel >/dev/null 2>&1; then
            # Only remove the group the installer created when no other user's
            # primary GID still references it.
            service_gid=$(getent group "$SERVICE_GROUP" | cut -d: -f3)
            if [ -n "$service_gid" ] && [ -z "$(awk -F: -v gid="$service_gid" '$4==gid {print}' /etc/passwd 2>/dev/null)" ]; then
                as_root groupdel "$SERVICE_GROUP" 2>/dev/null || true
            fi
        fi
        ok "数据目录已删除；备份目录仍保留: $BACKUP_DIR"
    else
        info "数据目录已保留: $DATA_DIR"
    fi
    ok "Meridian 已卸载"
}

usage() {
    cat <<'USAGE'
Meridian 一键安装工具

用法:
  install.sh install [--domain example.com] [--email EMAIL] [--no-domain] [-y]
      首次安装最新版本；已安装时只补充或重新配置管理面板域名。
  install.sh update [-y]
      更新到最新 Release，自动备份、健康检查并在失败时回滚。
  install.sh password
      隐藏输入并修改唯一管理员密码，同时轮换 JWT 密钥。
  install.sh uninstall [-y] [--purge]
      卸载程序；默认保留数据与备份，--purge 才删除数据。
  install.sh help
      显示本帮助。

选项:
  --domain DOMAIN  仅为管理面板配置 HTTPS 域名，固定代理到 127.0.0.1:9090（或 PORT）
  --email EMAIL    Certbot 证书邮箱，可留空
  --no-domain      不配置或取消安装器管理的面板域名
  -y, --yes        非交互确认；安装未指定域名时保留现有配置，首次安装则使用 IP
  --purge          卸载时删除数据目录；不会删除备份、Nginx、Certbot 或证书

不带参数运行时进入交互式菜单，可选择安装、更新、修改密码、卸载（保留数据）或卸载并删除数据。
USAGE
}

main_menu() {
    local current choice
    current=$(get_current_version)
    printf '\n%s\n' "Meridian 一键安装工具"
    printf '  当前版本: %s\n\n' "${current:-未安装}"
    printf '  1) 安装\n'
    printf '  2) 更新到最新版\n'
    printf '  3) 修改管理员密码\n'
    printf '  4) 卸载（保留数据）\n'
    printf '  5) 卸载并删除数据\n'
    printf '  0) 退出\n\n'
    read -r -p "请选择 [0-5]: " choice
    case "$choice" in
        1) do_install ;;
        2) do_update ;;
        3) do_password ;;
        4) PURGE_DATA=0; UNINSTALL_KEEP_DATA=1; do_uninstall ;;
        5) PURGE_DATA=1; UNINSTALL_KEEP_DATA=0; do_uninstall ;;
        0) exit 0 ;;
        *) fail "无效选项" ;;
    esac
}

run_cli() {
    local action="${1:-menu}"
    [ "$#" -eq 0 ] || shift
    case "$action" in -h|--help) action="help" ;; esac

    while [ "$#" -gt 0 ]; do
        case "$1" in
            -y|--yes) ASSUME_YES=1 ;;
            --purge)
                [ "$action" = "uninstall" ] || fail "--purge 仅用于 uninstall"
                PURGE_DATA=1
                ;;
            --domain)
                [ "$action" = "install" ] || fail "--domain 仅用于 install"
                [ "$#" -ge 2 ] || fail "--domain 需要一个域名"
                [ "$DOMAIN_MODE" = "ask" ] || fail "域名选项不能重复"
                REQUESTED_DOMAIN=$(normalize_domain "$2")
                valid_domain "$REQUESTED_DOMAIN" || fail "域名格式无效"
                DOMAIN_MODE="configure"
                shift
                ;;
            --email)
                [ "$action" = "install" ] || fail "--email 仅用于 install"
                [ "$#" -ge 2 ] || fail "--email 需要一个邮箱；留空时请省略该选项"
                CERTBOT_EMAIL="$2"
                valid_certbot_email "$CERTBOT_EMAIL" || fail "证书邮箱格式无效"
                shift
                ;;
            --no-domain)
                [ "$action" = "install" ] || fail "--no-domain 仅用于 install"
                [ "$DOMAIN_MODE" = "ask" ] || fail "域名选项不能重复"
                DOMAIN_MODE="disable"
                ;;
            -h|--help) action="help" ;;
            *) fail "未知参数: $1" ;;
        esac
        shift
    done

    [ -z "$CERTBOT_EMAIL" ] || [ "$DOMAIN_MODE" = "configure" ] \
        || fail "--email 必须与 --domain 一起使用"
    case "$action" in
        install) do_install ;;
        update) do_update ;;
        password) do_password ;;
        uninstall) do_uninstall ;;
        help) usage ;;
        menu) main_menu ;;
        *) fail "未知操作: $action（仅支持 install、update、password、uninstall、help）" ;;
    esac
}

if [[ "${BASH_SOURCE[0]-}" == "$0" || -z "${BASH_SOURCE[0]-}" ]]; then
    # curl | bash consumes standard input while Bash reads the script. Keep the
    # complete interactive flow attached to the controlling terminal instead.
    if [ ! -t 0 ] && { : </dev/tty; } 2>/dev/null; then
        run_cli "$@" </dev/tty
    else
        run_cli "$@"
    fi
fi
