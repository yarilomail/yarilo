#!/usr/bin/env bash
# Mail in the smoketest accounts that the deployment cannot read: what
# an encrypted run leaves behind once its key is gone. The smoketest reads the
# last messages of these long-lived INBOXes, so such mail fails it on every
# later run that does not mount the key (docs-internal#386).
#
# Usage, on the runner:
#   KUBECONFIG=~/.kube/sbox.yaml bash hack/stand/smoke-sealed.sh check
#     the messages of each account, in every folder, the server cannot read,
#     with the server's reason; status 1 when any
#   KUBECONFIG=~/.kube/sbox.yaml bash hack/stand/smoke-sealed.sh remove
#     expunges them: for mail whose key is gone, the only way back
#   KUBECONFIG=~/.kube/sbox.yaml bash hack/stand/smoke-sealed.sh unseal
#     re-encrypts the accounts to plaintext, while the run's key is mounted,
#     and fails unless no mail file of theirs carries an encryption header
#   KUBECONFIG=~/.kube/sbox.yaml bash hack/stand/smoke-sealed.sh sealed
#     the mail files of each account that carry an encryption header
#
# Sourced, it defines the same as functions for accept.sh and the windows.
#
# "Cannot read" is the server's own answer: a FETCH of a header returns the
# message without it, whatever the storage type.

. "$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)/session.sh"

SMOKE_USERS="${SMOKE_USERS:-u1@d00001.test u51@d00002.test u101@d00003.test}"
SMOKE_NS="${YARILO_NS:-yarilo-sb}"

smoke_kube() { kubectl -n "$SMOKE_NS" --request-timeout=120s "$@"; }

smoke_password() {
  if [ -z "${SMOKE_PASSWORD:-}" ]; then
    . "$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)/../sandbox/creds.sh"
    SMOKE_PASSWORD="$(sandbox_password)"
  fi
  printf '%s' "$SMOKE_PASSWORD"
}

# smoke_imap runs one IMAP conversation as user and prints the replies.
smoke_imap() {
  local user="$1" script="$2" pw
  pw="$(smoke_password)"
  # The client's side stays open until LOGOUT is answered: closed early, the
  # login proxy gave a long FETCH 5 s and cut it (docs-internal#390).
  YARILO_NS="$SMOKE_NS" stand_session yarilo-backend-0 yarilo-imap yarilo-imap-login 143 300 \
    "a LOGIN $user $pw\r\n${script}z LOGOUT\r\n" | tr -d '\r'
}

# smoke_folders prints user's folders, one a line.
smoke_folders() {
  smoke_imap "$1" 'b LIST "" "*"\r\n' |
    awk '/^\* LIST / { n = $NF; if (n ~ /^".*"$/) n = substr(n, 2, length(n) - 2); print n }'
}

# SMOKE_EVIDENCE is the directory a cut FETCH leaves its evidence in; the
# callers set it under their output. Unset, a new directory under /tmp.
# SMOKE_EVIDENCE_SINCE is how far back the pods' logs go. SMOKE_TIMES, when
# set, gets one line per account and folder: how long its FETCH took.
SMOKE_EVIDENCE_SINCE="${SMOKE_EVIDENCE_SINCE:-10m}"

