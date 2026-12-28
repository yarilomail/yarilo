#!/usr/bin/env bash
# Stage 1 under disk load (docs-internal#635): mail load from yarilo-loadtest
# on users of the same storage keeps the disk busy while one arm runs.
#
#   DL_ARM=idle    DL_IDLE_SESSIONS sessions in IDLE on one INBOX of
#                  DL_IDLE_FOLDER messages, a delivery into it
#                  DL_IDLE_DELIVER_RATE times a second: the
#                  delivery rate and time, and the time from a delivery to the
#                  EXISTS that shows it. Before the load the INBOX is
#                  brought to DL_IDLE_FOLDER messages over IMAP: the newest
#                  over it are expunged, and a folder that holds another
#                  count after that makes the arm not valid. So the arms of
#                  a window start from the same folder.
#   DL_ARM=resume  survival-imap.sh with SURV_DELETE=force, first with no
#                  background load, then with it: resume seconds, sessions
#                  dropped by reason, mix logins again. Over the threshold
#                  when either run dropped a session with reason window.
#                  The background runs on users the director places off the
#                  backend the run deletes, at least DL_BG_RESUME_MIN of each
#                  store; the disk delta over a deleted pod is a lower bound.
#   DL_ARM=compare the idle arm of an A/B/A window: three idle runs given
#                  as directories, A B A. Over the threshold when the median
#                  delivery time of B is more than DL_DELIVER_RISE_PCT % over
#                  the higher A, or when one of the runs is not valid. One
#                  serial client on a schedule cannot show a rate above the
#                  schedule, so the time is the measure, not the rate.
#
# A job does not remove itself: its log and status (conditions, exit code and
# reason) are kept as soon as it ends, and a job that fails ends the wait.
#
# The disk figures come before the background starts and when it ends, from cadvisor of the node
# (file system bytes, operations and I/O time of the yarilo pods) and, unless
# DL_PROCESS_METRICS=absent (an image before yarilo#3042), from the backend
# pods (bytes and operations by process; time of fsync, message write and
# index journal write; bytes by storage operation). An empty read stops the run before the load starts and keeps
# the read's error text. A run whose background LMTP started more than
# DL_LATE_PCT % of its deliveries late is not valid: the disk load it meant to
# make did not run. In the resume arm only the late starts outside the delete
# window (from the delete to the last resumed session) count; those in it are
# a result, printed per 10 s on the axis of the delete with the second each
# director stopped giving the deleted address (yarilo-loadtest 0.13.0 or
# later: it prints each late start).
#
# Usage:
#   KUBECONFIG=~/.kube/sbox.yaml DL_ARM=idle bash hack/stand/disk-load.sh ~/windows/<name>
#   DL_ARM=compare bash hack/stand/disk-load.sh ~/windows/<name> <A dir> <B dir> <A dir>
#
# Runs on the runner, on whatever image is deployed: an A/B/A comparison is
# three idle runs, a deploy of the arm image before each, then DL_ARM=compare.
set -Eeuo pipefail
trap 'rc=$?; echo "disk-load: line $LINENO: $BASH_COMMAND exited $rc" >&2' ERR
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

DL_ARM="${DL_ARM:-idle}"
DL_NODE="${DL_NODE:-sb-k8s-01}"
DL_IMAGE="${DL_IMAGE:-ghcr.io/yarilomail/yarilo-loadtest:0.13.1}"
DL_PROCESS_METRICS="${DL_PROCESS_METRICS:-required}"
# Background load: other users than the arms, on maildir and sdbox.
DL_BG_USERS="${DL_BG_USERS:-u51@d00002.test:50,u101@d00003.test:50}"
DL_BG_DURATION="${DL_BG_DURATION:-600}"
DL_BG_RATE="${DL_BG_RATE:-10}"
DL_BG_LMTP_CLIENTS="${DL_BG_LMTP_CLIENTS:-16}"
DL_BG_IMAP_CLIENTS="${DL_BG_IMAP_CLIENTS:-16}"
DL_BG_IMAP_MIX="${DL_BG_IMAP_MIX:-append=45,fetch2=45,select=10}"
# Seconds the background runs before an arm starts.
DL_BG_WARMUP="${DL_BG_WARMUP:-60}"
# The background users keep what every run delivers and appends, and a full
# quota refuses the next delivery (docs-internal#651): before the background
# starts, each of these folders of each background user is brought down to at
# most DL_BG_FOLDER_MAX messages, oldest first.
DL_BG_FOLDER_MAX="${DL_BG_FOLDER_MAX:-200}"
DL_BG_FOLDERS="${DL_BG_FOLDERS:-INBOX Load1 Load2 Load3 Load4}"
# Arm resume: background users of each store that the directors place off the
# backend the run deletes.
DL_BG_RESUME_MIN="${DL_BG_RESUME_MIN:-20}"
DL_LATE_PCT="${DL_LATE_PCT:-1}"
# Arm idle across an A/B/A window: how far B's median delivery time may rise
# over the higher A.
DL_DELIVER_RISE_PCT="${DL_DELIVER_RISE_PCT:-10}"
# Arm idle.
DL_IDLE_USER="${DL_IDLE_USER:-u31@d00001.test}"
DL_IDLE_SESSIONS="${DL_IDLE_SESSIONS:-20}"
# A run adds about 840 messages; the quota of u31 refused at about 2195
# (docs-internal#651).
DL_IDLE_FOLDER="${DL_IDLE_FOLDER:-1000}"
DL_IDLE_DELIVER_RATE="${DL_IDLE_DELIVER_RATE:-2}"
DL_IDLE_DURATION="${DL_IDLE_DURATION:-420}"
# Seconds a job may run past its duration (the fill of a large folder).
DL_JOB_GRACE="${DL_JOB_GRACE:-900}"
# Seconds between two reads of the job states while the script waits.
DL_POLL="${DL_POLL:-5}"
LMTP_ADDR="${DL_LMTP_ADDR:-yarilo-lmtp-login.$NS.svc.cluster.local:24}"
# Seconds one IMAP conversation of the folder step may take (an expunge of
# a few thousand messages).
DL_FOLDER_LIMIT="${DL_FOLDER_LIMIT:-300}"

