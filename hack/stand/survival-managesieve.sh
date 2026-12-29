#!/usr/bin/env bash
# Backend restart under ManageSieve load (docs-internal#652): the ManageSieve
# job runs on one store's accounts, the backend pod that serves them is deleted
# SURV_RESTART_AT seconds in, and the run reports the rows, how many sessions
# logged in again, the wrong answers and the TRYLATER outcomes,
# managesieve-login's resume counters before and after, and its resume log
# lines. Next to the managesieve-login log it keeps the directors' log and the
# log of the deleted backend pod. It exits 1 when the job hung or left no
# summary, or not every client logged in.
#
# Usage:
#   KUBECONFIG=~/.kube/sbox.yaml bash hack/stand/survival-managesieve.sh ~/windows/<name>
#
# Runs on the runner, like accept.sh, on whatever image is deployed.
set -Eeuo pipefail
trap 'rc=$?; echo "survival: line $LINENO: $BASH_COMMAND exited $rc" >&2' ERR
OUT="${1:?output directory}"
NS="${YARILO_NS:-yarilo-sb}"
export KUBECONFIG="${KUBECONFIG:-$HOME/.kube/config}"
REPO="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
# shellcheck source=hack/stand/survival-lib.sh
. "$REPO/hack/stand/survival-lib.sh"

# The store and accounts, apart from accept.sh's ranges and the other
# survival scenarios.
SURV_RANGE="${SURV_RANGE:-d00003.test:126:130}"
SURV_CLIENTS="${SURV_CLIENTS:-8}"
# Empty: the driver's default mix.
SURV_MIX="${SURV_MIX:-}"
SURV_SCRIPTS="${SURV_SCRIPTS:-2}"
SURV_DURATION="${SURV_DURATION:-180}"
SURV_MAX_ERRORS_IN_ROW="${SURV_MAX_ERRORS_IN_ROW:-0}"
SURV_RESTART_AT="${SURV_RESTART_AT:-30}"
SURV_DELETE="${SURV_DELETE:-graceful}"
case "$SURV_DELETE" in
  graceful) DELETE_ARGS=(--wait=false) ;;
  force) DELETE_ARGS=(--grace-period=0 --force --wait=false) ;;
  *) echo "FAIL SURV_DELETE '$SURV_DELETE': graceful or force"; exit 1 ;;
esac
SURV_JOB_GRACE="${SURV_JOB_GRACE:-240}"
# The load clients' own timeout, seconds: above login.backend_resume_window,
# so a command the login pod holds through a resume is answered, not cut by
# the client.
SURV_CLIENT_TIMEOUT="${SURV_CLIENT_TIMEOUT:-150}"
JOB=yarilo-survival-managesieve

# survival_sieve_report prints, from the rows, the sessions that logged in
# again, the command errors, the wrong answers and the TRYLATER outcomes; it
# judges none of them.
survival_sieve_report() {
  awk -v clients="$2" '
    $1 == "first" { next }
    { e = $(NF - 1); n = $(NF - 2); op = $0; sub(/ +[0-9.]+ +[0-9.]+ +[0-9.]+$/, "", op) }
    op == "AUTHENTICATE" { logins = n }
    op == "TRYLATER done" { done = n }
    op == "TRYLATER not done" { notdone = n }
    op ~ / check$/ { if (e > 0) { wrong += e; wlist = wlist (wlist ? ", " : "") op " " e }; next }
    e > 0 { errs += e; list = list (list ? ", " : "") op " " e }
    END {
      printf "sessions logged in again: %d\n", (logins > clients ? logins - clients : 0)
      printf "command errors: %d%s\n", errs, (list ? " (" list ")" : "")
      printf "wrong answers: %d%s\n", wrong, (wlist ? " (" wlist ")" : "")
      printf "TRYLATER: %d done, %d not done\n", done, notdone
    }' "$1"
}

# survival_sieve_verdict prints why the run failed, nothing when it passed:
# any wrong answer fails it.
survival_sieve_verdict() {
  local result="$1" clients="$2" rows="$3" logins wrong why=""
  [ "$result" = hung ] && { printf 'job hung'; return; }
  [ -s "$rows" ] || { printf 'job %s without a summary' "$result"; return; }
  logins=$(awk '$1 == "AUTHENTICATE" { print $2 - $3 }' "$rows")
  [ "${logins:-0}" -ge "$clients" ] || why="${logins:-0} logins for $clients clients"
  wrong=$(survival_wrong "$rows")
  [ "$wrong" -eq 0 ] || why="${why:+$why; }wrong answers: $wrong"
  printf '%s' "$why"
}

