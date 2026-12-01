#!/usr/bin/env bash
# Mutation check for the config-ownership recovery path.
#
# It guards four families of criteria:
#
#   internal/core/config_supervisor_test.go
#     - TestConfigSupervisorTakesTheLockOverAfterItIsLost
#     - TestConfigSupervisorKeepsRetryingWhileAPeerHoldsTheLock
#     - TestConfigSupervisorStopsWhenTheContextEnds
#     - TestConfigSupervisorSurvivesAFailedIndexRebuild
#   internal/core/sweeper_test.go
#     - TestStartNamingSweeperWithoutAnIntervalDoesNotPanic
#   internal/storage/config_owner_recovery_integration_test.go
#     - TestConfigOwnershipIsTakenOverAfterTheDatabaseDropsTheLock
#     - TestConfigOwnershipTakeOverNeverDisplacesALivePeer
#   internal/api/config_recovery_integration_test.go
#     - TestConfigPlaneRecoversAfterTheDatabaseDropsTheLock
#   internal/app/standby_integration_test.go
#     - TestStandbyInstanceStaysUpAndTakesOverWhenThePeerReleasesTheLock
#
# A criterion that cannot fail proves nothing. This script mutates the
# ownership code, the supervisor, the start-up wiring and the sweeper guard,
# one mutation at a time, and requires that the NAMED criteria go red for
# each one. A mutation nobody catches is reported as a survival and fails the
# run.
#
# The mutations are the realistic ways this path breaks:
#   * the lost-ownership flag stays terminal — the state 211 actually hit:
#     a database restart drops the advisory lock and the config plane never
#     comes back without a process restart;
#   * the supervisor gives up after the first failed take-over;
#   * the supervisor rebuilds the in-process index while it does not own the
#     lock — a standby publishing somebody else's view;
#   * the start-up wiring stops standing by and exits instead;
#   * the sweeper guard is removed, so a config without a sweep interval
#     panics the whole process from a background goroutine.
#
# ## What the harness proves about itself
#
#   * every named criterion is run on the pristine tree first and must be
#     GREEN — a criterion that cannot pass proves nothing when it fails;
#   * a mutation that does not change the source is a hard error, never a
#     silent pass;
#   * a mutation is caught only when the NAMED criterion goes red: if the
#     named criterion still reports PASS, the run is reported as SURVIVED
#     (something else went red) and fails;
#   * a panic counts as red for the named criterion only when that criterion
#     did not report PASS — a panic in a background goroutine kills the test
#     binary before the criterion can finish.
#
# ## Usage
#
#   bash scripts/mutation-check-config-ownership-recovery.sh
#
# Needs a Go toolchain, perl, and a scratch PostgreSQL:
#
#   docker run -d --name goacos-pg-it -e POSTGRES_PASSWORD=goacos_it_pwd_12345 \
#     -e POSTGRES_DB=w038_test -p 35432:5432 postgres:17-alpine
#
#   GOACOS_TEST_PG_DSN='postgres://postgres:goacos_it_pwd_12345@127.0.0.1:35432/w038_test?sslmode=disable' \
#     bash scripts/mutation-check-config-ownership-recovery.sh
#
# Deliberately NOT wired into `make test`: it needs a database, and it is a
# checker of the checker.

set -uo pipefail

ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
GO="${GO:-go}"
WORK="$(mktemp -d "${TMPDIR:-/tmp}/goacos-ownership-mut.XXXXXX")"

HARNESS_FINISHED=0

cleanup() {
  if [ -d "$WORK" ]; then
    find "$WORK" -mindepth 1 -delete 2>/dev/null
    rmdir "$WORK" 2>/dev/null
  fi
}

# A harness that dies half way through proves nothing — and the worst version
# of that is one that dies *quietly* and leaves the caller reading the last
# line it printed.
on_exit() {
  local rc=$?
  if [ "$HARNESS_FINISHED" -ne 1 ]; then
    echo
    echo "FATAL: the harness stopped before its summary (exit code $rc)."
    echo "       Treat this run as FAILED, not as 'no failures found'."
    cleanup
    exit 1
  fi
  cleanup
}
trap on_exit EXIT

if ! command -v "$GO" >/dev/null 2>&1; then
  echo "FATAL: no Go toolchain found (looked for '$GO')." >&2
  exit 2
fi
if ! command -v perl >/dev/null 2>&1; then
  echo "FATAL: perl is required for the multiline edits." >&2
  exit 2
fi
if [ -z "${GOACOS_TEST_PG_DSN:-}" ]; then
  cat >&2 <<'EOF'
FATAL: GOACOS_TEST_PG_DSN is not set.
This harness needs a scratch PostgreSQL: the criteria drop every session of
the database to reproduce what a database restart does to the advisory lock.
See the header of this script for the docker command.
EOF
  exit 2
