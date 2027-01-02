#!/usr/bin/env bash
# Backend restart under held POP3 sessions (docs-internal#652): the accounts
# are emptied and filled, the POP3 job holds one session per account that
# retrieves, reads again and deletes, the backend pod that serves them is
# deleted SURV_RESTART_AT seconds in, and the run reports the rows, the lost
# sessions, the wrong answers, pop3-login's resume counters and lines, and per
# account the messages and read marks IMAP finds against what the sessions
# logged. Next to the pop3-login log it keeps the directors' log and the log of
# the deleted backend pod. It exits 1 when the job hung or left no summary, or
# not every client logged in.
#
# Usage:
#   KUBECONFIG=~/.kube/sbox.yaml bash hack/stand/survival-pop3.sh ~/windows/<name>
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
# shellcheck source=hack/stand/session.sh
. "$REPO/hack/stand/session.sh"
# shellcheck source=hack/sandbox/creds.sh
. "$REPO/hack/sandbox/creds.sh"

# The store and accounts, apart from every other stand script's accounts;
# they are emptied and filled at the start.
SURV_RANGE="${SURV_RANGE:-d00002.test:76:80}"
# Where the homes of the range are: /var/mail/nfs for the accounts on NFS.
SURV_HOME_ROOT="${SURV_HOME_ROOT:-/var/mail/vhosts}"
SURV_FILL="${SURV_FILL:-40}"
# A held session keeps its maildrop locked: one client per account at most.
SURV_CLIENTS="${SURV_CLIENTS:-5}"
SURV_HOLD="${SURV_HOLD:-60}"
SURV_PACE="${SURV_PACE:-1s}"
SURV_RETR="${SURV_RETR:-10}"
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
JOB=yarilo-survival-pop3

# survival_pop3_report prints, from the rows and the job log, the sessions
# lost, the command errors and the wrong answers; it judges none of them.
survival_pop3_report() {
  local lost
  lost=$(grep -c '"msg":"pop3: session lost' "$2" || true)
  awk -v lost="$lost" '
    $1 == "first" { next }
    { e = $(NF - 1); op = $0; sub(/ +[0-9.]+ +[0-9.]+ +[0-9.]+$/, "", op) }
    op ~ / check$/ { if (e > 0) { wrong += e; wlist = wlist (wlist ? ", " : "") op " " e }; next }
    e > 0 { errs += e; list = list (list ? ", " : "") op " " e }
    END {
      printf "sessions lost: %d\n", lost
      printf "command errors: %d%s\n", errs, (list ? " (" list ")" : "")
      printf "wrong answers: %d%s\n", wrong, (wlist ? " (" wlist ")" : "")
    }' "$1"
}

# survival_pop3_expect prints, per account, from the job log's "held session
# ended" lines, how many messages QUITs removed and how many retrieved ones
# are left: "user gone read".
survival_pop3_expect() {
  { grep '"msg":"pop3: held session ended"' "$1" || true; } | awk '
    function field(name,   v) {
      if (!match($0, "\"" name "\":\"[^\"]*\"")) return ""
      v = substr($0, RSTART, RLENGTH); sub("^\"" name "\":\"", "", v); sub(/"$/, "", v); return v
    }
    {
      u = field("user"); users[u] = 1
      n = split(field("retrieved"), r, ","); for (i = 1; i <= n; i++) if (r[i] != "") read[u, r[i]] = 1
      if ($0 ~ /"quit":true/) { n = split(field("deleted"), d, ","); for (i = 1; i <= n; i++) if (d[i] != "") gone[u, d[i]] = 1 }
    }
    END {
      for (k in gone) { split(k, p, SUBSEP); g[p[1]]++ }
      for (k in read) { split(k, p, SUBSEP); if (!(k in gone)) s[p[1]]++ }
      for (u in users) printf "%s %d %d\n", u, g[u], s[u]
    }' | sort
}

# survival_pop3_found prints "messages read" from an IMAP answer to EXAMINE and
# SEARCH SEEN.
survival_pop3_found() {
  awk '/^\* [0-9]+ EXISTS/ { n = $2 } /^\* SEARCH/ { s = NF - 2 } END { printf "%d %d\n", n, s }'
}

# survival_pop3_marks prints per account the messages and read marks found
# against the ones expected, and a line of how many accounts match. $1 is the
# expectation, $2 a file of "user messages read" found, $3 the fill.
survival_pop3_marks() {
  awk -v fill="$3" '
    FILENAME == ARGV[1] { gone[$1] = $2; read[$1] = $3; next }
    {
      wm = fill - gone[$1]; wr = read[$1] + 0; n++
      ok = ($2 == wm && $3 == wr); if (ok) good++
      printf "%s messages %d (want %d) read %d (want %d)%s\n", $1, $2, wm, $3, wr, (ok ? "" : " MISMATCH")
    }
    END { printf "read marks and messages: %d of %d accounts match\n", good, n }' "$1" "$2"
}

# survival_pop3_verdict prints why the run failed, nothing when it passed: any
# wrong answer fails it, and so does an account of $4, the marks, that does
# not match or no account checked.
survival_pop3_verdict() {
  local result="$1" clients="$2" rows="$3" marks="$4" logins wrong match why=""
  [ "$result" = hung ] && { printf 'job hung'; return; }
  [ -s "$rows" ] || { printf 'job %s without a summary' "$result"; return; }
  logins=$(awk '$1 == "PASS" { print $2 - $3 }' "$rows")
  [ "${logins:-0}" -ge "$clients" ] || why="${logins:-0} logins for $clients clients"
  wrong=$(survival_wrong "$rows")
  [ "$wrong" -eq 0 ] || why="${why:+$why; }wrong answers: $wrong"
  match=$(sed -n 's/^read marks and messages: \([0-9]*\) of \([0-9]*\) accounts match$/\1 \2/p' "$marks")
  case "$match" in
    "" | "0 0" | *" 0") why="${why:+$why; }no account checked" ;;
    *) [ "${match% *}" = "${match#* }" ] || why="${why:+$why; }accounts that do not match: $(( ${match#* } - ${match% *} )) of ${match#* }" ;;
  esac
  printf '%s' "$why"
}

