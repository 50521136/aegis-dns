#!/usr/bin/env bash
# Isolated regression tests for deploy/install.sh. Never use live services or paths.
set -euo pipefail

SCRIPT_DIR=$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)
INSTALLER="${SCRIPT_DIR}/install.sh"
if [[ ${EUID} -ne 0 ]]; then
  echo "test-install.sh requires root because install.sh enforces EUID=0" >&2
  exit 77
fi

TEST_ROOT=$(mktemp -d "${TMPDIR:-/tmp}/aegis-install-test.XXXXXX")
FAILURES=0
cleanup() {
  if [[ ${KEEP_TEST_ROOT:-0} == 1 ]]; then
    printf 'test fixtures retained at %s\n' "$TEST_ROOT" >&2
  else
    rm -rf -- "$TEST_ROOT"
  fi
}
trap cleanup EXIT

FAKE_BIN="${TEST_ROOT}/fake-bin"
mkdir -p "$FAKE_BIN"
REAL_CP=$(command -v cp)
REAL_INSTALL=$(command -v install)
REAL_TAR=$(command -v tar)

cat >"${FAKE_BIN}/curl" <<'FAKE_CURL'
#!/usr/bin/env bash
set -euo pipefail
out=""
url="${!#}"
while (($#)); do
  case "$1" in
    -o) out="$2"; shift 2 ;;
    *) shift ;;
  esac
done
name=${url##*/}
printf 'curl:%s\n' "$name" >>"$EVENT_LOG"
if [[ "$url" == *ifconfig.me* ]]; then
  printf '203.0.113.7\n'
  exit 0
fi
if [[ "$name" == checksums.txt && ${CURL_MISSING_CHECKSUM:-0} == 1 ]]; then
  exit 22
fi
[[ -n "$out" && -f "${CURL_FIXTURES}/${name}" ]] || exit 22
cp -- "${CURL_FIXTURES}/${name}" "$out"
FAKE_CURL

cat >"${FAKE_BIN}/tar" <<'FAKE_TAR'
#!/usr/bin/env bash
set -euo pipefail
printf 'extract\n' >>"$EVENT_LOG"
exec "$REAL_TAR" "$@"
FAKE_TAR

cat >"${FAKE_BIN}/uname" <<'FAKE_UNAME'
#!/usr/bin/env bash
printf 'x86_64\n'
FAKE_UNAME

cat >"${FAKE_BIN}/systemctl" <<'FAKE_SYSTEMCTL'
#!/usr/bin/env bash
set -euo pipefail
printf 'systemctl:%s\n' "$*" >>"$EVENT_LOG"
state_dir="${EVENT_LOG%/*}/service-state"
unit_dir="${SYSTEMD_UNIT_DIR}"
mkdir -p "$state_dir" "$unit_dir/multi-user.target.wants"
action="${1:-}"
shift
case "$action" in
  is-active)
    unit="${!#}"
    [[ -f "$state_dir/$unit.active" ]]
    exit $?
    ;;
  is-enabled)
    unit="${!#}"
    [[ -L "$unit_dir/multi-user.target.wants/$unit.service" ]]
    exit $?
    ;;
  stop|start|restart|enable|disable)
    for unit in "$@"; do
      case "$action" in
        stop)
          rm -f "$state_dir/$unit.active"
          if [[ ${FAIL_STOP_PARTIAL:-0} == 1 ]]; then
            printf 'systemctl:partial-stop\n' >>"$EVENT_LOG"
            exit 42
          fi
          ;;
        start|restart)
          [[ -f "$unit_dir/$unit.service" ]] || exit 5
          : >"$state_dir/$unit.active"
          # A multi-unit restart can start one service before failing.
          if [[ "$action" == restart && ${FAIL_RESTART:-0} == 1 ]]; then exit 43; fi
          ;;
        enable)
          [[ -f "$unit_dir/$unit.service" ]] || exit 5
          ln -sf "../$unit.service" "$unit_dir/multi-user.target.wants/$unit.service"
          ;;
        disable) rm -f "$unit_dir/multi-user.target.wants/$unit.service" ;;
      esac
    done
    ;;
