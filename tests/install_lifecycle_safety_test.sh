#!/usr/bin/env bash
# shellcheck disable=SC2034,SC2317,SC2329
set -euo pipefail

REPO_ROOT=$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)
# shellcheck disable=SC1091
source "${REPO_ROOT}/install.sh"

# Run the real public installer operations with an entirely virtual filesystem
# and service manager. No product deletion, rename, privileged command or host
# service call can escape as_root, even when a failure path exits the shell.
init_privilege() { ROOT_PREFIX=(); }
is_systemd() { return 0; }
need_cmd() { :; }
id() { return 1; }
getent() { return 1; }
mktemp() {
  [ "${audit_mktemp_mode:-normal}" != failure ] || return 1
  printf '/srv/meridian-lifecycle-test-work\n'
}
chmod() { :; }
remove_managed_nginx_config() { printf 'TRACE remove-nginx\n'; }
validate_existing_secret_configuration() { return 0; }
validate_data_directory_for_install() { validate_data_dir; }
migrate_managed_nginx_redaction() { return 0; }
prepare_data_and_config() { return 0; }
migrate_update_systemd_service() {
  printf 'TRACE service-migration\n'
  case "${audit_migration_mode:-normal}" in
    failure|terminate)
      UPDATE_SERVICE_CHANGED=1
      if [ "$audit_migration_mode" = terminate ]; then kill -TERM "$BASHPID"; fi
      return 1
      ;;
  esac
}
restore_update_systemd_service() {
  if [ "$UPDATE_SERVICE_CHANGED" = 1 ]; then
    printf 'TRACE service-restore\n'
    [ "${audit_restore_blocked:-0}" = 0 ] || return 1
    UPDATE_SERVICE_CHANGED=0
  fi
  return 0
}
fix_database_permissions() { return 0; }
get_current_version() { printf '%s\n' "${audit_version:-v1.11.9}"; }
resolve_latest_version() { printf 'v1.11.10\n'; }
download_release_binary() { DOWNLOADED_BINARY=/srv/synthetic-new-binary; }
read_env_value() {
  if [ "$1" = DB_PATH ]; then printf '%s/meridian.db\n' "$DATA_DIR"; else printf '9090\n'; fi
}
service_is_active() { [ "$audit_state" = active ]; }
create_backup_archive() {
  [ "$audit_state" = inactive ] || return 1
  [ "$audit_update_state" = inactive ] || return 1
  [ "$audit_accept_state" = inactive ] || return 1
  LAST_BACKUP_PATH=/srv/synthetic-backup.tar.gz
  printf 'TRACE backup-inactive\n'
}
wait_for_health() {
  audit_health_calls=$((audit_health_calls + 1))
  if [ "$audit_health_calls" = 1 ]; then
    printf 'TRACE health-failed state=%s\n' "$audit_state"
    return 1
  fi
  return 0
}

