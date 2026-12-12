#!/usr/bin/env bash
# The leg from yarilo-lmtp-login to the backend, by phase (#2724): a storage
# type at a time, MSGS messages through lmtp-rate.sh, and the counters of
# lmtp-login and of the backends' yarilo-lmtp read before and after each row.
# A row says, in ms a message:
#
#   client       the client's time a message, one pipelined connection
#   delivery     lmtp_delivery_seconds in yarilo-lmtp
#   rcpt         the RCPT phases in lmtp-login (userdb, director, warden, token)
#   remainder    client less delivery less rcpt: the leg, as it was measured
#                before it had phases (docs-internal#318)
#   dial         TCP and the whole internal TLS handshake
#   setup        preamble, LHLO, MAIL, RCPT to the backend
#   data         DATA to the backend's answer; holds the delivery
#   leg          dial + setup + data less delivery: what the phases put in the
#                remainder; the row says how far the two are apart
#
# and the share of TLS handshakes resumed, and yarilo-lmtp's CPU throttling:
# periods throttled and the time throttled a message, from the container's own
# cgroup cpu.stat, its limit from cpu.max. The last row sends each message to
# MULTI recipients (5) of one storage type that one backend holds: lmtp-login
# sends them in one transaction on a connection it keeps for the session
# (#2778), so its phases are given a transaction as well as a message, and the
# deliveries a backend counted say whether they all went to one. Connections
# are the dials, transactions the data phases.
#
# Each RCPT phase is given as ms a recipient, in lmtp-login and on the backend
# (lmtp_rcpt_phase_seconds), with yarilo-auth's own time for VERIFY beside the
# backend's token phase (docs-internal#363). On a token connection the token
# phase is the one exchange that also brings the userdb record, so no userdb
# phase is shown there. The tokens retired at the end of each transaction are
# a line of their own, beside yarilo-auth's time for a CONSUME.
#
# Around each row the leg also reads the lock service and Valkey (#2787): the
# acquisitions yarilo-locks served, ok and busy, a message and its own time for
# one; the commands it sent Valkey a message, by command (a script is one
# command, releases and events count too), from yarilo_locks_backend_seconds;
# yarilo-lmtp's side of it, the wait for a lock and the parts of a lock command
# (pool, exchange); and the Valkey master's commands, from INFO commandstats,
# a message and in microseconds a call, the busiest first: commands a script
# runs inside count there one by one. Valkey serves the
# token store and the auth cache too, so its lines are the whole store's.
#
# YARILO_LEG_PROFILE=<seconds> also takes a CPU profile of every backend's
# yarilo-lmtp (:8083, pprof is on in the sandbox values) at the start of each
# row, into <out-dir>/leg-<label>-<row>-<pod>.pprof.
#
# YARILO_LEG_TRACE=<seconds> takes, two seconds into each row, an execution
# trace and a block profile of every backend's yarilo-lmtp over that many
# seconds, into leg-<label>-<row>-<pod>.trace and .block. The trace shows time
# in system calls, the network and locks, which a CPU profile cannot; the block
# profile is empty unless telemetry.pprof.blockProfileRate is set for the run
# (docs-internal#364). A pass that traces is slowed by it: take its ms from a
# pass without.
#
# Usage:
#   KUBECONFIG=~/.kube/sbox.yaml bash hack/stand/lmtp-leg.sh <label> <out-dir>

set -Eeuo pipefail
# A command set -e stops on names itself: a run once ended after two rows of
# four with nothing said (#2724).
trap 'rc=$?; echo "lmtp-leg: line $LINENO: $BASH_COMMAND exited $rc" >&2' ERR

