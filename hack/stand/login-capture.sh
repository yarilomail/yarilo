#!/usr/bin/env bash
# login-capture.sh: sourced by ab-arm.sh. For the login path pods
# (imap-login, auth, director): a CPU profile over the same 40 s as the backend
# one, and /metrics before and after the imaptest run. Read with wget inside
# the pod: port-forwards to the directors did not come up under load.
#
# sched_capture needs schedwait on PATH:
#   (cd hack/stand/schedwait && GOOS=linux go build -o ~/bin/schedwait .)

login_pods() {
  kube get pods --no-headers -o custom-columns=N:.metadata.name |
    grep -E '^yarilo-(imap-login|auth|director)-'
}

login_metrics() {
  local tag="$1" pod
  for pod in $(login_pods); do
    kube exec "$pod" -- wget -qO- http://127.0.0.1:8080/metrics > "$OUT/loginmetrics-$tag-$pod.txt" ||
      { echo "login-capture: no metrics from $pod" >&2; return 1; }
  done
  return 0
}

login_cpu_profile() { login_profile profile "$@"; }

login_profile() {
  local kind="$1"; shift
  local label="$1" secs="$2" pod pids=() files=() rc=0 f
  for pod in $(login_pods); do
    f="$OUT/login$kind-$label-$pod-req${secs}s.pprof"
    files+=("$f")
    kube exec "$pod" -- wget -qO- "http://127.0.0.1:8080/debug/pprof/$kind?seconds=$secs" > "$f" &
    pids+=($!)
  done
  for p in "${pids[@]}"; do wait "$p" || rc=1; done
  for f in "${files[@]}"; do [ -s "$f" ] || { echo "login-capture: empty $f" >&2; rc=1; }; done
  return "$rc"
}

# preamble_count sums the backend_preamble login count over the login pods.
preamble_count() {
  local pod n total=0
  for pod in $(kube get pods --no-headers -o custom-columns=N:.metadata.name | grep -E "^yarilo-imap-login-"); do
    n=$(kube exec "$pod" -- wget -qO- http://127.0.0.1:8080/metrics |
      awk '/^yarilo_login_phase_seconds_count\{phase="backend_preamble",protocol="imap"\}/ {print $2}')
    [ -n "$n" ] || { echo "sched-capture: no preamble count from $pod" >&2; return 1; }
    total=$(awk -v a="$total" -v b="$n" 'BEGIN {printf "%d", a + b}')
  done
  echo "$total"
}

# sched_capture traces every backend pod for one second and writes the
# runnable-to-running waits beside the logins counted across that second.
sched_capture() {
  local tag="$1" pod pods f line rc=0 before after pids=()
  pods=$(kube get pods -l app.kubernetes.io/component=backend -o name | cut -d/ -f2)
  before=$(preamble_count) || return 1
  for pod in $pods; do
    kube exec "$pod" -c yarilo-imap -- sh -c "wget -qO- http://127.0.0.1:8080/debug/pprof/trace?seconds=1" \
      > "$OUT/schedtrace-$tag-$pod.out" &
    pids+=($!)
  done
  for p in "${pids[@]}"; do wait "$p" || rc=1; done
  after=$(preamble_count) || return 1
  {
    echo "logins_bracket=$((after - before))"
    for pod in $pods; do
      f="$OUT/schedtrace-$tag-$pod.out"
      [ -s "$f" ] || { echo "$pod empty"; rc=1; continue; }
      line=$(schedwait "$f" 2>&1) || rc=1
      echo "$pod $line"
    done
  } > "$OUT/sched-$tag.txt"
  return "$rc"
}
