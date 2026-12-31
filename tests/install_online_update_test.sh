#!/usr/bin/env bash
# shellcheck disable=SC2317,SC2329
set -euo pipefail

repo_root=$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)
test_root=$(mktemp -d)
trap 'rm -rf -- "$test_root"' EXIT

# Run the complete generated privileged helper. Only external downloads,
# service-manager state, and root ownership are synthetic; its transaction,
# checksum checks, health decisions, and filesystem operations are unchanged.
helper="$test_root/meridian-update-helper"
awk '
    /^UPDATEHELPER$/ { copy=0 }
    copy { print }
    /<<\x27UPDATEHELPER\x27/ { copy=1 }
' "$repo_root/install.sh" > "$helper"
[ -s "$helper" ] || { echo 'FAIL: installer helper could not be extracted' >&2; exit 1; }
bash -n "$helper"
mock_env="$test_root/mock-env.sh"
cat > "$mock_env" <<'MOCKS'
curl() {
    local output='' argument url='' safety="$*"
    while [ "$#" -gt 0 ]; do
        argument=$1
        shift
        case "$argument" in
            -o|--output) output=$1; shift ;;
            http://*|https://*) url=$argument ;;
        esac
    done
    if [[ "$url" == */api/auth/check ]]; then
        if [[ "$url" == https://panel.example.test:* ]]; then
            [[ "$safety" == *'--resolve panel.example.test:9090:192.0.2.4'* ]] || return 91
        else
            [[ "$url" == http://127.0.0.1:* || "$url" == https://127.0.0.1:* \
                || "$url" == 'http://[::1]:'* || "$url" == 'https://[::1]:'* ]] || return 91
        fi
        [[ "$safety" == *"--noproxy *"* && "$safety" == *'--max-time 2'* \
            && "$safety" != *--location* && "$safety" != *-fsSL* ]] || return 92
        printf 'probe %s\n' "$url" >> "$mock_case/events"
        case "$mock_health" in
            healthy) printf '200' ;;
            redirect) printf '302' ;;
            changed-pid) printf '%s\n' "$(( $(command cat "$mock_case/pid") + 1 ))" > "$mock_case/pid"; printf '200' ;;
            changed-exe) printf 'other\n' > "$mock_case/running"; printf '200' ;;
            *) return 22 ;;
        esac
        return
    fi
    [ -n "$output" ] || return 93
    printf 'download %s\n' "$url" >> "$mock_case/events"
    case "$url" in
        https://api.github.com/repos/chanhui800/Meridian/releases/latest)
            printf '{"tag_name":"%s"}\n' "$mock_latest" > "$output"
            ;;
        https://github.com/chanhui800/Meridian/releases/download/v9.9.9/SHA256SUMS)
            if [ "$mock_checksum" = corrupt ]; then
                printf '%064d  meridian-linux-amd64\n' 0 > "$output"
            else
                printf '%s  meridian-linux-amd64\n' \
                    "$(command sha256sum "$mock_case/release" | cut -d ' ' -f 1)" > "$output"
            fi
            ;;
        https://github.com/chanhui800/Meridian/releases/download/v9.9.9/meridian-linux-amd64)
            command cp -- "$mock_case/release" "$output"
            ;;
        *) return 94 ;;
    esac
}
ip() { printf '3: eth0 inet 192.0.2.4/24 scope global eth0\n'; }
systemctl() {
    printf 'systemctl %s\n' "$*" >> "$mock_case/events"
    case "$1" in
        show)
            if [ "${3:-}" = --property=MainPID ] && [ "${4:-}" = --value ]; then
                command cat "$mock_case/pid"
            else
                printf 'ActiveState=%s\nMainPID=%s\nControlPID=%s\n' \
                    "$(command cat "$mock_case/active")" \
                    "$(command cat "$mock_case/pid")" "$mock_control_pid"
            fi
            ;;
        is-active) [ "$(command cat "$mock_case/active")" = active ] ;;
        --no-block)
            if [ "${2:-}" = start ]; then [ "${3:-}" = meridian.service ]; return; fi
            [ "${2:-}" = stop ] || return 95
            [ "$mock_stop" = success ] || return 1
            printf 'inactive\n' > "$mock_case/active"
            printf '0\n' > "$mock_case/pid"
            ;;
        reset-failed) return 0 ;;
        *) return 95 ;;
    esac
}
sha256sum() {
    case "${1:-}" in
        /proc/*/exe)
            if [ "$mock_running" = target ] && [ "$(command cat "$mock_case/running")" = target ]; then
                printf '%s  %s\n' "$(command sha256sum "$mock_case/release" | cut -d ' ' -f 1)" "$1"
            else
                printf '%064d  %s\n' 0 "$1"
            fi
            ;;
        *) command sha256sum "$@" ;;
    esac
}
stat() {
    case "$*" in
        '-c %u .') printf '%s\n' "$mock_staging_owner" ;;
        "-c %u:%a $mock_case/bin/.meridian-update-state") printf '%s\n' "$mock_state_owner_mode" ;;
        *) command stat "$@" ;;
    esac
}
id() {
    if [ "$*" = '-u meridian-test' ]; then printf '1234\n'; else command id "$@"; fi
}
uname() {
    if [ "$*" = -m ]; then printf 'x86_64\n'; else command uname "$@"; fi
}
sleep() { printf 'sleep %s\n' "$*" >> "$mock_case/events"; }
mv() {
    if [ "$mock_publish" = fail ] && [ "${!#}" = "$mock_case/bin/.meridian-update-state" ]; then
        return 1
    fi
    if [ "$mock_swap" = fail ] && [ "${!#}" = "$mock_case/bin/meridian" ] \
        && [[ "$*" == *'/.meridian-update.'*'/meridian '* ]]; then
        return 1
    fi
    command mv "$@"
}
MOCKS

fail() { printf 'FAIL: %s\n' "$*" >&2; exit 1; }
assert_old() { cmp -s "$mock_case/old" "$mock_case/bin/meridian" || fail "$1 did not preserve/restore the previous executable"; }
assert_target() { cmp -s "$mock_case/release" "$mock_case/bin/meridian" || fail "$1 did not install the verified release"; }
assert_no_execution() { [ ! -e "$mock_case/executed" ] || fail 'a release or service-staged executable ran inside the root helper'; }
assert_state() {
    [ -d "$mock_case/bin/.meridian-update-state" ] || fail 'root recovery state was not retained'
    cmp -s "$mock_case/old" "$mock_case/bin/.meridian-update-state/previous" || fail 'root recovery backup differs from the previous executable'
    [ "$(cat "$mock_case/bin/.meridian-update-state/target.sha256")" = "$(sha256sum "$mock_case/release" | cut -d ' ' -f 1)" ] \
        || fail 'root recovery state has the wrong expected digest'
}
assert_no_state() { [ ! -e "$mock_case/bin/.meridian-update-state" ] || fail 'completed transaction retained recovery state'; }
assert_restart() {
    grep -Fqx 'systemctl --no-block start meridian.service' "$mock_case/events" || fail 'recovery did not request a nonblocking restart'
    if grep -Fqx 'systemctl start meridian.service' "$mock_case/events"; then fail 'recovery waited synchronously on its dependent unit'; fi
}
reset_case() {
    mock_case="$test_root/$1"
    mkdir -p "$mock_case/bin" "$mock_case/data/update"
    # The historical executable deliberately has no health-check/update flags.
    printf '#!/bin/sh\nexit 73\n' > "$mock_case/old"
    printf '#!/bin/sh\nprintf "release ran\\n" >> "%s/executed"\nexit 74\n' "$mock_case" > "$mock_case/release"
    printf '#!/bin/sh\nprintf "staging ran\\n" >> "%s/executed"\nexit 75\n' "$mock_case" > "$mock_case/data/update/meridian.new"
    chmod 0755 "$mock_case/old" "$mock_case/release" "$mock_case/data/update/meridian.new"
    cp "$mock_case/old" "$mock_case/bin/meridian"
    printf '{"version":"v9.9.9"}\n' > "$mock_case/data/update/pending.json"
    printf 'DB_PATH=%s/data/meridian.db\n' "$mock_case" > "$mock_case/data/.env"
    printf '9090\n' > "$mock_case/data/panel-port"
    printf '424242\n' > "$mock_case/pid"
    printf 'active\n' > "$mock_case/active"
    printf 'target\n' > "$mock_case/running"
    : > "$mock_case/events"
    export mock_case mock_health=healthy mock_running=target mock_stop=success mock_checksum=valid
    export mock_latest=v9.9.9 mock_staging_owner=1234 mock_state_owner_mode=0:700 mock_swap=success mock_publish=success mock_control_pid=0
}
run_helper() {
    local helper_status=0
    BASH_ENV="$mock_env" bash --noprofile --norc "$helper" "$@" \
        "$mock_case/data" "$mock_case/bin/meridian" meridian-test meridian.service \
        > "$mock_case/output" 2>&1 || helper_status=$?
    assert_no_execution
    return "$helper_status"
}

reset_case no-request
rm -f "$mock_case/data/update/pending.json"
run_helper
assert_old 'restart without an update request'
assert_no_state
[ ! -s "$mock_case/events" ] || fail 'ordinary restart made an update download or service call'
echo 'PASS: old official binaries restart without updater flags or a request'

reset_case verified-apply
run_helper
assert_target 'verified apply'
assert_state
cmp -s "$mock_case/old" "$mock_case/bin/meridian.previous" || fail 'previous executable backup was not preserved'
if [ -e "$mock_case/data/update/pending.json" ] || [ -e "$mock_case/data/update/meridian.new" ]; then
  fail 'applied request was not cleared'
fi
[ ! -e "$mock_case/executed" ] || fail 'apply executed an untrusted binary'
echo 'PASS: apply independently downloads and verifies a release without executing staged bytes'

run_helper --accept
assert_target 'healthy acceptance'
assert_no_state
[ "$(grep -c '^probe ' "$mock_case/events")" -eq 2 ] || fail 'acceptance did not require two healthy probes'
grep -Fqx 'sleep 1' "$mock_case/events" || fail 'acceptance did not separate healthy probes'
if grep -Fq 'systemctl --no-block stop ' "$mock_case/events"; then fail 'healthy acceptance stopped the controller'; fi
echo 'PASS: the expected running executable and two local HTTP successes accept the update'

reset_case named-panel
run_helper
printf '192.0.2.4\npanel.example.test\n' > "$mock_case/data/panel-health"
run_helper --accept
assert_target 'named listener acceptance'
assert_no_state
[ "$(grep -c '^probe https://panel.example.test:9090/api/auth/check' "$mock_case/events")" -eq 2 ] || fail 'named listener did not use its effective domain'
echo 'PASS: effective panel host is pinned to the configured local interface'

for bad_domain in 2852039166 0xa9fea9fe 169.254.43518 169.254.169.254. localhost; do
    reset_case "bad-health-domain-$bad_domain"
    run_helper
    printf '192.0.2.4\n%s\n' "$bad_domain" > "$mock_case/data/panel-health"
    run_helper --accept
    assert_old "rejected forged panel-health domain $bad_domain"
    assert_no_state
    assert_restart
    if grep -Eq '^probe ' "$mock_case/events"; then
        fail "helper issued curl probe for non-FQDN panel-health domain $bad_domain"
    fi
done
echo 'PASS: update helper rejects numeric/IPv4/non-FQDN panel-health domains'

reset_case corrupt-checksum
mock_checksum=corrupt
run_helper
assert_old 'corrupt release'
assert_no_state
[ -e "$mock_case/data/update/pending.json" ] || fail 'transient download failure discarded the retryable request'
echo 'PASS: a corrupt official download leaves the running release available'

reset_case nonlatest-request
mock_latest=v9.9.10
run_helper
assert_old 'nonlatest request'
assert_no_state
echo 'PASS: a service request cannot select a release other than official latest'

reset_case substituted-backup
printf 'unrelated file\n' > "$mock_case/unrelated"
ln "$mock_case/unrelated" "$mock_case/bin/meridian.previous"
run_helper
assert_target 'substituted backup'
assert_state
[ "$(cat "$mock_case/unrelated")" = 'unrelated file' ] || fail 'backup publication modified a substituted hard-link target'
cmp -s "$mock_case/old" "$mock_case/bin/meridian.previous" || fail 'backup publication did not replace a substituted hard link'
echo 'PASS: previous-backup publication replaces a hard link without modifying the unrelated file'

reset_case invalid-request
printf '{"version":"../../untrusted"}\n' > "$mock_case/data/update/pending.json"
run_helper
assert_old 'invalid request'
assert_no_state
if [ -e "$mock_case/data/update/pending.json" ] || [ -e "$mock_case/data/update/meridian.new" ]; then
  fail 'invalid request was not cleared'
fi
echo 'PASS: invalid versions are cleared without execution or download'

reset_case untrusted-staging
mock_staging_owner=1001
run_helper
assert_old 'untrusted staging'
assert_no_state
[ ! -s "$mock_case/events" ] || fail 'an untrusted staging directory triggered a download'
echo 'PASS: staging not owned by the managed service account is refused'

reset_case quoted-db
printf "DB_PATH='%s/data/meridian.db'\n" "$mock_case" > "$mock_case/data/.env"
# Deliberately literal shell syntax must remain inert in an environment value.
# shellcheck disable=SC2016
printf 'UNUSED=$(touch "%s/executed")\n' "$mock_case" >> "$mock_case/data/.env"
run_helper
run_helper --accept
assert_target 'quoted DB path acceptance'
assert_no_state
echo 'PASS: quoted database paths locate the panel port without executing environment content'

for failure in unavailable wrong-process changed-pid changed-exe redirect; do
    reset_case "health-$failure"
    run_helper
    case "$failure" in
        unavailable) mock_health=failed ;;
        wrong-process) mock_running=other ;;
        changed-pid) mock_health=changed-pid ;;
        changed-exe) mock_health=changed-exe ;;
        redirect) mock_health=redirect ;;
    esac
    run_helper --accept
    assert_old "$failure health"
    assert_no_state
    assert_restart
    echo "PASS: $failure health restores the previous release after a confirmed stop"
done

reset_case failed-start
run_helper
printf 'failed\n' > "$mock_case/active"
printf '0\n' > "$mock_case/pid"
run_helper --accept
assert_old 'failed startup'
assert_no_state
assert_restart
echo 'PASS: a release that fails startup is recovered by the independent worker'

for failure in live-main live-control; do
    reset_case "$failure"
    run_helper
    mock_health=failed
    mock_stop=fail
    if [ "$failure" = live-control ]; then
        printf 'failed\n' > "$mock_case/active"
        printf '0\n' > "$mock_case/pid"
        mock_control_pid=424244
    fi
    if run_helper --accept; then fail "$failure was treated as a confirmed stop"; fi
    assert_target "$failure recovery refusal"
    assert_state
    if grep -Fq 'systemctl --no-block start ' "$mock_case/events"; then fail 'recovery restarted without a confirmed stop'; fi
    echo "PASS: $failure retains the installed executable and root recovery state"
done

reset_case cancel
run_helper
if run_helper --cancel; then fail 'cancellation restored over an active service'; fi
assert_target 'active cancellation refusal'
assert_state
printf 'inactive\n' > "$mock_case/active"
printf '0\n' > "$mock_case/pid"
run_helper --cancel
assert_old 'stopped cancellation'
assert_no_state
echo 'PASS: manual cancellation restores only after all controller processes stop'

reset_case pending-transaction
run_helper
printf '{"version":"v9.9.9"}\n' > "$mock_case/data/update/pending.json"
: > "$mock_case/events"
run_helper
assert_target 'pending transaction'
assert_state
[ ! -s "$mock_case/events" ] || fail 'an unaccepted transaction was reapplied'
echo 'PASS: an existing root transaction suppresses reapplication until accepted or recovered'

reset_case untrusted-state
run_helper
mock_state_owner_mode=1000:777
if run_helper --accept; then fail 'untrusted root-state ownership was accepted'; fi
assert_target 'untrusted-state refusal'
[ -d "$mock_case/bin/.meridian-update-state" ] || fail 'untrusted state was destructively cleared'
echo 'PASS: untrusted recovery state cannot be accepted or restored'

reset_case failed-publication
mock_publish=fail
run_helper
assert_old 'failed root-state publication'
assert_no_state
[ ! -e "$mock_case/data/update/pending.json" ] || fail 'failed state publication retained a self-retrying request'
: > "$mock_case/events"
run_helper
[ ! -s "$mock_case/events" ] || fail 'failed state publication retried itself during the next start'
echo 'PASS: failed root-state publication leaves the previous release and consumes the verified request'

reset_case failed-swap
mock_swap=fail
run_helper
assert_old 'failed atomic install'
assert_state
[ ! -e "$mock_case/data/update/pending.json" ] || fail 'an interrupted swap left a self-retrying request'
mock_swap=success
mock_running=other
run_helper --accept
assert_old 'failed-swap recovery'
assert_no_state
assert_restart
echo 'PASS: interrupted publication retains enough root state to recover the previous release'

echo 'Native online update helper tests passed'