counters() { login_counters managesieve-login "$(survival_resume_series managesieve)"; }

mkdir -p "$OUT"
exec > >(tee "$OUT/survival.log") 2>&1
IFS=: read -r dom from to <<< "$SURV_RANGE"
user="u${from}@${dom}"
echo "-- tooling: $(git -C "$REPO" log --oneline -1) image=$(kube get pod yarilo-backend-0 -o jsonpath='{.spec.containers[0].image}')"
echo "-- survival: range=$SURV_RANGE clients=$SURV_CLIENTS mix=${SURV_MIX:-default} scripts=$SURV_SCRIPTS duration=${SURV_DURATION}s restart_at=${SURV_RESTART_AT}s delete=$SURV_DELETE client_timeout=${SURV_CLIENT_TIMEOUT}s"

WINDOW=$(kube get cm yarilo -o jsonpath='{.data.yarilo\.yaml}' | survival_resume_window || true)
echo "-- login.backend_resume_window: ${WINDOW:-absent, the release has no resume}"
[ "$SURV_CLIENT_TIMEOUT" -gt "${WINDOW:-0}" ] || { echo "FAIL SURV_CLIENT_TIMEOUT $SURV_CLIENT_TIMEOUT must be above login.backend_resume_window $WINDOW"; exit 1; }
DIRECTORS=$(kube get pods -l app.kubernetes.io/component=director -o go-template='{{range .items}}{{if not .metadata.deletionTimestamp}}{{.metadata.name}}{{"\n"}}{{end}}{{end}}' | tr '\n' ' ')
DIRECTOR=${DIRECTORS%% *}

extra="- -json\n        - -max-errors-in-row=$SURV_MAX_ERRORS_IN_ROW\n        - -timeout=${SURV_CLIENT_TIMEOUT}s"
[ -n "$SURV_MIX" ] && extra="$extra\n        - -profile=$SURV_MIX"
sed -e "/^        # /d" \
    -e "s|- -users=.*|- -users=u${from}@${dom}:$((to - from + 1))|" \
    -e "s|- -concurrency=.*|- -concurrency=$SURV_CLIENTS|" \
    -e "s|- -duration=.*|- -duration=${SURV_DURATION}s|" \
    -e "s|- -scripts=.*|- -scripts=$SURV_SCRIPTS|" \
    -e "s|- -interval=.*|- -interval=0\n        $extra|" \
    -e "s|name: yarilo-loadtest-managesieve|name: $JOB|" \
    "$REPO/hack/loadtest/managesieve-job.yaml" > "$OUT/job.yaml"
for want in "-timeout=${SURV_CLIENT_TIMEOUT}s" "-json" "-users=u${from}@${dom}:" "-scripts=$SURV_SCRIPTS" "-starttls" "name: $JOB"; do
  grep -qF -- "$want" "$OUT/job.yaml" || { echo "FAIL '$want' not in the rendered job: hack/loadtest/managesieve-job.yaml changed shape"; exit 1; }
done

kube delete job "$JOB" --ignore-not-found --wait=true > /dev/null
counters > "$OUT/counters-before.txt"
kube apply -f "$OUT/job.yaml" > /dev/null
waited=0
until grep -q '"loadtest: starting"' <<< "$(kube logs "job/$JOB" 2>/dev/null || true)"; do
  [ "$waited" -ge 120 ] && { echo "FAIL the job did not start in 120 s"; kube delete job "$JOB" --ignore-not-found > /dev/null; exit 1; }
  sleep 1; waited=$((waited + 1))
done
start=$(date +%s)
echo "-- load started $(date -u +%FT%TZ)"
survival_follow "job/$JOB" "$OUT/job.log"
jobfollower=$SURV_FOLLOWER
pod=""
for _ in $(seq 1 20); do
  backend=$(director_pin "$DIRECTOR" "$user")
  [ -n "$backend" ] && pod=$(pod_of "$backend") && [ -n "$pod" ] && break
  sleep 1