# smoke_evidence keeps what explains a FETCH that had no tagged answer,
# before the caller exits and anyone restarts a pod (docs-internal#389): the
# raw answer with its start and end, kubectl's own output, the pods with
# their age and restarts, the namespace's events, and the last minutes of
# the logs of every backend, director and imap-login container, with the
# container before a restart where there was one.
smoke_evidence() {
  local user="$1" folder="$2" raw="$3" err="$4" start="$5" end="$6" dir p c
  dir="${SMOKE_EVIDENCE:-$(mktemp -d /tmp/smoke-evidence.XXXXXX)}/$(date -u +%Y%m%dT%H%M%SZ)-$user-$(printf '%s' "$folder" | tr '/ ' '__')"
  mkdir -p "$dir/logs"
  printf 'user=%s folder=%s start=%s end=%s\n' "$user" "$folder" "$start" "$end" > "$dir/fetch-times.txt"
  printf '%s\n' "$raw" > "$dir/fetch-raw.txt"
  printf '%s' "$err" > "$dir/fetch-stderr.txt"
  smoke_kube get pods -o wide > "$dir/pods.txt" 2>&1
  smoke_kube get events --sort-by=.lastTimestamp > "$dir/events.txt" 2>&1
  for p in $(smoke_kube get pods -o name 2>/dev/null | grep -E '^pod/yarilo-(backend|director|imap-login)'); do
    for c in $(smoke_kube get "$p" -o jsonpath='{.spec.containers[*].name}' 2>/dev/null); do
      smoke_kube logs "$p" -c "$c" --since="$SMOKE_EVIDENCE_SINCE" > "$dir/logs/${p#pod/}.$c.log" 2>&1
      # A container that restarted: the one before it, where the failure is.
      smoke_kube logs "$p" -c "$c" --previous > "$dir/logs/${p#pod/}.$c.previous.log" 2>/dev/null ||
        rm -f "$dir/logs/${p#pod/}.$c.previous.log"
    done
  done
  echo "smoke-sealed: the cut FETCH's answer, the pods, the events and their logs are in $dir" >&2
}

# smoke_unreadable prints "<folder> <uid>" for each message of user's, in
# every folder, that the server answers a header FETCH for without the
# header. EXAMINE: no flag changes. A folder whose FETCH has no tagged answer
# fails the call, with its evidence kept: a cut reply never reads as "nothing
# unreadable".
smoke_unreadable() {
  local user="$1" f out errf start end took
  errf=$(mktemp)
  for f in $(smoke_folders "$user"); do
    start=$(date -u +%FT%T.%3NZ)
    out=$(smoke_imap "$user" "b EXAMINE \"$f\"\r\nc UID FETCH 1:* (UID BODY.PEEK[HEADER.FIELDS (SUBJECT)])\r\n" 2>"$errf")
    end=$(date -u +%FT%T.%3NZ)
    # The conversation's own time, per account and folder, for the run's
    # report (SMOKE_TIMES).
    if [ -n "${SMOKE_TIMES:-}" ]; then
      took=$(sed -n 's/^stand_session: [^ ]* \([0-9.]*\)s$/\1/p' "$errf")
      [ -z "$took" ] || printf '%s %s %ss\n' "$user" "$f" "$took" >> "$SMOKE_TIMES"
    fi
    grep -v '^stand_session: ' "$errf" >&2 || true
    # A here-string, not a pipe: grep -q leaves at the match and the writer
    # of a long answer dies of SIGPIPE, which pipefail reads as no tagged
    # answer (docs-internal#391).
    if ! grep -qE '^c (OK|NO|BAD) ' <<< "$out"; then
      echo "smoke-sealed: $user $f: the FETCH did not finish ($start to $end); the answer is not counted" >&2
      smoke_evidence "$user" "$f" "$out" "$(cat "$errf")" "$start" "$end"
      rm -f "$errf"
      return 1
    fi
    # The server's own reason, for whoever reports this (#2836).
    grep -E '^c NO ' <<< "$out" | sed -n 1p >> "${SMOKE_REASON_FILE:-/dev/null}"
    printf '%s\n' "$out" |
      awk -v f="$f" '/^\* [0-9]+ FETCH \(/ && !/BODY\[/ { if (match($0, /UID [0-9]+/)) print f, substr($0, RSTART + 4, RLENGTH - 4) }'
  done
  rm -f "$errf"
}

# smoke_check prints "<user> <count> <the server's first NO line>" per account
# and fails when any count is not 0.
smoke_check() {
  local u n found reason bad=0
  SMOKE_REASON_FILE=$(mktemp)
  for u in $SMOKE_USERS; do
    : > "$SMOKE_REASON_FILE"
    if ! found=$(smoke_unreadable "$u"); then
      echo "$u unknown"
      bad=1
      continue
    fi
    n=$(printf '%s' "$found" | grep -c . || true)
    reason=$(head -1 "$SMOKE_REASON_FILE")
    echo "$u $n${reason:+ $reason}"
    [ "$n" = 0 ] || bad=1
  done
  rm -f "$SMOKE_REASON_FILE"
  SMOKE_REASON_FILE=""
  return "$bad"
}