counters() { login_counters pop3-login "$(survival_resume_series pop3)"; }

mkdir -p "$OUT"
exec > >(tee "$OUT/survival.log") 2>&1
IFS=: read -r dom from to <<< "$SURV_RANGE"
user="u${from}@${dom}"
accounts=$((to - from + 1))
echo "-- tooling: $(git -C "$REPO" log --oneline -1) image=$(kube get pod yarilo-backend-0 -o jsonpath='{.spec.containers[0].image}')"
echo "-- survival: range=$SURV_RANGE fill=$SURV_FILL clients=$SURV_CLIENTS hold=${SURV_HOLD}s pace=$SURV_PACE retr=$SURV_RETR duration=${SURV_DURATION}s restart_at=${SURV_RESTART_AT}s delete=$SURV_DELETE client_timeout=${SURV_CLIENT_TIMEOUT}s"
[ "$SURV_CLIENTS" -le "$accounts" ] || { echo "FAIL SURV_CLIENTS $SURV_CLIENTS above the $accounts accounts of $SURV_RANGE: a held session locks its maildrop"; exit 1; }

WINDOW=$(kube get cm yarilo -o jsonpath='{.data.yarilo\.yaml}' | survival_resume_window || true)
echo "-- login.backend_resume_window: ${WINDOW:-absent, the release has no resume}"
[ "$SURV_CLIENT_TIMEOUT" -gt "${WINDOW:-0}" ] || { echo "FAIL SURV_CLIENT_TIMEOUT $SURV_CLIENT_TIMEOUT must be above login.backend_resume_window $WINDOW"; exit 1; }
DIRECTORS=$(kube get pods -l app.kubernetes.io/component=director -o go-template='{{range .items}}{{if not .metadata.deletionTimestamp}}{{.metadata.name}}{{"\n"}}{{end}}{{end}}' | tr '\n' ' ')
DIRECTOR=${DIRECTORS%% *}

# Empty and fill: every message starts unread, so the read marks after the
# run are the sessions' own.
for p in $(kube get pods -l app.kubernetes.io/component=backend -o name | cut -d/ -f2); do
  kube exec "$p" -c yarilo-imap -- sh -c \
    "for n in \$(seq $from $to); do rm -rf \"$SURV_HOME_ROOT/$dom/u\${n}@$dom\"; done" > /dev/null
done
YARILO_NS="$NS" YARILO_FILL_DOMAIN="$dom" bash "$REPO/hack/stand/fill-mailboxes.sh" "$from" "$to" "$SURV_FILL" > "$OUT/fill.txt" 2>&1 ||
  { echo "FAIL the fill of $SURV_RANGE did not take ($OUT/fill.txt)"; exit 1; }
