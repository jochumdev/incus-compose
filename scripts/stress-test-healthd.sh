#!/usr/bin/env bash
# Copyright (c) 2026 René Jochum <rene@jochum.dev>
# This script is released into the public domain or under CC0-1.0.
# Use it however you want, no restrictions.

#
# Stress tests for ic-healthd. Each test brings up its own project, runs a
# scenario, and reports pass/fail. Exit code is non-zero if any test fails.
#
# Tests:
#   restart-loop              Repeated `incus restart` without config changes.
#                             Reproduces issue #363: the second restart's
#                             event can be dropped as a duplicate, leaving the
#                             status at `stopped`.
#   restart-with-config       Same, but a unique user.test key is set before
#                             each restart so events differ (workaround).
#   stop-start-loop           `incus stop` + `incus start` instead of restart;
#                             sends two distinct events, never triggers #363.
#   rapid-restart             Restarts in quick succession with minimal delay,
#                             stressing the event pipeline.
#   concurrent-restarts       Two instances restarted at the same time.
#
# Usage: ./stress-test-healthd.sh [TEST ...]
#        no arguments runs all tests.

set -u

STATUS_KEY="user.healthcheck.status"
EARLY_WAIT=8
LATE_WAIT=27
ROUNDS=8

RESULTS_DIR=$(mktemp -d)
PROJECTS=()

cleanup() {
  for p in "${PROJECTS[@]}"; do
    local dir="${RESULTS_DIR}/${p}"
    just run -P "${dir}" -p "${p}" down --project >/dev/null 2>&1 || true
  done
}
trap cleanup EXIT

# ---------------------------------------------------------------------------
# Helpers
# ---------------------------------------------------------------------------

status() {
  local project=$1 instance=$2
  just incus config get "${instance}" "${STATUS_KEY}" --project "${project}" 2>/dev/null || echo "unknown"
}

setup_project() {
  local name=$1 dir="${RESULTS_DIR}/${1}"
  PROJECTS+=("${name}")
  just run -P "${dir}" -p "${name}" up --detach >"${dir}/up.log" 2>&1
}

wait_healthy() {
  local project=$1 instance=$2 timeout=${3:-60}
  local elapsed=0
  while [[ ${elapsed} -lt ${timeout} ]]; do
    [[ "$(status "${project}" "${instance}")" == "healthy" ]] && return 0
    sleep 2
    elapsed=$((elapsed + 2))
  done
  return 1
}

# Single-instance compose with a healthcheck, named $1.
single_compose() {
  cat <<EOF
name: $1

services:
  app:
    image: docker.io/library/busybox:1.37
    container_name: app
    command: ["sh", "-c", "trap 'exit 0' TERM; while true; do sleep 1; done"]
    restart: unless-stopped
    healthcheck:
      test: ["CMD", "true"]
      interval: 5s
      timeout: 10s
      retries: 3
EOF
}

# Two-instance compose, both with healthchecks.
double_compose() {
  cat <<EOF
name: $1

services:
  app1:
    image: docker.io/library/busybox:1.37
    container_name: app1
    command: ["sh", "-c", "trap 'exit 0' TERM; while true; do sleep 1; done"]
    restart: unless-stopped
    healthcheck:
      test: ["CMD", "true"]
      interval: 5s
      timeout: 10s
      retries: 3

  app2:
    image: docker.io/library/busybox:1.37
    container_name: app2
    command: ["sh", "-c", "trap 'exit 0' TERM; while true; do sleep 1; done"]
    restart: unless-stopped
    healthcheck:
      test: ["CMD", "true"]
      interval: 5s
      timeout: 10s
      retries: 3
EOF
}

# ---------------------------------------------------------------------------
# Tests
# ---------------------------------------------------------------------------

