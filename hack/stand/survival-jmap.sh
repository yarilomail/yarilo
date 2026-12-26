#!/usr/bin/env bash
# Backend restart under JMAP load with push clients (docs-internal#550, §3):
# the JMAP job runs on one store's accounts with EventSource and WebSocket
# clients, the backend pod that serves them is deleted SURV_RESTART_AT seconds
# in, and the run reports errors per operation, the push rows, jmap-login's
# push and retry counters before and after, and what the directors answered
# for the user while the pod was gone. It exits 1 when the job hung or left no
# summary, or a push stream has no tail row or is silent at the end.
#
# Usage:
#   KUBECONFIG=~/.kube/sbox.yaml bash hack/stand/survival-jmap.sh ~/windows/<name>
#
# Runs on the runner, like accept.sh, on whatever image is deployed: the same
# scenario measures the image before a change and the one after it.
set -Eeuo pipefail
trap 'rc=$?; echo "survival: line $LINENO: $BASH_COMMAND exited $rc" >&2' ERR
OUT="${1:?output directory}"
NS="${YARILO_NS:-yarilo-sb}"
export KUBECONFIG="${KUBECONFIG:-$HOME/.kube/config}"
REPO="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"

# The store and accounts, as one JMAP_RANGES entry of accept.sh; the mix,
# clients and fill as accept.sh's JMAP step, so the request rows compare.
SURV_RANGE="${SURV_RANGE:-d00001.test:21:25}"
SURV_CLIENTS="${SURV_CLIENTS:-8}"
SURV_MIX="${SURV_MIX:-read=40,changes=25,flag=15,move=10,import=5,destroy=5}"
SURV_FILL="${SURV_FILL:-200}"
SURV_DURATION="${SURV_DURATION:-90}"
SURV_MAX_ERRORS_IN_ROW="${SURV_MAX_ERRORS_IN_ROW:-0}"
# Push clients held for the run, and the pace they ask events at.
SURV_PUSH_EVENTSOURCE="${SURV_PUSH_EVENTSOURCE:-4}"
SURV_PUSH_WEBSOCKET="${SURV_PUSH_WEBSOCKET:-4}"
SURV_PUSH_PING="${SURV_PUSH_PING:-10s}"
# Seconds into the run the backend pod is deleted, and how long past the run
# the job may take to end.
SURV_RESTART_AT="${SURV_RESTART_AT:-30}"
# graceful: the pod gets SIGTERM and its grace; force: deleted with no grace,
# as close to a crash as the API allows.
SURV_DELETE="${SURV_DELETE:-graceful}"
case "$SURV_DELETE" in
  graceful) DELETE_ARGS=(--wait=false) ;;
  force) DELETE_ARGS=(--grace-period=0 --force --wait=false) ;;
  *) echo "FAIL SURV_DELETE '$SURV_DELETE': graceful or force"; exit 1 ;;
esac
SURV_JOB_GRACE="${SURV_JOB_GRACE:-180}"
# The load clients' own timeout, seconds: above backend_retry_window, so a
# retried request is answered or refused by the proxy, not cut by the client.
SURV_CLIENT_TIMEOUT="${SURV_CLIENT_TIMEOUT:-75}"

kube() { kubectl -n "$NS" --request-timeout=60s "$@"; }

# svc_addr is a client Service's address: the load balancer's, else the first
# externalIPs entry (as accept.sh).
svc_addr() {
  local out lb ext
  out=$(kube get svc "$1" -o jsonpath='{.status.loadBalancer.ingress[0].ip}{"|"}{.spec.externalIPs[0]}' || true)
  case "$out" in *"|"*) lb=${out%%|*} ext=${out#*|} ;; *) lb="" ext="" ;; esac
  printf '%s' "${lb:-$ext}"
}

director_pin() {
  kube exec "$1" -- yarctl -O json director map --user "$2" 2>/dev/null |
    sed -n 's/.*"backend": *"\([^"]*\)".*/\1/p' || true
}