function [ {
  if builtin [ "$#" = 4 ] && builtin [ "$1" = '!' ] && builtin [ "$2" = -f ] && builtin [ "$3" = "$SERVICE_FILE" ]; then return 1; fi
  if builtin [ "$#" = 3 ]; then
    case "$1:$2" in
      "-f:$SERVICE_FILE"|"-f:$PREVIOUS_BIN"|"-x:$INSTALL_DIR/$BIN_NAME"|-d:/srv/meridian-lifecycle-test-work|-d:/srv/meridian-lifecycle-test-work/data-snapshot) return 0 ;;
    esac
  fi
  builtin [ "$@"
}

reset_audit() {
  DATA_DIR=/srv/meridian-lifecycle-test-data
  audit_state=active; audit_main_pid=123; audit_control_pid=0
  audit_stop_mode=normal; audit_show_mode=normal
  audit_stop_calls=0; audit_health_calls=0; audit_started_new=0
  audit_block_rollback=0; audit_stop_with_live_pid=0
  audit_update_state=inactive; audit_update_stop_blocked=0
  audit_update_block_on_restart=0; audit_version=v1.11.9
  audit_accept_present=0; audit_accept_state=inactive; audit_accept_stop_blocked=0
  audit_root_update_state_present=0
  audit_mktemp_mode=normal; audit_migration_mode=normal
  audit_restore_blocked=0; audit_trace_recovery=0; audit_trace_stop=0
  audit_fail_first_restart=0; audit_restart_calls=0
  ASSUME_YES=1; PURGE_DATA=1; UNINSTALL_KEEP_DATA=0
  UPDATE_TRANSACTION=0; UPDATE_TMP_DIR=''; UPDATE_SNAPSHOT_DIR=''
  UPDATE_SNAPSHOT_RESTORED=0; UPDATE_BINARY_CHANGED=0; UPDATE_AGENT_CHANGED=0
  UPDATE_SERVICE_CHANGED=0; UPDATE_SERVICE_SNAPSHOT=''; UPDATE_WAS_ACTIVE=0
}

as_root() {
  local operation="$1" target source
  shift; target="${!#}"
  case "$operation" in
    test)
      if [ "$target" = "${INSTALL_DIR}/.meridian-update-state" ]; then [ "$audit_root_update_state_present" = 1 ]; return; fi
      if [ "$target" = "$UPDATE_ACCEPT_SERVICE_FILE" ]; then [ "$audit_accept_present" = 1 ]; return; fi
      case "$1" in -L) return 1 ;; -f|-d|-e) return 0 ;; *) return 99 ;; esac
      ;;
    bash)
      if [ "${5:-}" = meridian-cancel-update ]; then
        [ "$audit_state" = inactive ] && [ "$audit_update_state" = inactive ] || return 1
        printf 'TRACE cancel-pending-update\n'
      else printf '%s\n' "$target"
      fi
      ;;
    stat) printf '0:600\n' ;;
    cat) printf '%s\n' "$DATA_DIRECTORY_SIGNATURE" ;;
    find) return 0 ;;
    systemctl)
      if [ "${2:-}" = "$UPDATE_ACCEPT_SERVICE_NAME" ]; then
        case "$1" in
          stop)
            printf 'TRACE accept-stop\n'
            [ "$audit_accept_stop_blocked" = 0 ] || return 1
            audit_accept_state=inactive
            ;;
          show)
            if [ "$audit_accept_state" = inactive ]; then
              printf 'ActiveState=inactive\nMainPID=0\nControlPID=0\n'
            else
              printf 'ActiveState=activating\nMainPID=457\nControlPID=0\n'
            fi
            ;;
        esac
        return 0
      fi
      if [ "${2:-}" = "$UPDATE_SERVICE_NAME" ]; then
        case "$1" in
          stop)
            [ "$audit_update_stop_blocked" = 0 ] || return 1
            audit_update_state=inactive
            ;;
          show)
            if [ "$audit_update_state" = inactive ]; then
              printf 'ActiveState=inactive\nMainPID=0\nControlPID=0\n'
            else
              printf 'ActiveState=activating\nMainPID=456\nControlPID=0\n'
            fi
            ;;
        esac
        return 0
      fi
      case "$1" in
        stop)
          audit_stop_calls=$((audit_stop_calls + 1))
          if [ "$audit_trace_stop" = 1 ]; then printf 'TRACE stop-observed\n' >&3; fi
          printf 'TRACE stop state=%s\n' "$audit_state"
          if [ "$audit_block_rollback" = 1 ] && [ "$audit_started_new" = 1 ]; then return 1; fi
          case "$audit_stop_mode" in
            refused) return 1 ;;
            false-success) return 0 ;;
            failed-dead) audit_state=failed; audit_main_pid=0; return 1 ;;
            *) audit_state=inactive; audit_main_pid=0 ;;
          esac
          if [ "$audit_stop_with_live_pid" = 1 ]; then audit_main_pid=456; fi
          ;;
        show)
          [ "$audit_show_mode" != error ] || return 1
          if [ "$audit_show_mode" = malformed ]; then printf 'ActiveState=inactive\nMainPID=unknown\nControlPID=0\n'
          elif [ "$audit_show_mode" = missing ]; then printf 'ActiveState=inactive\nMainPID=0\n'
          else printf 'ActiveState=%s\nMainPID=%s\nControlPID=%s\n' "$audit_state" "$audit_main_pid" "$audit_control_pid"
          fi
          ;;
        restart|start)
          audit_restart_calls=$((audit_restart_calls + 1))
          audit_started_new=1; audit_state=active; audit_main_pid=789
          if [ "$audit_trace_recovery" = 1 ]; then printf 'TRACE recovery-restart\n' >&3; fi
          if [ "$audit_update_block_on_restart" = 1 ]; then
            audit_update_state=activating; audit_update_stop_blocked=1
          fi
          if [ "$audit_fail_first_restart" = 1 ] && [ "$audit_restart_calls" = 1 ]; then
            printf 'TRACE restart-failed\n'
            return 1
          fi
          printf 'TRACE restart-active\n'
          ;;
        *) return 0 ;;
      esac
      ;;
    install|cp|chown|chmod) return 0 ;;
    "${INSTALL_DIR}/meridian-update-helper")
      [ "${1:-}" = --cancel ] && [ "$audit_state" = inactive ] \
        && [ "$audit_update_state" = inactive ] && [ "$audit_accept_state" = inactive ] || return 1
      audit_root_update_state_present=0
      printf 'TRACE cancel-root-transaction\n'
      ;;
    mv)
      local -a arguments=("$@")
      source="${arguments[${#arguments[@]}-2]}"
      if [ "$source" = "$DATA_DIR" ] || [[ "$source" = */.meridian-lifecycle-test-data.restore.* ]]; then
        printf 'TRACE data-swap state=%s pid=%s control=%s\n' "$audit_state" "$audit_main_pid" "$audit_control_pid"
      elif [[ "$target" = "$INSTALL_DIR"/* ]]; then printf 'TRACE binary-replacement\n'
      fi
      ;;
    rm)
      if [ "$target" = /srv/meridian-lifecycle-test-work ]; then printf 'TRACE temporary-cleanup\n'
      elif [ "$target" = "$DATA_DIR" ] || [[ "$target" = */.meridian-lifecycle-test-data.pre-restore.* ]]; then
        printf 'TRACE data-delete state=%s pid=%s control=%s\n' "$audit_state" "$audit_main_pid" "$audit_control_pid"
      elif [[ "$*" = *"$INSTALL_DIR/$BIN_NAME"* ]] || [ "$target" = "$SERVICE_FILE" ]; then printf 'TRACE product-delete\n'
      fi
      ;;
    *) printf 'BLOCKED unexpected privileged command: %s\n' "$operation" >&2; return 99 ;;
  esac
}