done
[ -n "$pod" ] || { echo "FAIL $user was not pinned to a pod within 20 s of the start"; kube delete job "$JOB" --ignore-not-found > /dev/null; exit 1; }
for i in $(seq "$from" "$to"); do
  b=$(director_pin "$DIRECTOR" "u${i}@${dom}")
  echo "-- u${i}@${dom} on ${b:-not pinned} ($(pod_of "$b"))"
done
echo "-- restarting $user's pod $pod"
left=$(( SURV_RESTART_AT - ($(date +%s) - start) ))
[ "$left" -gt 0 ] && sleep "$left"
deleted=$(date -u +%FT%TZ)
echo "-- deleting $pod at $deleted, $(( $(date +%s) - start )) s in"
# The deleted pod's log: its replacement has the same name, so the log is
# read before a forced delete and followed through a graceful one until the
# container ends.
follower=
if [ "$SURV_DELETE" = force ]; then
  kube logs "$pod" --all-containers=true --prefix --tail=-1 > "$OUT/backend-deleted.log" 2>&1 || true
else
  survival_follow "pod/$pod" "$OUT/backend-deleted.log"
  follower=$SURV_FOLLOWER
fi
kube delete pod "$pod" "${DELETE_ARGS[@]}" > /dev/null 2>&1
end=$(( start + SURV_DURATION ))
while [ "$(date +%s)" -lt "$end" ]; do
  line="$(( $(date +%s) - start ))s"
  for d in $DIRECTORS; do line="$line $d=$(director_pin "$d" "$user")"; done
  echo "$line" >> "$OUT/pins.txt"
  sleep 1
done
deadline=$(( end + SURV_JOB_GRACE ))
result=hung
while [ "$(date +%s)" -lt "$deadline" ]; do
  [ "$(kube get job "$JOB" -o jsonpath='{.status.succeeded}' 2>/dev/null)" = 1 ] && { result=succeeded; break; }
  [ "$(kube get job "$JOB" -o jsonpath='{.status.failed}' 2>/dev/null)" = 1 ] && { result=failed; break; }
  sleep 5
done
survival_unfollow "$jobfollower" 30
kube delete job "$JOB" --ignore-not-found > /dev/null
kube logs -l app.kubernetes.io/component=managesieve-login --since=15m --tail=-1 > "$OUT/managesieve-login.log" 2>&1 || true
kube logs -l app.kubernetes.io/component=director --since=15m --tail=-1 --prefix --max-log-requests=10 > "$OUT/director.log" 2>&1 || true
[ -z "$follower" ] || survival_unfollow "$follower" 30
grep -q . "$OUT/job.log" && survival_whole_log "$OUT/job.log" || { echo "FAIL the job log does not start with the driver's start line: the run is not valid"; exit 1; }
echo "== result: job=$result"
echo "== rows: operation count errors max_ms (a check row's errors are wrong answers)"
survival_rows "$OUT/job.log" > "$OUT/rows.txt"
cat "$OUT/rows.txt"
echo "== report"
survival_sieve_report "$OUT/rows.txt" "$SURV_CLIENTS"
counters > "$OUT/counters-after.txt"
echo "== managesieve-login counters: series before after"
survival_counters "$OUT/counters-before.txt" "$OUT/counters-after.txt"
echo "== managesieve-login resume lines: time message user (the pod was deleted at $deleted)"
survival_resumes "$OUT/managesieve-login.log"
echo "== $pod again: created $(kube get pod "$pod" -o jsonpath='{.metadata.creationTimestamp}' 2>/dev/null), Ready since $(kube get pod "$pod" -o jsonpath='{.status.conditions[?(@.type=="Ready")].lastTransitionTime}' 2>/dev/null)"
echo "== directors' answers for $user (first change, last change)"
awk '{ k = $0; sub(/^[0-9]+s /, "", k); if (k != prev) { print; prev = k } }' "$OUT/pins.txt" 2>/dev/null || true
fail=$(survival_sieve_verdict "$result" "$SURV_CLIENTS" "$OUT/rows.txt")
echo "== verdict: ${fail:-ok}"
[ -z "$fail" ] || exit 1