mkdir -p "$OUT"
exec > >(tee "$OUT/survival.log") 2>&1
IFS=: read -r dom from to <<< "$SURV_RANGE"
user="u${from}@${dom}"
echo "-- tooling: $(git -C "$REPO" log --oneline -1) image=$(kube get pod yarilo-backend-0 -o jsonpath='{.spec.containers[0].image}')"
echo "-- survival: range=$SURV_RANGE clients=$SURV_CLIENTS mix=$SURV_MIX fill=$SURV_FILL duration=${SURV_DURATION}s push=es:$SURV_PUSH_EVENTSOURCE,ws:$SURV_PUSH_WEBSOCKET ping=$SURV_PUSH_PING restart_at=${SURV_RESTART_AT}s delete=$SURV_DELETE client_timeout=${SURV_CLIENT_TIMEOUT}s"

MAIL_HOST=$(kube get cm yarilo -o jsonpath='{.data.yarilo\.yaml}' | sed -n 's/.*jmap_base_url: *"https:\/\/\([^"/]*\)".*/\1/p' || true)
JMAP_IP=$(svc_addr yarilo-jmap-login)
[ -n "$MAIL_HOST" ] && [ -n "$JMAP_IP" ] || { echo "FAIL mail host '$MAIL_HOST' or JMAP address '$JMAP_IP' of yarilo-jmap-login not read"; exit 1; }
DIRECTORS=$(kube get pods -l app.kubernetes.io/component=director -o go-template='{{range .items}}{{if not .metadata.deletionTimestamp}}{{.metadata.name}}{{"\n"}}{{end}}{{end}}' | tr '\n' ' ')
DIRECTOR=${DIRECTORS%% *}
# pod_of names the pod holding a backend address, empty when none does.
pod_of() { kube get pods -o wide --no-headers | awk -v ip="${1%%:*}" '$6 == ip {print $1}' | head -1; }
# counters prints jmap-login's push and retry series, each summed over its pods.
counters() {
  local p port
  for p in $(kube get pods -l app.kubernetes.io/component=jmap-login -o name | sed 's#pod/##'); do
    for port in $(kube get pod "$p" -o jsonpath='{range .spec.containers[*].ports[*]}{.containerPort}{"\n"}{end}' | grep -E '^80[0-9]{2}$' | sort -u); do
      kubectl --request-timeout=20s get --raw "/api/v1/namespaces/$NS/pods/$p:$port/proxy/metrics" 2>/dev/null |
        grep -E '^yarilo_jmap_login_(push_backend_silent|push_reconnects|request_retries)_total' || true
    done
  done | awk '{ s[$1] += $2 } END { for (k in s) print k, s[k] }' | sort
}

# survival_rows prints the job summary's rows: operation, count, errors, max ms,
# and the first error under its row.
survival_rows() {
  awk '/^  "commands": \{/ { in_cmds = 1; next }
       in_cmds && /^  \}/ { in_cmds = 0 }
       in_cmds && /^    "[^"]*": \{/ { op = $0; sub(/^    "/, "", op); sub(/": \{.*/, "", op); fe = "" }
       in_cmds && /^      "count": / { n = $2; sub(/,$/, "", n) }
       in_cmds && /^      "errors": / { e = $2; sub(/,$/, "", e) }
       in_cmds && /^      "firstError": / { fe = $0; sub(/^      "firstError": /, "", fe); sub(/,$/, "", fe) }
       in_cmds && /^      "maxMs": / { m = $2; sub(/,$/, "", m); printf "%-28s %6s %6s %10s\n", op, n, e, m; if (fe != "") printf "%-28s first error %s\n", "", fe }' "$1"
}

# survival_counters prints each series' value before and after; a series not
# there before was 0.
survival_counters() {
  awk 'FILENAME == ARGV[1] { b[$1] = $2; next }
       { print $1, ($1 in b ? b[$1] : 0), $2; seen[$1] = 1; n++ }
       END { for (k in b) if (!(k in seen)) { print k, b[k], "gone"; n++ }; if (!n) print "none" }' "$1" "$2"
}

# survival_window prints backend_retry_window from a rendered yarilo.yaml on stdin.
survival_window() {
  sed -n 's/^ *backend_retry_window: *\([0-9][0-9]*\).*/\1/p' | head -1
}

