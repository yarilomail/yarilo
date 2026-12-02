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
# and the share of TLS handshakes resumed, and how many of yarilo-lmtp's CFS
# periods were throttled (from the node's cadvisor; none with no CPU limit). The last row sends each message to
# MULTI recipients (5) of one storage type that one backend holds: lmtp-login
# opens a connection a recipient and runs them at once, so its phases are given
# a connection as well as a message, and the deliveries a backend counted say
# whether they all went to one.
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
HERE="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
mkdir -p "$OUT"
L="$OUT/leg-$LABEL.txt"

k() { kubectl --request-timeout=60s "$@"; }
backends() { k -n "$NS" get pods -l app.kubernetes.io/component=backend -o name | cut -d/ -f2; }

# page <file>: lmtp-login's metrics and every backend's yarilo-lmtp metrics,
# the backend lines tagged with their pod.
page() {
  local pod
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
    k -n "$NS" exec "$pod" -c yarilo-lmtp -- sh -c 'wget -qO- http://127.0.0.1:8083/metrics' 2>/dev/null |
      grep '^lmtp_delivery_seconds_' | sed "s/^/$pod /" >> "$1" ||
      { echo "lmtp-leg: $pod does not answer on :8083/metrics" >&2; return 1; }
  done
  # yarilo-lmtp's CFS periods, from the cadvisor of each node a backend runs
  # on, as "THROTTLE <pod> <periods|throttled> <n>".
  local nodes node
  nodes=$(k -n "$NS" get pods -l app.kubernetes.io/component=backend -o jsonpath='{.items[*].spec.nodeName}' | tr ' ' '\n' | sort -u)
  for node in $nodes; do
    k get --raw "/api/v1/nodes/$node/proxy/metrics/cadvisor" 2>/dev/null | awk -v ns="namespace=\"$NS\"" '
      /^container_cpu_cfs_(throttled_)?periods_total\{/ && index($0, "container=\"yarilo-lmtp\"") && index($0, ns) {
        match($0, /pod="[^"]*"/); pod = substr($0, RSTART + 5, RLENGTH - 6)
        kind = ($0 ~ /^container_cpu_cfs_throttled/) ? "throttled" : "periods"
        split($0, f, "} "); split(f[2], v, " ")
        print "THROTTLE", pod, kind, v[1]
      }' >> "$1"
  done
}

# row <name> <rcpts> <messages>
row() {
  local rate
  page "$OUT/leg-$LABEL-$1-before.prom"
  rate=$(bash "$HERE/lmtp-rate.sh" "$NS" yarilo-backend-0 yarilo-imap yarilo-lmtp-login 24 "$2" "$3" 2>&1 | tail -1)
  page "$OUT/leg-$LABEL-$1-after.prom"
  echo "$rate" > "$OUT/leg-$LABEL-$1-rate.txt"
  awk -v label="$LABEL" -v name="$1" -v rate="$rate" '
    FNR == 1 { f++ }
    function add(key, v) { d[key] += (f == 1 ? -v : v) }
    /^yarilo_lmtp_login_rcpt_phase_seconds_sum\{/ { add("rcpt", $2) }
    /^yarilo_lmtp_login_backend_phase_seconds_(sum|count)\{/ {
      match($0, /phase="[^"]*"/); ph = substr($0, RSTART + 7, RLENGTH - 8)
      add(ph ($0 ~ /_sum\{/ ? "_s" : "_n"), $2)
    }
    /^yarilo_lmtp_login_backend_tls_handshakes_total\{/ { add($0 ~ /resumed="true"/ ? "res" : "full", $2) }
    $1 == "THROTTLE" { add("cfs_" $3, $4) }
    $2 ~ /^lmtp_delivery_seconds_(sum|count)\{outcome="delivered"\}$/ {
      add($2 ~ /_sum/ ? "del_s" : "del_n", $3)
      if ($2 ~ /_count/) add("pod " $1, $3)
    }
    END {
      nkv = split(rate, kv, /[ =]/); for (i = 1; i < nkv; i += 2) r[kv[i]] = kv[i + 1]
      m = r["acked"]; conns = d["data_n"]
      if (m < 2 || conns < 1) { printf "%s %s: nothing to read (%s)\n", label, name, rate; exit 1 }
      client = r["ms_per"]; del = d["del_s"] * 1000 / m; rc = d["rcpt"] * 1000 / m
      dial = d["dial_s"] * 1000 / m; setup = d["setup_s"] * 1000 / m; data = d["data_s"] * 1000 / m
      rem = client - del - rc; leg = dial + setup + data - del
      pods = ""; for (k in d) if (k ~ /^pod / && d[k] > 0) pods = pods sprintf(" %s=%d", substr(k, 5), d[k])
      printf "%s %s: %d messages, %d backend connections, %d deliveries (%s)\n", label, name, m, conns, d["del_n"], substr(pods, 2)
      printf "  ms a message: client %.1f, delivery %.1f, rcpt %.1f, remainder %.1f | dial %.2f, setup %.2f, data %.2f, leg %.1f (remainder less leg %+.1f)\n",
        client, del, rc, rem, dial, setup, data, leg, rem - leg
      printf "  ms a connection: dial %.2f, setup %.2f, data %.2f; delivery %.2f a delivery\n",
        d["dial_s"] * 1000 / conns, d["setup_s"] * 1000 / conns, d["data_s"] * 1000 / conns, d["del_s"] * 1000 / (d["del_n"] + (d["del_n"] == 0))
      t = d["res"] + d["full"]; share = 0
      if (t > 0) share = 100 * d["res"] / t
      printf "  TLS handshakes %d, resumed %d (%.0f %%)\n", t, d["res"], share
      if (d["cfs_periods"] > 0)
        printf "  yarilo-lmtp CPU throttled in %d of %d periods (%.0f %%)\n", d["cfs_throttled"], d["cfs_periods"], 100 * d["cfs_throttled"] / d["cfs_periods"]
      else
        print "  yarilo-lmtp: no CFS periods counted (no CPU limit)"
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