# Issue #363: repeated restarts without config changes can leave the status
# at `stopped` because the second instance-restarted event is dropped as a
# duplicate of the first.
test_restart_loop() {
  local name="stress-restart-loop" dir="${RESULTS_DIR}/stress-restart-loop"
  local failures=0

  mkdir -p "${dir}"
  single_compose "${name}" >"${dir}/compose.yaml"

  echo "--- restart-loop: ${ROUNDS} restarts, no config change ---"
  setup_project "${name}" || { echo "FAIL: up"; return 1; }

  wait_healthy "${name}" app 60 || { echo "FAIL: never became healthy"; return 1; }

  for ((i = 1; i <= ROUNDS; i++)); do
    just incus restart app --project "${name}" >/dev/null 2>&1
    sleep "${EARLY_WAIT}"
    local early
    early=$(status "${name}" app)
    sleep "${LATE_WAIT}"
    local late
    late=$(status "${name}" app)

    local flag=""
    if [[ "${early}" == "stopped" ]]; then
      flag="  <-- BUG #363"
      failures=$((failures + 1))
    fi
    printf "  restart %2d: %2ss=%-8s %2ss=%-8s%s\n" \
      "${i}" "${EARLY_WAIT}" "${early}" "$((EARLY_WAIT + LATE_WAIT))" "${late}" "${flag}"
  done

  if [[ ${failures} -gt 0 ]]; then
    echo "FAIL: ${failures}/${ROUNDS} restarts stuck at stopped"
    return 1
  fi
  echo "PASS"
  return 0
}

# Same as restart-loop but sets a unique config key before each restart, so
# the events differ and the dedup never triggers. Verifies the workaround.
test_restart_with_config() {
  local name="stress-restart-config" dir="${RESULTS_DIR}/stress-restart-config"
  local failures=0

  mkdir -p "${dir}"
  single_compose "${name}" >"${dir}/compose.yaml"

  echo "--- restart-with-config: ${ROUNDS} restarts, unique user.test each ---"
  setup_project "${name}" || { echo "FAIL: up"; return 1; }

  wait_healthy "${name}" app 60 || { echo "FAIL: never became healthy"; return 1; }

  for ((i = 1; i <= ROUNDS; i++)); do
    just incus config set app "user.test=${i}" --project "${name}" >/dev/null 2>&1
    sleep 3
    just incus restart app --project "${name}" >/dev/null 2>&1
    sleep "${EARLY_WAIT}"
    local early
    early=$(status "${name}" app)
    sleep "${LATE_WAIT}"
    local late
    late=$(status "${name}" app)

    local flag=""
    if [[ "${early}" == "stopped" ]]; then
      flag="  <-- UNEXPECTED"
      failures=$((failures + 1))
    fi
    printf "  restart %2d: %2ss=%-8s %2ss=%-8s%s\n" \
      "${i}" "${EARLY_WAIT}" "${early}" "$((EARLY_WAIT + LATE_WAIT))" "${late}" "${flag}"
  done

  if [[ ${failures} -gt 0 ]]; then
    echo "FAIL: ${failures}/${ROUNDS} restarts stuck at stopped (workaround broken?)"
    return 1
  fi
  echo "PASS"
  return 0
}

# stop + start sends two distinct events (stopped, started) instead of one
# instance-restarted, so the dedup never sees duplicates.
test_stop_start_loop() {
  local name="stress-stop-start" dir="${RESULTS_DIR}/stress-stop-start"
  local failures=0

  mkdir -p "${dir}"
  single_compose "${name}" >"${dir}/compose.yaml"

  echo "--- stop-start-loop: ${ROUNDS} stop/start cycles ---"
  setup_project "${name}" || { echo "FAIL: up"; return 1; }

  wait_healthy "${name}" app 60 || { echo "FAIL: never became healthy"; return 1; }

  for ((i = 1; i <= ROUNDS; i++)); do
    just incus stop app --project "${name}" >/dev/null 2>&1
    sleep 2
    just incus start app --project "${name}" >/dev/null 2>&1
    sleep "${EARLY_WAIT}"
    local early
    early=$(status "${name}" app)
    sleep "${LATE_WAIT}"
    local late
    late=$(status "${name}" app)

    local flag=""
    if [[ "${early}" == "stopped" ]]; then
      flag="  <-- UNEXPECTED"
      failures=$((failures + 1))
    fi
    printf "  cycle %2d: %2ss=%-8s %2ss=%-8s%s\n" \
      "${i}" "${EARLY_WAIT}" "${early}" "$((EARLY_WAIT + LATE_WAIT))" "${late}" "${flag}"
  done

  if [[ ${failures} -gt 0 ]]; then
    echo "FAIL: ${failures}/${ROUNDS} cycles stuck at stopped"
    return 1
  fi
  echo "PASS"
  return 0
}