# smoke_sealed prints "<user> <files>": the account's mail files, in every
# folder and storage type, that carry an encryption header. It reads the disk,
# not the server: with a key mounted the server reads sealed mail, so only the
# disk tells plaintext. BusyBox find and grep, as the pod has them.
smoke_sealed() {
  local u home n bad=0
  for u in $SMOKE_USERS; do
    home="/var/mail/vhosts/${u#*@}/$u"
    n=$(smoke_kube exec yarilo-backend-0 -c yarilo-imap -- sh -c \
      "[ -d '$home' ] || { echo missing; exit 0; }; find '$home' -type f \\( -path '*/cur/*' -o -path '*/new/*' -o -path '*/dbox-Mails/u.*' -o -path '*/storage/m.*' \\) -exec grep -lF 'age-encryption.org/v1' {} + | wc -l" 2>&1 | tr -d ' \r')
    echo "$u $n"
    [ "$n" = 0 ] || bad=1
  done
  return "$bad"
}

# smoke_purge compacts the mdbox accounts' storage files: an expunged or
# rewritten record stays in its m.N file, sealed bytes and all, until a purge,
# and the disk check reads files. The other storage types answer that they
# are not mdbox, which is fine: their answer, and kubectl's line about the
# exit code that comes with it, are left out of the output.
smoke_purge() {
  local u out
  for u in $SMOKE_USERS; do
    out=$(smoke_kube exec yarilo-backend-0 -c yarilo-backend-api -- yarctl backend mdbox purge "$u" 2>&1) || true
    if grep -q -i "not.*mdbox" <<< "$out"; then
      continue
    fi
    printf '%s\n' "$out" | sed "s/^/$u purge: /"
  done
}

# smoke_remove expunges, per account and folder, the messages the server
# cannot read, then purges mdbox so their bytes leave the disk.
smoke_remove() {
  local u found f uids
  for u in $SMOKE_USERS; do
    if ! found=$(smoke_unreadable "$u"); then
      echo "$u: not read, nothing removed"
      continue
    fi
    [ -n "$found" ] || { echo "$u: nothing to remove"; continue; }
    for f in $(printf '%s\n' "$found" | awk '{ print $1 }' | sort -u); do
      uids=$(printf '%s\n' "$found" | awk -v f="$f" '$1 == f { print $2 }' | paste -sd, -)
      smoke_imap "$u" "b SELECT \"$f\"\r\nc UID STORE $uids +FLAGS.SILENT (\\\\Deleted)\r\nd UID EXPUNGE $uids\r\n" | grep -E '^[bcd] ' || true
      echo "$u $f: expunged $(echo "$uids" | tr ',' '\n' | grep -c .)"
    done
  done
  smoke_purge
}

# smoke_unseal re-encrypts the accounts to plaintext; the run's key must still
# be mounted. It ends an encrypted run, so the next run reads what this wrote.
# It prints the sealed files per account before and after, and succeeds only
# when some were there before and none is left: that, not the command's
# status, decides whether the key may go.
smoke_unseal() {
  local u rc=0 before
  # The disk before: a run that sealed nothing proves nothing by ending at 0.
  echo "-- sealed files before (user, files)"
  before=$(smoke_sealed)
  echo "$before"
  if ! echo "$before" | awk '$2 ~ /^[0-9]+$/ && $2 > 0 { found = 1 } END { exit !found }'; then
    echo "smoke-sealed: no account held a sealed file before the re-encryption; nothing is shown by it" >&2
    rc=1
  fi
  for u in $SMOKE_USERS; do
    smoke_kube exec yarilo-backend-0 -c yarilo-backend-api -- yarctl backend crypt reencrypt "$u" --to plain --rate 0 || rc=1
  done
  smoke_purge
  echo "-- sealed files after (user, files)"
  smoke_sealed || rc=1
  return "$rc"
}

if [ "${BASH_SOURCE[0]}" = "$0" ]; then
  set -uo pipefail
  case "${1:-}" in
    check) smoke_check ;;
    remove) smoke_remove && smoke_check && smoke_sealed ;;
    unseal) smoke_unseal ;;
    sealed) smoke_sealed ;;
    *) echo "usage: $0 check|remove|unseal|sealed" >&2; exit 2 ;;
  esac
fi
