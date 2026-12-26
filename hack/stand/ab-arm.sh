#!/usr/bin/env bash
# One arm of a stand A/B: deploy, restore the same start, run the three storage
# types, and record the auth latency histogram either side.
#
# The same start before every arm is the point: mailbox fill moves throughput
# further than most things under test (#1733).
#
# Usage:
#   KUBECONFIG=~/.kube/ihorru-sbox-nc.yaml \
#     bash hack/stand/ab-arm.sh <arm-label> <image-tag> <out-dir>
#
# YARILO_ARM_CHART names a checkout whose helm/ and helm_values/ the arm deploys
# instead of this one's, so a release's own chart runs under this tooling.

set -euo pipefail

# The seed below runs with its output hidden; an unreadable password must stop here.
. "$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)/../sandbox/creds.sh"
YARILO_PASSWORD="$(sandbox_password)"
YARILO_DB_PASSWORD="$(sandbox_db_password)"
export YARILO_PASSWORD YARILO_DB_PASSWORD

# snapshot keeps the stand as the failure left it, before anything else runs:
# "pods did not settle" alone named no pod, and the namespace events had
# expired by the time anyone looked (winrel247).
snapshot() {
  local d="$OUT/snap-$ARM" po
  mkdir -p "$d" || return 0
  kube get pods -o wide > "$d/pods.txt" 2>&1 || true
  kube get sts,deploy,job -o wide > "$d/workloads.txt" 2>&1 || true
  kube get events --sort-by=.lastTimestamp > "$d/events.txt" 2>&1 || true
  helm --kubeconfig="$KCFG" status yarilo -n "$NS" > "$d/helm-status.txt" 2>&1 || true
  # Every pod not ready, by its READY column, Completed jobs aside.
  for po in $(kube get pods --no-headers 2>/dev/null | awk '{split($2, r, "/"); if (r[1] != r[2] && $3 != "Completed") print $1}'); do
    kube describe pod "$po" > "$d/describe-$po.txt" 2>&1 || true
    kube logs "$po" --all-containers --timestamps > "$d/logs-$po.txt" 2>&1 || true
    kube logs "$po" --all-containers --timestamps --previous > "$d/logs-previous-$po.txt" 2>&1 || true
  done
  echo "ab-arm: the stand as this arm left it is in $d" >&2
}

# An arm that ends anywhere but its own last line says so: three runs died
# inside the fill leaving only the line before it (#1875). Past the checkout
# the stand is the arm's, so its state is kept too.
trap 'rc=$?; if [ "$rc" != 0 ]; then echo "ab-arm: arm ${ARM:-?} ended during ${STEP:-?} with status $rc" >&2; case "${STEP:-starting}" in starting|checkout) ;; *) snapshot ;; esac; fi' EXIT

ARM="${1:?arm label}"
TAG="${2:?image tag}"
OUT="${3:?output directory}"
NS="${YARILO_NS:-yarilo-sb}"
KCFG="${KUBECONFIG:-$HOME/.kube/config}"
REPO="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
CHART="${YARILO_ARM_CHART:-$REPO}"

kube() { kubectl --kubeconfig="$KCFG" -n "$NS" --request-timeout=60s "$@"; }

# first_pod names one pod of a component. Captured whole and then cut: piping
# kubectl into head closes the pipe under its feet, and pipefail turns that
# SIGPIPE into status 141 -- which ended an arm after its fill, with no line
# naming the step (#1875).
first_pod() {
  local out
  out=$(kube get pods -l "app.kubernetes.io/component=$1" -o name 2>/dev/null) || return 1
  out=${out%%$'\n'*}
  printf '%s\n' "${out#pod/}"
}

# step names what the arm is doing, so the exit trap can say where it stopped.
step() { STEP="$1"; }
STEP="starting"
mkdir -p "$OUT"

# A dirty file stops a checkout, the runner stays on the commit before it, and
# the window then measures tooling nobody asked for (#1875).
step "checkout"
dirty=$(git -C "$REPO" status --porcelain 2>/dev/null)
head=$(git -C "$REPO" rev-parse HEAD 2>/dev/null)
if [ -n "$dirty" ]; then
  echo "ab-arm: the checkout at $REPO is not clean, so the arm would run tooling nobody reviewed:" >&2
  printf '%s\n' "$dirty" >&2
  exit 1
fi
if [ -n "${YARILO_ARM_COMMIT:-}" ] && [ "$head" != "$YARILO_ARM_COMMIT" ]; then
  echo "ab-arm: the checkout is at $head, and the window was asked for $YARILO_ARM_COMMIT" >&2
  exit 1
fi
echo "-- tooling: $(git -C "$REPO" log --oneline -1 2>/dev/null)"
if [ "$CHART" != "$REPO" ]; then
  dirty=$(git -C "$CHART" status --porcelain 2>&1) || {
    echo "ab-arm: YARILO_ARM_CHART=$CHART is not a checkout: $dirty" >&2
    exit 1
  }
  if [ -n "$dirty" ]; then
    echo "ab-arm: the chart checkout at $CHART is not clean, so the arm would deploy a chart nobody reviewed:" >&2
    printf '%s\n' "$dirty" >&2
    exit 1
  fi
fi
echo "-- chart: $(git -C "$CHART" describe --tags --always 2>/dev/null) ($CHART)"

IMAGE_REPO="${YARILO_IMAGE_REPO:-yarilomail/yarilo}"

# A tag with no image deploys, backs off, and reports "pods did not settle" ten
# minutes later -- a true sentence pointing at the wrong thing (#1881).
tag_exists() {
  local tok code
  tok=$(curl -fsS "https://ghcr.io/token?scope=repository:${IMAGE_REPO}:pull&service=ghcr.io" |
    sed 's/.*"token":"\([^"]*\)".*/\1/') || return 2
  [ -n "$tok" ] || return 2
  code=$(printf 'Authorization: Bearer %s\n' "$tok" | curl -s -o /dev/null -w '%{http_code}' -H @- \
    -H "Accept: application/vnd.oci.image.index.v1+json,application/vnd.docker.distribution.manifest.list.v2+json,application/vnd.docker.distribution.manifest.v2+json" \
    "https://ghcr.io/v2/${IMAGE_REPO}/manifests/$1") || return 2
  case "$code" in 200) return 0;; 404) return 1;; *) return 2;; esac
}

last_built_tag() {
  local tok
  tok=$(curl -fsS "https://ghcr.io/token?scope=repository:${IMAGE_REPO}:pull&service=ghcr.io" |
    sed 's/.*"token":"\([^"]*\)".*/\1/') || return 1
  printf 'Authorization: Bearer %s\n' "$tok" | curl -fsS -H @- "https://ghcr.io/v2/${IMAGE_REPO}/tags/list?n=1000" |
    tr ',' '\n' | grep -o '[0-9]\+\.[0-9]\+\.[0-9]\+-dev\.[0-9]\+' | sort -t. -k4 -n | tail -1
}

# The node keeps images the registry no longer lists, and an A arm is taken
# from that cache by rule: pullPolicy is IfNotPresent, so a cached tag starts.
# Checked on the node itself, not in the registry (#1875).
NODE_SSH="${YARILO_NODE_SSH:-ssh -J ncjump -o BatchMode=yes -o ConnectTimeout=15 root@10.50.80.24}"
# node_reachable says whether the node can be asked at all. From a laptop with
# the jump host open it can; from the runner, which has no such access, it
# cannot -- and "cannot ask" must not read as "the image is not there".
node_reachable() {
  $NODE_SSH "true" >/dev/null 2>&1
}

cached_on_node() {
  # Anchored on both ends of the reference: ctr prints one full reference per
  # line, and an unanchored match answers "yes" for dev.676 when asked about
  # dev.67 -- a check that accepts a neighbour reports another arm's number.
  local pat
  pat=$(printf '%s' "${IMAGE_REPO}:$1" | sed 's/[.]/\\./g')
  $NODE_SSH "microk8s.ctr images ls -q 2>/dev/null | grep -qE '(^|/)${pat}\$'" >/dev/null 2>&1
}

tag_exists "$TAG" && rc=0 || rc=$?
if [ "$rc" != 0 ]; then
  if ! node_reachable; then
    # The rollout is the authoritative check: an image the node does not have
    # leaves the pods in ImagePullBackOff, and the wait below fails on it.
    echo "-- tag $TAG is not in the registry and the node cannot be asked from here; the rollout decides" |
      tee "$OUT/tag-$ARM-unverified.txt"
  elif cached_on_node "$TAG"; then
    echo "-- tag $TAG is not in the registry and is cached on the node; the arm runs from the cache" |
      tee "$OUT/tag-$ARM-from-node-cache.txt"
  else
    echo "ab-arm: no image for tag $TAG, in the registry or on the node; the last built tag is $(last_built_tag)" >&2
    exit 1
  fi
