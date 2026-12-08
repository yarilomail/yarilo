# shellcheck shell=bash
# Lock and thread metrics over a run: every 30 s, from every yarilo container's
# /metrics through the API server's pod proxy, the series a run report shows.
# Sourced by accept.sh, which starts the sampler when the run's window opens
# and prints the summary with its verdict, so no report goes without it.
#
#   run_metrics_sample <out-file> <stop-file>   # until the stop file exists
#   run_metrics_summary <out-file>              # the report block
#
# Needs NS and kubectl on PATH.

RUN_METRICS_RE='^yarilo_(locks_client_(holds_lost_total|renew_retried_total|hold_oldest_seconds)|threads_(leave_skipped_total|expunge_not_recorded_total|left_on_read_total))'
RUN_METRICS_EVERY="${RUN_METRICS_EVERY:-30}"

# One sample line: "<time> <pod>:<port> <series> <value>".
run_metrics_sample() {
  local out="$1" stop="$2" t p port
  trap - ERR
  set +e
  : > "$out"
  while [ ! -e "$stop" ]; do
    t=$(date -u +%FT%TZ)
    for p in $(kubectl -n "$NS" --request-timeout=20s get pods -o name 2>/dev/null | grep -E '^pod/yarilo-' | sed 's#pod/##'); do
      for port in $(kubectl -n "$NS" --request-timeout=20s get pod "$p" -o jsonpath='{range .spec.containers[*].ports[*]}{.containerPort}{"\n"}{end}' 2>/dev/null | grep -E '^80[0-9]{2}$' | sort -u); do
        kubectl --request-timeout=20s get --raw "/api/v1/namespaces/$NS/pods/$p:$port/proxy/metrics" 2>/dev/null |
          grep -E "$RUN_METRICS_RE" | sed "s#^#$t $p:$port #" >> "$out"
      done
    done
    sleep "$RUN_METRICS_EVERY"
  done
}

run_metrics_samples() {
  [ -s "$1" ] || { echo 0; return; }
  cut -d' ' -f1 "$1" | sort -u | wc -l | tr -d ' '
}

# Counters are read as last minus first per series, so pods that were there
# for the whole run count and a pod replaced mid-run starts from its own first.
run_metrics_summary() {
  local f="$1" m first last
  [ -e "$f" ] || : > "$f"
  first=$(head -1 "$f" | cut -d' ' -f1); last=$(tail -1 "$f" | cut -d' ' -f1)
  echo "-- samples: $(run_metrics_samples "$f"), from ${first:-none} to ${last:-none}"
  echo "-- holds lost, by reason (last minus first per series)"
  { grep ' yarilo_locks_client_holds_lost_total' "$f" || true; } | awk '{k=$2" "$3; v=$4; if(!(k in a)) a[k]=v; b[k]=v}
    END {n=0; for(k in b){r=k; sub(/.*reason="/,"",r); sub(/".*/,"",r); s[r]+=b[k]-a[k]; n++} for(r in s) print r, s[r]; if(n==0) print "none reported"}'
  echo "-- renewals retried (last minus first, summed)"
  { grep ' yarilo_locks_client_renew_retried_total' "$f" || true; } | awk '{k=$2" "$3; v=$4; if(!(k in a)) a[k]=v; b[k]=v} END {t=0; for(k in b) t+=b[k]-a[k]; print t}'
  echo "-- oldest hold, the largest value seen, by class"
  { grep ' yarilo_locks_client_hold_oldest_seconds' "$f" || true; } | awk '{c=$3; sub(/.*class="/,"",c); sub(/".*/,"",c); if(!(c in m) || $4>m[c]) m[c]=$4} END {for(c in m) printf "%s %.1f\n", c, m[c]}' | sort
  for m in threads_leave_skipped_total threads_expunge_not_recorded_total threads_left_on_read_total; do
    echo "-- yarilo_$m: summed over pods and labels, last value, and last minus first"
    { grep " yarilo_$m" "$f" || true; } | awk '{k=$2" "$3; v=$4; if(!(k in a)) a[k]=v; b[k]=v} END {l=0; d=0; for(k in b){l+=b[k]; d+=b[k]-a[k]} printf "last %d, grew %d\n", l, d}'
  done
}