fail_test() { printf 'FAIL: %s\n' "$*" >&2; exit 1; }
assert_absent() { if [[ "$1" = *"$2"* ]]; then fail_test "$3"; fi; }

reset_audit
set +e
audit_output=$( (set -e; do_update) 2>&1 )
audit_status=$?
set -e
[ "$audit_status" != 0 ] || fail_test 'failed health check did not fail the update'
[[ "$audit_output" = *'TRACE backup-inactive'* ]] || fail_test 'update did not take its initial backup while inactive'
[[ "$audit_output" = *'TRACE data-swap state=inactive pid=0 control=0'* ]] || fail_test 'rollback did not confirm an inactive process before the data swap'
assert_absent "$audit_output" 'TRACE data-swap state=active' 'health failure restored data while the new process was still active'
assert_absent "$audit_output" 'TRACE data-delete state=active' 'health failure deleted live process data'
restart_count=$(printf '%s\n' "$audit_output" | grep -Fc 'TRACE restart-active')
[ "$restart_count" = 2 ] || fail_test "verified rollback triggered redundant EXIT-trap restarts (expected 2, got $restart_count)"
printf 'PASS update health failure stops and confirms the process before rollback without redundant EXIT restart\n'

reset_audit; audit_fail_first_restart=1
set +e
audit_output=$( (
  wait_for_health() { printf 'TRACE health-verified\n'; return 0; }
  set -e
  do_update
) 2>&1 )
audit_status=$?
set -e
[ "$audit_status" != 0 ] || fail_test 'failed initial systemctl restart did not fail the update'
[[ "$audit_output" = *'TRACE restart-failed'*'TRACE data-swap state=inactive pid=0 control=0'*'TRACE restart-active'*'TRACE health-verified'* ]] \
  || fail_test 'failed initial systemctl restart bypassed the verified rollback block'
restart_count=$(printf '%s\n' "$audit_output" | grep -Fc 'TRACE restart-active')
[ "$restart_count" = 1 ] || fail_test "failed initial restart triggered extra EXIT-trap restarts (expected 1, got $restart_count)"
printf 'PASS failed initial systemctl restart runs verified rollback and clears transaction\n'