fi
# Lock acquisitions by resource class, summed over the backends: the number that
# says which lock a change moved, which throughput alone cannot (#1884).
# A pod that has taken no lock yet has no such metric, and the grep that finds
# none exits 1 -- which under set -e ended the arm before its first run.
# Nothing acquired is an answer, and an empty file is how it is written.
lock_classes() {
  local pod page
  for pod in $(kube get pods -l app.kubernetes.io/component=backend -o name | cut -d/ -f2); do
    # The page first, and it is never empty -- runtime series are always there.
    # An empty one means the endpoint is unreadable, which is not the same
    # answer as "this pod has taken no lock yet", and must not be written as
    # one: only the grep for the lock series may come back with nothing.
    page=$(kube exec "$pod" -c yarilo-imap -- sh -c \
      'wget -qO- http://127.0.0.1:8080/metrics 2>/dev/null' 2>/dev/null)
    if [ -z "$page" ]; then
      echo "ab-arm: $pod does not answer on /metrics; lock classes cannot be counted" >&2
      return 1
    fi
    printf '%s\n' "$page" | grep "^yarilo_locks_acquire_wait_seconds_count{" || true
  done | awk -F'"' '{split($0,f," "); sum[$2]+=f[length(f)]} END{for (c in sum) printf "%s %d\n", c, sum[c]}' | sort
}



# The profiling overlay, for an arm that measures waiting rather than
# throughput. Off unless the arm asks: accounting for every blocking operation
# changes the pod being measured (#1875).
BLOCKPROFILE="${YARILO_ARM_BLOCKPROFILE:-0}"
# OVERLAY_NAME picks a second values file, and the arm records which one it ran
# with: an arm whose config nobody can name is not a comparison (#1875).
OVERLAY_NAME="${YARILO_ARM_OVERLAY:-}"
[ "$BLOCKPROFILE" = "1" ] && OVERLAY_NAME="blockprofile"
[[ "$OVERLAY_NAME" == blockprofile* ]] && BLOCKPROFILE=1
overlay_args=()

# The keys each overlay is allowed to carry, as an extended regex over the
# "top.second" path. Anything else and the arm stops.
overlay_allows() {
  case "$1" in
    blockprofile) echo '^telemetry(\.pprof)?$' ;;
    blockprofile-auth248) echo '^(telemetry(\.pprof)?|components(\.auth)?)$' ;;
    fsync-never) echo '^storage(\.mail_fsync)?$' ;;
    notls) echo '^internalTLS(\.enabled)?$' ;;
    no-protocol-rule) echo '^components(\.auth)?$' ;;
    mailcrypt-keys|mailcrypt-write) echo '^(mailCrypt(\.secretName)?|storage(\.mail_crypt)?)$' ;;
    mailcrypt-folder-a|mailcrypt-folder-b|mailcrypt-folder-p) echo '^(mailCrypt(\.secretName|\.userKeySecretName)?|storage(\.mail_crypt)?)$' ;;
    locks-cpu) echo '^components(\.locks)?$' ;;
    lmtp-nocpu) echo '^components(\.lmtp)?$' ;;
    compress-off) echo '^protocol(\.imap)?$' ;;
    login-memory) echo '^components(\.imapLogin)?$' ;;
    *) return 1 ;;
  esac
}

if [ -n "$OVERLAY_NAME" ]; then
  allow=$(overlay_allows "$OVERLAY_NAME") || {
    echo "ab-arm: no overlay is named $OVERLAY_NAME" >&2
    exit 1
  }
  OVERLAY="$CHART/helm_values/values-sandbox-$OVERLAY_NAME.yaml"
  # login-memory alone is written by the window from an earlier arm's figures
  # and lives in the window's directory; its keys are checked like any other.
  if [ "$OVERLAY_NAME" = "login-memory" ]; then
    OVERLAY="${YARILO_ARM_OVERLAY_FILE:?login-memory needs YARILO_ARM_OVERLAY_FILE}"
  fi
  [ -f "$OVERLAY" ] || { echo "ab-arm: $OVERLAY is missing" >&2; exit 1; }
  # Both levels the header promises: a guard that reads only the first lets a
  # sibling key in, and the file then says one thing while the arm does another.
  stray=$(awk '
    /^[[:space:]]*#/ || /^[[:space:]]*$/ { next }
    /^[^[:space:]]/ { key=$1; sub(":.*","",key); top=key; print key; next }
    /^[[:space:]][[:space:]][^[:space:]]/ { key=$1; sub(":.*","",key); print top "." key }
  ' "$OVERLAY" | grep -Ev "$allow" || true)
  if [ -n "$stray" ]; then
    echo "ab-arm: $OVERLAY carries keys the $OVERLAY_NAME overlay may not: $stray" >&2
    exit 1
  fi
  overlay_args=(-f "$OVERLAY")
  echo "-- arm $ARM runs with the $OVERLAY_NAME overlay" | tee "$OUT/overlay-$ARM.txt"
  cat "$OVERLAY" >> "$OUT/overlay-$ARM.txt"
fi

# FILL is how many messages each user starts with. An empty mailbox is a state
# no deployment is in, and on this stand it is worth about four times the
# throughput of a filled one -- so a window on empty mailboxes measures
# something nobody runs (#1875). Set 0 for the empty mode, which is still the
# right start for a question about the login path alone.
FILL="${YARILO_ARM_FILL:-200}"

# TYPES narrows an arm to the storage the question is about: a maildir counter
# reads zero under the other two (README.md: the quick arm).
TYPES="${YARILO_ARM_TYPES:-mdbox maildir sdbox}"

# KEEP_STORE answers one question: run 1 against run 2 of the same arm. It is
# not a throughput comparison with the arm before (README.md, #1714).
KEEP_STORE="${YARILO_ARM_KEEP_STORE:-0}"

# REPEATS runs each type more than once in one arm, so the first run can be
# told from the ones after it -- the only way a cold listing is visible (#1714).
REPEATS="${YARILO_ARM_REPEATS:-1}"
# CLIENTS is the imaptest connection count, 50 as in job.yaml: a lower one
# prices a login on a node that is not saturated.
CLIENTS="${YARILO_ARM_CLIENTS:-50}"
# COMPRESS_PCT has imaptest send COMPRESS DEFLATE once on each connection, at
# this percentage of its command plan (0: never, the job's own plan).
COMPRESS_PCT="${YARILO_ARM_COMPRESS:-0}"
case "$COMPRESS_PCT" in
  ''|*[!0-9]*) echo "ab-arm: YARILO_ARM_COMPRESS is a percentage, not $COMPRESS_PCT" >&2; exit 1 ;;
esac
# IMAPTEST_IMAGE replaces job.yaml's imaptest image, by digest: upstream's
# client drops planned commands while COMPRESS is pending (docs-internal#435),
# so a COMPRESS arm runs the 0kaba0hub/imaptest build. Empty keeps job.yaml's.
IMAPTEST_IMAGE="${YARILO_ARM_IMAPTEST_IMAGE:-}"
case "$IMAPTEST_IMAGE" in
  ''|*@sha256:*) ;;
  *) echo "ab-arm: YARILO_ARM_IMAPTEST_IMAGE takes an image by digest, not $IMAPTEST_IMAGE" >&2; exit 1 ;;
esac
# LOGIN_MID reads the login path's /metrics at 30 s and 60 s into the run as
# well: what a session holds is a gauge, and after the run every session is gone.
LOGIN_MID="${YARILO_ARM_LOGIN_MID:-0}"
# LOGIN_SAMPLE reads the login path's /metrics every this many seconds while
# imaptest runs (0: never): the most a pod holds is between two fixed
# snapshots as often as on one.
LOGIN_SAMPLE="${YARILO_ARM_LOGIN_SAMPLE:-0}"
case "$LOGIN_SAMPLE" in
  ''|*[!0-9]*) echo "ab-arm: YARILO_ARM_LOGIN_SAMPLE is seconds, not $LOGIN_SAMPLE" >&2; exit 1 ;;
esac

# dict_ops prints the dict service's operation counters, one per line. Read
# either side of a run, the difference is what that run asked of the service.
dict_ops() {
  local pod page deadline
  # A blink of the network reads exactly like a silent pod, and it costs the
  # arm its fill -- half an hour of deliveries. So the read is retried to a
  # deadline, and the two causes are told apart before giving up.
  deadline=$(( $(date +%s) + 60 ))
  while :; do
    pod=$(first_pod dict)
    if [ -n "$pod" ]; then
      page=$(kube exec "$pod" -- sh -c 'wget -qO- http://127.0.0.1:8080/metrics 2>/dev/null' 2>/dev/null)
      [ -n "$page" ] && break
    fi
    if [ "$(date +%s)" -ge "$deadline" ]; then
      if kube get nodes >/dev/null 2>&1; then
        echo "ab-arm: ${pod:-the dict pod} does not answer on /metrics; the dict counters cannot be read" >&2
      else
        echo "ab-arm: the cluster API is unreachable; the dict counters cannot be read" >&2
      fi
      return 1
    fi
    sleep 5
  done
  # Only the absence of these series is an answer -- a dict nobody asked
  # anything of. The page itself is never empty.
  printf '%s\n' "$page" | grep "^yarilo_dict_operations_total{" || true
}