echo "-- filled $SURV_RANGE with $SURV_FILL messages each"

sed -e "/^        # /d" -e "/- -uidl$/d" -e "/- -max-errors-in-row=/d" \
    -e "s|- -users=.*|- -users=u${from}@${dom}:$accounts|" \
    -e "s|- -concurrency=.*|- -concurrency=$SURV_CLIENTS|" \
    -e "s|- -duration=.*|- -duration=${SURV_DURATION}s|" \
    -e "s|- -retr=.*|- -retr=$SURV_RETR|" \
    -e "s|- -interval=.*|- -interval=0\n        - -json\n        - -hold=${SURV_HOLD}s\n        - -pace=$SURV_PACE\n        - -delete\n        - -max-errors-in-row=$SURV_MAX_ERRORS_IN_ROW\n        - -timeout=${SURV_CLIENT_TIMEOUT}s|" \
    -e "s|name: yarilo-loadtest-pop3|name: $JOB|" \
    "$REPO/hack/loadtest/pop3-job.yaml" > "$OUT/job.yaml"
for want in "-timeout=${SURV_CLIENT_TIMEOUT}s" "-hold=${SURV_HOLD}s" "-delete" "-json" "-users=u${from}@${dom}:$accounts" "-retr=$SURV_RETR" "name: $JOB"; do
  grep -qF -- "$want" "$OUT/job.yaml" || { echo "FAIL '$want' not in the rendered job: hack/loadtest/pop3-job.yaml changed shape"; exit 1; }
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
kube logs -l app.kubernetes.io/component=pop3-login --since=15m --tail=-1 > "$OUT/pop3-login.log" 2>&1 || true
kube logs -l app.kubernetes.io/component=director --since=15m --tail=-1 --prefix --max-log-requests=10 > "$OUT/director.log" 2>&1 || true
[ -z "$follower" ] || survival_unfollow "$follower" 30
grep -q . "$OUT/job.log" && survival_whole_log "$OUT/job.log" || { echo "FAIL the job log does not start with the driver's start line: the run is not valid"; exit 1; }
echo "== result: job=$result"
echo "== rows: operation count errors max_ms (a check row's errors are wrong answers)"
survival_rows "$OUT/job.log" > "$OUT/rows.txt"
cat "$OUT/rows.txt"
echo "== report"
survival_pop3_report "$OUT/rows.txt" "$OUT/job.log"
# EXAMINE, not SELECT: the check must not change what it reads.
PASSWORD="$(sandbox_password)"
: > "$OUT/found.txt"
for i in $(seq "$from" "$to"); do
  u="u${i}@${dom}"
  ans=$(YARILO_NS="$NS" stand_session yarilo-backend-0 yarilo-imap yarilo-imap-login 143 60 "a LOGIN $u $PASSWORD\r\nb EXAMINE INBOX\r\nc SEARCH SEEN\r\nd LOGOUT\r\n" 2>/dev/null | tr -d '\r')
  echo "$u $(survival_pop3_found <<< "$ans")" >> "$OUT/found.txt"
done
unset PASSWORD
survival_pop3_expect "$OUT/job.log" > "$OUT/expect.txt"
echo "== messages and read marks per account (IMAP against the sessions' log)"
survival_pop3_marks "$OUT/expect.txt" "$OUT/found.txt" "$SURV_FILL" | tee "$OUT/marks.txt"
counters > "$OUT/counters-after.txt"
echo "== pop3-login counters: series before after"
survival_counters "$OUT/counters-before.txt" "$OUT/counters-after.txt"
echo "== pop3-login resume lines: time message user (the pod was deleted at $deleted)"
survival_resumes "$OUT/pop3-login.log"
echo "== $pod again: created $(kube get pod "$pod" -o jsonpath='{.metadata.creationTimestamp}' 2>/dev/null), Ready since $(kube get pod "$pod" -o jsonpath='{.status.conditions[?(@.type=="Ready")].lastTransitionTime}' 2>/dev/null)"
echo "== directors' answers for $user (first change, last change)"
awk '{ k = $0; sub(/^[0-9]+s /, "", k); if (k != prev) { print; prev = k } }' "$OUT/pins.txt" 2>/dev/null || true
fail=$(survival_pop3_verdict "$result" "$SURV_CLIENTS" "$OUT/rows.txt" "$OUT/marks.txt")
echo "== verdict: ${fail:-ok}"
[ -z "$fail" ] || exit 1