reset_audit; audit_block_rollback=1
set +e
audit_output=$( (set -e; do_update) 2>&1 )
audit_status=$?
set -e
[ "$audit_status" != 0 ] || fail_test 'blocked rollback unexpectedly succeeded'
assert_absent "$audit_output" 'TRACE data-swap' 'blocked rollback changed live data'
assert_absent "$audit_output" 'TRACE data-delete' 'blocked rollback deleted live data'
assert_absent "$audit_output" 'TRACE temporary-cleanup' 'blocked rollback deleted the preserved recovery snapshot'
printf 'PASS failed stop preserves live data and the update snapshot\n'

reset_audit; audit_started_new=1; audit_block_rollback=1
set +e
audit_output=$( (
  UPDATE_TRANSACTION=1; UPDATE_BINARY_CHANGED=1
  UPDATE_TMP_DIR=/srv/meridian-lifecycle-test-work
  UPDATE_SNAPSHOT_DIR=/srv/meridian-lifecycle-test-work/data-snapshot
  false
  cleanup_update_transaction
) 2>&1 )
audit_status=$?
set -e
[ "$audit_status" != 0 ] || fail_test 'EXIT rollback lost its failure status'
assert_absent "$audit_output" 'TRACE binary-replacement' 'EXIT rollback replaced binaries before a successful stop'
assert_absent "$audit_output" 'TRACE data-swap' 'EXIT rollback changed live data after stop failed'
assert_absent "$audit_output" 'TRACE temporary-cleanup' 'EXIT rollback removed the recovery snapshot after stop failed'
printf 'PASS EXIT rollback also preserves files when stopping cannot be confirmed\n'

for audit_case in controller agent data; do
  reset_audit; audit_trace_recovery=1
  set +e
  audit_output=$( (
    UPDATE_TRANSACTION=1; UPDATE_WAS_ACTIVE=1
    UPDATE_TMP_DIR=/srv/meridian-lifecycle-test-work
    case "$audit_case" in
      controller)
        UPDATE_BINARY_CHANGED=1
        restore_previous_binary() { printf 'TRACE restore-failed\n'; return 1; }
        ;;
      agent)
        UPDATE_AGENT_CHANGED=1
        restore_previous_agent_binary() { printf 'TRACE restore-failed\n'; return 1; }
        ;;
      data)
        UPDATE_SNAPSHOT_DIR=/srv/meridian-lifecycle-test-work/data-snapshot
        restore_update_snapshot() { printf 'TRACE restore-failed\n'; return 1; }
        ;;
    esac
    false
    cleanup_update_transaction
  ) 3>&1 2>&1 )
  audit_status=$?
  set -e
  [ "$audit_status" != 0 ] || fail_test "$audit_case restore failure lost the transaction failure status"
  [[ "$audit_output" = *'TRACE restore-failed'* ]] || fail_test "$audit_case restore failure was not exercised"
  assert_absent "$audit_output" 'TRACE recovery-restart' "$audit_case restore failure restarted a partially restored installation"
  assert_absent "$audit_output" 'TRACE temporary-cleanup' "$audit_case restore failure deleted the retained recovery snapshot"
  printf 'PASS EXIT rollback retains snapshots and leaves the controller stopped when %s restoration fails\n' "$audit_case"
done

reset_audit; audit_trace_recovery=1
set +e
audit_output=$( (
  restore_update_snapshot() { printf 'TRACE restore-failed\n'; return 1; }
  set -e
  do_update
) 3>&1 2>&1 )
audit_status=$?
set -e
[ "$audit_status" != 0 ] || fail_test 'health rollback ignored a persistent data restore failure'
[[ "$audit_output" = *'TRACE health-failed'*'TRACE restore-failed'* ]] \
  || fail_test 'health rollback did not exercise the failed data restore'