# The AUTH histogram summed over every auth pod: the service balances the
# logins across its replicas, so one pod's series is a share, and a replica
# that took no AUTH has no such series at all.
auth_hist() {
  local pods pod page
  pods=$(kube get pods -l app.kubernetes.io/component=auth -o name 2>/dev/null) || pods=
  [ -n "$pods" ] || { echo "ab-arm: no auth pod to read the histogram from" >&2; return 1; }
  for pod in $pods; do
    page=$(kube exec "${pod#pod/}" -- sh -c 'wget -qO- http://127.0.0.1:8080/metrics' 2>/dev/null) || {
      echo "ab-arm: ${pod#pod/} did not answer its metrics" >&2; return 1; }
    printf '%s\n' "$page"
  done | awk '/^yarilo_auth_request_seconds_(bucket|count|sum)\{.*verb="AUTH"/ { v[$1] += $2 }
    END { for (k in v) printf "%s %.17g\n", k, v[k] }' | sort
}

# backend_counters prints the per-run counters of the imap container, summed
# over the backends: with two pods serving one load, a per-pod number answers
# only which pod the director picked (#1875).
backend_counters() {
  local pods pod page deadline total=""
  deadline=$(( $(date +%s) + 60 ))
  while :; do
    pods=$(kube get pods -l app.kubernetes.io/component=backend -o name 2>/dev/null | cut -d/ -f2)
    if [ -n "$pods" ]; then
      total=""
      for pod in $pods; do
        page=$(kube exec "$pod" -c yarilo-imap -- sh -c 'wget -qO- http://127.0.0.1:8080/metrics 2>/dev/null' 2>/dev/null)
        # One silent backend makes the sum a different question, so the whole
        # read is retried rather than answered from the pods that did reply.
        [ -n "$page" ] || { total=""; break; }
        total+=$(printf '%s\n' "$page" |
          grep -E "^(imap_maildir_sync_total\{|imap_maildir_sync_seconds_(count|sum)\{|maildir_partial_pass_empty_total|quota_folders_opened_total|quota_usage_count_total\{|index_cache_record_crc_mismatch_total|mailbox_message_opened_total\{|fileindex_journal_write_failed_total\{|mailbox_write_failed_total\{|maildir_uidlist_read_total\{|maildir_dir_read_total\{|maildir_listing_miss_total\{|maildir_listing_retry_total\{|maildir_uidlist_stamp_hit_total|fileindex_maildir_stamp_unchanged_total|maildir_uidlist_stamp_miss_total|maildir_cache_stat_total\{|maildir_window_closed_total\{|maildir_lock_hold_seconds_(bucket|count|sum)\{|imap_thread_record_seconds_bucket\{|yarilo_threads_save_not_recorded_total )" || true)
        total+=$'\n'
        # The FTS service reconciles the same folders and takes the same list
        # lock: its holds are half of what the section costs (#2184).
        page=$(kube exec "$pod" -c yarilo-fts -- sh -c 'wget -qO- http://127.0.0.1:8085/metrics 2>/dev/null' 2>/dev/null) || true
        total+=$(printf '%s\n' "$page" | grep -E "^maildir_lock_hold_seconds_(bucket|count|sum)\{" || true)
        total+=$'\n'
      done
      [ -n "${total//[$'\n']/}" ] && break
    fi
    if [ "$(date +%s)" -ge "$deadline" ]; then
      if kube get nodes >/dev/null 2>&1; then
        echo "ab-arm: a backend does not answer on /metrics; the reconcile counters cannot be read" >&2
      else
        echo "ab-arm: the cluster API is unreachable; the reconcile counters cannot be read" >&2
      fi
      return 1
    fi
    sleep 5
  done
  # The admin API is its own process with its own registry: what an admin
  # command moved is not in the session containers' counters (#1999).
  for pod in $pods; do
    page=$(kube exec "$pod" -c yarilo-backend-api -- sh -c \
      'wget -qO- http://127.0.0.1:8088/metrics 2>/dev/null' 2>/dev/null) || continue
    total+=$(printf '%s\n' "$page" | grep -E "^fileindex_guid_" || true)
    total+=$'\n'
  done
  printf '%s\n' "$total" | awk 'NF == 2 { sum[$1] += $2 } END { for (k in sum) printf "%s %d\n", k, sum[k] }' | sort
}

# dict_delta writes what one run cost the dict service, per dict and verb. The
# shape is a counter page either side, so the reconcile counters share it.
dict_delta() {
  local before="$1" after="$2" out="$3"
  awk '
    FNR==NR { was[$1]=$2; next }
    {
      d = $2 - (($1 in was) ? was[$1] : 0)
      if (d == 0) next
      # Seconds are fractions: printing them as integers reports a walk that
      # took 0.4s as zero, and the average is then a division by a lie.
      if ($1 ~ /_seconds_sum/) printf "%s %.6f\n", $1, d
      else printf "%s %d\n", $1, d
    }
  ' "$before" "$after" | sort > "$out"
}

# block_profile captures both backends while the run is under way: waiting is
# not a CPU sample, and a profile taken after the load measures silence. Which
# pod carried the load is only visible afterwards, from the sample seconds in
# the file name.
# The file name carries the window asked for, not the sample seconds -- those
# are inside the profile, and naming them here would be a promise this script
# cannot keep without reading the file back.
. "$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)/pprof.sh"

block_profile() { retry_capture block "$1" "${2:-40}"; }

# cpu_profile is the same capture against the CPU endpoint, which needs no
# overlay: pprof is on in the sandbox values with the block rate at zero.
cpu_profile() { retry_capture profile "$1" "${2:-40}"; }
. "$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)/login-capture.sh"

step "deploy"
# The knobs beside the tag, so a window says what kind of arm it is: a quick
# arm's numbers are per-login ratios, not throughput (README.md).
echo "== arm $ARM: $TAG types=[$TYPES] fill=$FILL clients=$CLIENTS imaptest=${IMAPTEST_IMAGE:-job.yaml}"
. "$REPO/hack/stand/deploy.sh"
mkdir -p "$OUT/deploy-$ARM"
helm_args=(-f "$CHART/helm_values/values-sandbox.yaml" ${overlay_args[@]+"${overlay_args[@]}"})