case "$DL_ARM" in idle | resume | compare) ;; *) echo "FAIL DL_ARM '$DL_ARM': idle, resume or compare"; exit 1 ;; esac
case "$DL_PROCESS_METRICS" in required | absent) ;; *) echo "FAIL DL_PROCESS_METRICS '$DL_PROCESS_METRICS': required or absent"; exit 1 ;; esac

# dl_rows prints a loadtest summary's rows: operation, count, errors, per
# second, median, p95 and max ms, and the first error under its row.
dl_rows() {
  awk '/^  "commands": \{/ { in_cmds = 1; next }
       in_cmds && /^  \}/ { in_cmds = 0 }
       in_cmds && /^    "[^"]*": \{/ { op = $0; sub(/^    "/, "", op); sub(/": \{.*/, "", op); fe = ""; ps = md = p95 = "-" }
       in_cmds && /^      "count": / { n = $2; sub(/,$/, "", n) }
       in_cmds && /^      "errors": / { e = $2; sub(/,$/, "", e) }
       in_cmds && /^      "firstError": / { fe = $0; sub(/^      "firstError": /, "", fe); sub(/,$/, "", fe) }
       in_cmds && /^      "perSecond": / { ps = $2; sub(/,$/, "", ps) }
       in_cmds && /^      "medianMs": / { md = $2; sub(/,$/, "", md) }
       in_cmds && /^      "p95Ms": / { p95 = $2; sub(/,$/, "", p95) }
       in_cmds && /^      "maxMs": / { m = $2; sub(/,$/, "", m)
         printf "%-16s %7s %6s %8s %10s %10s %10s\n", op, n, e, ps, md, p95, m
         if (fe != "") printf "%-16s first error %s\n", "", fe }' "$1"
}

# dl_late prints the background LMTP's deliveries and late starts, from its
# rows, and why the run is not valid when more than pct % started late.
dl_late() {
  awk -v pct="$2" '$1 == "DATA" { n = $2 } $1 == "RATE" && $2 == "late" { late = $3 }
    END {
      printf "background deliveries %d, started late %d\n", n, late
      if (!n) { print "NOT VALID: the background LMTP made no delivery"; exit }
      if (pct != "-" && late * 100 > n * pct) printf "NOT VALID: %d late is above %s %% of %d deliveries\n", late, pct, n
    }' "$1"
}