audit_after_health_failure=${audit_output#*TRACE health-failed}
assert_absent "$audit_after_health_failure" 'TRACE recovery-restart' 'health rollback restarted after failed data restoration'
assert_absent "$audit_output" 'TRACE temporary-cleanup' 'health rollback deleted snapshots after failed data restoration'
printf 'PASS health rollback leaves the controller stopped and retains snapshots after failed data restoration\n'

reset_audit; audit_version=v1.11.10; audit_mktemp_mode=failure; audit_trace_stop=1
set +e
audit_output=$( (set -e; do_update) 3>&1 2>&1 )
audit_status=$?
set -e
[ "$audit_status" != 0 ] || fail_test 'same-version migration accepted a failed temporary directory'
assert_absent "$audit_output" 'TRACE stop-observed' 'same-version migration stopped the panel before preparing a temporary directory'
assert_absent "$audit_output" 'TRACE service-migration' 'same-version migration ran without a temporary directory'
printf 'PASS same-version migration prepares its temporary directory before stopping the panel\n'

for audit_case in failure terminate; do
  for audit_prior_state in active inactive; do
    reset_audit; audit_version=v1.11.10; audit_migration_mode="$audit_case"
    audit_state="$audit_prior_state"; audit_trace_recovery=1
    if [ "$audit_prior_state" = inactive ]; then audit_main_pid=0; fi
    set +e
    audit_output=$( (set -e; do_update) 3>&1 2>&1 )
    audit_status=$?
    set -e
    [ "$audit_status" != 0 ] || fail_test "same-version migration accepted $audit_case"
    [[ "$audit_output" = *'TRACE service-restore'* ]] || fail_test "same-version $audit_case did not restore service configuration"
    [[ "$audit_output" = *'TRACE temporary-cleanup'* ]] || fail_test "same-version $audit_case did not clean restored snapshots"
    if [ "$audit_prior_state" = active ]; then
      [[ "$audit_output" = *'TRACE service-restore'*'TRACE recovery-restart'* ]] || fail_test "same-version $audit_case did not restart the previously active panel after restoring configuration"
    else
      assert_absent "$audit_output" 'TRACE recovery-restart' "same-version $audit_case started a previously stopped panel"
    fi
    assert_absent "$audit_output" 'TRACE binary-replacement' "same-version $audit_case replaced an unchanged binary"
    assert_absent "$audit_output" 'TRACE data-swap' "same-version $audit_case restored unchanged data"
    printf 'PASS same-version migration %s restores a previously %s panel\n' "$audit_case" "$audit_prior_state"
  done
done

reset_audit; audit_version=v1.11.10; audit_migration_mode=failure
audit_restore_blocked=1; audit_trace_recovery=1
set +e
audit_output=$( (set -e; do_update) 3>&1 2>&1 )
audit_status=$?
set -e
[ "$audit_status" != 0 ] || fail_test 'same-version migration ignored a failed service restore'
[[ "$audit_output" = *'TRACE service-restore'* ]] || fail_test 'same-version migration did not attempt service restore'
assert_absent "$audit_output" 'TRACE recovery-restart' 'failed service restore restarted an unconfirmed configuration'
assert_absent "$audit_output" 'TRACE temporary-cleanup' 'failed service restore deleted recovery snapshots'
printf 'PASS same-version migration preserves snapshots when service restoration fails\n'

for audit_case in update same-version-migration; do
  reset_audit; audit_update_state=activating; audit_update_stop_blocked=1
  if [ "$audit_case" = same-version-migration ]; then audit_version=v1.11.10; fi
  set +e
  audit_output=$( (set -e; do_update) 2>&1 )
  audit_status=$?
  set -e
  [ "$audit_status" != 0 ] || fail_test "$audit_case accepted a live updater"
  assert_absent "$audit_output" 'TRACE backup-inactive' "$audit_case backed up during an active update"
  assert_absent "$audit_output" 'TRACE binary-replacement' "$audit_case replaced a binary during an active update"
  assert_absent "$audit_output" 'TRACE service-migration' "$audit_case replaced an active updater helper"
  assert_absent "$audit_output" 'TRACE cancel-pending-update' "$audit_case removed pending files during an active update"
  printf 'PASS %s refuses an unconfirmed live updater\n' "$audit_case"
done

for audit_case in update same-version-migration; do
  reset_audit; audit_update_block_on_restart=1
  if [ "$audit_case" = same-version-migration ]; then audit_version=v1.11.10; fi
  set +e
  audit_output=$( (set -e; do_update) 2>&1 )
  audit_status=$?
  set -e
  [ "$audit_status" != 0 ] || fail_test "$audit_case health rollback accepted a live updater"
  assert_absent "$audit_output" 'TRACE data-swap' "$audit_case health rollback replaced data while the updater remained active"
  assert_absent "$audit_output" 'TRACE temporary-cleanup' "$audit_case health rollback removed recovery files while the updater remained active"
  printf 'PASS %s health rollback refuses a live updater and preserves recovery files\n' "$audit_case"
done

reset_audit; audit_update_state=activating; audit_update_stop_blocked=1
set +e
audit_output=$( (
  UPDATE_TRANSACTION=1; UPDATE_BINARY_CHANGED=1
  UPDATE_TMP_DIR=/srv/meridian-lifecycle-test-work
  UPDATE_SNAPSHOT_DIR=/srv/meridian-lifecycle-test-work/data-snapshot
  false
  cleanup_update_transaction
) 2>&1 )
audit_status=$?
set -e
[ "$audit_status" != 0 ] || fail_test 'EXIT rollback lost its failure status for a live updater'
assert_absent "$audit_output" 'TRACE binary-replacement' 'EXIT rollback replaced binaries while the updater remained active'
assert_absent "$audit_output" 'TRACE data-swap' 'EXIT rollback replaced data while the updater remained active'
assert_absent "$audit_output" 'TRACE temporary-cleanup' 'EXIT rollback removed snapshots while the updater remained active'
printf 'PASS EXIT rollback refuses a live updater before any recovery mutation\n'

reset_audit; audit_update_state=activating
audit_output=$( (set -e; stop_and_confirm_meridian_update_services) 2>&1 ) \
  || fail_test 'update services did not stop a stoppable updater'
[[ "$audit_output" = *'TRACE cancel-pending-update'* ]] || fail_test 'stopped update request was not cleared before restart'
printf 'PASS pending online request clears only after both services stop\n'

for audit_case in update same-version-migration uninstall; do
  reset_audit; audit_accept_present=1; audit_accept_state=activating; audit_accept_stop_blocked=1
  if [ "$audit_case" = same-version-migration ]; then audit_version=v1.11.10; fi
  set +e
  audit_output=$( (
    set -e
    if [ "$audit_case" = uninstall ]; then do_uninstall; else do_update; fi
  ) 2>&1 )
  audit_status=$?
  set -e
  [ "$audit_status" != 0 ] || fail_test "$audit_case accepted a live acceptance worker"
  assert_absent "$audit_output" 'TRACE backup-inactive' "$audit_case backed up during acceptance"
  assert_absent "$audit_output" 'TRACE binary-replacement' "$audit_case replaced a binary during acceptance"
  assert_absent "$audit_output" 'TRACE service-migration' "$audit_case replaced the active acceptance helper"
  assert_absent "$audit_output" 'TRACE remove-nginx' "$audit_case removed configuration during acceptance"
  assert_absent "$audit_output" 'TRACE product-delete' "$audit_case deleted files during acceptance"
  printf 'PASS %s refuses an unconfirmed live acceptance worker\n' "$audit_case"
done

reset_audit; audit_accept_present=1; audit_accept_state=activating
audit_update_state=activating; audit_root_update_state_present=1
audit_output=$( (set -e; stop_and_confirm_meridian_update_services) 2>&1 ) \
  || fail_test 'stopped services did not settle the root recovery transaction'
[[ "$audit_output" = *'TRACE cancel-root-transaction'*'TRACE cancel-pending-update'* ]] \
  || fail_test 'queued request was cleared before root recovery completed'
printf 'PASS manual updates stop acceptance and both services before restoring root state and clearing the request\n'

# Use the real trust-chain validator with a virtual filesystem. A protected
# leaf is insufficient when an ancestor can rename or replace that directory.
for audit_case in trusted leaf-owned ancestor-owned ancestor-writable root-writable symlink nonexistent; do
  set +e
  audit_output=$( (
    INSTALL_DIR=/srv/meridian-root/bin
    as_root() {
      local operation="$1" path="${!#}"
      shift
      case "$operation" in
        test)
          if [ "$1" = -L ]; then [ "$audit_case" = symlink ] && [ "$path" = /srv/meridian-root ]; return; fi
          if [ "$audit_case" = nonexistent ] && { [ "$path" = "$INSTALL_DIR" ] || [ "$path" = /srv/meridian-root ]; }; then return 1; fi
          return 0
          ;;
        stat)
          if { [ "$audit_case" = leaf-owned ] && [ "$path" = "$INSTALL_DIR" ]; } \
            || { [ "$audit_case" = ancestor-owned ] && [ "$path" = /srv/meridian-root ]; }; then printf '1000:755\n'
          elif { [ "$audit_case" = ancestor-writable ] && [ "$path" = /srv ]; } \
            || { [ "$audit_case" = root-writable ] && [ "$path" = / ]; }; then printf '0:775\n'
          else printf '0:755\n'
          fi
          ;;
        *) return 99 ;;
      esac
    }
    validate_system_update_install_directory
  ) 2>&1 )
  audit_status=$?
  set -e
  case "$audit_case" in
    trusted|nonexistent) [ "$audit_status" = 0 ] || fail_test "trusted install directory refused: $audit_case" ;;
    *) [ "$audit_status" != 0 ] || fail_test "untrusted helper directory accepted: $audit_case" ;;
  esac
  printf 'PASS helper directory trust-chain case %s\n' "$audit_case"