# Restarts in quick succession with only 2s between them, stressing the event
# pipeline and the checker's ability to keep up.
test_rapid_restart() {
  local name="stress-rapid" dir="${RESULTS_DIR}/stress-rapid"
  local rapid_rounds=12

  mkdir -p "${dir}"
  single_compose "${name}" >"${dir}/compose.yaml"

  echo "--- rapid-restart: ${rapid_rounds} restarts, 2s apart ---"
  setup_project "${name}" || { echo "FAIL: up"; return 1; }

  wait_healthy "${name}" app 60 || { echo "FAIL: never became healthy"; return 1; }

  for ((i = 1; i <= rapid_rounds; i++)); do
    just incus restart app --project "${name}" >/dev/null 2>&1
    sleep 2
  done

  # After the storm, the status must converge to healthy within the normal
  # check interval + retries.
  if ! wait_healthy "${name}" app 90; then
    local final
    final=$(status "${name}" app)
    echo "FAIL: status did not converge to healthy after rapid restarts (last: ${final})"
    return 1
  fi
  echo "PASS: converged to healthy"
  return 0
}

# Two instances restarted at the same time; both must recover.
test_concurrent_restarts() {
  local name="stress-concurrent" dir="${RESULTS_DIR}/stress-concurrent"
  local failures=0

  mkdir -p "${dir}"
  double_compose "${name}" >"${dir}/compose.yaml"

  echo "--- concurrent-restarts: ${ROUNDS} rounds, app1+app2 together ---"
  setup_project "${name}" || { echo "FAIL: up"; return 1; }

  wait_healthy "${name}" app1 60 || { echo "FAIL: app1 never became healthy"; return 1; }
  wait_healthy "${name}" app2 60 || { echo "FAIL: app2 never became healthy"; return 1; }

  for ((i = 1; i <= ROUNDS; i++)); do
    just incus restart app1 --project "${name}" >/dev/null 2>&1 &
    just incus restart app2 --project "${name}" >/dev/null 2>&1 &
    wait

    sleep "${EARLY_WAIT}"
    local s1 s2
    s1=$(status "${name}" app1)
    s2=$(status "${name}" app2)
    sleep "${LATE_WAIT}"
    local l1 l2
    l1=$(status "${name}" app1)
    l2=$(status "${name}" app2)

    local flag=""
    if [[ "${s1}" == "stopped" || "${s2}" == "stopped" ]]; then
      flag="  <-- BUG #363"
      failures=$((failures + 1))
    fi
    printf "  round %2d: app1 %2ss=%-8s %2ss=%-8s | app2 %2ss=%-8s %2ss=%-8s%s\n" \
      "${i}" "${EARLY_WAIT}" "${s1}" "$((EARLY_WAIT + LATE_WAIT))" "${l1}" \
      "${EARLY_WAIT}" "${s2}" "$((EARLY_WAIT + LATE_WAIT))" "${l2}" "${flag}"
  done

  if [[ ${failures} -gt 0 ]]; then
    echo "FAIL: ${failures}/${ROUNDS} rounds had a stuck instance"
    return 1
  fi
  echo "PASS"
  return 0
}

# ---------------------------------------------------------------------------
# Runner
# ---------------------------------------------------------------------------

ALL_TESTS=(
  test_restart_loop
  test_restart_with_config
  test_stop_start_loop
  test_rapid_restart
  test_concurrent_restarts
)

run_test() {
  local fn=$1
  echo
  echo "=== ${fn#test_} ==="
  if "${fn}"; then
    echo "=== ${fn#test_}: PASS ==="
    return 0
  else
    echo "=== ${fn#test_}: FAIL ==="
    return 1
  fi
}

main() {
  local tests=("$@")
  if [[ ${#tests[@]} -eq 0 ]]; then
    tests=("${ALL_TESTS[@]}")
  fi

  echo "Logs in ${RESULTS_DIR}"
  echo "Rounds per test: ${ROUNDS}, early wait: ${EARLY_WAIT}s, late wait: ${LATE_WAIT}s"

  local failed=0
  for t in "${tests[@]}"; do
    if ! declare -F "${t}" >/dev/null; then
      if ! declare -F "test_${t}" >/dev/null; then
        echo "Unknown test: ${t}"
        failed=$((failed + 1))
        continue
      fi
      t="test_${t}"
    fi
    run_test "${t}" || failed=$((failed + 1))
  done

  echo
  if [[ ${failed} -gt 0 ]]; then
    echo "${failed} test(s) failed. Logs in ${RESULTS_DIR}"
    exit 1
  fi
  echo "All tests passed. Logs in ${RESULTS_DIR}"
}

main "$@"
