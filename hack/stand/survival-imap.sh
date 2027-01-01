#!/usr/bin/env bash
# Backend restart under IMAP load with IDLE clients (docs-internal#635): the
# IMAP job runs on one store's accounts, the mix and SURV_IDLE sessions held in
# IDLE on the same INBOX, the backend pod that serves them is deleted
# SURV_RESTART_AT seconds in (or, with SURV_DELETE=move, the accounts' domain
# moves to the other live backend), and the run reports the rows, how many sessions
# logged in again, imap-login's resume counters before and after, and its
# resume log lines, yarilo-fts's deferred and dropped passes, deferred and
# dropped retractions and count-check reconciles by reason per backend pod, the
# reconcile lines per pod, the searches that stopped waiting for the index since
# the load start, the index lock refusals by holder, and the SEARCH row. Next to the imap-login log
# it keeps the directors' log, the backend logs, the deleted pod's included, the
# yarilo-locks log from the load start and the whole yarilo-fts log of each pod
# left. With SURV_FTS_LOGS, the directory of hack/stand/fts-follow.sh, the
# analyses also read the yarilo-fts logs it kept from the session start
# (#3116). It exits 1 when the job hung or left no summary, not every IDLE
# client opened, or yarilo-fts skipped a message or dropped an index pass.
#
# Usage:
#   KUBECONFIG=~/.kube/sbox.yaml bash hack/stand/survival-imap.sh ~/windows/<name>
#
# Runs on the runner, like accept.sh, on whatever image is deployed: the same
# scenario measures the image before a change and the one after it.
set -Eeuo pipefail
trap 'rc=$?; echo "survival: line $LINENO: $BASH_COMMAND exited $rc" >&2' ERR
OUT="${1:?output directory}"
NS="${YARILO_NS:-yarilo-sb}"
export KUBECONFIG="${KUBECONFIG:-$HOME/.kube/config}"
REPO="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
# shellcheck source=hack/stand/survival-lib.sh
. "$REPO/hack/stand/survival-lib.sh"

# The store and accounts, apart from accept.sh's IMAP and JMAP ranges.
SURV_RANGE="${SURV_RANGE:-d00001.test:26:30}"
SURV_CLIENTS="${SURV_CLIENTS:-8}"
# No LOGOUT: a session that logs in again is what the run counts.
SURV_MIX="${SURV_MIX:-append=20,fetch=30,fetch2=10,store=15,search=5,expunge=5,noop=5,list=5,status=5,select=5,logout=0}"
SURV_FILL="${SURV_FILL:-100}"
SURV_DURATION="${SURV_DURATION:-180}"
SURV_MAX_ERRORS_IN_ROW="${SURV_MAX_ERRORS_IN_ROW:-0}"
# Sessions held in IDLE for the run, and how often each ends it with DONE.
SURV_IDLE="${SURV_IDLE:-8}"
SURV_IDLE_REFRESH="${SURV_IDLE_REFRESH:-20s}"
SURV_RESTART_AT="${SURV_RESTART_AT:-30}"
SURV_DELETE="${SURV_DELETE:-graceful}"
case "$SURV_DELETE" in
  graceful) DELETE_ARGS=(--wait=false) ;;
  force) DELETE_ARGS=(--grace-period=0 --force --wait=false) ;;
  move) ;; # no pod is deleted: the domain moves to the other backend (#3133)
  *) echo "FAIL SURV_DELETE '$SURV_DELETE': graceful, force or move"; exit 1 ;;
esac
SURV_JOB_GRACE="${SURV_JOB_GRACE:-240}"
# The load clients' own timeout, seconds: above login.backend_resume_window,
# so a command the login pod holds through a resume is answered, not cut by
# the client.
SURV_CLIENT_TIMEOUT="${SURV_CLIENT_TIMEOUT:-150}"

# survival_imap_report prints, from the rows, the sessions that logged in again
# and the errors; it judges none of them.
survival_imap_report() {
  awk -v clients="$2" -v idle="$3" '
    $1 == "first" { next }
    { e = $(NF - 1); n = $(NF - 2); op = $0; sub(/ +[0-9.]+ +[0-9.]+ +[0-9.]+$/, "", op) }
    op == "LOGIN" { logins = n }
    op == "IDLE open" { opens = n }
    op == "IDLE stream" { drops = n }
    op == "IDLE count" { shrank = e }
    op != "IDLE stream" && op != "IDLE count" && e > 0 { errs += e; list = list (list ? ", " : "") op " " e }
    END {
      printf "mix sessions logged in again: %d\n", (logins > clients ? logins - clients : 0)
      printf "IDLE sessions opened again: %d, ended by the server: %d\n", (opens > idle ? opens - idle : 0), drops
      printf "IDLE counts that fell with no EXPUNGE: %d\n", shrank
      printf "command errors: %d%s\n", errs, (list ? " (" list ")" : "")
    }' "$1"
}