done

for audit_case in refused false-success query-error query-malformed query-missing live-main-pid live-control-pid; do
  reset_audit
  case "$audit_case" in
    refused|false-success) audit_stop_mode="$audit_case" ;;
    query-error) audit_show_mode=error ;;
    query-malformed) audit_show_mode=malformed ;;
    query-missing) audit_show_mode=missing ;;
    live-main-pid) audit_stop_with_live_pid=1 ;;
    live-control-pid) audit_control_pid=987 ;;
  esac
  set +e
  audit_output=$( (set -e; do_uninstall) 2>&1 )
  audit_status=$?
  set -e
  [ "$audit_status" != 0 ] || fail_test "uninstall accepted $audit_case"
  assert_absent "$audit_output" 'TRACE remove-nginx' "uninstall removed configuration before confirming $audit_case"
  assert_absent "$audit_output" 'TRACE product-delete' "uninstall removed product files in $audit_case"
  assert_absent "$audit_output" 'TRACE data-delete' "uninstall purged live or unconfirmed data in $audit_case"
  printf 'PASS uninstall refused %s before any removal\n' "$audit_case"
done

reset_audit; audit_update_state=activating; audit_update_stop_blocked=1
set +e
audit_output=$( (set -e; do_uninstall) 2>&1 )
audit_status=$?
set -e
[ "$audit_status" != 0 ] || fail_test 'uninstall accepted a live updater'
assert_absent "$audit_output" 'TRACE remove-nginx' 'uninstall removed configuration while updater remained live'
assert_absent "$audit_output" 'TRACE product-delete' 'uninstall removed product files while updater remained live'
assert_absent "$audit_output" 'TRACE data-delete' 'uninstall purged data while updater remained live'
printf 'PASS uninstall refuses a live updater before any removal\n'