fi

mkdir -p "$WORK/src"
tar -cf - -C "$ROOT" --exclude=.git . | tar -xf - -C "$WORK/src"

TOTAL=0
FAILED=0
CAUGHT=0

MUTATED_FILES="
internal/storage/config_owner.go
internal/core/config_supervisor.go
internal/core/sweeper.go
internal/app/app.go
"

for f in $MUTATED_FILES; do
  if [ ! -f "$WORK/src/$f" ]; then
    echo "FATAL: $f is missing from the copy — the harness would measure nothing." >&2
    exit 2
  fi
  cp "$WORK/src/$f" "$WORK/src/$f.pristine"
done

restore_pristine() {
  for f in $MUTATED_FILES; do
    cp "$WORK/src/$f.pristine" "$WORK/src/$f"
  done
}

# run_criterion <suite> <test-name> — runs one named criterion, echoes output.
run_criterion() {
  local suite="$1" name="$2"
  case "$suite" in
    core)
      (cd "$WORK/src" && "$GO" test -v ./internal/core/ -count=1 -run "^${name}\$" 2>&1)
      ;;
    storage)
      (cd "$WORK/src" && "$GO" test -v -tags integration ./internal/storage/ -count=1 -run "^${name}\$" 2>&1)
      ;;
    api)
      (cd "$WORK/src" && "$GO" test -v -tags integration ./internal/api/ -count=1 -run "^${name}\$" 2>&1)
      ;;
    app)
      (cd "$WORK/src" && "$GO" test -v -tags integration ./internal/app/ -count=1 -run "^${name}\$" 2>&1)
      ;;
    *)
      echo "unknown suite $suite" >&2
      return 3
      ;;
  esac
}

# criterion_is_green <suite> <name> — true when the named criterion passed.
criterion_is_green() {
  local out rc
  out="$(run_criterion "$1" "$2")"
  rc=$?
  if [ "$rc" -ne 0 ]; then
    return 1
  fi
  printf '%s\n' "$out" | grep -q -- "--- PASS: ${2}"
}

# criterion_is_red <suite> <name> — true when the named criterion went red.
#
# Red means: the run failed AND the named criterion did not report PASS.
# A panic in a background goroutine kills the test binary before the
# criterion can report, so a panic counts as red too — but only when the
# named criterion did not pass first.
criterion_is_red() {
  local out rc
  out="$(run_criterion "$1" "$2")"
  rc=$?
  if [ "$rc" -eq 0 ]; then
    return 1
  fi
  if printf '%s\n' "$out" | grep -q -- "--- PASS: ${2}"; then
    return 1
  fi
  return 0
}

# check_positive_control — every named criterion must be green on the
# pristine tree. Without this, a criterion that cannot run at all would
# masquerade as a catch.
check_positive_control() {
  local specs="$1" bad=0 spec suite name
  for spec in $specs; do
    suite="${spec%%:*}"
    name="${spec#*:}"
    if criterion_is_green "$suite" "$name"; then
      printf '  [POS ] green on the pristine tree: %s\n' "$name"
    else
      printf '  [POS ] NOT GREEN on the pristine tree: %s (%s)\n' "$name" "$suite"
      bad=1
    fi
  done
  return $bad
}

# run_mutation <id> <file> <description> <perl-expression> <suite:name>...
#
# Every named criterion must go red. A mutation that changes nothing is a
# hard error: it would count a no-op as a catch.
run_mutation() {
  local id="$1" file="$2" desc="$3" expr="$4"
  shift 4
  local specs=("$@")
  TOTAL=$((TOTAL + 1))

  restore_pristine
  local src="$WORK/src/$file"
  if ! perl -0pi -e "$expr" "$src"; then
    printf '  [%-4s] ERROR    perl failed\n' "$id"
    FAILED=$((FAILED + 1))
    return 2
  fi
  if cmp -s "$src" "$WORK/src/$file.pristine"; then
    printf '  [%-4s] ERROR    mutation did not change the source — the run would count a no-op\n' "$id"
    FAILED=$((FAILED + 1))
    return 2
  fi

  local spec suite name
  for spec in "${specs[@]}"; do
    suite="${spec%%:*}"
    name="${spec#*:}"
    if criterion_is_red "$suite" "$name"; then
      printf '  [%-4s] caught   %s\n            (by %s)\n' "$id" "$desc" "$name"
      CAUGHT=$((CAUGHT + 1))
    else
      printf '  [%-4s] SURVIVED %s\n            (expected %s to go red)\n' "$id" "$desc" "$name"
      FAILED=$((FAILED + 1))
    fi
  done
  return 0
}