# dl_axis prints one run of survival-imap.sh on a time axis from its pod
# delete: the second each director stopped giving the deleted address, the
# seconds of the first and the last resumed session. With the background
# LMTP log, the rate and the late share, it adds the late starts per 10 s and
# splits them at the delete window (from the delete to the last resumed
# session): late starts in it are a result, and only those outside it make
# the run not valid when above pct % of the deliveries outside it.
# Args: survival output, survival directory, user; then LMTP log, rate, pct.
dl_axis() {
  awk -v user="$3" -v pins="$2/pins.txt" -v lmtp="${4:-}" -v rate="${5:-0}" -v pct="${6:-0}" '
    function epoch(s,  y, mo, d, se) {
      y = substr(s, 1, 4) + 0; mo = substr(s, 6, 2) + 0; d = substr(s, 9, 2) + 0
      se = substr(s, 18); sub(/Z$/, "", se)
      if (mo <= 2) { y--; mo += 12 }
      d = 365 * y + int(y / 4) - int(y / 100) + int(y / 400) + int((153 * (mo - 3) + 2) / 5) + d - 719469
      return d * 86400 + substr(s, 12, 2) * 3600 + substr(s, 15, 2) * 60 + se
    }
    function bin(x) { return (x < 0 ? -int((-x + 9.999999) / 10) : int(x / 10)) * 10 }
    $1 == "--" && $2 == user && $3 == "on" && ip == "" { ip = $4 }
    $1 == "--" && $2 == "deleting" && $4 == "at" { sub(/,$/, "", $5); del = epoch($5); at = $6 + 0; pod = $3 }
    /^== imap-login resume lines/ { inres = 1; next }
    /^== / { inres = 0 }
    inres && $2 == "session" && $3 == "resumed" { t = epoch($1) - del; if (t >= 0) { if (first == "" || t < first) first = t; if (t > last) last = t } }
    END {
      if (del == "") { print "NOT VALID: no delete in the survival output"; exit }
      printf "-- axis from the delete of %s (%s), %d s into the run\n", pod, ip, at
      while ((getline l < pins) > 0) {
        n = split(l, f, " "); s = f[1] + 0
        for (i = 2; i <= n; i++) {
          split(f[i], kv, "="); name = kv[1]
          if (!(name in seen)) { seen[name] = 1; names[++nn] = name }
          if (s >= at && kv[2] != ip && !(name in stop)) stop[name] = s - at
        }
      }
      for (i = 1; i <= nn; i++)
        if (names[i] in stop) printf "director %s stopped giving %s at +%d s\n", names[i], ip, stop[names[i]]
        else printf "director %s gave %s in every sample after the delete\n", names[i], ip
      if (first == "") { print "NOT VALID: no session resumed after the delete"; exit }
      printf "sessions resumed from +%.1f s to +%.1f s\n", first, last
      if (lmtp == "") exit
      while ((getline l < lmtp) > 0) {
        if (l ~ /"msg":"loadtest: late start"/ && l ~ /"row":"RATE late"/) {
          p = l; sub(/.*"planned":"/, "", p); sub(/".*/, "", p); t = epoch(p) - del
          lines++; b = bin(t); cnt[b]++
          if (t >= 0 && t <= last) inw++
        }
        if (l ~ /^    "DATA": \{/) data = 1
        if (data && l ~ /^      "count": /) { n = l; sub(/.*: /, "", n); sub(/,$/, "", n); total = n + 0; data = 0 }
        if (l ~ /^    "RATE late": \{/) rl = 1
        if (rl && l ~ /^      "count": /) { n = l; sub(/.*: /, "", n); sub(/,$/, "", n); late = n + 0; rl = 0 }
      }
      if (lines != late) { printf "NOT VALID: %d late lines for %d late starts: the loadtest image prints no late line\n", lines, late; exit }
      m = 0; for (b in cnt) keys[++m] = b + 0
      for (i = 1; i <= m; i++) for (j = i + 1; j <= m; j++) if (keys[j] < keys[i]) { x = keys[i]; keys[i] = keys[j]; keys[j] = x }
      for (i = 1; i <= m; i++) printf "late from %+d s: %d\n", keys[i], cnt[keys[i]]
      win = int(last * rate + 0.5); out = total - win; outl = late - inw
      printf "late in the delete window (+0 to +%.1f s): %d; outside it: %d of %d deliveries\n", last, inw, outl, out
      if (out <= 0) { print "NOT VALID: no delivery outside the delete window"; exit }
      if (outl * 100 > out * pct) printf "NOT VALID: %d late outside the delete window is above %s %% of %d deliveries\n", outl, pct, out
    }' "$1"
}

# dl_series_delta prints after less before per counter name, summed over its
# series: a cadvisor name over its labels, a backend name over its pods ($3
# is cadvisor or backend). A series that started again counts its after
# value, a new one counts in full and one gone counts nothing; the last line
# then says the sums are a lower bound.
dl_series_delta() {
  local out
  out=$(awk -v mode="$3" '
    function name(k) { if (mode == "cadvisor") sub(/\{.*/, "", k); else sub(/\|.*/, "", k); return k }
    FILENAME == ARGV[1] { b[$1] = $2; next }
    { n = name($1); seen[$1] = 1
      if (!($1 in b)) d = $2
      else if ($2 + 0 >= b[$1] + 0) d = $2 - b[$1]
      else { d = $2; reset++ }
      s[n] += d }
    END { for (k in b) if (!(k in seen)) { gone++; n = name(k); s[n] += 0 }
          for (n in s) printf "%s %.0f\n", n, s[n]
          if (reset + gone > 0) printf "~ lower bound: %d series started again and %d ended between the two reads\n", reset, gone }' "$1" "$2")
  grep -v '^~ ' <<< "$out" | sort
  grep '^~ ' <<< "$out" || true
}

# dl_window_drops prints the sessions dropped with reason window between two
# reads of imap-login's counters.
dl_window_drops() {
  awk 'FILENAME == ARGV[1] { if (index($1, "reason=\"window\"")) b += $2; next } index($1, "reason=\"window\"") { a += $2 }
    END { printf "%d\n", a - b }' "$1" "$2"
}

# read_cadvisor writes the node's cadvisor series of the namespace's yarilo
# containers to $OUT/cadvisor-<tag>.txt, and stops the run on an empty read.
read_cadvisor() {
  local raw="$OUT/cadvisor-$1.raw" err="$OUT/cadvisor-$1.err"
  if ! kubectl --request-timeout=60s get --raw "/api/v1/nodes/$DL_NODE/proxy/metrics/cadvisor" > "$raw" 2> "$err"; then
    echo "FAIL the cadvisor read of $DL_NODE ($1) failed: $(cat "$err")"
    return 1
  fi
  awk -v n="namespace=\"$NS\"" '/^container_fs_(reads|writes)(_bytes)?_total\{|^container_fs_io_time_seconds_total\{/ &&
    index($0, n) && !index($0, "container=\"\"") && !index($0, "container=\"POD\"")' "$raw" > "$OUT/cadvisor-$1.txt"
  if [ ! -s "$OUT/cadvisor-$1.txt" ]; then
    echo "FAIL the cadvisor read of $DL_NODE ($1) has no file system series of namespace $NS ($(wc -l < "$raw") lines read): $(cat "$err")"
    return 1
  fi
  rm -f "$raw"
}

# read_backend writes the backend pods' disk counters to
# $OUT/backend-<tag>.txt, and stops the run on an empty read unless the image
# has none.
read_backend() {
  local p port err="$OUT/backend-$1.err"
  : > "$err"
  [ "$DL_PROCESS_METRICS" = absent ] && { : > "$OUT/backend-$1.txt"; return 0; }
  for p in $(kube get pods -l app.kubernetes.io/component=backend -o name 2>> "$err" | sed 's#pod/##'); do
    for port in $(kube get pod "$p" -o jsonpath='{range .spec.containers[*].ports[*]}{.containerPort}{"\n"}{end}' 2>> "$err" | grep -E '^80[0-9]{2}$' | sort -u); do
      kubectl --request-timeout=20s get --raw "/api/v1/namespaces/$NS/pods/$p:$port/proxy/metrics" 2>> "$err" |
        grep -E '^(yarilo_process_(disk_read_bytes|disk_write_bytes|read_ops|write_ops)_total|mailbox_io_seconds_(sum|count)\{.*op="(fsync|message_write|index_journal_write)"|mailbox_io_bytes_total)' || true
    done | sed "s/ /|$p /"
  done | awk '{ s[$1] += $2 } END { for (k in s) print k, s[k] }' | sort > "$OUT/backend-$1.txt"
  grep -q '^yarilo_process_disk_write_bytes_total' "$OUT/backend-$1.txt" && return 0
  echo "FAIL the backend read ($1) has no yarilo_process_disk_write_bytes_total: $(tr '\n' ' ' < "$err")"
  return 1
}

read_disk() { read_cadvisor "$1" && read_backend "$1" && eval "DISK_T_$1=$(date +%s)"; }

# dl_per_second adds the rate over $1 seconds to each delta line.
dl_per_second() {
  awk -v d="$1" '/^~ / { print; next } { printf "%s %s (%.1f/s)\n", $1, $2, $2 / d }'
}

report_disk() {
  local secs="$1"
  echo "== disk: cadvisor of $DL_NODE, namespace $NS, after less before, over $secs s"
  dl_series_delta "$OUT/cadvisor-before.txt" "$OUT/cadvisor-after.txt" cadvisor | dl_per_second "$secs"
  if [ "$DL_PROCESS_METRICS" = required ]; then
    echo "== disk: backend pods, after less before"
    dl_series_delta "$OUT/backend-before.txt" "$OUT/backend-after.txt" backend | dl_per_second "$secs"
  fi
}

# render_job prints a loadtest job from a template of hack/loadtest, with this
# run's image, name and duration and the sed edits given.
render_job() {
  local t=$1 name=$2 dur=$3; shift 3
  sed -e "s|image: ghcr.io/yarilomail/yarilo-loadtest:latest|image: $DL_IMAGE|" -e "s|name: yarilo-loadtest-$t|name: $name|" \
      -e "s|- -duration=.*|- -duration=${dur}s|" -e "/^        # /d" -e "/ttlSecondsAfterFinished:/d" "$@" "$REPO/hack/loadtest/$t-job.yaml"
}

# need checks that each string is in a rendered job.
need() {
  local f=$1 w; shift
  for w in "$@"; do
    grep -qF -- "$w" "$f" || { echo "FAIL '$w' not in $f: the template changed shape"; return 1; }
  done
  ! grep -q ttlSecondsAfterFinished "$f" || { echo "FAIL $f removes itself: its log would go before the script reads it"; return 1; }
}

# job_state prints complete, failed or running for a job, gone when it is
# not there.
job_state() {
  local s
  s=$(kube get job "$1" -o jsonpath='{.status.succeeded}/{.status.failed}' 2> /dev/null) || { echo gone; return 0; }
  case "$s" in
    [1-9]*/*) echo complete ;;
    */[1-9]*) echo failed ;;
    *) echo running ;;
  esac
}

# wait_job waits at most $2 seconds for job $1 to end, or for one of the jobs
# after it to fail, whichever comes first, and prints that job and its state.
wait_job() {
  local target=$1 end j st; end=$(( $(date +%s) + $2 )); shift 2
  while :; do
    for j in "$target" "$@"; do
      st=$(job_state "$j")
      if [ "$j" = "$target" ] && [ "$st" != running ]; then echo "$j $st"; return 0; fi
      if [ "$st" = failed ] || [ "$st" = gone ]; then echo "$j $st"; return 0; fi
    done
    [ "$(date +%s)" -lt "$end" ] || { echo "$target timeout"; return 0; }
    sleep "$DL_POLL"
  done
}

# save_job keeps a job's log and its status (conditions, exit code and
# reason of its container) as $OUT/$2.log and $OUT/$2.status.
save_job() {
  kube logs "job/$1" > "$OUT/$2.log" 2>&1 || true
  {
    kube get job "$1" -o jsonpath='{range .status.conditions[*]}condition {.type}={.status} reason={.reason} message={.message}{"\n"}{end}' 2>&1 || true
    kube get pods -l "job-name=$1" -o jsonpath='{range .items[*]}pod {.metadata.name} phase={.status.phase}{range .status.containerStatuses[*]} exit={.state.terminated.exitCode} reason={.state.terminated.reason}{end}{"\n"}{end}' 2>&1 || true
  } > "$OUT/$2.status"
  sed "s/^/-- $2: /" "$OUT/$2.status"
}

# job_ended prints NOT VALID when a job's end, as wait_job printed it, is not
# complete.
job_ended() {
  case "$1" in
    *" complete") ;;
    *) echo "NOT VALID: $1, while the script waited for $2" ;;
  esac
}