for audit_case in normal failed-dead; do
  reset_audit; audit_stop_mode="$audit_case"
  if ! audit_output=$( (set -e; do_uninstall) 2>&1 ); then fail_test "uninstall rejected verified $audit_case service"; fi
  [[ "$audit_output" = *'TRACE product-delete'* ]] || fail_test "verified $audit_case uninstall did not remove the product"
  [[ "$audit_output" = *'TRACE data-delete state='*'pid=0 control=0'* ]] || fail_test "verified $audit_case uninstall did not purge after zero PIDs"
  printf 'PASS uninstall accepts verified %s with no main or control process\n' "$audit_case"
done

# Verify symlink defenses in fix_database_permissions, restore_panel_state,
# snapshot_panel_state, and restore_auth_snapshot, plus quoted DB_PATH unquoting.
for symlink_suffix in '' '-wal' '-shm' '-journal'; do
  set +e
  audit_output=$( (
    # shellcheck disable=SC1091
    source "${REPO_ROOT}/install.sh"
    SERVICE_USER=meridian; SERVICE_GROUP=meridian
    as_root() {
      local op="$1" target="${!#}"
      shift
      case "$op" in
        test)
          if [ "$1" = -L ]; then [ "$target" = "/srv/data/meridian.db${symlink_suffix}" ]; return; fi
          if [ "$1" = -e ]; then return 0; fi
          return 1
          ;;
        chown|chmod)
          if [ "$target" = "/srv/data/meridian.db${symlink_suffix}" ]; then
            printf 'TRACE mutated-symlink %s\n' "$target"
          fi
          return 0
          ;;
        *) return 99 ;;
      esac
    }
    fix_database_permissions /srv/data/meridian.db
  ) 2>&1 )
  audit_status=$?
  set -e
  [ "$audit_status" != 0 ] || fail_test "fix_database_permissions accepted symlink for suffix '${symlink_suffix}'"
  assert_absent "$audit_output" 'TRACE mutated-symlink' "fix_database_permissions chowned/chmodded symlink for suffix '${symlink_suffix}'"