LABEL="${1:?label}"
OUT="${2:?output directory}"
NS="${YARILO_NS:-yarilo-sb}"
MSGS="${YARILO_LEG_MSGS:-300}"
USERS="${YARILO_LEG_USERS:-u49@d00001.test u99@d00002.test u149@d00003.test}"
MULTI="${YARILO_LEG_MULTI:-5}"
MULTI_DOMAIN="${YARILO_LEG_MULTI_DOMAIN:-d00003.test}"
MULTI_RANGE="${YARILO_LEG_MULTI_RANGE:-101 148}"
PROFILE="${YARILO_LEG_PROFILE:-0}"
TRACE="${YARILO_LEG_TRACE:-0}"
REDIS_NS="${YARILO_REDIS_NS:-redis}"
HERE="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
mkdir -p "$OUT"
L="$OUT/leg-$LABEL.txt"

k() { kubectl --request-timeout=60s "$@"; }
backends() { k -n "$NS" get pods -l app.kubernetes.io/component=backend -o name | cut -d/ -f2; }

# page <file>: lmtp-login's metrics and every backend's yarilo-lmtp metrics,
# the backend lines tagged with their pod.
page() {
  local pod m
  # The whole list first: under pipefail a reader that stops early (grep -m1,
  # head) fails the pipe by SIGPIPE, and set -e ends the script without a word.
  local pods p
  pods=$(k -n "$NS" get pods -o name)
  pod=
  for p in $pods; do case "$p" in *lmtp-login*) pod=${p#pod/}; break ;; esac; done
  [ -n "$pod" ] || { echo "lmtp-leg: no lmtp-login pod" >&2; return 1; }
  k -n "$NS" exec "$pod" -- sh -c 'wget -qO- http://127.0.0.1:8080/metrics' > "$1" 2>/dev/null ||
    { echo "lmtp-leg: $pod does not answer on :8080/metrics" >&2; return 1; }
  for pod in $(backends); do
    # A fresh pod has no lmtp_delivery_seconds_ series before its first
    # delivery, so only a failed read is an error, not an empty match.
    m=$(k -n "$NS" exec "$pod" -c yarilo-lmtp -- sh -c 'wget -qO- http://127.0.0.1:8083/metrics' 2>/dev/null) ||
      { echo "lmtp-leg: $pod does not answer on :8083/metrics" >&2; return 1; }
    printf '%s\n' "$m" | { grep -E '^(lmtp_(delivery|rcpt_phase|rcpt_token_retire)_seconds|yarilo_locks_(acquire_wait|client_part)_seconds)_(sum|count)' || true; } | sed "s/^/$pod /" >> "$1"
  done
  # yarilo-auth's own time for VERIFY, every replica: against the backend's
  # token phase it tells the server's work from waiting on the way to it.
  # "AUTH <pod> <series> <value>".
  for p in $pods; do
    case "$p" in *-auth-*) ;; *) continue ;; esac
    m=$(k -n "$NS" exec "${p#pod/}" -- sh -c 'wget -qO- http://127.0.0.1:8080/metrics' 2>/dev/null) ||
      { echo "lmtp-leg: ${p#pod/} does not answer on :8080/metrics" >&2; return 1; }
    printf '%s\n' "$m" | { grep -E '^yarilo_auth_request_seconds_(sum|count)\{.*verb="(VERIFY|CONSUME)"' || true; } | sed "s/^/AUTH ${p#pod/} /" >> "$1"
  done
  # The lock service, every replica: its acquisitions by result and its own
  # time for them, refusals, and its Valkey commands. "LOCKS <pod> <series> <value>".
  for p in $pods; do
    case "$p" in *-locks-*) ;; *) continue ;; esac
    m=$(k -n "$NS" exec "${p#pod/}" -- sh -c 'wget -qO- http://127.0.0.1:8080/metrics' 2>/dev/null) ||
      { echo "lmtp-leg: ${p#pod/} does not answer on :8080/metrics" >&2; return 1; }
    printf '%s\n' "$m" | { grep -E '^yarilo_locks_(acquire_seconds_(sum|count)|busy_total|backend_seconds_(sum|count))' || true; } | sed "s/^/LOCKS ${p#pod\/} /" >> "$1"
  done
  # The Valkey master's command counts and times. "VALKEY <command> <calls> <usec>".
  local vp found=
  for vp in $(k -n "$REDIS_NS" get pods -o name | cut -d/ -f2); do
    case "$vp" in *sentinel*|*probe*) continue ;; esac
    m=$(k -n "$REDIS_NS" exec "$vp" -c valkey -- sh -c 'REDISCLI_AUTH=$VALKEY_PROBE_PASSWORD valkey-cli --no-auth-warning ROLE' 2>/dev/null) || continue
    [ "${m%%$'\n'*}" = master ] || continue
    k -n "$REDIS_NS" exec "$vp" -c valkey -- sh -c 'REDISCLI_AUTH=$VALKEY_PROBE_PASSWORD valkey-cli --no-auth-warning INFO commandstats' 2>/dev/null |
      tr -d '\r' | awk -F'[:,=]' '/^cmdstat_/ { print "VALKEY", substr($1, 9), $3, $5 }' >> "$1"
    found=1
    break
  done
  [ -n "$found" ] || { echo "lmtp-leg: no Valkey master answered in $REDIS_NS" >&2; return 1; }
  # yarilo-lmtp's cgroup as it stands at the read, from the container itself:
  # cpu.stat (nr_periods, nr_throttled, throttled_usec) and cpu.max, whose
  # "max" says there is no CPU limit. "CGROUP <pod> <key> <value>".
  for pod in $(backends); do
    k -n "$NS" exec "$pod" -c yarilo-lmtp -- sh -c 'cat /sys/fs/cgroup/cpu.stat; echo "cpu_max $(cut -d" " -f1 /sys/fs/cgroup/cpu.max)"' 2>/dev/null |
      awk -v pod="$pod" '{ print "CGROUP", pod, $1, $2 }' >> "$1" ||
      { echo "lmtp-leg: no cgroup cpu.stat from $pod" >&2; return 1; }
  done
}