esac
exit 0
FAKE_SYSTEMCTL

cat >"${FAKE_BIN}/ss" <<'FAKE_SS'
#!/usr/bin/env bash
# No listeners: avoid all /etc/systemd/resolved.conf and /etc/resolv.conf paths.
exit 0
FAKE_SS

cat >"${FAKE_BIN}/sleep" <<'FAKE_SLEEP'
#!/usr/bin/env bash
exit 0
FAKE_SLEEP

cat >"${FAKE_BIN}/cp" <<'FAKE_CP'
#!/usr/bin/env bash
set -euo pipefail
for arg in "$@"; do
  case "$arg" in
    /etc/systemd/system|/etc/systemd/system/*)
      printf 'blocked-live-systemd-path\n' >>"$EVENT_LOG"
      exit 97
      ;;
  esac
done
dest="${!#}"
if [[ ${FAIL_RESTORE_DNSD:-0} == 1 && "${dest##*/}" == aegis-dnsd.aegis-restore.* ]]; then
  exit 77
fi
exec "$REAL_CP" "$@"
FAKE_CP

cat >"${FAKE_BIN}/install" <<'FAKE_INSTALL'
#!/usr/bin/env bash
set -euo pipefail
dest="${!#}"
printf 'install:%s\n' "${dest##*/}" >>"$EVENT_LOG"
if [[ ${FAIL_INSTALL_APID:-0} == 1 && ( "${dest##*/}" == aegis-apid || "${dest##*/}" == .aegis-apid.new.* ) ]]; then
  exit 55
fi
exec "$REAL_INSTALL" "$@"
FAKE_INSTALL

chmod +x "$FAKE_BIN"/*

fail() {
  printf 'FAIL: %s\n' "$1" >&2
  FAILURES=$((FAILURES + 1))
}
pass() { printf 'PASS: %s\n' "$1"; }
assert_true() { if "$@"; then pass "$1"; else fail "$1"; fi; }
assert_equal() {
  local expected="$1" actual="$2" label="$3"
  if [[ "$expected" == "$actual" ]]; then pass "$label"; else fail "$label (expected '$expected', got '$actual')"; fi
}

make_binary() {
  local comp="$1" out="$2"
  cat >"$out" <<EOF
#!/bin/sh
printf 'binary:${comp}:%s\\n' "\$*" >>"\$EVENT_LOG"
case "\${1:-}" in
  -version) echo fixture-${comp}; exit 0 ;;
  -gen-secret) echo fixture-generated-secret-for-testing; exit 0 ;;
esac
exit 0
EOF
  chmod +x "$out"
}

setup_case() {
  local name="$1"
  CASE_ROOT="${TEST_ROOT}/${name}"
  FIXTURES="${CASE_ROOT}/fixtures"
  INSTALL_DIR="${CASE_ROOT}/install"
  mkdir -p "$FIXTURES" "$INSTALL_DIR" "${CASE_ROOT}/tmp" "${CASE_ROOT}/etc/systemd/system"
  make_binary dnsd "${CASE_ROOT}/dnsd"
  make_binary apid "${CASE_ROOT}/apid"
  local comp
  for comp in dnsd apid; do
    local payload="${CASE_ROOT}/payload-${comp}"
    mkdir -p "$payload"
    cp "${CASE_ROOT}/${comp}" "${payload}/aegis-${comp}"
    "$REAL_TAR" czf "${FIXTURES}/aegis-${comp}-1.2.3-linux-amd64.tar.gz" -C "$payload" "aegis-${comp}"
  done
  write_manifest
  : >"${CASE_ROOT}/events"
}

write_manifest() {
  local manifest="${FIXTURES}/checksums.txt"
  : >"$manifest"
  local asset hash size
  for asset in "${FIXTURES}"/aegis-*-1.2.3-linux-amd64.tar.gz; do
    hash=$(sha256sum "$asset" | awk '{print $1}')
    size=$(wc -c <"$asset" | tr -d ' ')
    if [[ "${asset##*/}" == aegis-dnsd-* ]]; then
      printf '%s  %s\n' "$hash" "${asset##*/}" >>"$manifest"
    else
      printf '%s %s %s\n' "$hash" "$size" "${asset##*/}" >>"$manifest"
    fi
  done
}