# survival_replies prints the time and the error of each 502 jmap-login gave,
# one per "backend unreachable" line of its log.
survival_replies() {
  grep '"jmap-login: backend unreachable"' "$1" |
    sed -n 's/.*"time":"\([^"]*\)".*"err":"\([^"]*\)".*/\1 \2/p' || true
}

# survival_request_errors prints the errors of the request rows, every row but
# push, and the rows that have them; they are reported, not judged.
survival_request_errors() {
  awk '$1 != "push" && $1 != "first" {
         e = $(NF - 1); n += e
         if (e > 0) { op = $0; sub(/ +[0-9.]+ +[0-9.]+ +[0-9.]+$/, "", op); list = list (list ? ", " : "") op " " e }
       }
       END { printf "%d%s", n, (list ? " (" list ")" : "") }' "$1"
}

# survival_verdict prints why the run failed, nothing when it passed. It reads
# the summary rows, not the job's status: the job fails on any error, gap
# errors after the delete included.
survival_verdict() {
  local result="$1" streams="$2" rows="$3" tails silent why=""
  [ "$result" = hung ] && { printf 'job hung'; return; }
  [ -s "$rows" ] || { printf 'job %s without a summary' "$result"; return; }
  tails=$(awk '$1 == "push" && $3 == "tail" { n += $4 } END { print n + 0 }' "$rows")
  silent=$(awk '$1 == "push" && $3 == "tail" { n += $5 } END { print n + 0 }' "$rows")
  [ "$tails" -eq "$streams" ] || why="$tails tail rows for $streams push streams"
  [ "$silent" -eq 0 ] || why="${why:+$why; }$silent push streams silent at the end"
  printf '%s' "$why"
}

WINDOW=$(kube get cm yarilo -o jsonpath='{.data.yarilo\.yaml}' | survival_window || true)
[ -n "$WINDOW" ] || { echo "FAIL jmap_login_service.backend_retry_window not read from ConfigMap yarilo"; exit 1; }
[ "$SURV_CLIENT_TIMEOUT" -gt "$WINDOW" ] || { echo "FAIL SURV_CLIENT_TIMEOUT $SURV_CLIENT_TIMEOUT must be above backend_retry_window $WINDOW"; exit 1; }

sed -e "/- -max-errors-in-row=/d" \
    -e "s|- -users=.*|- -users=u${from}@${dom}:$((to - from + 1))|" \
    -e "s|- -concurrency=.*|- -concurrency=$SURV_CLIENTS|" \
    -e "s|- -duration=.*|- -duration=${SURV_DURATION}s|" \
    -e "s|- -interval=.*|- -interval=0\n        - -json\n        - -profile=$SURV_MIX\n        - -msgs=$SURV_FILL\n        - -max-errors-in-row=$SURV_MAX_ERRORS_IN_ROW\n        - -push-eventsource=$SURV_PUSH_EVENTSOURCE\n        - -push-websocket=$SURV_PUSH_WEBSOCKET\n        - -push-ping=$SURV_PUSH_PING\n        - -timeout=${SURV_CLIENT_TIMEOUT}s|" \
    -e "s|^      restartPolicy: Never|      restartPolicy: Never\n      hostAliases:\n      - ip: \"$JMAP_IP\"\n        hostnames: [\"$MAIL_HOST\"]|" \
    -e "s|name: yarilo-loadtest-jmap|name: yarilo-survival-jmap|" \
    "$REPO/hack/loadtest/jmap-job.yaml" > "$OUT/job.yaml"
for want in "-timeout=${SURV_CLIENT_TIMEOUT}s" "-push-eventsource=$SURV_PUSH_EVENTSOURCE" "-push-websocket=$SURV_PUSH_WEBSOCKET" "-users=u${from}@${dom}:" "name: yarilo-survival-jmap" "hostnames: [\"$MAIL_HOST\"]"; do
  grep -qF -- "$want" "$OUT/job.yaml" || { echo "FAIL '$want' not in the rendered job: hack/loadtest/jmap-job.yaml changed shape"; exit 1; }
done