# survival_imap_verdict prints why the run failed, nothing when it passed.
survival_imap_verdict() {
  local result="$1" idle="$2" rows="$3" lost="$4" opened sep=""
  [ "$result" = hung ] && { printf 'job hung'; return; }
  [ -s "$rows" ] || { printf 'job %s without a summary' "$result"; return; }
  opened=$(awk '$1 == "IDLE" && $2 == "open" { print $3 - $4 }' "$rows")
  [ "${opened:-0}" -ge "$idle" ] || { printf '%s IDLE opens for %s IDLE clients' "${opened:-0}" "$idle"; sep="; "; }
  awk -v sep="$sep" '{ c = $1; $1 = $2 = $3 = ""; sub(/^ +/, ""); printf "%s%s %s", sep, c, $0; sep = "; " }' "$lost"
}

counters() { login_counters imap-login "$(survival_resume_series imap)"; }
FTS_SERIES='^fts_index_(deferred|dropped|retractions_deferred|retractions_dropped|reconciled|reconcile_postponed)_total'
fts_counters() { pod_counters backend "$FTS_SERIES"; }

mkdir -p "$OUT"
exec > >(tee "$OUT/survival.log") 2>&1
IFS=: read -r dom from to <<< "$SURV_RANGE"
user="u${from}@${dom}"
echo "-- tooling: $(git -C "$REPO" log --oneline -1) image=$(kube get pod yarilo-backend-0 -o jsonpath='{.spec.containers[0].image}')"
echo "-- survival: range=$SURV_RANGE clients=$SURV_CLIENTS mix=$SURV_MIX fill=$SURV_FILL duration=${SURV_DURATION}s idle=$SURV_IDLE refresh=$SURV_IDLE_REFRESH restart_at=${SURV_RESTART_AT}s delete=$SURV_DELETE client_timeout=${SURV_CLIENT_TIMEOUT}s"

WINDOW=$(kube get cm yarilo -o jsonpath='{.data.yarilo\.yaml}' | survival_resume_window || true)
echo "-- login.backend_resume_window: ${WINDOW:-absent, the release has no resume}"
[ "$SURV_CLIENT_TIMEOUT" -gt "${WINDOW:-0}" ] || { echo "FAIL SURV_CLIENT_TIMEOUT $SURV_CLIENT_TIMEOUT must be above login.backend_resume_window $WINDOW"; exit 1; }
DIRECTORS=$(kube get pods -l app.kubernetes.io/component=director -o go-template='{{range .items}}{{if not .metadata.deletionTimestamp}}{{.metadata.name}}{{"\n"}}{{end}}{{end}}' | tr '\n' ' ')
DIRECTOR=${DIRECTORS%% *}

sed -e "/- -max-errors-in-row=/d" -e "/- -mailboxes-per-user=/d" -e "/^        # /d" \
    -e "s|- -users=.*|- -users=u${from}@${dom}:$((to - from + 1))|" \
    -e "s|- -concurrency=.*|- -concurrency=$SURV_CLIENTS|" \
    -e "s|- -duration=.*|- -duration=${SURV_DURATION}s|" \
    -e "s|- -msgs=.*|- -msgs=$SURV_FILL|" \
    -e "s|- -interval=.*|- -interval=0\n        - -json\n        - -mailboxes=INBOX\n        - -profile=$SURV_MIX\n        - -max-errors-in-row=$SURV_MAX_ERRORS_IN_ROW\n        - -idle=$SURV_IDLE\n        - -idle-refresh=$SURV_IDLE_REFRESH\n        - -timeout=${SURV_CLIENT_TIMEOUT}s|" \
    -e "s|name: yarilo-loadtest-imap|name: yarilo-survival-imap|" \
    "$REPO/hack/loadtest/imap-job.yaml" > "$OUT/job.yaml"
for want in "-timeout=${SURV_CLIENT_TIMEOUT}s" "-idle=$SURV_IDLE" "-mailboxes=INBOX" "-users=u${from}@${dom}:" "-msgs=$SURV_FILL" "name: yarilo-survival-imap"; do
  grep -qF -- "$want" "$OUT/job.yaml" || { echo "FAIL '$want' not in the rendered job: hack/loadtest/imap-job.yaml changed shape"; exit 1; }