seed_old_binaries() {
  printf 'old dnsd\n' >"${INSTALL_DIR}/aegis-dnsd"
  printf 'old apid\n' >"${INSTALL_DIR}/aegis-apid"
  mkdir -p "${CASE_ROOT}/service-state" "${CASE_ROOT}/etc/systemd/system/multi-user.target.wants"
  local comp
  for comp in dnsd apid; do
    printf 'old %s unit\n' "$comp" >"${CASE_ROOT}/etc/systemd/system/aegis-${comp}.service"
    : >"${CASE_ROOT}/service-state/aegis-${comp}.active"
    ln -s "../aegis-${comp}.service" "${CASE_ROOT}/etc/systemd/system/multi-user.target.wants/aegis-${comp}.service"
  done
}

run_installer() {
  local case_root="$1"
  shift
  set +e
  env PATH="${FAKE_BIN}:/usr/bin:/bin" \
    TMPDIR="${case_root}/tmp" \
    SYSTEMD_UNIT_DIR="${case_root}/etc/systemd/system" \
    CURL_FIXTURES="${case_root}/fixtures" \
    EVENT_LOG="${case_root}/events" \
    REAL_CP="$REAL_CP" REAL_INSTALL="$REAL_INSTALL" REAL_TAR="$REAL_TAR" \
    "$@" bash "$INSTALLER" --domain example.test --version v1.2.3 \
      --dir "${case_root}/install" --no-ufw >"${case_root}/output" 2>&1
  RUN_STATUS=$?
  set -e
}