kube delete job yarilo-survival-jmap --ignore-not-found --wait=true > /dev/null
counters > "$OUT/counters-before.txt"
kube apply -f "$OUT/job.yaml" > /dev/null
# The clock starts when the driver says it starts, not when the job is made.
waited=0
until grep -q '"loadtest: starting"' <<< "$(kube logs job/yarilo-survival-jmap 2>/dev/null || true)"; do
  [ "$waited" -ge 120 ] && { echo "FAIL the job did not start in 120 s"; kube delete job yarilo-survival-jmap --ignore-not-found > /dev/null; exit 1; }
  sleep 1; waited=$((waited + 1))
done
start=$(date +%s)
echo "-- load started $(date -u +%FT%TZ)"
# A user is pinned at its first login: read where each one landed.
pod=""
for _ in $(seq 1 20); do
  backend=$(director_pin "$DIRECTOR" "$user")
  [ -n "$backend" ] && pod=$(pod_of "$backend") && [ -n "$pod" ] && break
  sleep 1
done
[ -n "$pod" ] || { echo "FAIL $user was not pinned to a pod within 20 s of the start"; kube delete job yarilo-survival-jmap --ignore-not-found > /dev/null; exit 1; }
for i in $(seq "$from" "$to"); do
  b=$(director_pin "$DIRECTOR" "u${i}@${dom}")
  echo "-- u${i}@${dom} on ${b:-not pinned} ($(pod_of "$b"))"
done
echo "-- restarting $user's pod $pod"
left=$(( SURV_RESTART_AT - ($(date +%s) - start) ))
[ "$left" -gt 0 ] && sleep "$left"
deleted=$(date -u +%FT%TZ)
echo "-- deleting $pod at $deleted, $(( $(date +%s) - start )) s in"
kube delete pod "$pod" "${DELETE_ARGS[@]}" > /dev/null 2>&1
# What the directors answer for the user, once a second, until the run ends.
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
  [ "$(kube get job yarilo-survival-jmap -o jsonpath='{.status.succeeded}' 2>/dev/null)" = 1 ] && { result=succeeded; break; }
  [ "$(kube get job yarilo-survival-jmap -o jsonpath='{.status.failed}' 2>/dev/null)" = 1 ] && { result=failed; break; }
  sleep 5
done
kube logs job/yarilo-survival-jmap > "$OUT/job.log" 2>&1 || true
kube delete job yarilo-survival-jmap --ignore-not-found > /dev/null
kube logs -l app.kubernetes.io/component=jmap-login --since=10m --tail=-1 > "$OUT/jmap-login.log" 2>&1 || true
unreachable=$(grep -c '"jmap-login: backend unreachable"' "$OUT/jmap-login.log" || true)
echo "== result: job=$result, jmap-login 'backend unreachable' lines: $unreachable"
echo "== jmap-login 502 replies: time error (the pod was deleted at $deleted)"
survival_replies "$OUT/jmap-login.log"
echo "== rows: operation count errors max_ms (push rows: open, stream = dropped, gap errors = over two pings, tail errors = silent at the end)"
survival_rows "$OUT/job.log" > "$OUT/rows.txt"
cat "$OUT/rows.txt"
echo "== request errors: $(survival_request_errors "$OUT/rows.txt")"
counters > "$OUT/counters-after.txt"
echo "== jmap-login counters: series before after"
survival_counters "$OUT/counters-before.txt" "$OUT/counters-after.txt"
echo "== $pod again: created $(kube get pod "$pod" -o jsonpath='{.metadata.creationTimestamp}' 2>/dev/null), Ready since $(kube get pod "$pod" -o jsonpath='{.status.conditions[?(@.type=="Ready")].lastTransitionTime}' 2>/dev/null)"
echo "== directors' answers for $user (first change, last change)"
awk '{ k = $0; sub(/^[0-9]+s /, "", k); if (k != prev) { print; prev = k } }' "$OUT/pins.txt" 2>/dev/null || true
fail=$(survival_verdict "$result" "$((SURV_PUSH_EVENTSOURCE + SURV_PUSH_WEBSOCKET))" "$OUT/rows.txt")
echo "== verdict: ${fail:-ok}"
[ -z "$fail" ] || exit 1