start_background() {
  render_job lmtp yarilo-diskload-lmtp "$DL_BG_DURATION" -e "s|- -recipients=.*|- -recipients=$DL_BG_USERS|" \
    -e "s|- -concurrency=.*|- -concurrency=$DL_BG_LMTP_CLIENTS\n        - -rate=$DL_BG_RATE\n        - -json|" > "$OUT/bg-lmtp-job.yaml"
  render_job imap yarilo-diskload-imap "$DL_BG_DURATION" -e "s|- -users=.*|- -users=$DL_BG_USERS|" \
    -e "s|- -concurrency=.*|- -concurrency=$DL_BG_IMAP_CLIENTS|" \
    -e "s|- -interval=.*|- -interval=60s\n        - -json\n        - -profile=$DL_BG_IMAP_MIX|" > "$OUT/bg-imap-job.yaml"
  need "$OUT/bg-lmtp-job.yaml" "image: $DL_IMAGE" "-duration=${DL_BG_DURATION}s" "-recipients=$DL_BG_USERS" "-rate=$DL_BG_RATE" "name: yarilo-diskload-lmtp"
  need "$OUT/bg-imap-job.yaml" "image: $DL_IMAGE" "-duration=${DL_BG_DURATION}s" "-users=$DL_BG_USERS" "-profile=$DL_BG_IMAP_MIX" "name: yarilo-diskload-imap"
  kube delete job yarilo-diskload-lmtp yarilo-diskload-imap --ignore-not-found --wait=true > /dev/null
  kube apply -f "$OUT/bg-lmtp-job.yaml" -f "$OUT/bg-imap-job.yaml" > /dev/null
  BG_START=$(date +%s)
  echo "-- background started $(date -u +%FT%TZ): lmtp rate=$DL_BG_RATE clients=$DL_BG_LMTP_CLIENTS, imap clients=$DL_BG_IMAP_CLIENTS mix=$DL_BG_IMAP_MIX, users=$DL_BG_USERS, ${DL_BG_DURATION}s"
}