case_valid_release_checks_before_extract() {
  setup_case valid
  seed_old_binaries
  printf 'preserve me\n' >"${CASE_ROOT}/tmp/unrelated"
  run_installer "$CASE_ROOT"
  local checksum_line extract_line binary_line
  checksum_line=$(grep -n '^curl:checksums.txt$' "${CASE_ROOT}/events" | head -1 | cut -d: -f1 || true)
  extract_line=$(grep -n '^extract$' "${CASE_ROOT}/events" | head -1 | cut -d: -f1 || true)
  binary_line=$(grep -n '^binary:' "${CASE_ROOT}/events" | head -1 | cut -d: -f1 || true)
  [[ -n "$checksum_line" && -n "$extract_line" && "$checksum_line" -lt "$extract_line" ]] \
    && pass 'official checksum manifest is fetched before extraction' \
    || fail 'official checksum manifest is fetched before extraction'
  [[ -n "$checksum_line" && -n "$binary_line" && "$checksum_line" -lt "$binary_line" ]] \
    && pass 'official checksum manifest is fetched before binary execution' \
    || fail 'official checksum manifest is fetched before binary execution'
  [[ $RUN_STATUS -eq 0 ]] && pass 'valid official release installs in isolation' || fail 'valid official release installs in isolation'
  [[ $(cat "${INSTALL_DIR}/aegis-dnsd" 2>/dev/null || true) != 'old dnsd' ]] \
    && pass 'valid release replaces old dnsd' || fail 'valid release replaces old dnsd'
  [[ -f "${CASE_ROOT}/etc/systemd/system/aegis-apid.service" ]] \
    && pass 'systemd unit writes stay in the isolated fixture' || fail 'systemd unit writes stay in the isolated fixture'
  ! grep -q '^blocked-live-systemd-path$' "${CASE_ROOT}/events" \
    && pass 'installer does not attempt a live /etc unit write' || fail 'installer does not attempt a live /etc unit write'
  [[ -f "${CASE_ROOT}/tmp/unrelated" ]] \
    && pass 'installer preserves unrelated TMPDIR content' || fail 'installer preserves unrelated TMPDIR content'
  shopt -s nullglob
  local leftovers=("${CASE_ROOT}"/tmp/aegis-install-*)
  shopt -u nullglob
  ((${#leftovers[@]} == 0)) && pass 'installer removes only its own scratch directory' || fail 'installer removes only its own scratch directory'
}

case_hash_mismatch_rejected_before_side_effects() {
  setup_case bad-hash
  seed_old_binaries
  printf '%064d  %s\n' 0 'aegis-dnsd-1.2.3-linux-amd64.tar.gz' >"${FIXTURES}/checksums.txt"
  hash=$(sha256sum "${FIXTURES}/aegis-apid-1.2.3-linux-amd64.tar.gz" | awk '{print $1}')
  size=$(wc -c <"${FIXTURES}/aegis-apid-1.2.3-linux-amd64.tar.gz" | tr -d ' ')
  printf '%s %s aegis-apid-1.2.3-linux-amd64.tar.gz\n' "$hash" "$size" >>"${FIXTURES}/checksums.txt"
  run_installer "$CASE_ROOT"
  [[ $RUN_STATUS -ne 0 ]] && pass 'hash mismatch is rejected' || fail 'hash mismatch is rejected'
  grep -q 'SHA-256 校验不匹配' "${CASE_ROOT}/output" \
    && pass 'hash mismatch is the rejection reason' || fail 'hash mismatch is the rejection reason'
  ! grep -q '^extract$' "${CASE_ROOT}/events" && pass 'hash mismatch is rejected before extraction' || fail 'hash mismatch is rejected before extraction'
  [[ $(cat "${INSTALL_DIR}/aegis-dnsd") == 'old dnsd' && $(cat "${INSTALL_DIR}/aegis-apid") == 'old apid' ]] \
    && pass 'hash mismatch leaves both installed binaries untouched' || fail 'hash mismatch leaves both installed binaries untouched'
  ! grep -q '^systemctl:stop ' "${CASE_ROOT}/events" && pass 'hash mismatch does not stop services' || fail 'hash mismatch does not stop services'
}

case_missing_manifest_fails_closed() {
  setup_case missing-manifest
  seed_old_binaries
  : >"${CASE_ROOT}/events"
  set +e
  env PATH="${FAKE_BIN}:/usr/bin:/bin" TMPDIR="${CASE_ROOT}/tmp" \
    SYSTEMD_UNIT_DIR="${CASE_ROOT}/etc/systemd/system" CURL_FIXTURES="$FIXTURES" \
    EVENT_LOG="${CASE_ROOT}/events" CURL_MISSING_CHECKSUM=1 \
    REAL_CP="$REAL_CP" REAL_INSTALL="$REAL_INSTALL" REAL_TAR="$REAL_TAR" \
    bash "$INSTALLER" --domain example.test --version v1.2.3 --dir "$INSTALL_DIR" --no-ufw \
    >"${CASE_ROOT}/output" 2>&1
  RUN_STATUS=$?
  set -e
  [[ $RUN_STATUS -ne 0 ]] && pass 'missing official checksum manifest fails closed' || fail 'missing official checksum manifest fails closed'
  grep -q '下载 checksums.txt 失败' "${CASE_ROOT}/output" \
    && pass 'missing checksum manifest is the rejection reason' || fail 'missing checksum manifest is the rejection reason'
  ! grep -q '^extract$' "${CASE_ROOT}/events" && pass 'missing manifest is rejected before extraction' || fail 'missing manifest is rejected before extraction'
  [[ $(cat "${INSTALL_DIR}/aegis-dnsd") == 'old dnsd' && $(cat "${INSTALL_DIR}/aegis-apid") == 'old apid' ]] \
    && pass 'missing manifest leaves installed binaries untouched' || fail 'missing manifest leaves installed binaries untouched'
}

case_missing_component_record_fails_closed() {
  setup_case missing-record
  seed_old_binaries
  local hash size
  hash=$(sha256sum "${FIXTURES}/aegis-apid-1.2.3-linux-amd64.tar.gz" | awk '{print $1}')
  size=$(wc -c <"${FIXTURES}/aegis-apid-1.2.3-linux-amd64.tar.gz" | tr -d ' ')
  printf '%s %s aegis-apid-1.2.3-linux-amd64.tar.gz\n' "$hash" "$size" >"${FIXTURES}/checksums.txt"
  run_installer "$CASE_ROOT"
  [[ $RUN_STATUS -ne 0 ]] && pass 'missing component checksum record fails closed' || fail 'missing component checksum record fails closed'
  grep -q '缺少 aegis-dnsd-1.2.3-linux-amd64.tar.gz' "${CASE_ROOT}/output" \
    && pass 'missing component record is identified' || fail 'missing component record is identified'
  ! grep -q '^extract$' "${CASE_ROOT}/events" && pass 'missing component record is rejected before extraction' || fail 'missing component record is rejected before extraction'
  [[ $(cat "${INSTALL_DIR}/aegis-dnsd") == 'old dnsd' && $(cat "${INSTALL_DIR}/aegis-apid") == 'old apid' ]] \
    && pass 'missing component record leaves installed binaries untouched' || fail 'missing component record leaves installed binaries untouched'
}

case_size_mismatch_rejected() {
  setup_case bad-size
  seed_old_binaries
  local first hash
  first=$(head -1 "${FIXTURES}/checksums.txt")
  hash=${first%% *}
  printf '%s 1 %s\n' "$hash" 'aegis-dnsd-1.2.3-linux-amd64.tar.gz' >"${FIXTURES}/checksums.txt"
  hash=$(sha256sum "${FIXTURES}/aegis-apid-1.2.3-linux-amd64.tar.gz" | awk '{print $1}')
  local size
  size=$(wc -c <"${FIXTURES}/aegis-apid-1.2.3-linux-amd64.tar.gz" | tr -d ' ')
  printf '%s %s aegis-apid-1.2.3-linux-amd64.tar.gz\n' "$hash" "$size" >>"${FIXTURES}/checksums.txt"
  run_installer "$CASE_ROOT"
  [[ $RUN_STATUS -ne 0 ]] && pass 'manifest size mismatch is rejected' || fail 'manifest size mismatch is rejected'
  grep -q '文件大小不匹配' "${CASE_ROOT}/output" \
    && pass 'manifest size mismatch is the rejection reason' || fail 'manifest size mismatch is the rejection reason'
  ! grep -q '^extract$' "${CASE_ROOT}/events" && pass 'size mismatch is rejected before extraction' || fail 'size mismatch is rejected before extraction'
}

case_failed_second_replace_rolls_back() {
  setup_case rollback
  seed_old_binaries
  set +e
  env PATH="${FAKE_BIN}:/usr/bin:/bin" TMPDIR="${CASE_ROOT}/tmp" \
    SYSTEMD_UNIT_DIR="${CASE_ROOT}/etc/systemd/system" CURL_FIXTURES="$FIXTURES" \
    EVENT_LOG="${CASE_ROOT}/events" FAIL_INSTALL_APID=1 \
    REAL_CP="$REAL_CP" REAL_INSTALL="$REAL_INSTALL" REAL_TAR="$REAL_TAR" \
    bash "$INSTALLER" --domain example.test --version v1.2.3 --dir "$INSTALL_DIR" --no-ufw \
    >"${CASE_ROOT}/output" 2>&1
  RUN_STATUS=$?
  set -e
  [[ $RUN_STATUS -ne 0 ]] && pass 'injected second replacement failure is reported' || fail 'injected second replacement failure is reported'
  [[ $(cat "${INSTALL_DIR}/aegis-dnsd") == 'old dnsd' && $(cat "${INSTALL_DIR}/aegis-apid") == 'old apid' ]] \
    && pass 'failed upgrade restores both old binaries' || fail 'failed upgrade restores both old binaries'
  grep -q '^systemctl:start aegis-dnsd$' "${CASE_ROOT}/events" && grep -q '^systemctl:start aegis-apid$' "${CASE_ROOT}/events" \
    && pass 'failed upgrade restarts the old services' || fail 'failed upgrade restarts the old services'
  shopt -s nullglob
  local stages=("${INSTALL_DIR}"/.aegis-*.new.*)
  shopt -u nullglob
  ((${#stages[@]} == 0)) \
    && pass 'failed upgrade removes only its staged binaries' || fail 'failed upgrade removes only its staged binaries'
}

case_partial_stop_failure_restarts_old_services() {
  setup_case partial-stop
  seed_old_binaries
  run_installer "$CASE_ROOT" FAIL_STOP_PARTIAL=1
  [[ $RUN_STATUS -ne 0 ]] && pass 'partial systemctl stop failure is reported' || fail 'partial systemctl stop failure is reported'
  grep -q '^systemctl:partial-stop$' "${CASE_ROOT}/events" \
    && pass 'fake systemctl exercised partial stop' || fail 'fake systemctl exercised partial stop'
  [[ $(cat "${INSTALL_DIR}/aegis-dnsd") == 'old dnsd' && $(cat "${INSTALL_DIR}/aegis-apid") == 'old apid' ]] \
    && pass 'partial stop failure leaves old binaries intact' || fail 'partial stop failure leaves old binaries intact'
  grep -q '^systemctl:start aegis-dnsd$' "${CASE_ROOT}/events" && grep -q '^systemctl:start aegis-apid$' "${CASE_ROOT}/events" \
    && pass 'partial stop failure restarts old services' || fail 'partial stop failure restarts old services'
  ! grep -q '^binary:' "${CASE_ROOT}/events" \
    && pass 'partial stop failure occurs before running replacement binaries' || fail 'partial stop failure occurs before running replacement binaries'
}

case_restore_failure_does_not_start_mixed_binaries() {
  setup_case restore-failure
  seed_old_binaries
  run_installer "$CASE_ROOT" FAIL_INSTALL_APID=1 FAIL_RESTORE_DNSD=1
  [[ $RUN_STATUS -ne 0 ]] && pass 'injected restore failure is reported' || fail 'injected restore failure is reported'
  grep -q '旧文件未能全部恢复，未自动启动服务' "${CASE_ROOT}/output" \
    && pass 'restore failure is surfaced' || fail 'restore failure is surfaced'
  ! grep -q '^systemctl:start aegis-dnsd aegis-apid$' "${CASE_ROOT}/events" \
    && pass 'services are not started with mixed binaries' || fail 'services are not started with mixed binaries'
}

case_late_failure_restores_config_and_units() {
  setup_case late-failure
  seed_old_binaries
  mkdir -p "${CASE_ROOT}/expected"
  printf 'old env\nJWT_SECRET=old-secret\nADMIN_PASSWORD=old-password\n' >"${INSTALL_DIR}/.env"
  printf 'old config\n' >"${INSTALL_DIR}/config.yaml"
  printf 'old dns unit\n' >"${CASE_ROOT}/etc/systemd/system/aegis-dnsd.service"
  printf 'old api unit\n' >"${CASE_ROOT}/etc/systemd/system/aegis-apid.service"
  cp "${INSTALL_DIR}/.env" "${CASE_ROOT}/expected/env"
  cp "${INSTALL_DIR}/config.yaml" "${CASE_ROOT}/expected/config"
  cp "${CASE_ROOT}/etc/systemd/system/aegis-dnsd.service" "${CASE_ROOT}/expected/dnsd.service"
  cp "${CASE_ROOT}/etc/systemd/system/aegis-apid.service" "${CASE_ROOT}/expected/apid.service"
  run_installer "$CASE_ROOT" FAIL_RESTART=1
  [[ $RUN_STATUS -ne 0 ]] && pass 'late service restart failure is returned' || fail 'late service restart failure is returned'
  cmp -s "${CASE_ROOT}/expected/env" "${INSTALL_DIR}/.env" \
    && pass 'failed upgrade restores .env exactly' || fail 'failed upgrade restores .env exactly'
  cmp -s "${CASE_ROOT}/expected/config" "${INSTALL_DIR}/config.yaml" \
    && pass 'failed upgrade preserves config.yaml' || fail 'failed upgrade preserves config.yaml'
  cmp -s "${CASE_ROOT}/expected/dnsd.service" "${CASE_ROOT}/etc/systemd/system/aegis-dnsd.service" \
    && pass 'failed upgrade restores dnsd unit' || fail 'failed upgrade restores dnsd unit'
  cmp -s "${CASE_ROOT}/expected/apid.service" "${CASE_ROOT}/etc/systemd/system/aegis-apid.service" \
    && pass 'failed upgrade restores apid unit' || fail 'failed upgrade restores apid unit'
  local reload_count reload_line start_line
  reload_count=$(grep -c '^systemctl:daemon-reload$' "${CASE_ROOT}/events" || true)
  reload_line=$(grep -n '^systemctl:daemon-reload$' "${CASE_ROOT}/events" | tail -1 | cut -d: -f1 || true)
  start_line=$(grep -n '^systemctl:start aegis-' "${CASE_ROOT}/events" | tail -1 | cut -d: -f1 || true)
  [[ "$reload_count" -ge 2 && -n "$start_line" && "$reload_line" -lt "$start_line" ]] \
    && pass 'old systemd units are reloaded before old services restart' \
    || fail 'old systemd units are reloaded before old services restart'
}

case_offline_bare_binaries_remain_supported() {
  setup_case offline
  local bare="${CASE_ROOT}/bare"
  mkdir -p "$bare"
  cp "${CASE_ROOT}/dnsd" "$bare/aegis-dnsd"
  cp "${CASE_ROOT}/apid" "$bare/aegis-apid"
  set +e
  env PATH="${FAKE_BIN}:/usr/bin:/bin" TMPDIR="${CASE_ROOT}/tmp" \
    SYSTEMD_UNIT_DIR="${CASE_ROOT}/etc/systemd/system" CURL_FIXTURES="$FIXTURES" \
    EVENT_LOG="${CASE_ROOT}/events" REAL_CP="$REAL_CP" REAL_INSTALL="$REAL_INSTALL" REAL_TAR="$REAL_TAR" \
    bash "$INSTALLER" --domain example.test --version v1.2.3 --dir "$INSTALL_DIR" \
      --from-dir "$bare" --no-ufw >"${CASE_ROOT}/output" 2>&1
  RUN_STATUS=$?
  set -e
  [[ $RUN_STATUS -eq 0 ]] && pass 'offline bare-binary installation remains supported' || fail 'offline bare-binary installation remains supported'
  ! grep -q '^curl:aegis-\|^curl:checksums.txt$' "${CASE_ROOT}/events" \
    && pass 'offline bare binaries do not fetch release assets' || fail 'offline bare binaries do not fetch release assets'
  grep -q '本地信任输入' "${CASE_ROOT}/output" \
    && pass 'offline inputs are explicitly identified as locally trusted' || fail 'offline inputs are explicitly identified as locally trusted'
}

case_systemd_writable_paths_are_scoped() {
  grep -qx 'ProtectSystem=strict' "${SCRIPT_DIR}/aegis-apid.service" \
    && pass 'apid keeps ProtectSystem=strict' || fail 'apid keeps ProtectSystem=strict'
  grep -qx 'ReadWritePaths=/opt/aegis' "${SCRIPT_DIR}/aegis-apid.service" \
    && pass 'apid can atomically write under its install directory' || fail 'apid can atomically write under its install directory'
}

case_failed_upgrade_preserves_individual_activity() {
  local active stopped
  for active in dnsd apid; do
    if [[ "$active" == dnsd ]]; then stopped=apid; else stopped=dnsd; fi
    setup_case "mixed-activity-$active"
    seed_old_binaries
    rm "${CASE_ROOT}/service-state/aegis-${stopped}.active"
    run_installer "$CASE_ROOT" FAIL_INSTALL_APID=1
    [[ $RUN_STATUS -ne 0 ]] && pass "mixed activity ($active running): failure returned" || fail "mixed activity ($active running): failure returned"
    [[ -f "${CASE_ROOT}/service-state/aegis-${active}.active" && ! -f "${CASE_ROOT}/service-state/aegis-${stopped}.active" ]] \
      && pass "rollback restores only originally active $active" || fail "rollback restores only originally active $active"
  done
  setup_case disabled-running
  seed_old_binaries
  rm "${CASE_ROOT}/etc/systemd/system/multi-user.target.wants/aegis-apid.service"
  run_installer "$CASE_ROOT" FAIL_RESTART=1
  [[ $RUN_STATUS -ne 0 ]] && pass 'disabled-but-running upgrade restart failure is returned' || fail 'disabled-but-running upgrade restart failure is returned'
  [[ -f "${CASE_ROOT}/service-state/aegis-dnsd.active" && -f "${CASE_ROOT}/service-state/aegis-apid.active" ]] \
    && pass 'rollback restores both originally active services, including disabled apid' \
    || fail 'rollback restores both originally active services, including disabled apid'
  [[ -L "${CASE_ROOT}/etc/systemd/system/multi-user.target.wants/aegis-dnsd.service" && ! -L "${CASE_ROOT}/etc/systemd/system/multi-user.target.wants/aegis-apid.service" ]] \
    && pass 'rollback restores enabled dnsd and disabled apid' || fail 'rollback restores enabled dnsd and disabled apid'
  setup_case fresh-restart-failure
  run_installer "$CASE_ROOT" FAIL_RESTART=1
  [[ $RUN_STATUS -ne 0 ]] && pass 'fresh install restart failure is returned' || fail 'fresh install restart failure is returned'
  [[ ! -e "${CASE_ROOT}/etc/systemd/system/multi-user.target.wants/aegis-dnsd.service" && ! -e "${CASE_ROOT}/etc/systemd/system/multi-user.target.wants/aegis-apid.service" ]] \
    && pass 'fresh install rollback removes newly enabled service links' || fail 'fresh install rollback removes newly enabled service links'
  [[ ! -f "${CASE_ROOT}/service-state/aegis-dnsd.active" && ! -f "${CASE_ROOT}/service-state/aegis-apid.active" ]] \
    && pass 'fresh install rollback does not start services without old binaries' || fail 'fresh install rollback does not start services without old binaries'
}

case_valid_release_checks_before_extract
case_failed_upgrade_preserves_individual_activity
case_hash_mismatch_rejected_before_side_effects
case_missing_manifest_fails_closed
case_missing_component_record_fails_closed
case_size_mismatch_rejected
case_failed_second_replace_rolls_back
case_partial_stop_failure_restarts_old_services
case_restore_failure_does_not_start_mixed_binaries
case_late_failure_restores_config_and_units
case_offline_bare_binaries_remain_supported
case_systemd_writable_paths_are_scoped

if ((FAILURES)); then
  printf '\n%d regression assertion(s) failed.\n' "$FAILURES" >&2
  exit 1
fi
printf '\nAll installer regression tests passed.\n'