# spec.loadBalancerClass cannot change on a live Service, and a deploy across a
# change of it fails half applied: such a Service is deleted, helm makes it
# again. Only name and class leave the render; it carries Secrets.
service_lb_class() {
  helm --kubeconfig="$KCFG" template yarilo "$CHART/helm" -n "$NS" "${helm_args[@]}" --set image.tag="$TAG" |
    awk '
      function flush() { if (kind == "Service" && name != "") print name "\t" cls }
      /^---/ { flush(); kind = ""; name = ""; cls = ""; sect = ""; next }
      /^kind:/ { kind = $2; next }
      /^[a-zA-Z]/ { sect = $1; next }
      sect == "metadata:" && /^  name:/ && name == "" { name = $2; gsub(/"/, "", name); next }
      sect == "spec:" && /^  loadBalancerClass:/ { cls = $2; gsub(/"/, "", cls); next }
      END { flush() }
    '
}
want_lb=$(service_lb_class) || { echo "ab-arm: the chart did not render" >&2; exit 1; }
have_lb=$(kube get svc -o jsonpath='{range .items[*]}{.metadata.name}{"\t"}{.spec.loadBalancerClass}{"\n"}{end}')
lb_changed=$(awk -F'\t' 'FNR == NR { want[$1] = $2; next } ($1 in want) && want[$1] != $2 { print $1 }' \
  <(printf '%s\n' "$want_lb") <(printf '%s\n' "$have_lb"))
for svc in $lb_changed; do
  kube delete svc "$svc" --wait=true > /dev/null || { echo "ab-arm: Service $svc could not be deleted" >&2; exit 1; }
done

deploy_rc=0
# GOMAXPROCS in the yarilo-lmtp container alone: the chart's extraEnv reaches
# every container, and the LMTP pair counts the CPU of every tier
# (docs-internal#318). Empty means absent, and the deploy removes it then.
STAND_LMTP_GOMAXPROCS="${YARILO_ARM_LMTP_GOMAXPROCS:-}" \
stand_deploy "$OUT/deploy-$ARM" "$TAG" "$CHART/helm" "${helm_args[@]}" || deploy_rc=$?
echo "-- Services deleted for a changed loadBalancerClass: $(echo ${lb_changed:-none})" | tee -a "$OUT/deploy-$ARM/deploy.txt"
[ "$deploy_rc" = 0 ] || { echo "ab-arm: the deploy did not settle ($OUT/deploy-$ARM/deploy.txt)" >&2; exit 1; }

deadline=$(( $(date +%s) + 600 ))
until [ "$(kube get pods --no-headers | grep -cv 'Running\|Completed')" = "0" ]; do
  [ "$(date +%s)" -lt "$deadline" ] || { echo "ab-arm: pods did not settle" >&2; exit 1; }
  sleep 10
done

# A Service made again is a new object, and its address answers later than the
# pods are Ready: load before then counts as failed logins.
ports_wait="${YARILO_ARM_PORTS_WAIT:-300}"
for svc in $lb_changed; do
  addrs=$(kube get svc "$svc" -o jsonpath='{.spec.externalIPs[*]} {.status.loadBalancer.ingress[*].ip}')
  ports=$(kube get svc "$svc" -o jsonpath='{.spec.ports[*].port}')
  [ -n "${addrs// /}" ] || { echo "ab-arm: Service $svc has no address" >&2; exit 1; }
  deadline=$(( $(date +%s) + ports_wait ))
  for a in $addrs; do
    for p in $ports; do
      until timeout 3 bash -c "exec 9<>/dev/tcp/$a/$p" 2>/dev/null; do
        [ "$(date +%s)" -lt "$deadline" ] || { echo "ab-arm: $svc $a:$p does not answer" >&2; exit 1; }
        sleep 5
      done
      echo "-- $svc $a:$p answers" | tee -a "$OUT/deploy-$ARM/deploy.txt"
    done
  done
done

# The arm's lmtp GOMAXPROCS, read from the StatefulSet after the deploy made it
# what YARILO_ARM_LMTP_GOMAXPROCS asks (deploy.sh, stand_lmtp_gomaxprocs).
cp "$OUT/deploy-$ARM/lmtp-gomaxprocs.txt" "$OUT/lmtp-gomaxprocs-$ARM.txt"

# What actually runs, read from the pods: a rollout that quietly left the old
# pod in place, or a tag that resolved elsewhere, is otherwise invisible -- and
# on a path where the image could not be verified beforehand, this is the
# proof (#1875).
running_images() {
  kube get pods -l app.kubernetes.io/component=backend -o \
    jsonpath='{range .items[*]}{.metadata.name}{"\t"}{range .status.containerStatuses[?(@.name=="yarilo-imap")]}{.image}{"\t"}{.imageID}{end}{"\n"}{end}' 2>/dev/null
}
running_images > "$OUT/image-$ARM.txt"
echo "-- running image: $(head -1 "$OUT/image-$ARM.txt" | awk '{print $2}')"
# Every backend, not any: a rollout that left one pod behind is the case this
# exists for, and half a window is not a window.
if ! [ -s "$OUT/image-$ARM.txt" ]; then
  echo "ab-arm: no backend reported a running image" >&2
  exit 1
fi
wrong=$(grep -v ":${TAG}[[:space:]]" "$OUT/image-$ARM.txt" | grep -v ":$TAG$" || true)
if [ -n "$wrong" ]; then
  echo "ab-arm: not every backend runs $TAG:" >&2
  printf '%s\n' "$wrong" >&2
  exit 1
fi

# A deploy probe: the arm's deploy and checks, then no load.
if [ "${YARILO_ARM_DEPLOY_ONLY:-0}" = "1" ]; then
  echo "== arm $ARM: deploy only, no load"
  exit 0
fi

# Every pod with its uid and each container's restart count, once the deploy
# has settled and again at the end: a restart or a replacement under load cut
# sessions, and the arm's files are the only place to read it afterwards.
pod_state() {
  kube get pods -l '!job-name' -o jsonpath='{range .items[*]}{.metadata.deletionTimestamp}|{.metadata.name} {.metadata.uid}{range .status.containerStatuses[*]} {.name}={.restartCount}{end}{"\n"}{end}' |
    awk -F'|' '$1 == "" { print $2 }' | sort
}
pod_state > "$OUT/pods-$ARM-start.txt"

# One domain per storage type (#1943): a single domain puts the whole stand on
# one backend under assignment_policy: domain, which is the policy working and
# a window measuring half a cluster. The ranges are the accounts the sandbox
# holds for each.
MDBOX_DOMAIN="${YARILO_MDBOX_DOMAIN:-d00001.test}"
MAILDIR_DOMAIN="${YARILO_MAILDIR_DOMAIN:-d00002.test}"
SDBOX_DOMAIN="${YARILO_SDBOX_DOMAIN:-d00003.test}"

# message_inventory is the start as the INDEX sees it: a cache rewritten in
# place moves the file count while the mailbox is unchanged (#1714).
message_inventory() {
  local pod total=0 n out
  pod=$(first_pod backend-api)
  [ -n "$pod" ] || pod=$(first_pod backend)
  for t in $TYPES; do
    set -- $(type_domain "$t")
    for n in $(seq "$2" "$3"); do
      out=$(kube exec "$pod" -c yarilo-backend-api -- yarctl -O json backend quota show "u${n}@$1" 2>/dev/null |
        awk -F'[:,]' '/"message_value"/ { gsub(/[^0-9-]/, "", $2); print $2 + 0; exit }')
      total=$((total + ${out:-0}))
    done
  done
  echo "messages=$total"
}

# type → domain and the range that type's accounts live in.
type_domain() {
  case "$1" in
    mdbox) echo "$MDBOX_DOMAIN 1 50" ;;
    maildir) echo "$MAILDIR_DOMAIN 51 100" ;;
    sdbox) echo "$SDBOX_DOMAIN 101 150" ;;
    *) return 1 ;;
  esac
}

# type → the account range one run of that type logs in as.
type_run_range() {
  case "$1" in
    mdbox) echo "1-20" ;;
    maildir) echo "51-70" ;;
    sdbox) echo "101-120" ;;
    *) return 1 ;;
  esac
}

for t in $TYPES; do
  type_run_range "$t" >/dev/null || { echo "ab-arm: $t is no storage type this stand has" >&2; exit 1; }
done