echo "== positive control: every named criterion must be green on the pristine tree =="
CHECKS="
core:TestConfigSupervisorTakesTheLockOverAfterItIsLost
core:TestConfigSupervisorKeepsRetryingWhileAPeerHoldsTheLock
core:TestConfigSupervisorStopsWhenTheContextEnds
core:TestConfigSupervisorSurvivesAFailedIndexRebuild
core:TestStartNamingSweeperWithoutAnIntervalDoesNotPanic
storage:TestConfigOwnershipIsTakenOverAfterTheDatabaseDropsTheLock
storage:TestConfigOwnershipTakeOverNeverDisplacesALivePeer
api:TestConfigPlaneRecoversAfterTheDatabaseDropsTheLock
app:TestStandbyInstanceStaysUpAndTakesOverWhenThePeerReleasesTheLock
"
if ! check_positive_control "$CHECKS"; then
  echo "FATAL: a named criterion is not green on the pristine tree." >&2
  echo "       Fix the criterion (or the fix) before trusting the mutation run." >&2
  exit 1
fi

echo
echo "== mutations =="

# M1: the lost-ownership flag becomes terminal again — the state 211 hit.
#
# The two criteria below are the ones that cover the *loss* path: an instance
# that owned the lock, lost it to a database restart, and has to take it over
# again. The standby criterion is deliberately not listed here: a standby that
# never owned the lock takes it over through the first-attempt path, which
# this mutation does not touch — M4 covers that one.
run_mutation "M1" "internal/storage/config_owner.go" \
  "lost ownership stays terminal (no take-over)" \
  's/\t\tif !o\.lost\.Load\(\) \{.*?\n\t\ts\.configOwner\.Store\(nil\)/\t\tif o.lost.Load() {\n\t\t\treturn ErrConfigInactive\n\t\t}\n\t\treturn s.CheckConfigOwnership(ctx)/s' \
  "storage:TestConfigOwnershipIsTakenOverAfterTheDatabaseDropsTheLock" \
  "api:TestConfigPlaneRecoversAfterTheDatabaseDropsTheLock"

# M2: the supervisor gives up after the first failed take-over.
run_mutation "M2" "internal/core/config_supervisor.go" \
  "the supervisor gives up after the first failed take-over" \
  's/(\t\t\tslog\.Warn\("config ownership re-acquire failed"[^\n]*\n)/$1\t\t\treturn\n/' \
  "core:TestConfigSupervisorKeepsRetryingWhileAPeerHoldsTheLock"

# M3: the supervisor rebuilds the index while it does not own the lock.
run_mutation "M3" "internal/core/config_supervisor.go" \
  "the index is rebuilt without owning the lock" \
  's/(\t\t\terr := st\.AcquireConfigOwnership\(acqCtx\)\n\t\t\tcancel\(\)\n)/$1\t\t\tif r != nil {\n\t\t\t\trelCtx, relCancel := context.WithTimeout(ctx, 10*time.Second)\n\t\t\t\t_ = r.Reload(relCtx)\n\t\t\t\trelCancel()\n\t\t\t}\n/' \
  "core:TestConfigSupervisorKeepsRetryingWhileAPeerHoldsTheLock"

# M4: the start-up wiring stops standing by and exits instead.
run_mutation "M4" "internal/app/app.go" \
  "the second instance exits instead of standing by" \
  's/\t\tif !errors\.Is\(err, storage\.ErrConfigHeldByPeer\) \{\n\t\t\treturn err\n\t\t\}\n/\t\treturn err\n/' \
  "app:TestStandbyInstanceStaysUpAndTakesOverWhenThePeerReleasesTheLock"

# M5: the sweeper guard is removed, so a config without a sweep interval
# panics the process from a background goroutine.
run_mutation "M5" "internal/core/sweeper.go" \
  "the sweeper guard is removed (a zero interval panics the process)" \
  's/\tif cfg == nil \|\| cfg\.SweepInterval <= 0 \{.*?\n\t\}\n//s' \
  "core:TestStartNamingSweeperWithoutAnIntervalDoesNotPanic" \
  "app:TestStandbyInstanceStaysUpAndTakesOverWhenThePeerReleasesTheLock"

restore_pristine

echo
echo "== summary =="
printf '  mutations: %d   caught: %d   failed: %d\n' "$TOTAL" "$CAUGHT" "$FAILED"
if [ "$FAILED" -ne 0 ]; then
  echo "  RESULT: FAILED — at least one mutation was not caught."
  HARNESS_FINISHED=1
  exit 1
fi
echo "  RESULT: PASSED — every mutation was caught by a named criterion."
HARNESS_FINISHED=1
exit 0