# end_background waits for the background to end, reads the disk at that
# moment, then keeps the logs and status of both jobs before any verdict.
end_background() {
  local pct="${1:-$DL_LATE_PCT}" left st
  left=$(( BG_START + DL_BG_DURATION + DL_JOB_GRACE - $(date +%s) ))
  st=$(wait_job yarilo-diskload-lmtp "$(( left > 1 ? left : 1 ))" yarilo-diskload-imap)
  job_ended "$st" "the background lmtp job"
  case "$st" in
    "yarilo-diskload-lmtp complete")
      st=$(wait_job yarilo-diskload-imap 60)
      job_ended "$st" "the background imap job" ;;
  esac
  read_disk after
  echo "-- background ended $(date -u +%FT%TZ), $(( DISK_T_after - BG_START )) s after its start"
  save_job yarilo-diskload-lmtp bg-lmtp
  save_job yarilo-diskload-imap bg-imap
  kube delete job yarilo-diskload-lmtp yarilo-diskload-imap --ignore-not-found > /dev/null
  echo "== background lmtp: operation count errors per_s median_ms p95_ms max_ms"
  dl_rows "$OUT/bg-lmtp.log" | tee "$OUT/bg-lmtp-rows.txt"
  echo "== background imap"
  dl_rows "$OUT/bg-imap.log"
  dl_late "$OUT/bg-lmtp-rows.txt" "$pct" | tee "$OUT/bg-late.txt"
}

# dl_deliver prints the median ms, p95 ms and rate of an idle run's DELIVER
# row and the p95 ms of its IDLE seen row; nothing without a DELIVER row.
dl_deliver() {
  awk '$1 == "DELIVER" && $2 ~ /^[0-9]+$/ { med = $5; p95 = $6; rate = $4 }
       $1 == "IDLE" && $2 == "seen" { seen = $7 }
       END { if (med != "") print med, p95, rate, (seen == "" ? "-" : seen) }' "$1"
}

# dl_compare prints the delivery of three idle runs A B A and why the window
# is over the threshold: the median delivery time of B more than pct % over
# the higher A, or a run that is not valid or has no DELIVER row.
dl_compare() {
  local pct=$1 d s tag med p95 rate seen meds=(); shift
  for d in "$@"; do
    if [ "${#meds[@]}" -eq 1 ]; then tag=B; else tag=A; fi
    if grep -q '^NOT VALID' "$d/disk-load.log" 2> /dev/null; then
      echo "OVER THRESHOLD: $tag $d is not valid: $(grep '^NOT VALID' "$d/disk-load.log" | head -1)"
    fi
    s=$(dl_deliver "$d/idle-rows.txt" 2> /dev/null || true)
    if [ -z "$s" ]; then
      echo "OVER THRESHOLD: $tag $d has no DELIVER row"
      s="0 - - -"
    fi
    read -r med p95 rate seen <<< "$s"
    echo "-- $tag $d: delivery median $med ms, p95 $p95 ms, rate $rate/s; delivery to EXISTS p95 $seen ms"
    meds+=("$med")
  done
  awk -v a1="${meds[0]}" -v b="${meds[1]}" -v a2="${meds[2]}" -v pct="$pct" 'BEGIN {
    hi = a1 > a2 ? a1 : a2
    printf "== median delivery: higher A %s ms, B %s ms, ceiling %.3f ms (%s %% over the higher A)\n", hi, b, hi * (100 + pct) / 100, pct
    if (b * 100 > hi * (100 + pct)) printf "OVER THRESHOLD: B %s ms is more than %s %% over the higher A %s ms\n", b, pct, hi
  }'
}