done
printf 'PASS fix_database_permissions refuses symlinks on database and sidecar files\n'

for panel_target in env env-restore nginx nginx-restore; do
  case "$panel_target" in
    env) expected_panel_symlink="/srv/panel-data/.env" ;;
    env-restore) expected_panel_symlink="/srv/panel-data/.env.restore" ;;
    nginx) expected_panel_symlink="/etc/nginx/conf.d/meridian-panel.conf" ;;
    nginx-restore) expected_panel_symlink="/etc/nginx/conf.d/meridian-panel.conf.restore" ;;
  esac
  set +e
  audit_output=$( (
    # shellcheck disable=SC1091
    source "${REPO_ROOT}/install.sh"
    DATA_DIR=/srv/panel-data
    NGINX_CONFIG=/etc/nginx/conf.d/meridian-panel.conf
    cat() { printf '1\n'; }
    as_root() {
      local op="$1" target="${!#}"
      shift
      case "$op" in
        test)
          if [ "$1" = -L ]; then
            [ "$target" = "$expected_panel_symlink" ]
            return
          fi
          return 0
          ;;
        cp|mv|rm|install)
          if [ "$op" = cp ] && [ "$panel_target" = env-restore ] && [ "$target" = "${DATA_DIR}/.env.restore" ]; then
            printf 'TRACE wrote-symlink\n'
          elif [ "$op" = cp ] && [ "$panel_target" = nginx-restore ] && [ "$target" = "${NGINX_CONFIG}.restore" ]; then
            printf 'TRACE wrote-symlink\n'
          fi
          return 0
          ;;
        *) return 0 ;;
      esac
    }
    restore_panel_state /srv/work
  ) 2>&1 )
  audit_status=$?
  set -e
  [ "$audit_status" != 0 ] || fail_test "restore_panel_state accepted symlink target $panel_target"
  assert_absent "$audit_output" 'TRACE wrote-symlink' "restore_panel_state followed symlink target $panel_target"
done
printf 'PASS restore_panel_state refuses symlinks on env and nginx restore paths\n'

for auth_target in env env-restore db wal; do
  case "$auth_target" in
    env) expected_auth_symlink="/srv/auth-data/.env" ;;
    env-restore) expected_auth_symlink="/srv/auth-data/.env.restore" ;;
    db) expected_auth_symlink="/srv/auth-data/meridian.db" ;;
    wal) expected_auth_symlink="/srv/auth-data/meridian.db-wal" ;;
  esac
  set +e
  audit_output=$( (
    # shellcheck disable=SC1091
    source "${REPO_ROOT}/install.sh"
    DATA_DIR=/srv/auth-data
    as_root() {
      local op="$1" target="${!#}"
      shift
      case "$op" in
        test)
          if [ "$1" = -L ]; then
            [ "$target" = "$expected_auth_symlink" ]
            return
          fi
          return 0
          ;;
        cp) printf 'TRACE copied-over-symlink\n'; return 0 ;;
        rm|mv) return 0 ;;
        *) return 99 ;;
      esac
    }
    restore_auth_snapshot /srv/snap "${DATA_DIR}/meridian.db"
  ) 2>&1 )
  audit_status=$?
  set -e
  [ "$audit_status" != 0 ] || fail_test "restore_auth_snapshot accepted symlink target $auth_target"
  assert_absent "$audit_output" 'TRACE copied-over-symlink' "restore_auth_snapshot copied onto symlink target $auth_target"
done
printf 'PASS restore_auth_snapshot refuses symlinks on env and database paths\n'

[ "$(unquote_env_value '"/var/lib/meridian/meridian.db"')" = '/var/lib/meridian/meridian.db' ] \
  || fail_test 'unquote_env_value failed on double-quoted path'
[ "$(unquote_env_value "'/var/lib/meridian/meridian.db'")" = '/var/lib/meridian/meridian.db' ] \
  || fail_test 'unquote_env_value failed on single-quoted path'
[ "$(unquote_env_value '/var/lib/meridian/meridian.db')" = '/var/lib/meridian/meridian.db' ] \
  || fail_test 'unquote_env_value changed unquoted path'
printf 'PASS unquote_env_value handles quoted and unquoted DB_PATH values\n'

printf 'installer lifecycle safety tests passed (all mutations captured, none executed)\n'