done
! grep -q -- '-mailboxes-per-user' "$OUT/job.yaml" || { echo "FAIL -mailboxes-per-user left in the rendered job"; exit 1; }

kube delete job yarilo-survival-imap --ignore-not-found --wait=true > /dev/null
counters > "$OUT/counters-before.txt"
fts_counters > "$OUT/fts-before.txt"
kube apply -f "$OUT/job.yaml" > /dev/null
waited=0
until grep -q '"loadtest: starting"' <<< "$(kube logs job/yarilo-survival-imap 2>/dev/null || true)"; do
  [ "$waited" -ge 120 ] && { echo "FAIL the job did not start in 120 s"; kube delete job yarilo-survival-imap --ignore-not-found > /dev/null; exit 1; }
  sleep 1; waited=$((waited + 1))
done
start=$(date +%s)
started=$(date -u +%FT%TZ)
echo "-- load started $started"
survival_follow job/yarilo-survival-imap "$OUT/job.log"
jobfollower=$SURV_FOLLOWER
pod=""
for _ in $(seq 1 20); do
  backend=$(director_pin "$DIRECTOR" "$user")
  [ -n "$backend" ] && pod=$(pod_of "$backend") && [ -n "$pod" ] && break
  sleep 1
done
[ -n "$pod" ] || { echo "FAIL $user was not pinned to a pod within 20 s of the start"; kube delete job yarilo-survival-imap --ignore-not-found > /dev/null; exit 1; }
for i in $(seq "$from" "$to"); do
  b=$(director_pin "$DIRECTOR" "u${i}@${dom}")
  echo "-- u${i}@${dom} on ${b:-not pinned} ($(pod_of "$b"))"
done
echo "-- $SURV_DELETE: $user's pod $pod"
left=$(( SURV_RESTART_AT - ($(date +%s) - start) ))
[ "$left" -gt 0 ] && sleep "$left"
deleted=$(date -u +%FT%TZ)
[ "$SURV_DELETE" = move ] || echo "-- deleting $pod at $deleted, $(( $(date +%s) - start )) s in"
# The deleted pod's log: its replacement has the same name, so the log is
# read before a forced delete and followed through a graceful one until the
# container ends.
follower=
if [ "$SURV_DELETE" = move ]; then
  : > "$OUT/backend-deleted.log"
elif [ "$SURV_DELETE" = force ]; then
  kube logs "$pod" --all-containers=true --prefix --tail=-1 > "$OUT/backend-deleted.log" 2>&1 || true
else
  survival_follow "pod/$pod" "$OUT/backend-deleted.log"
  follower=$SURV_FOLLOWER
fi
pod_counters backend "$FTS_SERIES" | grep "^$pod/" > "$OUT/fts-at-delete.txt" || true
if [ "$SURV_DELETE" = move ]; then
  to=$(survival_move "$DIRECTOR" "$dom" "$pod") || { echo "FAIL $to"; kube delete job yarilo-survival-imap --ignore-not-found > /dev/null; exit 1; }
  echo "-- moved $dom from $pod to $to at $deleted, both pods live"
else
  kube delete pod "$pod" "${DELETE_ARGS[@]}" > /dev/null 2>&1
fi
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
  [ "$(kube get job yarilo-survival-imap -o jsonpath='{.status.succeeded}' 2>/dev/null)" = 1 ] && { result=succeeded; break; }
  [ "$(kube get job yarilo-survival-imap -o jsonpath='{.status.failed}' 2>/dev/null)" = 1 ] && { result=failed; break; }
  sleep 5
done
survival_unfollow "$jobfollower" 30
kube delete job yarilo-survival-imap --ignore-not-found > /dev/null
kube logs -l app.kubernetes.io/component=imap-login --since=15m --tail=-1 > "$OUT/imap-login.log" 2>&1 || true
kube logs -l app.kubernetes.io/component=backend --since=15m --tail=-1 --all-containers=true --prefix --max-log-requests=40 > "$OUT/backend.log" 2>&1 || true
kube logs -l app.kubernetes.io/component=director --since=15m --tail=-1 --prefix --max-log-requests=10 > "$OUT/director.log" 2>&1 || true
kube logs -l app.kubernetes.io/component=locks --since-time="$started" --tail=-1 --prefix --max-log-requests=10 > "$OUT/locks.log" 2>&1 || true
# The whole yarilo-fts log of each pod left, past the 15 minutes above.
for p in $(kube get pods -l app.kubernetes.io/component=backend -o name); do
  [ "${p#pod/}" = "$pod" ] && [ "$SURV_DELETE" != move ] || kube logs "$p" -c yarilo-fts --tail=-1 > "$OUT/fts-${p#pod/}.log" 2>&1 || true
