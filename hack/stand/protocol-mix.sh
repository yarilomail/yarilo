#!/usr/bin/env bash
# The POP3 and ManageSieve mix of one window arm (docs-internal#652 §8): the
# mix's accounts are emptied and the POP3 ones filled the same way in every
# arm, then a POP3 run of full sessions (USER, PASS, STAT, LIST, UIDL, RETR,
# QUIT) and a ManageSieve run of held clients, one after the other. The rates
# go to <out-dir>/mix.txt as "<label> <protocol> <figure> <value>" lines.
#
# Usage:
#   KUBECONFIG=~/.kube/sbox.yaml bash hack/stand/protocol-mix.sh <label> <out-dir>
#
# Runs against whatever image is deployed, right after an ab-arm.sh arm. A job
# that fails, has a command error or a wrong answer fails the run.
set -euo pipefail

LABEL="${1:?label}"
OUT="${2:?output directory}"
NS="${YARILO_NS:-yarilo-sb}"
KCFG="${KUBECONFIG:-$HOME/.kube/config}"
REPO="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
# One range per storage type for POP3 and one for ManageSieve, inside the arm's
# u1-150: the mix runs after the arm took its numbers, and the next arm empties them.
MIX_POP3_RANGES="${YARILO_MIX_POP3_RANGES:-d00001.test:31:35 d00002.test:81:85 d00003.test:131:135}"
MIX_SIEVE_RANGE="${YARILO_MIX_SIEVE_RANGE:-d00003.test:136:140}"
MIX_FILL="${YARILO_MIX_FILL:-40}"
MIX_SECS="${YARILO_MIX_SECS:-180}"
MIX_POP3_CLIENTS="${YARILO_MIX_POP3_CLIENTS:-15}"
# One client per account: two clients of one user write its scripts under one lock.
MIX_SIEVE_CLIENTS="${YARILO_MIX_SIEVE_CLIENTS:-5}"

kube() { kubectl --kubeconfig="$KCFG" -n "$NS" --request-timeout=60s "$@"; }

# shellcheck source=hack/stand/protocol-mix-lib.sh
. "$REPO/hack/stand/protocol-mix-lib.sh"

mkdir -p "$OUT"
echo "== mix $LABEL: pop3 [$MIX_POP3_RANGES] fill=$MIX_FILL clients=$MIX_POP3_CLIENTS, managesieve [$MIX_SIEVE_RANGE] clients=$MIX_SIEVE_CLIENTS, ${MIX_SECS}s each"

# shellcheck disable=SC2086 # each range is one argument
why=$(mix_clients_fit "$MIX_POP3_CLIENTS" $MIX_POP3_RANGES; mix_clients_fit "$MIX_SIEVE_CLIENTS" $MIX_SIEVE_RANGE)
[ -z "$why" ] || { echo "mix: $why"; exit 1; }

users=""
for r in $MIX_POP3_RANGES $MIX_SIEVE_RANGE; do
  IFS=: read -r dom from to <<< "$r"
  for n in $(seq "$from" "$to"); do users="$users /var/mail/vhosts/$dom/u${n}@$dom"; done
done
for p in $(kube get pods -l app.kubernetes.io/component=backend -o name | cut -d/ -f2); do
  kube exec "$p" -c yarilo-imap -- sh -c "rm -rf $users" > /dev/null
done
pop3_users=""
for r in $MIX_POP3_RANGES; do
  IFS=: read -r dom from to <<< "$r"
  YARILO_NS="$NS" YARILO_FILL_DOMAIN="$dom" bash "$REPO/hack/stand/fill-mailboxes.sh" "$from" "$to" "$MIX_FILL" >> "$OUT/mix-$LABEL-fill.txt" 2>&1 ||
    { echo "mix: the fill of $r did not take (mix-$LABEL-fill.txt)"; exit 1; }
  pop3_users="${pop3_users:+$pop3_users,}u${from}@${dom}:$((to - from + 1))"
done
IFS=: read -r sdom sfrom sto <<< "$MIX_SIEVE_RANGE"
echo "-- emptied the mix accounts, filled [$MIX_POP3_RANGES] with $MIX_FILL messages each"

# render <protocol> <users> <clients>: the job of hack/loadtest, its load
# kept, with this run's accounts, clients, length and the JSON summary.
render() {
  local job="yarilo-mix-$1" f="$OUT/mix-$LABEL-$1.yaml"
  sed -e "/^        # /d" \
      -e "s|- -users=.*|- -users=$2|" \
      -e "s|- -concurrency=.*|- -concurrency=$3|" \
      -e "s|- -duration=.*|- -duration=${MIX_SECS}s|" \
      -e "s|- -interval=.*|- -interval=0\n        - -json|" \
      -e "s|name: yarilo-loadtest-$1|name: $job|" \
      "$REPO/hack/loadtest/$1-job.yaml" > "$f"
  for want in "-users=$2" "-concurrency=$3" "-duration=${MIX_SECS}s" "-json" "name: $job"; do
    grep -qF -- "$want" "$f" || { echo "mix: '$want' not in the rendered job: hack/loadtest/$1-job.yaml changed shape" >&2; return 1; }
  done
  echo "$f"
}

failed=""
for proto in pop3 managesieve; do
  if [ "$proto" = pop3 ]; then f=$(render pop3 "$pop3_users" "$MIX_POP3_CLIENTS") || exit 1
  else f=$(render managesieve "u${sfrom}@${sdom}:$((sto - sfrom + 1))" "$MIX_SIEVE_CLIENTS") || exit 1; fi
  jl="$OUT/mix-$LABEL-$proto.log"
  rc=0
  KUBECONFIG="$KCFG" YARILO_NS="$NS" bash "$REPO/hack/stand/run-job.sh" "yarilo-mix-$proto" "$f" "$jl" $((MIX_SECS + 300)) || rc=$?
  rates=$(mix_rates "$jl" "$proto") || { echo "mix: $proto left no summary (run-job exit $rc, $jl)"; exit 1; }
  printf '%s\n' "$rates" | sed "s/^/$LABEL $proto /" | tee -a "$OUT/mix.txt"
  why=$(mix_verdict <<< "$rates")
  [ "$rc" = 0 ] || why="${why:+$why; }job exit $rc"
  [ -z "$why" ] || failed="${failed:+$failed; }$proto: $why"
done
[ -z "$failed" ] || { echo "mix $LABEL FAILED: $failed"; exit 1; }
echo "mix $LABEL: ok"