# dl_imap runs one IMAP conversation through imap-login, as accept.sh does.
dl_imap() {
  YARILO_NS="$NS" stand_session yarilo-backend-0 yarilo-imap yarilo-imap-login 143 "$DL_FOLDER_LIMIT" "$1" | tr -d '\r'
}

# dl_count prints the message count of a STATUS reply; nothing without one.
dl_count() {
  sed -n 's/^\* STATUS [^ ]* (MESSAGES \([0-9]*\)).*/\1/p' | head -1
}

# dl_set_folder brings the INBOX of user $1 to $2 messages: it reads the
# count, expunges the newest messages over $2, reads the count again and
# prints both. NOT VALID when the count after it is not $2, with the way to
# fill a folder that holds fewer.
dl_set_folder() {
  local user=$1 want=$2 before after n
  before=$(dl_imap "a LOGIN $user $PASSWORD\r\nb STATUS INBOX (MESSAGES)\r\nc LOGOUT\r\n" | dl_count)
  if [ -n "$before" ] && [ "$before" -gt "$want" ]; then
    dl_imap "a LOGIN $user $PASSWORD\r\nb SELECT INBOX\r\nc SEARCH RETURN (SAVE) $(( want + 1 )):$before\r\nd UID STORE \$ +FLAGS.SILENT (\\\\Deleted)\r\ne UID EXPUNGE \$\r\nf LOGOUT\r\n" > "$OUT/idle-folder-trim.imap"
  fi
  after=$(dl_imap "a LOGIN $user $PASSWORD\r\nb STATUS INBOX (MESSAGES)\r\nc LOGOUT\r\n" | dl_count)
  echo "-- idle folder: $user INBOX held ${before:-no count} messages before the step, ${after:-no count} after it, target $want"
  if [ "$after" != "$want" ]; then
    echo "NOT VALID: $user INBOX holds ${after:-no count} messages, not $want, before the load"
    if [ -n "$after" ] && [ "$after" -lt "$want" ]; then
      n=${user%%@*}; n=${n#u}
      echo "-- fill it: YARILO_FILL_DOMAIN=${user#*@} KUBECONFIG=$KUBECONFIG bash hack/stand/fill-mailboxes.sh $n $n $(( want - after ))"
    fi
  fi
}

# dl_expand prints one user a line from a loadtest user list.
dl_expand() {
  local part u n i k
  for part in ${1//,/ }; do
    u=${part%%:*}; n=${part##*:}
    [ "$n" = "$part" ] && n=1
    i=${u%%@*}; i=${i#u}
    for (( k = 0; k < n; k++ )); do echo "u$(( i + k ))@${u#*@}"; done
  done
}

# dl_pick_background pins each background user with a login and keeps those
# the director places off backend $1, the one the run deletes. It prints how
# many users of each store landed on each backend, writes the kept users as a
# loadtest list to $OUT/bg-users.txt, and prints NOT VALID when a store keeps
# fewer than $2.
dl_pick_background() {
  local del=$1 min=$2 u pin kept=()
  : > "$OUT/bg-pins.txt"
  while read -r u; do
    dl_imap "a LOGIN $u $PASSWORD\r\nb LOGOUT\r\n" > /dev/null
    pin=$(director_pin "$DIRECTOR" "$u")
    echo "$u ${u#*@} ${pin:-none}" >> "$OUT/bg-pins.txt"
    if [ -n "$pin" ] && [ "$pin" != "$del" ]; then kept+=("$u"); fi
  done < <(dl_expand "$DL_BG_USERS")
  awk -v del="$del" -v min="$min" '{ n[$2 " " $3]++; s[$2] = 1; if ($3 != del && $3 != "none") k[$2]++ }
    END { for (x in n) { split(x, f, " "); printf "-- background users of %s on %s: %d%s\n", f[1], f[2], n[x], (f[2] == del ? ", the backend the run deletes" : "") }
          for (d in s) if (k[d] + 0 < min) printf "NOT VALID: %d background users of %s are off the backend the run deletes (%s), fewer than %d\n", k[d], d, del, min }' "$OUT/bg-pins.txt" | sort
  (IFS=,; echo "${kept[*]}") > "$OUT/bg-users.txt"
}

# dl_folder_counts prints "folder count" for each of DL_BG_FOLDERS of user $1
# that exists.
dl_folder_counts() {
  local u=$1 f i=0 cmd
  cmd="a LOGIN $u $PASSWORD\r\n"
  for f in $DL_BG_FOLDERS; do i=$(( i + 1 )); cmd+="s$i STATUS $f (MESSAGES)\r\n"; done
  dl_imap "${cmd}z LOGOUT\r\n" | sed -n 's/^\* STATUS "\{0,1\}\([^" ]*\)"\{0,1\} (MESSAGES \([0-9]*\)).*/\1 \2/p'
}

# dl_trim_plan reads "folder count" lines and prints the IMAP commands that
# expunge the oldest messages over $1 in each folder; nothing when no folder
# is over it.
dl_trim_plan() {
  awk -v max="$1" '$2 ~ /^[0-9]+$/ && $2 > max {
    k++
    printf "t%da SELECT %s\\r\\nt%db SEARCH RETURN (SAVE) 1:%d\\r\\nt%dc UID STORE $ +FLAGS.SILENT (\\\\Deleted)\\r\\nt%dd UID EXPUNGE $\\r\\n", k, $1, k, $2 - max, k, k
  }'
}

# dl_trim_background brings the folders of every background user in list $1
# to at most $2 messages and prints how many users it trimmed and the largest
# folder left. NOT VALID when a folder is still over $2 after the step. The
# counts of each user before and after go to $OUT/bg-trim.txt.
dl_trim_background() {
  local list=$1 max=$2 u before plan after trimmed=0 users=0 worst=0 w
  : > "$OUT/bg-trim.txt"
  while read -r u; do
    users=$(( users + 1 ))
    before=$(dl_folder_counts "$u")
    plan=$(dl_trim_plan "$max" <<< "$before")
    if [ -n "$plan" ]; then
      trimmed=$(( trimmed + 1 ))
      dl_imap "a LOGIN $u $PASSWORD\r\n${plan}z LOGOUT\r\n" > /dev/null
      after=$(dl_folder_counts "$u")
    else
      after=$before
    fi
    echo "$u before: $(tr '\n' ' ' <<< "$before")after: $(tr '\n' ' ' <<< "$after")" >> "$OUT/bg-trim.txt"
    w=$(awk -v m=0 '$2 > m { m = $2 } END { print m + 0 }' <<< "$after")
    [ "$w" -le "$worst" ] || worst=$w
    [ "$w" -le "$max" ] || echo "NOT VALID: $u still holds a folder of $w messages, over $max, before the load"
  done < <(dl_expand "$list")
  echo "-- background folders: $trimmed of $users users trimmed to $max messages a folder; the largest folder left holds $worst"
}

mkdir -p "$OUT"
exec > >(tee "$OUT/disk-load.log") 2>&1
if [ "$DL_ARM" = compare ]; then
  [ $# -eq 4 ] || { echo "FAIL compare takes three run directories after the output directory: A B A"; exit 1; }
  dl_compare "$DL_DELIVER_RISE_PCT" "$2" "$3" "$4"
  if grep -q '^OVER THRESHOLD' "$OUT/disk-load.log"; then
    echo "== verdict: over threshold"
    exit 1
  fi
  echo "== verdict: within threshold"
  exit 0
fi
echo "-- tooling: $(git -C "$REPO" log --oneline -1) image=$(kube get pod yarilo-backend-0 -o jsonpath='{.spec.containers[0].image}')"
echo "-- arm=$DL_ARM loadtest=$DL_IMAGE process_metrics=$DL_PROCESS_METRICS late_pct=$DL_LATE_PCT"

if [ "$DL_ARM" = idle ]; then
  PASSWORD="$(sandbox_password)"
  folder=$(dl_set_folder "$DL_IDLE_USER" "$DL_IDLE_FOLDER")
  echo "$folder"
  if grep -q '^NOT VALID' <<< "$folder"; then
    echo "== verdict: not valid"
    exit 1
  fi
  dl_trim_background "$DL_BG_USERS" "$DL_BG_FOLDER_MAX"
  if grep -q '^NOT VALID' "$OUT/disk-load.log"; then
    echo "== verdict: not valid"
    exit 1
  fi
  render_job imap yarilo-diskload-idle "$DL_IDLE_DURATION" -e "/- -max-errors-in-row=/d" -e "/- -mailboxes-per-user=/d" \
    -e "s|- -users=.*|- -users=$DL_IDLE_USER:1|" -e "s|- -concurrency=.*|- -concurrency=0|" -e "s|- -msgs=.*|- -msgs=$DL_IDLE_FOLDER|" \
    -e "s|- -interval=.*|- -interval=0\n        - -json\n        - -mailboxes=INBOX\n        - -idle=$DL_IDLE_SESSIONS\n        - -idle-deliver-addr=$LMTP_ADDR\n        - -idle-deliver-rate=$DL_IDLE_DELIVER_RATE|" > "$OUT/idle-job.yaml"
  need "$OUT/idle-job.yaml" "image: $DL_IMAGE" "-users=$DL_IDLE_USER:1" "-concurrency=0" "-msgs=$DL_IDLE_FOLDER" "-idle=$DL_IDLE_SESSIONS" \
    "-idle-deliver-addr=$LMTP_ADDR" "-idle-deliver-rate=$DL_IDLE_DELIVER_RATE" "name: yarilo-diskload-idle"
  kube delete job yarilo-diskload-idle --ignore-not-found --wait=true > /dev/null
  read_disk before
  start_background
  sleep "$DL_BG_WARMUP"
  t0=$(date +%s)
  kube apply -f "$OUT/idle-job.yaml" > /dev/null
  echo "-- idle arm started $(date -u +%FT%TZ): $DL_IDLE_SESSIONS sessions on $DL_IDLE_USER INBOX of $DL_IDLE_FOLDER, $DL_IDLE_DELIVER_RATE deliveries a second, ${DL_IDLE_DURATION}s"
  [ $(( DL_BG_WARMUP + DL_IDLE_DURATION )) -lt "$DL_BG_DURATION" ] ||
    echo "-- note: the background ends before the idle arm can: DL_BG_DURATION $DL_BG_DURATION, warmup $DL_BG_WARMUP, idle ${DL_IDLE_DURATION}s"
  st=$(wait_job yarilo-diskload-idle $(( DL_IDLE_DURATION + DL_JOB_GRACE )) yarilo-diskload-lmtp yarilo-diskload-imap)
  t1=$(date +%s)
  job_ended "$st" "the idle job"
  save_job yarilo-diskload-idle idle
  kube delete job yarilo-diskload-idle --ignore-not-found > /dev/null
  end_background
  echo "== idle arm: operation count errors per_s median_ms p95_ms max_ms"
  dl_rows "$OUT/idle.log" | tee "$OUT/idle-rows.txt"
  report_disk $(( DISK_T_after - DISK_T_before ))
  echo "-- idle arm ran $(( t1 - t0 )) s"
else
  read_disk before
  echo "== resume arm, no background load"
  SURV_DELETE=force bash "$REPO/hack/stand/survival-imap.sh" "$OUT/surv-quiet" | tee "$OUT/surv-quiet.out" || echo "-- survival-imap.sh exited $? (no background)"
  PASSWORD="$(sandbox_password)"
  directors=$(kube get pods -l app.kubernetes.io/component=director -o go-template='{{range .items}}{{if not .metadata.deletionTimestamp}}{{.metadata.name}}{{"\n"}}{{end}}{{end}}' | tr '\n' ' ')
  DIRECTOR=${directors%% *}
  IFS=: read -r surv_dom surv_from _ <<< "${SURV_RANGE:-d00001.test:26:30}"
  surv_user="u${surv_from}@${surv_dom}"
  dl_imap "a LOGIN $surv_user $PASSWORD\r\nb LOGOUT\r\n" > /dev/null
  del=$(director_pin "$DIRECTOR" "$surv_user")
  del_pod=$(pod_of "$del")
  echo "-- the run will delete $surv_user's backend ${del:-none} (${del_pod:-no pod})"
  [ -n "$del_pod" ] || { echo "NOT VALID: $surv_user is not pinned to a pod"; echo "== verdict: not valid"; exit 1; }
  picked=$(dl_pick_background "$del" "$DL_BG_RESUME_MIN")
  echo "$picked"
  if grep -q '^NOT VALID' <<< "$picked"; then
    echo "== verdict: not valid"
    exit 1
  fi
  DL_BG_USERS=$(cat "$OUT/bg-users.txt")
  dl_trim_background "$DL_BG_USERS" "$DL_BG_FOLDER_MAX"
  if grep -q '^NOT VALID' "$OUT/disk-load.log"; then
    echo "== verdict: not valid"
    exit 1
  fi
  start_background
  sleep "$DL_BG_WARMUP"
  echo "== resume arm, with the background load"
  SURV_DELETE=force bash "$REPO/hack/stand/survival-imap.sh" "$OUT/surv-busy" | tee "$OUT/surv-busy.out" || echo "-- survival-imap.sh exited $? (background)"
  grep -qF -- "-- restarting $surv_user's pod $del_pod" "$OUT/surv-busy.out" ||
    echo "NOT VALID: the run did not delete $del_pod, the backend the background was kept off: $(grep -- "-- restarting" "$OUT/surv-busy.out")"
  surv_end=$(date +%s)
  [ "$surv_end" -le $(( BG_START + DL_BG_DURATION )) ] ||
    echo "NOT VALID: the background ended before the survival run: background end $(( BG_START + DL_BG_DURATION )), run end $surv_end"
  end_background -
  echo "== quiet run on the axis of its delete"
  dl_axis "$OUT/surv-quiet.out" "$OUT/surv-quiet" "$surv_user"
  echo "== busy run on the axis of its delete"
  dl_axis "$OUT/surv-busy.out" "$OUT/surv-busy" "$surv_user" "$OUT/bg-lmtp.log" "$DL_BG_RATE" "$DL_LATE_PCT" | tee "$OUT/bg-axis.txt"
  report_disk $(( DISK_T_after - DISK_T_before ))
  for m in quiet busy; do
    if [ -e "$OUT/surv-$m/counters-before.txt" ] && [ -s "$OUT/surv-$m/counters-after.txt" ]; then
      w=$(dl_window_drops "$OUT/surv-$m/counters-before.txt" "$OUT/surv-$m/counters-after.txt")
      echo "== $m: sessions dropped with reason window: $w"
      [ "$w" -eq 0 ] || echo "OVER THRESHOLD: the $m run dropped $w sessions with reason window"
    else
      echo "NOT VALID: the $m run has no counters"
    fi
  done
fi
if grep -q '^NOT VALID' "$OUT/disk-load.log"; then
  echo "== verdict: not valid"
  exit 1
fi
if grep -q '^OVER THRESHOLD' "$OUT/disk-load.log"; then
  echo "== verdict: over threshold"
  exit 1
fi
echo "== verdict: ran"