done
[ -z "$follower" ] || survival_unfollow "$follower" 30
grep -q . "$OUT/job.log" && survival_whole_log "$OUT/job.log" || { echo "FAIL the job log does not start with the driver's start line: the run is not valid"; exit 1; }
echo "== result: job=$result"
echo "== rows: operation count errors max_ms (IDLE stream = ended by the server, IDLE count errors = fell with no EXPUNGE)"
survival_rows "$OUT/job.log" > "$OUT/rows.txt"
cat "$OUT/rows.txt"
echo "== report"
survival_imap_report "$OUT/rows.txt" "$SURV_CLIENTS" "$SURV_IDLE"
counters > "$OUT/counters-after.txt"
echo "== imap-login counters: series before after"
survival_counters "$OUT/counters-before.txt" "$OUT/counters-after.txt"
fts_counters > "$OUT/fts-after.txt"
echo "== fts counters: pod/series before after ($pod counts again from 0 after its restart)"
survival_counters "$OUT/fts-before.txt" "$OUT/fts-after.txt"
echo "== fts counters of $pod just before its deletion: pod/series before at_delete"
survival_counters "$OUT/fts-before.txt" "$OUT/fts-at-delete.txt" | grep "^$pod/" || echo none
LOGS=("$OUT/backend-deleted.log" "$OUT/backend.log")
if [ -n "${SURV_FTS_LOGS:-}" ]; then
  for f in "$SURV_FTS_LOGS"/fts-*.log; do [ -e "$f" ] && LOGS+=("$f"); done
fi
echo "== logs read by the analyses below: ${LOGS[*]}"
if [ -n "${SURV_FTS_LOGS:-}" ]; then
  echo "== kept yarilo-fts logs: file bytes lines first_line last_line (pod $pod, $SURV_DELETE at $deleted)"
  fts_kept_logs "$SURV_FTS_LOGS"/fts-*.log
fi
echo "== searches that stopped waiting for the index from $started: count first last reason (the deleted pod and the pods left)"
survival_giving_up "$started" "${LOGS[@]}"
survival_fts_lost "$started" "${LOGS[@]}" > "$OUT/fts-lost.txt"
echo "== left out of the index from $started: count first last what (the deleted pod and the pods left)"
if [ -s "$OUT/fts-lost.txt" ]; then cat "$OUT/fts-lost.txt"; else echo none; fi
echo "== count-check reconciles of yarilo-fts from $started: count first last pod excess_1 excess_more max_excess (the deleted pod and the pods left)"
survival_reconciles "$started" "${LOGS[@]}"
echo "== count-check reconciles in the whole saved logs: count first last pod excess_1 excess_more max_excess"
survival_reconciles "" "${LOGS[@]}"
survival_reconcile_follow "${LOGS[@]}" > "$OUT/reconcile-follow.txt"
echo "== count-check reconciles with an excess of one in the whole saved logs, by the nearest EXPUNGE notice of the same user and folder, before or after (Debug lines; each line, with the signed ms and removed or deferred, in $OUT/reconcile-follow.txt): count within_100ms within_1s within_10s farther none"
survival_follow_summary "$OUT/reconcile-follow.txt"
echo "== index lock refusals from $started: count first last kind user folder holder site from held_for (the deleted pod and the pods left)"
survival_lock_holders "$started" "${LOGS[@]}"
echo "== SEARCH row: operation count errors max_ms"
survival_search_rows "$OUT/rows.txt"
echo "== imap-login resume lines: time message user ($SURV_DELETE at $deleted)"
survival_resumes "$OUT/imap-login.log"
echo "== $pod again: created $(kube get pod "$pod" -o jsonpath='{.metadata.creationTimestamp}' 2>/dev/null), Ready since $(kube get pod "$pod" -o jsonpath='{.status.conditions[?(@.type=="Ready")].lastTransitionTime}' 2>/dev/null)"
echo "== directors' answers for $user (first change, last change)"
awk '{ k = $0; sub(/^[0-9]+s /, "", k); if (k != prev) { print; prev = k } }' "$OUT/pins.txt" 2>/dev/null || true
fail=$(survival_imap_verdict "$result" "$SURV_IDLE" "$OUT/rows.txt" "$OUT/fts-lost.txt")
echo "== verdict: ${fail:-ok}"
[ -z "$fail" ] || exit 1