# row <name> <rcpts> <messages>
row() {
  local rate
  local pids=() pod f
  page "$OUT/leg-$LABEL-$1-before.prom"
  if [ "$PROFILE" -gt 0 ]; then
    for pod in $(backends); do
      k -n "$NS" exec "$pod" -c yarilo-lmtp -- sh -c "wget -qO- 'http://127.0.0.1:8083/debug/pprof/profile?seconds=$PROFILE'" \
        > "$OUT/leg-$LABEL-$1-$pod.pprof" 2>/dev/null &
      pids+=($!)
    done
  fi
  if [ "$TRACE" -gt 0 ]; then
    # Two seconds in, so the window holds deliveries and not the row's start.
    (
      sleep 2
      for pod in $(backends); do
        k -n "$NS" exec "$pod" -c yarilo-lmtp -- sh -c "wget -qO- 'http://127.0.0.1:8083/debug/pprof/trace?seconds=$TRACE'" \
          > "$OUT/leg-$LABEL-$1-$pod.trace" 2>/dev/null &
        k -n "$NS" exec "$pod" -c yarilo-lmtp -- sh -c "wget -qO- 'http://127.0.0.1:8083/debug/pprof/block?seconds=$TRACE'" \
          > "$OUT/leg-$LABEL-$1-$pod.block" 2>/dev/null &
      done
      wait
    ) &
    pids+=($!)
  fi
  rate=$(bash "$HERE/lmtp-rate.sh" "$NS" yarilo-backend-0 yarilo-imap yarilo-lmtp-login 24 "$2" "$3" 2>&1 | tail -1)
  for pod in "${pids[@]}"; do wait "$pod" || echo "lmtp-leg: a profile or trace capture failed" >&2; done
  if [ "$TRACE" -gt 0 ]; then
    for f in "$OUT"/leg-"$LABEL"-"$1"-*.trace; do
      [ -s "$f" ] || echo "lmtp-leg: $(basename "$f") is empty; that pod was not traced" >&2
    done
  fi
  if [ "$PROFILE" -gt 0 ]; then
    for f in "$OUT"/leg-"$LABEL"-"$1"-*.pprof; do
      [ -s "$f" ] || echo "lmtp-leg: $(basename "$f") is empty; that pod was not profiled" >&2
    done
  fi
  page "$OUT/leg-$LABEL-$1-after.prom"
  echo "$rate" > "$OUT/leg-$LABEL-$1-rate.txt"
  awk -v label="$LABEL" -v name="$1" -v rate="$rate" '
    FNR == 1 { f++ }
    function add(key, v) { d[key] += (f == 1 ? -v : v) }
    /^yarilo_lmtp_login_rcpt_phase_seconds_(sum|count)\{/ {
      match($0, /phase="[^"]*"/); ph = substr($0, RSTART + 7, RLENGTH - 8)
      if ($0 ~ /_sum\{/) { add("rcpt", $2); add("lr " ph " s", $2) } else add("lr " ph " n", $2)
    }
    $2 ~ /^lmtp_rcpt_phase_seconds_(sum|count)\{/ {
      match($2, /phase="[^"]*"/); ph = substr($2, RSTART + 7, RLENGTH - 8)
      add("br " ph ($2 ~ /_sum\{/ ? " s" : " n"), $3)
    }
    $1 == "AUTH" && $3 ~ /verb="VERIFY"/ { add($3 ~ /_sum\{/ ? "av s" : "av n", $4) }
    $1 == "AUTH" && $3 ~ /verb="CONSUME"/ { add($3 ~ /_sum\{/ ? "ac s" : "ac n", $4) }
    $2 ~ /^lmtp_rcpt_token_retire_seconds_(sum|count)/ { add($2 ~ /_sum/ ? "rt s" : "rt n", $3) }
    /^yarilo_lmtp_login_backend_phase_seconds_(sum|count)\{/ {
      match($0, /phase="[^"]*"/); ph = substr($0, RSTART + 7, RLENGTH - 8)
      add(ph ($0 ~ /_sum\{/ ? "_s" : "_n"), $2)
    }
    /^yarilo_lmtp_login_backend_tls_handshakes_total\{/ { add($0 ~ /resumed="true"/ ? "res" : "full", $2) }
    $1 == "LOCKS" && $3 ~ /^yarilo_locks_acquire_seconds_(sum|count)/ {
      match($3, /result="[^"]*"/); res = substr($3, RSTART + 8, RLENGTH - 9)
      add("lk " res ($3 ~ /_sum/ ? " s" : " n"), $4)
    }
    $1 == "LOCKS" && $3 ~ /^yarilo_locks_busy_total/ { add("lk busy", $4) }
    $1 == "LOCKS" && $3 ~ /^yarilo_locks_backend_seconds_(sum|count)/ {
      add($3 ~ /_sum/ ? "lv s" : "lv n", $4)
      match($3, /command="[^"]*"/); cm = substr($3, RSTART + 9, RLENGTH - 10); lcmd[cm] = 1
      add("lc " cm ($3 ~ /_sum/ ? " s" : " n"), $4)
    }
    $2 ~ /^yarilo_locks_acquire_wait_seconds_(sum|count)/ { add($2 ~ /_sum/ ? "lw s" : "lw n", $3) }
    $2 ~ /^yarilo_locks_client_part_seconds_(sum|count)/ {
      match($2, /part="[^"]*"/); pt = substr($2, RSTART + 6, RLENGTH - 7)
      add("lp " pt ($2 ~ /_sum/ ? " s" : " n"), $3)
    }
    $1 == "VALKEY" { add("vc " $2, $3); add("vu " $2, $4); vcmd[$2] = 1 }
    $1 == "CGROUP" && $3 ~ /^(nr_periods|nr_throttled|throttled_usec)$/ { add($3, $4) }
    $1 == "CGROUP" && $3 == "cpu_max" && f == 2 { lim = lim sprintf(" %s=%s", $2, $4) }
    $2 ~ /^lmtp_delivery_seconds_(sum|count)\{outcome="delivered"\}$/ {
      add($2 ~ /_sum/ ? "del_s" : "del_n", $3)
      if ($2 ~ /_count/) add("pod " $1, $3)
    }
    END {
      nkv = split(rate, kv, /[ =]/); for (i = 1; i < nkv; i += 2) r[kv[i]] = kv[i + 1]
      m = r["acked"]; tx = d["data_n"]
      if (m < 2 || tx < 1) { printf "%s %s: nothing to read (%s)\n", label, name, rate; exit 1 }
      # A connection carries many transactions since #2778: the connections
      # are the dials, the transactions the data phases.
      conns = d["dial_n"]
      client = r["ms_per"]; del = d["del_s"] * 1000 / m; rc = d["rcpt"] * 1000 / m
      dial = d["dial_s"] * 1000 / m; setup = d["setup_s"] * 1000 / m; data = d["data_s"] * 1000 / m
      rem = client - del - rc; leg = dial + setup + data - del
      pods = ""; for (k in d) if (k ~ /^pod / && d[k] > 0) pods = pods sprintf(" %s=%d", substr(k, 5), d[k])
      printf "%s %s: %d messages, %d backend connections, %d transactions, %d deliveries (%s)\n", label, name, m, conns, tx, d["del_n"], substr(pods, 2)
      printf "  ms a message: client %.1f, delivery %.1f, rcpt %.1f, remainder %.1f | dial %.2f, setup %.2f, data %.2f, leg %.1f (remainder less leg %+.1f)\n",
        client, del, rc, rem, dial, setup, data, leg, rem - leg
      printf "  ms a transaction: setup %.2f, data %.2f; dial %.2f a connection; delivery %.2f a delivery\n",
        d["setup_s"] * 1000 / tx, d["data_s"] * 1000 / tx, d["dial_s"] * 1000 / (conns + (conns == 0)), d["del_s"] * 1000 / (d["del_n"] + (d["del_n"] == 0))
      # Each RCPT phase as ms a recipient, in lmtp-login and on the backend.
      for (side = 1; side <= 2; side++) {
        pre = (side == 1 ? "lr " : "br "); out = ""
        np = split("userdb token mailbox rate warden_dial warden_lookup warden_connect director_dial director_lookup", order, " ")
        for (i = 1; i <= np; i++) if (d[pre order[i] " n"] > 0)
          out = out sprintf(", %s %.2f", order[i], d[pre order[i] " s"] * 1000 / d[pre order[i] " n"])
        if (out != "") printf "  %s RCPT, ms a recipient: %s\n", (side == 1 ? "lmtp-login" : "backend"), substr(out, 3)
      }
      if (d["av n"] > 0) printf "  yarilo-auth VERIFY on the server: %.2f ms a request (%d requests)\n", d["av s"] * 1000 / d["av n"], d["av n"]
      # The tokens of a transaction, retired at its end all at
      # once, beside the time yarilo-auth takes for one CONSUME.
      if (d["rt n"] > 0) printf "  backend token retire: %.2f ms a transaction (%d); yarilo-auth CONSUME on the server %.2f ms a request (%d)\n", d["rt s"] * 1000 / d["rt n"], d["rt n"], d["ac s"] * 1000 / (d["ac n"] + (d["ac n"] == 0)), d["ac n"]
      # The lock service and its store (#2787).
      ln = d["lk ok n"] + d["lk busy n"] + d["lk error n"]
      if (ln > 0) printf "  yarilo-locks: %.2f acquisitions a message (ok %d, busy %d, error %d), %.3f ms each on the server\n",
        ln / m, d["lk ok n"], d["lk busy n"], d["lk error n"], (d["lk ok s"] + d["lk busy s"] + d["lk error s"]) * 1000 / ln
      else printf "  yarilo-locks: no acquisitions in the row\n"
      # Every command the service sent its Valkey, releases and events
      # included; a script (evalsha) is one, whatever it runs inside.
      out = ""
      for (cm in lcmd) if (d["lc " cm " n"] > 0) out = out sprintf(", %s %.2f (%.3f ms)", cm, d["lc " cm " n"] / m, d["lc " cm " s"] * 1000 / d["lc " cm " n"])
      if (d["lv n"] > 0) printf "  yarilo-locks to Valkey: %.2f commands a message, %.3f ms each; by command, a message:%s\n", d["lv n"] / m, d["lv s"] * 1000 / d["lv n"], substr(out, 2)
      out = ""
      for (k in d) if (k ~ /^lp .* n$/ && d[k] > 0) { pt = substr(k, 4, length(k) - 5); out = out sprintf(", %s %.3f ms (%d)", pt, d["lp " pt " s"] * 1000 / d[k], d[k]) }
      # A blocking acquisition is the only kind that waits; a row may have none.
      if (d["lw n"] > 0) out = sprintf(", blocking wait %.2f ms an acquisition (%d)", d["lw s"] * 1000 / d["lw n"], d["lw n"]) out
      if (out != "") printf "  yarilo-lmtp lock client: %s\n", substr(out, 3)
      vt = 0; nv = 0
      for (c in vcmd) if (d["vc " c] > 0) { vt += d["vc " c]; vn[++nv] = c }
      for (i = 2; i <= nv; i++) { c = vn[i]; for (j = i - 1; j >= 1 && d["vc " vn[j]] < d["vc " c]; j--) vn[j + 1] = vn[j]; vn[j + 1] = c }
      out = ""
      for (i = 1; i <= nv && i <= 8; i++) out = out sprintf(", %s %.2f (%.1f us)", vn[i], d["vc " vn[i]] / m, d["vu " vn[i]] / d["vc " vn[i]])
      printf "  Valkey master: %.2f commands a message%s%s\n", vt / m, (out == "" ? "" : "; a message, busiest first: "), substr(out, 3)
      t = d["res"] + d["full"]; share = 0
      if (t > 0) share = 100 * d["res"] / t
      printf "  TLS handshakes %d, resumed %d (%.0f %%)\n", t, d["res"], share
      tp = 0
      if (d["nr_periods"] > 0) tp = 100 * d["nr_throttled"] / d["nr_periods"]
      printf "  yarilo-lmtp CPU: limit (cpu.max)%s; throttled in %d of %d periods (%.0f %%), %.2f ms throttled a message\n",
        lim, d["nr_throttled"], d["nr_periods"], tp, d["throttled_usec"] / 1000 / m
    }' "$OUT/leg-$LABEL-$1-before.prom" "$OUT/leg-$LABEL-$1-after.prom" | tee -a "$L"
}

image=$(k -n "$NS" get pod yarilo-backend-0 -o jsonpath='{.spec.containers[0].image}')
echo "== $LABEL $image, $MSGS messages a row" | tee "$L"
for u in $USERS; do
  row "${u%%@*}" "$u" "$MSGS"
done

if [ "$MULTI" -gt 0 ]; then
  # The recipients are accounts of one type whose mail the first backend
  # holds; the deliveries each backend counts in the row prove the routing.
  set -- $MULTI_RANGE
  found=$(k -n "$NS" exec yarilo-backend-0 -c yarilo-imap -- sh -c "
    for n in \$(seq $1 $2); do [ -d /var/mail/vhosts/$MULTI_DOMAIN/u\$n@$MULTI_DOMAIN ] && echo u\$n@$MULTI_DOMAIN; done" 2>/dev/null || true)
  rcpts=$(printf '%s\n' $found | awk -v n="$MULTI" 'NR <= n' | paste -sd, -)
  have=$(echo "$rcpts" | tr ',' '\n' | grep -c . || true)
  [ "$have" -eq "$MULTI" ] || { echo "lmtp-leg: $have of $MULTI recipients found on yarilo-backend-0" >&2; exit 1; }
  echo "== $LABEL $MULTI recipients a message: $rcpts" | tee -a "$L"
  row "multi$MULTI" "$rcpts" "$MSGS"
fi