# The start as a number, not as a step that ran: a mailbox left behind moves
# throughput further than anything under test, and an arm that starts bigger
# than the one before it is not a comparison (#1875).
start_inventory() {
  local f=0 k=0 t
  for t in $TYPES; do
    set -- $(type_inventory "$t")
    f=$((f + ${1:-0}))
    k=$((k + ${2:-0}))
  done
  echo "files=$f du_kb=$k"
}
# type_inventory prints "<files> <du_kb>" over one type's filled accounts.
type_inventory() {
  local pod
  pod=$(first_pod backend)
  set -- $(type_domain "$1")
  kube exec "$pod" -c yarilo-imap -- sh -c "
    f=0; k=0
    for n in \$(seq $2 $3); do
      d=\"/var/mail/vhosts/$1/u\${n}@$1\"
      [ -d \"\$d\" ] || continue
      f=\$((f+\$(find \"\$d\" -type f 2>/dev/null | wc -l)))
      k=\$((k+\$(du -sk \"\$d\" 2>/dev/null | cut -f1)))
    done
    echo \"\$f \$k\"" 2>/dev/null
}
# probe_inventory counts the one mailbox the seed itself fills.
probe_inventory() {
  local pod
  pod=$(first_pod backend)
  kube exec "$pod" -c yarilo-imap -- sh -c '
    d="/var/mail/vhosts/'"$MDBOX_DOMAIN"'/over@'"$MDBOX_DOMAIN"'"
    echo "files=$(find "$d" -type f 2>/dev/null | wc -l) du_kb=$(du -sk "$d" 2>/dev/null | cut -f1)"' 2>/dev/null
}
if [ "$KEEP_STORE" = "1" ]; then
  step "carry"
  # Nothing is emptied, seeded or filled: a wipe would remove the very
  # question this arm is here to ask (#1714).
  carried=$(message_inventory)
  echo "-- start carried over: ${carried:-unreadable}" | tee "$OUT/start-$ARM-carried.txt"
  case "$carried" in
    "messages=0"|"") echo "ab-arm: nothing was carried over (${carried:-unreadable}); this arm has nothing to list over" >&2; exit 1 ;;
  esac
  # The arm before must have ended on this number, or the two arms did not
  # start from the same place and the comparison is not one.
  if [ -f "$OUT/messages-last-arm.txt" ]; then
    before=$(cat "$OUT/messages-last-arm.txt")
    [ "$before" = "$carried" ] || {
      echo "ab-arm: the arm before left $before and this one starts from $carried" >&2
      exit 1
    }
    echo "-- same start as the arm before: $carried"
  else
    echo "ab-arm: no arm recorded its messages, so a carried start cannot be proven" >&2
    exit 1
  fi
else

step "wipe"
echo "-- same start: emptying every type's accounts"
for pod in $(kube get pods -l app.kubernetes.io/component=backend -o name | cut -d/ -f2); do
  for t in $TYPES; do
    set -- $(type_domain "$t")
    kube exec "$pod" -c yarilo-imap -- sh -c \
      "for n in \$(seq $2 $3); do rm -rf \"/var/mail/vhosts/$1/u\${n}@$1\"; done" >/dev/null
  done
done
# The seed fills this mailbox again; left from the arm before, it is a store
# another release wrote (#2685).
for pod in $(kube get pods -l app.kubernetes.io/component=backend -o name | cut -d/ -f2); do
  kube exec "$pod" -c yarilo-imap -- rm -rf "/var/mail/vhosts/$MDBOX_DOMAIN/over@$MDBOX_DOMAIN" >/dev/null
done



left=$(start_inventory)
echo "-- start after wipe: ${left:-unreadable}" | tee "$OUT/start-$ARM-wiped.txt"
case "$left" in
  "files=0 du_kb=0") ;;
  "") echo "ab-arm: could not read the start inventory" >&2; exit 1 ;;
  *) echo "ab-arm: the wipe left $left behind; this arm would start from more than the last one" >&2; exit 1 ;;
esac

# Under user_key: password the first login makes a user's key and a delivery
# to a user with none is answered 451, so every account logs in before the
# seed delivers. The seed's other accounts keep their homes across arms; the
# keys an earlier arm made under another user_key would answer for them here.
if [ "${YARILO_ARM_LOGIN_FIRST:-0}" = "1" ]; then
  step "login"
  for pod in $(kube get pods -l app.kubernetes.io/component=backend -o name | cut -d/ -f2); do
    for u in scram nologin ruleimap rulelmtp; do
      kube exec "$pod" -c yarilo-imap -- rm -rf "/var/mail/vhosts/$MDBOX_DOMAIN/$u@$MDBOX_DOMAIN" >/dev/null
    done
  done
  NS="$NS" KCFG="$KCFG" bash "$REPO/hack/stand/password-login.sh" "$OUT" "$ARM" || {
    echo "ab-arm: the login step failed ($OUT/password-login-$ARM.txt)" >&2
    exit 1
  }
fi

# The seed delivers over LMTP, so it needs the pods serving, not merely Running.
for attempt in 1 2 3 4 5; do
  if KUBECONFIG="$KCFG" bash "$REPO/hack/db/seed-sandbox.sh" >/dev/null 2>&1; then break; fi
  [ "$attempt" -lt 5 ] || { echo "ab-arm: the seed did not take" >&2; exit 1; }
  sleep 20
done

if [ "$FILL" != "0" ]; then
  step "fill"
  echo "-- filling every type's accounts with $FILL messages each"
  for t in $TYPES; do
    set -- $(type_domain "$t")
    # The fill is LMTP delivery, so its time per type is the arm's delivery
    # throughput: the rest of the arm measures IMAP only (#2085).
    started=$(date +%s)
    filled=$(KUBECONFIG="$KCFG" YARILO_NS="$NS" YARILO_FILL_DOMAIN="$1" \
      bash "$REPO/hack/stand/fill-mailboxes.sh" "$2" "$3" "$FILL")
    took=$(( $(date +%s) - started ))
    printf '%s\n' "$filled" | tee -a "$OUT/fill-$ARM.txt"
    acked=$(printf '%s\n' "$filled" | sed -n 's/.* acked=\([0-9]*\).*/\1/p' | tail -1)
    rate="-"
    [ "$took" -gt 0 ] && rate=$(( ${acked:-0} / took ))
    echo "fill-time: arm=$ARM type=$t acked=${acked:-0} seconds=$took per_second=$rate" |
      tee -a "$OUT/fill-$ARM.txt"
  done
fi
fi

if [ "$KEEP_STORE" = "1" ]; then
  seeded="$carried"
else
  seeded=$(start_inventory)
  echo "-- start after seed: ${seeded:-unreadable}" | tee "$OUT/start-$ARM-seeded.txt"
  # Per type, as one type's growth hides in another's block rounding.
  for t in $TYPES; do
    set -- $(type_inventory "$t")
    echo "-- start after seed: type=$t files=${1:-?} du_kb=${2:-?}"
  done | tee "$OUT/start-$ARM-seeded-types.txt"
  # Per type, the message files' bytes (maildir cur/ and new/, sdbox u.*, mdbox
  # m.*) apart from the indexes: every arm fills the same messages, so one
  # arm's bytes against another's is what its write mode costs on disk.
  : > "$OUT/disk-$ARM.txt"
  for t in $TYPES; do
    set -- $(type_domain "$t")
    case "$t" in
      maildir) pat="-path '*/Maildir/cur/*' -o -path '*/Maildir/new/*'" ;;
      sdbox) pat="-path '*/dbox-Mails/u.*'" ;;
      mdbox) pat="-path '*/storage/m.*'" ;;
    esac
    out=$(kube exec "$(first_pod backend)" -c yarilo-imap -- sh -c "
      cd /var/mail/vhosts/$1 2>/dev/null || exit 0
      b=0; n=0; k=0
      for i in \$(seq $2 $3); do
        d=\"u\${i}@$1\"
        [ -d \"\$d\" ] || continue
        k=\$((k + \$(du -sk \"\$d\" | cut -f1)))
        set -- \$(find \"\$d\" -type f \\( $pat \\) -exec stat -c %s {} + | awk '{ b += \$1; n++ } END { print b + 0, n + 0 }')
        b=\$((b + \$1)); n=\$((n + \$2))
      done
      echo \"\$b \$n \$k\"" 2>/dev/null)
    set -- $out
    echo "disk: arm=$ARM type=$t message_bytes=${1:-?} message_files=${2:-?} du_kb=${3:-?}" | tee -a "$OUT/disk-$ARM.txt"
  done
fi
# u1-150 are empty at the start by design: the seed puts them in the database
# and imaptest fills them during the run. What the seed does deliver is the
# over-quota probe, so that is what proves the inventory reads a real volume
# rather than answering zero from the wrong path.
probe=$(probe_inventory)
echo "-- seeded probe mailbox: ${probe:-unreadable}" | tee "$OUT/start-$ARM-probe.txt"
case "$probe" in
  files=0\ *|"") echo "ab-arm: the inventory does not see the mailbox the seed delivered (${probe:-unreadable}); it is reading the wrong place" >&2; exit 1 ;;
esac

step "auth histogram"
auth_hist > "$OUT/auth-$ARM-before.txt"

for type in $TYPES; do
  range=$(type_run_range "$type")
 for run in $(seq 1 "$REPEATS"); do
  # One name per run: the counters, the log and the profile are that run's,
  # not the type's, or a first run cannot be told from a second.
  name="$type"
  [ "$REPEATS" = "1" ] || name="$type-run$run"
  domain=$(type_domain "$type" | cut -d' ' -f1)
  step "run $name"
  # Checked, not assumed: if either literal in job.yaml ever moves, an
  # unchecked sed runs one type three times and reports three.
  manifest="$OUT/job-$ARM-$name.yaml"
  sed -e "s/- users=1-20/- users=$range/" \
      -e "s/- user=u%d@d00001.test/- user=u%d@$domain/" \
      -e "s/- clients=50\$/- clients=$CLIENTS/" \
      "$REPO/hack/imaptest/job.yaml" > "$manifest"
  if [ -n "$IMAPTEST_IMAGE" ]; then
    sed -e "s|^\([[:space:]]*image:\) dovecot/imaptest:latest\$|\1 $IMAPTEST_IMAGE|" "$manifest" > "$manifest.tmp" &&
      mv "$manifest.tmp" "$manifest"
    grep -qF -- "image: $IMAPTEST_IMAGE" "$manifest" ||
      { echo "ab-arm: the imaptest image did not go in; hack/imaptest/job.yaml no longer carries 'image: dovecot/imaptest:latest'" >&2; exit 1; }
  fi
  if [ "$COMPRESS_PCT" != 0 ]; then
    awk -v pct="$COMPRESS_PCT" '{ print } /^[[:space:]]*- secs=90$/ { sub(/- secs=90$/, "- compress=" pct); print }' \
      "$manifest" > "$manifest.tmp" && mv "$manifest.tmp" "$manifest"
    grep -q -- "- compress=$COMPRESS_PCT\$" "$manifest" ||
      { echo "ab-arm: compress=$COMPRESS_PCT did not go in; hack/imaptest/job.yaml no longer carries 'secs=90'" >&2; exit 1; }
  fi
  if ! grep -q -- "- users=$range" "$manifest" || ! grep -q -- "- user=u%d@$domain" "$manifest" ||
    ! grep -q -- "- clients=$CLIENTS\$" "$manifest"; then
    echo "ab-arm: the range, the domain or the clients did not substitute; hack/imaptest/job.yaml no longer carries 'users=1-20', 'user=u%d@d00001.test' and 'clients=50'" >&2
    exit 1
  fi
  # The watcher runs beside the job: a stall captured after the run is one
  # nobody can explain (#1881).
  KUBECONFIG="$KCFG" YARILO_NS="$NS" bash "$REPO/hack/stand/watch-stalls.sh" "$OUT" "$ARM-$name" &
  watcher=$!
  # CPU beside the run: waiting removed does not move a number bounded by work,
  # and the ceiling has to be in the window rather than in someone's memory.
  KUBECONFIG="$KCFG" YARILO_NS="$NS" bash "$REPO/hack/stand/watch-cpu.sh" "$OUT" "$ARM-$name" 10 &
  cpuwatch=$!
  # The reconcile curve beside the CPU one: a cold cache and a changed folder
  # are the same total, and only their shapes over time tell them apart (#1875).
  KUBECONFIG="$KCFG" YARILO_NS="$NS" bash "$REPO/hack/stand/watch-reconcile.sh" "$OUT" "$ARM-$name" 10 &
  recwatch=$!
  # Sessions are counted while they exist: read after the run they are all
  # zero, because every client has disconnected (#1943).
  KUBECONFIG="$KCFG" YARILO_NS="$NS" bash "$REPO/hack/stand/watch-sessions.sh" "$OUT" "$ARM-$name" 5 &
  sesswatch=$!
  lock_classes > "$OUT/locks-$ARM-$name-before.txt"
  # Taken on every run, not only under the profiling overlay: these are the
  # numbers a change to the open path is judged by (#1875).
  backend_counters > "$OUT/backend-$ARM-$name-before.txt" || exit 1
  # The CPU profile is taken on every arm: what a read spends on the checksum
  # is a share of this file, and a share needs no second arm to compare with.
  ( sleep 20; cpu_profile "$ARM-$name" 40 ) &
  cpucapture=$!
  login_metrics "$ARM-$name-before" || exit 1
  ( sleep 20; login_cpu_profile "$ARM-$name" 40 ) &
  logincapture=$!
  if [ "$LOGIN_MID" = "1" ]; then
    ( sleep 30; login_metrics "$ARM-$name-mid30" ) &
    mid30=$!
    ( sleep 60; login_metrics "$ARM-$name-mid60" ) &
    mid60=$!
  fi
  sampler=
  if [ "$LOGIN_SAMPLE" -gt 0 ]; then
    # Until the 90 s run ends; each sample is tagged with its second.
    ( start=$SECONDS; t=$LOGIN_SAMPLE
      while [ "$t" -le 90 ]; do
        sleep $((start + t - SECONDS > 0 ? start + t - SECONDS : 0))
        login_metrics "$ARM-$name-s$(printf %03d "$t")" || exit 1
        t=$((t + LOGIN_SAMPLE))
      done ) &
    sampler=$!
  fi
  if [ "$BLOCKPROFILE" = "1" ]; then
    dict_ops > "$OUT/dict-$ARM-$name-before.txt" || exit 1
    # Block profiles run beside the CPU profile, inside the load; the login
    # counters either side of the window turn blocked seconds into a per-login wait.
    ( sleep 20; block_profile "$ARM-$name" 40 ) &
    capture=$!
    ( sleep 20; login_profile block "$ARM-$name" 40 ) &
    logincapture_block=$!
    ( sleep 20; date -u +%T.%N > "$OUT/blkwin-$ARM-$name-0.txt"; login_metrics "$ARM-$name-blk0" ) &
    blk0=$!
    ( sleep 60; date -u +%T.%N > "$OUT/blkwin-$ARM-$name-1.txt"; login_metrics "$ARM-$name-blk1" ) &
    blk1=$!
    ( sleep 20; sched_capture "$ARM-$name-20s" ) &
    sched0=$!
    ( sleep 60; sched_capture "$ARM-$name-60s" ) &
    sched1=$!
  fi
  KUBECONFIG="$KCFG" YARILO_NS="$NS" bash "$REPO/hack/stand/run-job.sh" imaptest "$manifest" "$OUT/ab-$ARM-$name.log" 900
  lock_classes > "$OUT/locks-$ARM-$name-after.txt"
  backend_counters > "$OUT/backend-$ARM-$name-after.txt" || exit 1
  dict_delta "$OUT/backend-$ARM-$name-before.txt" "$OUT/backend-$ARM-$name-after.txt" \
    "$OUT/backend-$ARM-$name-delta.txt"
  # A CPU profile that did not land is an arm with no read cost in it, which
  # is the number this window is for.
  if ! wait "$cpucapture"; then
    echo "ab-arm: the CPU capture failed for $name; this arm cannot price a read" >&2
    exit 1
  fi
  wait "$logincapture" || { echo "ab-arm: the login-path CPU capture failed for $name" >&2; exit 1; }
  login_metrics "$ARM-$name-after" || exit 1
  if [ -n "$sampler" ]; then
    wait "$sampler" || { echo "ab-arm: the login metrics samples failed for $name" >&2; exit 1; }
  fi
  if [ "$LOGIN_MID" = "1" ]; then
    wait "$mid30" || { echo "ab-arm: the login metrics at 30 s failed for $name" >&2; exit 1; }
    wait "$mid60" || { echo "ab-arm: the login metrics at 60 s failed for $name" >&2; exit 1; }
  fi
  if [ "$BLOCKPROFILE" = "1" ]; then
    wait "$blk0" || echo "ab-arm: login counters at the block window start failed for $name" >&2
    wait "$blk1" || echo "ab-arm: login counters at the block window end failed for $name" >&2
    wait "$sched0" || { echo "ab-arm: the scheduler trace at 20 s failed for $name" >&2; exit 1; }
    wait "$sched1" || { echo "ab-arm: the scheduler trace at 60 s failed for $name" >&2; exit 1; }
    wait "$logincapture_block" || { echo "ab-arm: the login-path block capture failed for $name" >&2; exit 1; }
    if ! wait "$capture"; then
      echo "ab-arm: the block capture failed for $name; this arm has no latency number" >&2
      exit 1
    fi
    dict_ops > "$OUT/dict-$ARM-$name-after.txt" || exit 1
    dict_delta "$OUT/dict-$ARM-$name-before.txt" "$OUT/dict-$ARM-$name-after.txt" "$OUT/dict-$ARM-$name-delta.txt"
  fi
  wait "$watcher" 2>/dev/null || true
  kill "$cpuwatch" 2>/dev/null || true
  kill "$recwatch" 2>/dev/null || true
  kill "$sesswatch" 2>/dev/null || true
  # The peak each side reached, so the reading does not need the whole file.
  # Per container against its own limit: imap is the one under load, and its
  # limit is one CPU whatever the pod totals say.
  # The limit comes from the file's own header, not from a line in this script:
  # the stand's limit has already changed once under a hardcoded "1000m".
  peak=$(awk '/^yarilo-backend/ && /yarilo-imap=/ {
                for (i = 1; i <= NF; i++) if ($i ~ /^yarilo-imap=/) { split($i, kv, "/"); lim = kv[2] }
              }
              /^[0-9][0-9]:/ {
                cpu=$4; sub("m","",cpu); cpu+=0
                if ($3 == "yarilo-imap" && cpu > i) i=cpu
                if ($2 ~ /imaptest/ && cpu > c) c=cpu
                if ($1 != last) { last=$1; delete pod }
                if ($2 ~ /backend/) { pod[$1"/"$2]+=cpu; if (pod[$1"/"$2] > p) p=pod[$1"/"$2] }
              }
              /^[0-9][0-9]:/ && $2 == "NODE" { n=$5; sub("%","",n); if (n+0 > nodepct) nodepct=n+0 }
              END { if (lim == "") lim = "?"
                    else if (lim !~ /m$/) lim = (lim * 1000) "m"   # "2" is two cores
                    printf "imap_peak=%dm (limit %s) backend_pod_peak=%dm imaptest_peak=%dm node_peak=%d%%", i, lim, p, c, nodepct }' \
        "$OUT/cpu-$ARM-$name.txt" 2>/dev/null)
  echo "$ARM $name cpu: ${peak:-unreadable}"
  logins=$(grep -A 3 '^Logi' "$OUT/ab-$ARM-$name.log" | tail -1 | awk '{print $1}')
  stalls=$(grep -c 'stalled for' "$OUT/ab-$ARM-$name.log" || true)
  echo "$ARM $name logins=${logins:-?} stalls=$stalls"
  # The peak, not the last sample: a run ends with every client gone. A nought
  # is printed too -- it is not the same answer as an absent backend (#1931).
  spread=$(awk '/^[0-9]/ { if (!($2 in peak) || $3 > peak[$2]) peak[$2] = $3 }
                END { for (ip in peak) printf "%s=%d ", ip, peak[ip] }' \
    "$OUT/spread-$ARM-$name.txt" 2>/dev/null)
  echo "$ARM $name sessions (peak): ${spread:-unreadable}"
  # What drove the walks, and how the cold share fades: the number A2 is
  # decided by. Read from the delta, with the curve beside it in the file.
  echo "$ARM $name $(awk '
      # This series and each result exactly: the seconds histogram carries the
      # same label, and "scanned" is a prefix of two more (#1875, #1952).
      $1 !~ /^imap_maildir_sync_total\{/ { next }
      $1 ~ /result="scanned"/            { full += $2 }
      $1 ~ /result="scanned-partial"/    { partial += $2 }
      $1 ~ /result="scanned-untokened"/  { untokened += $2 }
      $1 ~ /reason="first-seen"/ && $1 ~ /result="scanned"/ { cold += $2 }
      END { walks = full + partial + untokened
            printf "walks: full=%d partial=%d untokened=%d first-seen=%d", full, partial, untokened, cold
            # 20 accounts log in per run, so a first-seen outside 20-21 is a
            # different start, not a different image.
            if (cold + 0 < 20 || cold + 0 > 21) printf " first_seen_off=1"
            if (walks + 0 > 0) printf " partial_share=%.1f%%", 100 * partial / walks
            if (full + 0 > 0) printf " cold_share=%.1f%%", 100 * cold / full }
    ' "$OUT/backend-$ARM-$name-delta.txt")"
  # What each kind of walk cost, and how many arrivals passes had nothing to
  # move: the two numbers that price the trade the partial pass makes (#1952).
  echo "$ARM $name $(awk '
      $1 ~ /_seconds_sum\{/ && $1 ~ /result="scanned"/ { fullSum += $2 }
      $1 ~ /_seconds_count\{/ && $1 ~ /result="scanned"/ { fullN += $2 }
      $1 ~ /_seconds_sum\{/ && $1 ~ /result="scanned-partial"/ { partSum += $2 }
      $1 ~ /_seconds_count\{/ && $1 ~ /result="scanned-partial"/ { partN += $2 }
      $1 == "maildir_partial_pass_empty_total" { empty += $2 }
      END { printf "walk cost: full_ms=%s partial_ms=%s partial_empty=%d of %d",
              (fullN > 0 ? sprintf("%.3f", 1000 * fullSum / fullN) : "-"),
              (partN > 0 ? sprintf("%.3f", 1000 * partSum / partN) : "-"),
              empty, partN }
    ' "$OUT/backend-$ARM-$name-delta.txt")"
  # Per login, because that is the unit the arm already reports: a raw delta
  # says nothing without the load that produced it.
  echo "$ARM $name $(awk -v logins="${logins:-0}" '
      # Matched on the label, not on where it sits: a second label (reason,
      # #1875) sorts before result and an anchored pattern then reads zero.
      $1 ~ /^imap_maildir_sync_total\{/ && $1 ~ /result="scanned"/ { scanned += $2 }
      $1 ~ /^imap_maildir_sync_total\{/ && $1 ~ /result="scanned-partial"/ { partial += $2 }
      $1 ~ /^imap_maildir_sync_total\{/ && $1 ~ /result="skipped"/ { skipped += $2 }
      $1 == "quota_folders_opened_total" { opened += $2 }
      END { printf "reconcile: scanned=%d partial=%d skipped=%d folders_opened=%d",
              scanned, partial, skipped, opened
            if (logins + 0 > 0) printf " scanned_per_login=%.3f partial_per_login=%.3f folders_per_login=%.3f",
              scanned / logins, partial / logins, opened / logins }
    ' "$OUT/backend-$ARM-$name-delta.txt")"
  # Where a listing's cost comes from, per login: the list, cur/, and why the
  # cached listing could not be used (#1875).
  echo "$ARM $name $(awk -v logins="${logins:-0}" '
      $1 ~ /^maildir_uidlist_read_total\{/ && $1 ~ /mode="whole"/ { whole += $2 }
      $1 ~ /^maildir_uidlist_read_total\{/ && $1 ~ /mode="tail"/ { tail += $2 }
      $1 ~ /^maildir_dir_read_total\{/ && $1 ~ /reason="current-name"/ { byName += $2 }
      $1 ~ /^maildir_dir_read_total\{/ && $1 ~ /reason="scan"/ { byScan += $2 }
      $1 ~ /^maildir_dir_read_total\{/ && $1 ~ /reason="remove"/ { byRemove += $2 }
      $1 ~ /^maildir_listing_miss_total\{/ && $1 ~ /reason="no-listing"/ { missNone += $2 }
      $1 ~ /^maildir_listing_miss_total\{/ && $1 ~ /reason="stale-mtime"/ { missStale += $2 }
      $1 == "maildir_uidlist_stamp_hit_total" { stampHit += $2 }
      $1 == "maildir_uidlist_stamp_miss_total" { stampMiss += $2 }
      $1 == "fileindex_maildir_stamp_unchanged_total" { stampSame += $2 }
      $1 ~ /^maildir_listing_retry_total\{/ && $1 ~ /at="path"/ { retryPath += $2 }
      $1 ~ /^maildir_listing_retry_total\{/ && $1 ~ /at="rename"/ { retryRename += $2 }
      $1 ~ /^maildir_listing_retry_total\{/ && $1 ~ /at="open"/ { retryOpen += $2 }
      $1 ~ /^maildir_cache_stat_total\{/ && $1 ~ /what="dir"/ { statDir += $2 }
      $1 ~ /^maildir_cache_stat_total\{/ && $1 ~ /what="list"/ { statList += $2 }
      $1 ~ /^maildir_window_closed_total\{/ && $1 ~ /by="own-write"/ { shutOwn += $2 }
      $1 ~ /^maildir_window_closed_total\{/ && $1 ~ /by="expunge"/ { shutExpunge += $2 }
      $1 ~ /^maildir_window_closed_total\{/ && $1 !~ /by="own-write"/ && $1 !~ /by="expunge"/ { shutOther += $2 }
      END { printf "listing: list_whole=%d list_tail=%d dir_name=%d dir_scan=%d dir_remove=%d miss_none=%d miss_stale=%d retry_path=%d retry_rename=%d retry_open=%d stat_dir=%d stat_list=%d",
              whole, tail, byName, byScan, byRemove, missNone, missStale, retryPath, retryRename, retryOpen, statDir, statList
            printf " shut_own=%d shut_expunge=%d shut_other=%d stamp_hit=%d stamp_miss=%d stamp_same=%d",
              shutOwn, shutExpunge, shutOther, stampHit, stampMiss, stampSame
            if (logins + 0 > 0) printf " list_per_login=%.3f dir_per_login=%.3f stat_per_login=%.3f",
              (whole + tail) / logins, (byName + byScan + byRemove) / logins, (statDir + statList) / logins }
    ' "$OUT/backend-$ARM-$name-delta.txt")"
  # The per-user GUID store, read from the admin API's own registry (#1999).
  echo "$ARM $name $(awk '
      $1 == "fileindex_guid_store_rebuilt_total" { rebuilt += $2 }
      $1 == "fileindex_guid_store_stale_total" { stale += $2 }
      $1 == "fileindex_guid_image_built_total" { built += $2 }
      END { printf "guid store: rebuilt=%d stale=%d image_built=%d", rebuilt, stale, built }
    ' "$OUT/backend-$ARM-$name-delta.txt")"
  # Every counter this arm collects has a line, or it is a number nobody reads
  # (#1964). Zero is the expected reading for three of these four.
  echo "$ARM $name $(awk -v logins="${logins:-0}" '
      $1 == "index_cache_record_crc_mismatch_total" { crc += $2 }
      $1 ~ /^mailbox_message_opened_total\{/ { opened += $2 }
      $1 ~ /^fileindex_journal_write_failed_total\{/ { journal += $2 }
      $1 ~ /^mailbox_write_failed_total\{/ { writes += $2 }
      END { printf "cache: crc_mismatch=%d bodies_opened=%d journal_write_failed=%d store_write_failed=%d",
              crc, opened, journal, writes
            if (logins + 0 > 0) printf " opens_per_login=%.3f", opened / logins }
    ' "$OUT/backend-$ARM-$name-delta.txt")"
  # How long the list was held, by the site that held it: the reconcile's
  # apply section and a save's section, as bucket bounds from the run's delta
  # (#2184). The 10 s list wait must stay above the p99.
  echo "$ARM $name $(awk '
      $1 !~ /^maildir_lock_hold_seconds_bucket\{/ { next }
      {
        site = $1; sub(/.*site="/, "", site); sub(/".*/, "", site)
        le = $1; sub(/.*le="/, "", le); sub(/".*/, "", le)
        n[site, le] += $2; les[le] = 1; sites[site] = 1
      }
      END {
        m = 0
        for (l in les) if (l != "+Inf") bounds[++m] = l + 0
        for (i = 1; i <= m; i++) for (j = i + 1; j <= m; j++) if (bounds[j] < bounds[i]) { x = bounds[i]; bounds[i] = bounds[j]; bounds[j] = x }
        printf "lock hold:"
        split("reconcile-apply save", want, " ")
        for (w = 1; w <= 2; w++) {
          s = want[w]; total = n[s, "+Inf"]
          p50 = "-"; p99 = "-"
          for (i = 1; i <= m; i++) {
            c = 0
            for (l in les) if (l != "+Inf" && l + 0 == bounds[i]) c = n[s, l]
            if (p50 == "-" && total > 0 && c >= 0.5 * total) p50 = bounds[i] "s"
            if (p99 == "-" && total > 0 && c >= 0.99 * total) p99 = bounds[i] "s"
          }
          if (total > 0 && p99 == "-") p99 = "+Inf"
          printf " %s n=%d p50<=%s p99<=%s", s, total, p50, p99
        }
      }
    ' "$OUT/backend-$ARM-$name-delta.txt")"
  # An IMAP save's conversation write, its queue for the account's thread lock
  # included, and the saves it left outside their conversation (#2591): the
  # queue is part of the save's cost, so the p99 is read beside the A arms'.
  echo "$ARM $name $(awk '
      $1 == "yarilo_threads_save_not_recorded_total" { missed += $2; next }
      $1 !~ /^imap_thread_record_seconds_bucket\{/ { next }
      {
        le = $1; sub(/.*le="/, "", le); sub(/".*/, "", le)
        n[le] += $2; les[le] = 1
      }
      END {
        m = 0
        for (l in les) if (l != "+Inf") bounds[++m] = l + 0
        for (i = 1; i <= m; i++) for (j = i + 1; j <= m; j++) if (bounds[j] < bounds[i]) { x = bounds[i]; bounds[i] = bounds[j]; bounds[j] = x }
        total = n["+Inf"]; p50 = "-"; p99 = "-"
        for (i = 1; i <= m; i++) {
          c = 0
          for (l in les) if (l != "+Inf" && l + 0 == bounds[i]) c = n[l]
          if (p50 == "-" && total > 0 && c >= 0.5 * total) p50 = bounds[i] "s"
          if (p99 == "-" && total > 0 && c >= 0.99 * total) p99 = bounds[i] "s"
        }
        if (total > 0 && p99 == "-") p99 = "+Inf"
        printf "thread record: n=%d p50<=%s p99<=%s not_threaded=%d", total, p50, p99, missed
      }
    ' "$OUT/backend-$ARM-$name-delta.txt")"
 done
done

auth_hist > "$OUT/auth-$ARM-after.txt"

pod_state > "$OUT/pods-$ARM-end.txt"
# Restarts are the sum of each container's count moving; a pod whose uid is
# new was replaced, and one gone without a successor is counted as gone.
awk '
  FNR == NR { uid[$1] = $2; for (i = 3; i <= NF; i++) { split($i, kv, "="); rc[$1 SUBSEP kv[1]] = kv[2] }; next }
  { seen[$1] = 1
    if (!($1 in uid)) { added++; next }
    if (uid[$1] != $2) { replaced++; next }
    for (i = 3; i <= NF; i++) { split($i, kv, "="); d = kv[2] - rc[$1 SUBSEP kv[1]]; if (d > 0) { restarts += d; who = who " " $1 "/" kv[1] "+" d } } }
  END { for (p in uid) if (!(p in seen)) gone++
        printf "-- pods: restarts=%d replaced=%d new=%d gone=%d%s (pods-%s-start.txt, pods-%s-end.txt)\n", restarts, replaced, added, gone, who, arm, arm }
' arm="$ARM" "$OUT/pods-$ARM-start.txt" "$OUT/pods-$ARM-end.txt" | tee "$OUT/pods-$ARM.txt"

# Every container's log of every backend pod, kept before the next arm's
# deploy replaces the pods: an imaptest error that did not fail the arm is
# named only in its protocol's log, and only until then.
step "logs"
# Every pod of the namespace, not only the backends: the lock service, the
# directors and the login proxies say what the backends waited on.
mkdir -p "$OUT/logs-$ARM"
for po in $(kube get pods --field-selector=status.phase=Running -o name | cut -d/ -f2); do
  for c in $(kube get pod "$po" -o jsonpath='{.spec.containers[*].name}'); do
    kube logs "$po" -c "$c" --timestamps > "$OUT/logs-$ARM/$c-$po.log" 2>&1 || true
    kube logs "$po" -c "$c" --timestamps --previous > "$OUT/logs-$ARM/$c-$po.previous.log" 2>/dev/null ||
      rm -f "$OUT/logs-$ARM/$c-$po.previous.log"
  done
done

# Every metrics page of every pod, whole: an arm deploys its pods fresh, so a
# page read at its end is the arm's total, and a figure nobody listed in a
# filter (a command's latency, a lock client's wait) is read from here after
# the window instead of being lost with the next deploy. A port that is not a
# telemetry one answers nothing and is skipped.
step "metrics"
mkdir -p "$OUT/metrics-$ARM"
pages=0
for po in $(kube get pods --field-selector=status.phase=Running -o name | cut -d/ -f2); do
  ports=$(kube get pod "$po" -o jsonpath='{.spec.containers[*].ports[*].containerPort}' 2>/dev/null) || ports=
  first=$(kube get pod "$po" -o jsonpath='{.spec.containers[0].name}' 2>/dev/null) || first=
  for port in $ports; do
    page=$(kube exec "$po" -c "$first" -- sh -c "wget -T 5 -qO- http://127.0.0.1:$port/metrics" 2>/dev/null) || continue
    case "$page" in "# HELP"* | "# TYPE"*) ;; *) continue ;; esac
    printf '%s\n' "$page" > "$OUT/metrics-$ARM/$po-$port.prom"
    pages=$((pages + 1))
  done
done
echo "-- metrics: $pages pages of every pod in metrics-$ARM/"

# The index of every account, base and journals, no bodies: the next arm
# empties the accounts, and a header correction names only the folder, so the
# journal that shows where it began is found only among all of them.
# The backends are live: a fold may remove a file between find and tar. A
# failure is said in the arm's output and never stops an arm that passed.
step "index"
idxrc=0
idxpod=$(first_pod backend) || idxpod=
kube exec "$idxpod" -c yarilo-imap -- sh -c \
  'find /var/mail/vhosts -type f \( -name yarilo.index -o -name yarilo.index.log -o -name yarilo.index.log.2 \) | tar czf - -T -' \
  > "$OUT/index-$ARM.tgz" 2> "$OUT/index-$ARM.err" || idxrc=$?
idxn=$(( $( { tar tzf "$OUT/index-$ARM.tgz" 2>/dev/null || true; } | wc -l) ))
if [ "$idxrc" != 0 ] || [ "$idxn" -eq 0 ]; then
  echo "-- index of every account: FAILED rc=$idxrc, $idxn files in index-$ARM.tgz, see index-$ARM.err"
else
  echo "-- index of every account: $idxn files in index-$ARM.tgz"
fi

# The index's own counters from every service of every backend pod: header
# corrections and stale base and log pairs are counted in the process that
# read, fts as much as imap, and each serves its telemetry on its own port.
step "index-counters"
: > "$OUT/index-counters-$ARM.txt"
# A port that did not answer and a counter that never rose both leave no
# line: the summary says how many ports were asked and how many answered, by
# the request's own exit code, so a zero is a zero that was read.
asked=0
answered=0
for po in $(kube get pods -l app.kubernetes.io/component=backend -o name | cut -d/ -f2); do
  ports=$(kube get pod "$po" -o jsonpath='{.spec.containers[*].ports[*].containerPort}' 2>/dev/null) || ports=
  for port in $ports; do
    case "$port" in 808[0-9]) ;; *) continue ;; esac
    asked=$((asked + 1))
    if page=$(kube exec "$po" -c yarilo-imap -- sh -c "wget -qO- http://127.0.0.1:$port/metrics" 2>/dev/null); then
      answered=$((answered + 1))
      printf '%s\n' "$page" | grep -E '^fileindex_(stale_pair|header_corrected)_total' |
        sed "s/^/$po :$port /" >> "$OUT/index-counters-$ARM.txt" || true
    else
      echo "$po :$port no-answer" >> "$OUT/index-counters-$ARM.txt"
    fi
  done
done
awk -v asked="$asked" -v answered="$answered" '
  $3 ~ /^fileindex_header_corrected_total/ { corrected += $4 }
  $3 ~ /^fileindex_stale_pair_total/ && $3 ~ /result="retried"/ { retried += $4 }
  $3 ~ /^fileindex_stale_pair_total/ && $3 ~ /result="failed"/ { failed += $4 }
  END {
    mark = (asked == answered && asked > 0) ? "" : " INCOMPLETE"
    printf "-- index counters:%s ports=%d answered=%d header_corrected=%d stale_pair_retried=%d stale_pair_failed=%d (index-counters-'"$ARM"'.txt)\n", mark, asked, answered, corrected, retried, failed
  }
' "$OUT/index-counters-$ARM.txt"

# What the next arm must find if it carries this state over.
message_inventory > "$OUT/messages-last-arm.txt"
echo "-- this arm ends on $(cat "$OUT/messages-last-arm.txt")" | tee "$OUT/messages-$ARM-end.txt"
stand_round_end || exit 1
echo "== arm $ARM done"
