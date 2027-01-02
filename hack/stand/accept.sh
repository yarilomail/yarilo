#!/usr/bin/env bash
# The rollout acceptance run: deploy a tag, smoketest and imaptest on the three
# storage types, and judge every criterion a rollout must meet, PASS or FAIL.
# Every log line a criterion counts is kept verbatim: a count without its line
# explains nothing once the pods are replaced (#2183).
#
# Usage:
#   KUBECONFIG=~/.kube/sbox.yaml bash hack/stand/accept.sh <image-tag> <out-dir>
#
# ACCEPT_VALUES names the values files, apart by a space, applied in that order
# on top of values-sandbox.yaml, for a run that measures one stand setting
# against another; printed with the tooling line so the run says what it ran on.
#
# Runs on the runner, like a window. Exits 1 when any criterion fails, 2 without
# kubectl in PATH; a SKIP (a criterion that cannot run yet) is counted apart
# and does not.

set -Eeuo pipefail
# A command that prints nothing must not end the run without a word: two runs
# died that way inside uid_pairs.
trap 'rc=$?; echo "accept: line $LINENO: $BASH_COMMAND exited $rc" >&2' ERR

# Without kubectl the first read is the password, and its error names the
# Secret, not the missing tool (docs-internal#559).
if ! command -v kubectl > /dev/null; then
  echo "accept: kubectl is not in PATH ($PATH); on the runner it is ~/bin/kubectl, add it with PATH=\$HOME/bin:\$PATH" >&2
  exit 2
fi

TAG="${1:?image tag}"
OUT="${2:?output directory}"
NS="${YARILO_NS:-yarilo-sb}"
RELAY_NS="${RELAY_NS:-yarilo-relay}"
RELAY_SELECTOR="${RELAY_SELECTOR:-app=relay-mta}"
export KUBECONFIG="${KUBECONFIG:-$HOME/.kube/config}"
REPO="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
. "$REPO/hack/stand/session.sh"
. "$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)/../sandbox/creds.sh"
PASSWORD="$(sandbox_password)"
# What one smoketest run passes; it moves with every check added to the binary,
# and app/smoketest holds it to the checks the stand job registers.
SMOKE_CHECKS=71
# The only rows a run skips: they need the OAuth2 overlay, which acceptance runs without (#2231).
SMOKE_OAUTH2_SKIPS='oauth2 imap AUTHENTICATE OAUTHBEARER (SASL-IR) + SELECT INBOX
oauth2 pop3 AUTH OAUTHBEARER + STAT
oauth2 submission AUTH OAUTHBEARER + MAIL FROM'
# Rows the three runs skip because the run makes them itself later: the warden
# unblock row fails a login on purpose, so it runs after the load legs.
SMOKE_LATER_SKIPS='warden unblock clears the penalty a failed login left on this address'
mkdir -p "$OUT/logs" "$OUT/lines"
: > "$OUT/verdict.txt"
FAILS=0
SKIPS=0

kube() { kubectl -n "$NS" --request-timeout=60s "$@"; }

# svc_addr is a client Service's address: the load balancer's, else the first
# externalIPs entry of a Service the load balancer does not serve (#2971).
svc_addr() {
  local out lb ext
  out=$(kube get svc "$1" -o jsonpath='{.status.loadBalancer.ingress[0].ip}{"|"}{.spec.externalIPs[0]}' || true)
  case "$out" in *"|"*) lb=${out%%|*} ext=${out#*|} ;; *) lb="" ext="" ;; esac
  printf '%s' "${lb:-$ext}"
}

# smoke_judge reads one smoketest log: every row passed but the oauth2 rows and
# the rows the run makes later, which are skipped by name; any other skip
# fails, however the counts add up.
smoke_judge() {
  local summary skips want n
  summary=$(grep -o '"checks":[0-9]*,"passed":[0-9]*,"failed":[0-9]*,"skipped":[0-9]*' "$1" | tail -1 || true)
  skips=$(grep '"smoke: SKIP"' "$1" | grep -o '"check":"[^"]*"' | sed 's/^"check":"//; s/"$//' | sort || true)
  want=$(printf '%s\n%s\n' "$SMOKE_OAUTH2_SKIPS" "$SMOKE_LATER_SKIPS" | sort)
  n=$(printf '%s\n%s\n' "$SMOKE_OAUTH2_SKIPS" "$SMOKE_LATER_SKIPS" | grep -c .)
  if [ "$summary" = "\"checks\":$((SMOKE_CHECKS + n)),\"passed\":$SMOKE_CHECKS,\"failed\":0,\"skipped\":$n" ] && [ "$skips" = "$want" ]; then
    echo "ok $SMOKE_CHECKS passed, 0 failed, $n skipped (oauth2, and the rows run later)"
  else
    echo "fail ${summary:-no summary}; skipped: $(printf '%s' "$skips" | tr '\n' ';')"
  fi
}

# smoke_later_judge reads the later run's log: exactly the SMOKE_LATER_SKIPS
# rows ran, by name, and every one passed.
smoke_later_judge() {
  local summary ran want n
  summary=$(grep -o '"checks":[0-9]*,"passed":[0-9]*,"failed":[0-9]*,"skipped":[0-9]*' "$1" | tail -1 || true)
  ran=$(grep '"smoke: OK"' "$1" | grep -o '"check":"[^"]*"' | sed 's/^"check":"//; s/"$//' | sort || true)
  want=$(printf '%s\n' "$SMOKE_LATER_SKIPS" | sort)
  n=$(printf '%s\n' "$SMOKE_LATER_SKIPS" | grep -c .)
  if [ "$summary" = "\"checks\":$n,\"passed\":$n,\"failed\":0,\"skipped\":0" ] && [ "$ran" = "$want" ]; then
    echo "ok $n passed"
  else
    echo "fail ${summary:-no summary}; passed: $(printf '%s' "$ran" | tr '\n' ';')"
  fi
}

# verdict records one criterion: its name, ok, fail or skip, and what decided it.
verdict() {
  case "$2" in
    ok) echo "PASS $1: $3" | tee -a "$OUT/verdict.txt" ;;
    skip)
      echo "SKIP $1: $3" | tee -a "$OUT/verdict.txt"
      SKIPS=$((SKIPS + 1))
      ;;
    *)
      echo "FAIL $1: $3" | tee -a "$OUT/verdict.txt"
      FAILS=$((FAILS + 1))
      ;;
  esac
}

# srs_judge compares the SRS domain with arc-milter's seal domain: a bounce goes
# back through the one, the forwarded copy is sealed with the other. DKIM no
# longer signs a forward (dkim-milter#42), so its sign domain is not the measure.
srs_judge() {
  if [ -n "$1" ] && [ "$1" = "$2" ]; then
    echo "ok $1"
  else
    echo "fail SRS domain '${1:-none}', seal_domain '${2:-none}'"
  fi
}

# pod_state lists every pod with its uid and each container's restart count: a
# replaced pod shows as a new uid, a restarted container as a higher count.
pod_state() {
  kube get pods -l '!job-name' -o jsonpath='{range .items[*]}{.metadata.deletionTimestamp}|{.metadata.name} {.metadata.uid}{range .status.containerStatuses[*]} {.name}={.restartCount}{end}{"\n"}{end}' |
    awk -F'|' '$1 == "" { print $2 }' | sort
}

# settle waits for every workload to finish rolling out and for the previous
# pods to be gone: a pod still terminating at the start is not a replacement.
settle() {
  local d n waited=0
  for d in $(kube get deploy -o name); do
    kube rollout status "$d" --timeout=280s
  done
  while :; do
    n=$(kube get pods -o jsonpath='{range .items[*]}{.metadata.deletionTimestamp}{"\n"}{end}' | grep -c . || true)
    [ "$n" = 0 ] && return 0
    [ "$waited" -ge 180 ] && { echo "accept: $n pods still terminating after ${waited}s" >&2; return 0; }
    sleep 5; waited=$((waited + 5))
  done
}

# imap_session runs one IMAP conversation from a backend pod against the login
# service and prints the untagged and tagged replies; the client's side stays
# open until the last command is answered (docs-internal#390).
imap_session() {
  YARILO_NS="$NS" stand_session yarilo-backend-0 yarilo-imap yarilo-imap-login 143 120 "$1" | tr -d '\r'
}

# index_messages is the INBOX record count the admin API reports for a user.
index_messages() {
  kube exec yarilo-backend-0 -c yarilo-backend-api -- yarctl backend folder info "$1" INBOX 2>/dev/null |
    sed -n 's/.*"messages": *\([0-9]*\).*/\1/p'
}

# disk_messages counts a user's INBOX message files: sdbox u.*, maildir cur/ and new/.
disk_messages() {
  local user="$1" type="$2" dom="${1#*@}" home
  home="$(domain_dir "$dom")/$user"
  case "$type" in
    sdbox) kube exec yarilo-backend-0 -c yarilo-imap -- sh -c "ls $home/sdbox/mailboxes/INBOX/dbox-Mails 2>/dev/null | grep -c '^u\.' || true" ;;
    maildir) kube exec yarilo-backend-0 -c yarilo-imap -- sh -c "ls $home/Maildir/cur $home/Maildir/new 2>/dev/null | grep -vc -e '^\$' -e ':\$' || true" ;;
  esac
}

# The imaptest accounts of each type, wiped and filled at the start: runs that
# start from whatever the last one left are not comparable (#2661).
# The domain of each type; MDBOX_DOMAIN and the others are named as in
# hack/db/seed-sandbox.sh. Rows with an account of their own (policyd, spam,
# the delivery rules) stay on d00001.test.
MDBOX_DOMAIN="${MDBOX_DOMAIN:-d00001.test}"
MAILDIR_DOMAIN="${MAILDIR_DOMAIN:-d00002.test}"
SDBOX_DOMAIN="${SDBOX_DOMAIN:-d00003.test}"
# Where the homes of these three are; any other domain is in /var/mail/vhosts.
ACCEPT_HOME_ROOT="${ACCEPT_HOME_ROOT:-/var/mail/vhosts}"
domain_dir() {
  case " $MDBOX_DOMAIN $MAILDIR_DOMAIN $SDBOX_DOMAIN " in
    *" $1 "*) echo "$ACCEPT_HOME_ROOT/$1" ;;
    *) echo "/var/mail/vhosts/$1" ;;
  esac
}
IMAPTEST_RANGES="$MDBOX_DOMAIN:3:20 $MAILDIR_DOMAIN:53:70 $SDBOX_DOMAIN:103:120"
ACCEPT_FILL="${ACCEPT_FILL:-200}"

# JMAP load, one type at a time (docs-internal#537): five accounts per store
# that no other accept step touches, emptied and filled to JMAP_FILL, so the
# steady state the mix keeps (imports below -msgs, destroys above twice it)
# starts where it holds. JMAP_DURATION is in seconds: at 45 s three runs of
# one store spread 15 %, at 90 s every store within 5 % (docs-internal#537).
# JMAP_JOB_GRACE is how long past it the job may take to end before the run
# calls it hung.
JMAP_RANGES="${JMAP_RANGES:-$MDBOX_DOMAIN:21:25 $MAILDIR_DOMAIN:71:75 $SDBOX_DOMAIN:121:125}"
JMAP_FILL="${JMAP_FILL:-200}"
JMAP_CLIENTS="${JMAP_CLIENTS:-8}"
JMAP_MIX="${JMAP_MIX:-read=40,changes=25,flag=15,move=10,import=5,destroy=5}"
JMAP_DURATION="${JMAP_DURATION:-90}"
JMAP_MAX_ERRORS_IN_ROW="${JMAP_MAX_ERRORS_IN_ROW:-10}"
JMAP_JOB_GRACE="${JMAP_JOB_GRACE:-180}"
# The operations each store's JMAP row must reach: JMAP_MIN_SHARE percent of
# the mean of the three baseline runs in JMAP_BASELINE (docs-internal#540).
JMAP_BASELINE="${JMAP_BASELINE:-$MDBOX_DOMAIN=3033 $MAILDIR_DOMAIN=3072 $SDBOX_DOMAIN=3006}"
JMAP_MIN_SHARE="${JMAP_MIN_SHARE:-90}"

# nfs_superblocks prints "<pod> <device> <mountpoint>" for each NFS mount of a
# backend.
nfs_superblocks() {
  local pod
  for pod in $(kube get pods -l app.kubernetes.io/component=backend -o name | cut -d/ -f2); do
    kube exec "$pod" -c yarilo-imap -- cat /proc/self/mountinfo | awk -v p="$pod" '/ - nfs4? / { print p, $3, $5 }'
  done
}

# nfs_clients_judge reads that: ok when two backends or more have the mount and
# no device is in two of them.
nfs_clients_judge() {
  awk '{ pods[$1] = 1; if (($2 in owner) && owner[$2] != $1) same = $2; owner[$2] = $1; all = all " " $1 "=" $2 }
    END { n = 0; for (p in pods) n++
      if (same != "") print "fail superblock " same " is in two backends:" all
      else if (n < 2) print "fail " n " backend has the mount:" all
      else print "ok" all }'
}

# store_sizes prints "<domain> files=<n> du_kb=<k>" for each type's domain: the
# size the run's numbers belong to, at its start and at its end.
store_sizes() {
  local spec dom
  for spec in $IMAPTEST_RANGES; do
    dom=${spec%%:*}
    kube exec yarilo-backend-0 -c yarilo-imap -- sh -c \
      "d=$(domain_dir "$dom"); echo \"$dom files=\$(find \$d -type f 2>/dev/null | wc -l) du_kb=\$(du -sk \$d 2>/dev/null | cut -f1)\"" 2>/dev/null ||
      echo "$dom unreadable"
  done
}

# fill_ranges empties every account of each "<domain>:<from>:<to>" in $1 and
# delivers $2 messages to each, the fill's output appended to $3.
fill_ranges() {
  local spec dom from to pod left
  for spec in $1; do
    IFS=: read -r dom from to <<< "$spec"
    for pod in $(kube get pods -l app.kubernetes.io/component=backend -o name | cut -d/ -f2); do
      kube exec "$pod" -c yarilo-imap -- sh -c \
        "for n in \$(seq $from $to); do rm -rf \"$(domain_dir "$dom")/u\${n}@$dom\"; done" > /dev/null
    done
    # As an arm checks its wipe: a start from more than nothing is not the fill.
    left=$(kube exec yarilo-backend-0 -c yarilo-imap -- sh -c \
      "f=0; for n in \$(seq $from $to); do f=\$((f+\$(find \"$(domain_dir "$dom")/u\${n}@$dom\" -type f 2>/dev/null | wc -l))); done; echo \$f" 2>/dev/null)
    [ "$left" = 0 ] || { echo "accept: the wipe of $dom $from-$to left ${left:-an unreadable count of} files" >&2; exit 1; }
    YARILO_NS="$NS" YARILO_FILL_DOMAIN="$dom" \
      bash "$REPO/hack/stand/fill-mailboxes.sh" "$from" "$to" "$2" >> "$3" 2>&1 ||
      { echo "accept: the fill of $dom did not take ($3)" >&2; exit 1; }
  done
}

# fill_start empties the imaptest accounts and delivers ACCEPT_FILL messages to
# each, as an arm starts: the smoketest and aged accounts are outside them.
fill_start() { fill_ranges "$IMAPTEST_RANGES" "$ACCEPT_FILL" "$OUT/fill.txt"; }

# terminations prints, for every container that restarted, why its last run
# ended: an OOM kill and a crash read the same in a restart count (#2661).
terminations() {
  local pod
  for pod in $(kube get pods -o jsonpath='{range .items[*]}{.metadata.name}{"\n"}{end}'); do
    kube get pod "$pod" -o jsonpath='{range .status.containerStatuses[?(@.restartCount>0)]}{.name}{" restarts="}{.restartCount}{" reason="}{.lastState.terminated.reason}{" exit="}{.lastState.terminated.exitCode}{" at="}{.lastState.terminated.finishedAt}{"\n"}{end}' 2>/dev/null |
      sed "s|^|pod=$pod container=|"
  done
}

# aged_prepare makes the account the aged row opens, rather than hoping the
# stand kept one: the row guards #2172's class, a sweep that judged message
# files by mtime and lost some on the open of a mailbox whose files were old.
# What it needs is old mtimes, not an old account, so the files are set two
# days back by hand; an account the stand happened to keep is gone after every
# window, which empties the test domains (#2686). The account is outside the
# imaptest ranges and the MAILCRYPT scenarios, and is used by nothing else.
# Prints "<user> <files>", or "prep: <why>" when it could not be made.
AGED_N=30

# aged_target reads one "<what aged_prepare printed>:<type>": the type after
# the last colon, since a preparation's reason holds colons of its own. Prints
# "<type> user <user>", or "<type> fail <reason>".
aged_target() {
  local acct="${1%:*}" type="${1##*:}"
  case "$acct" in
    "prep: "* | "") echo "$type fail ${acct#prep: }" ;;
    *) echo "$type user ${acct%% *}" ;;
  esac
}

aged_prepare() {
  local user="$1" type="$2" dom="${1#*@}" home dir n pattern pod
  home="$(domain_dir "$dom")/$user"
  case "$type" in
    sdbox) dir="$home/sdbox/mailboxes/INBOX/dbox-Mails"; pattern='u.*' ;;
    maildir) dir="$home/Maildir/cur"; pattern='*' ;;
  esac
  for pod in $(kube get pods -l app.kubernetes.io/component=backend -o name | cut -d/ -f2); do
    kube exec "$pod" -c yarilo-imap -- rm -rf "$home" > /dev/null
  done
  n=${user%%@*}; n=${n#u}
  YARILO_NS="$NS" YARILO_FILL_DOMAIN="$dom"     bash "$REPO/hack/stand/fill-mailboxes.sh" "$n" "$n" "$AGED_N" >> "$OUT/fill-aged.txt" 2>&1 ||
    { echo "prep: the fill of $user did not take ($OUT/fill-aged.txt)"; return; }
  # One open first, so maildir moves new/ into cur/, where the sweep looked.
  imap_session "a LOGIN $user $PASSWORD\r\nb SELECT INBOX\r\nc LOGOUT\r\n" > /dev/null
  kube exec yarilo-backend-0 -c yarilo-imap -- sh -c \
    "t=\$(date -u -d @\$((\$(date +%s) - 172800)) +%Y%m%d%H%M.%S) && find '$dir' -maxdepth 1 -type f -name '$pattern' -exec touch -t \$t {} +" > /dev/null 2>&1 ||
    { echo "prep: the mtimes of $user could not be set"; return; }
  n=$(kube exec yarilo-backend-0 -c yarilo-imap -- sh -c \
    "find '$dir' -maxdepth 1 -type f -name '$pattern' -mmin +1440 2>/dev/null | wc -l" 2>/dev/null | tr -d ' ')
  [ "${n:-0}" -ge 20 ] || { echo "prep: $user has ${n:-an unreadable count of} files older than a day, want 20 or more"; return; }
  echo "$user $n"
}

# uid_pairs prints "user uid" for every UID both vanished and present, for the
# imaptest maildir accounts: a UID the server handed back after expunging it.
uid_pairs() {
  local n user uv out van pres
  for n in $(seq 53 70); do
    user="u$n@$MAILDIR_DOMAIN"
    uv=$(imap_session "a LOGIN $user $PASSWORD\r\nb SELECT INBOX\r\nc LOGOUT\r\n" | sed -n 's/.*UIDVALIDITY \([0-9]*\).*/\1/p' | head -1)
    [ -n "$uv" ] || { echo "$user no-uidvalidity"; continue; }
    out=$(imap_session "a LOGIN $user $PASSWORD\r\nb ENABLE QRESYNC\r\nc SELECT INBOX (QRESYNC ($uv 1))\r\nd UID SEARCH ALL\r\ne LOGOUT\r\n")
    van=$(echo "$out" | sed -n 's/^\* VANISHED (EARLIER) //p' | tr ',' '\n' | awk -F: 'NF==1{print $1} NF==2{for(i=$1;i<=$2;i++)print i}' | sort)
    pres=$(echo "$out" | sed -n 's/^\* SEARCH //p' | tr ' ' '\n' | { grep -v '^$' || true; } | sort)
    comm -12 <(echo "$van") <(echo "$pres") | grep -v '^$' | sed "s/^/$user /" || true
  done
}

# director_pin is the backend IP one director pins a user to (a peek: it
# places nobody).
director_pin() {
  kube exec "$1" -- yarctl -O json director map --user "$2" 2>/dev/null |
    sed -n 's/.*"backend": *"\([^"]*\)".*/\1/p' || true
}

# move_domain places a domain on a backend through the operator's command and
# prints "<from> <to> <moved>" from its reply.
move_domain() {
  local out
  out=$(kube exec "$DIRECTOR" -- yarctl -O json director domains move "$1" "$2" 2>&1) || { echo "error: $out" | tr '\n' ' '; return; }
  echo "$(echo "$out" | sed -n 's/.*"from": *"\([^:"]*\).*/\1/p') $(echo "$out" | sed -n 's/.*"to": *"\([^:"]*\).*/\1/p') $(echo "$out" | sed -n 's/.*"moved": *"\([a-z]*\)".*/\1/p')"
}

# login_lands logs a user in through the login service and asserts every
# director pinned that login to the expected backend: a pin left elsewhere
# would split the domain between two backends.
login_lands() {
  local name="$1" user="$2" want="$3" d pin bad=""
  sleep 3
  imap_session "a LOGIN $user $PASSWORD\r\nb SELECT INBOX\r\nc LOGOUT\r\n" > "$OUT/rebalance-${name// /-}.imap"
  grep -q '^b OK' "$OUT/rebalance-${name// /-}.imap" || { verdict "$name" fail "$user SELECT not OK after the move"; return; }
  for d in $DIRECTORS; do
    pin=$(director_pin "$d" "$user")
    echo "$name: $d pins $user to ${pin:-none}" >> "$OUT/rebalance.txt"
    [ "$pin" = "$want" ] || bad="$bad $d=${pin:-none}"
  done
  [ -z "$bad" ] && verdict "$name" ok "$user on $want at every director" ||
    verdict "$name" fail "want $want, $user pinned at$bad"
}

# lock_hold prints maildir_lock_hold_seconds from every backend's IMAP and FTS
# containers: both reconcile the same folders and take the same list lock.
lock_hold() {
  local pod
  for pod in $(kube get pods -l app.kubernetes.io/component=backend -o name | cut -d/ -f2); do
    kube exec "$pod" -c yarilo-imap -- sh -c 'wget -qO- http://127.0.0.1:8080/metrics' 2>/dev/null | { grep -E '^maildir_lock_hold_seconds_bucket\{' || true; }
    kube exec "$pod" -c yarilo-fts -- sh -c 'wget -qO- http://127.0.0.1:8085/metrics' 2>/dev/null | { grep -E '^maildir_lock_hold_seconds_bucket\{' || true; }
  done
}

# hold_quantiles reads the run's bucket delta and prints, per site, the count
# and the bucket bounds p50 and p99 fall under.
hold_quantiles() {
  awk '
    FILENAME == ARGV[1] { if ($1 ~ /_bucket\{/) start[$1] += $2; next }
    $1 ~ /_bucket\{/ {
      site = $1; sub(/.*site="/, "", site); sub(/".*/, "", site)
      le = $1; sub(/.*le="/, "", le); sub(/".*/, "", le)
      n[site, le] += $2 - start[$1]; start[$1] = 0; les[le] = 1; sites[site] = 1
    }
    END {
      m = 0
      for (l in les) if (l != "+Inf") b[++m] = l + 0
      for (i = 1; i <= m; i++) for (j = i + 1; j <= m; j++) if (b[j] < b[i]) { x = b[i]; b[i] = b[j]; b[j] = x }
      for (s in sites) {
        total = n[s, "+Inf"]; p50 = "-"; p99 = "-"
        for (i = 1; i <= m; i++) {
          c = 0
          for (l in les) if (l != "+Inf" && l + 0 == b[i]) c = n[s, l]
          if (p50 == "-" && total > 0 && c >= 0.5 * total) p50 = b[i]
          if (p99 == "-" && total > 0 && c >= 0.99 * total) p99 = b[i]
        }
        if (total > 0 && p50 == "-") p50 = "+Inf"
        if (total > 0 && p99 == "-") p99 = "+Inf"
        print s, total, p50, p99
      }
    }' "$1" "$2" | sort
}

# watch_stopped_naming copies a user's list, lock file, index and the named
# record's stat into evidence/ at the first stopped-naming line for that
# folder: the line alone does not say why the row went missing (#2183).
watch_stopped_naming() {
  set +e
  trap - ERR
  local seen="$OUT/evidence/.seen" pod c line user folder base dom home md ix
  mkdir -p "$OUT/evidence"; : > "$seen"
  while :; do
    for pod in $(kube get pods -l app.kubernetes.io/component=backend -o name 2>/dev/null | cut -d/ -f2); do
      for c in yarilo-imap yarilo-fts; do
        kube logs "$pod" -c "$c" --since-time="$START" 2>/dev/null | grep -a 'the list stopped naming this record' |
          while IFS= read -r line; do
            user=$(echo "$line" | sed -n 's/.*"user":"\([^"]*\)".*/\1/p')
            folder=$(echo "$line" | sed -n 's/.*"folder":"\([^"]*\)".*/\1/p')
            base=$(echo "$line" | sed -n 's/.*"base":"\([^"]*\)".*/\1/p')
            grep -qxF "$user $folder" "$seen" && continue
            echo "$user $folder" >> "$seen"
            dom=${user#*@}; home="$(domain_dir "$dom")/$user"
            md="Maildir"; ix="index"
            [ "$folder" = INBOX ] || { md="Maildir/.$folder"; ix="index/.$folder"; }
            d="$OUT/evidence/$user.${folder//\//_}"; mkdir -p "$d"
            echo "$line" > "$d/line.json"
            kube exec "$pod" -c yarilo-imap -- sh -c "cd $home && tar -cf - $md/yarilo-uidlist $md/yarilo-uidlist.lock $ix/yarilo.index $ix/yarilo.index.log $ix/yarilo.index.cache 2>/dev/null" > "$d/files.tar"
            kube exec "$pod" -c yarilo-imap -- sh -c "cd $home && stat $md/yarilo-uidlist $md/yarilo-uidlist.lock $md/cur/${base%%,*}* $md/new/${base%%,*}* 2>&1; ls -la --full-time $md/tmp 2>&1" > "$d/stat.txt"
            echo "-- evidence for $user $folder from $pod/$c in $d"
          done
      done
    done
    sleep 5
  done
}

# count_lines keeps every line matching the pattern from the run's logs in
# lines/<name>.txt and prints how many there were.
count_lines() {
  grep -ahE "$2" "$OUT"/logs/*.log > "$OUT/lines/$1.txt" 2>/dev/null || true
  wc -l < "$OUT/lines/$1.txt" | tr -d ' '
}

# not_kicked prints the lines of $2 that are no write to a connection a domain
# move in $1 closed: a broken pipe or reset within 2 s after a kick (#2388).
not_kicked() {
  awk '
    function at(line,   s, day, sec) {
      if (!match(line, /"time":"[0-9]+-[0-9]+-[0-9]+T[0-9]+:[0-9]+:[0-9.]+/)) return -1
      s = substr(line, RSTART + 8, RLENGTH - 8)
      day = substr(s, 1, 4) * 372 + substr(s, 6, 2) * 31 + substr(s, 9, 2)
      sec = substr(s, 12, 2) * 3600 + substr(s, 15, 2) * 60 + substr(s, 18)
      return day * 86400 + sec
    }
    FNR == NR { if ((t = at($0)) >= 0) kick[++n] = t; next }
    {
      t = at($0)
      if (t >= 0 && $0 ~ /broken pipe|connection reset by peer/)
        for (i = 1; i <= n; i++) if (t >= kick[i] && t - kick[i] <= 2) next
      print
    }' "$1" "$2"
}

# curl_as runs curl with "login:password" fed on stdin as its config, so the
# password is in no argument a process listing shows and in no log.
curl_as() {
  local cred="$1"
  shift
  cred=${cred//\\/\\\\}
  cred=${cred//\"/\\\"}
  printf 'user = "%s"\n' "$cred" | curl -sS --max-time 60 -K - "$@"
}

# smtp_send submits one message through the stand's submission listener.
smtp_send() {
  local login="$1" pass="$2" from="$3" to="$4" marker="$5"
  printf 'From: <%s>\r\nTo: <%s>\r\nSubject: %s\r\nMessage-ID: <%s@accept.invalid>\r\n\r\ncross-mailbox check\r\n' \
    "$from" "$to" "$marker" "$marker" > "$OUT/cross/$marker.eml"
  curl_as "$login:$pass" --ssl-reqd --resolve "$MAIL_HOST:587:$SUBMISSION_IP" "smtp://$MAIL_HOST:587" \
    --mail-from "$from" --mail-rcpt "$to" --upload-file "$OUT/cross/$marker.eml" > "$OUT/cross/$marker.smtp" 2>&1
}

jmap_post() {
  curl_as "$1:$2" --resolve "$MAIL_HOST:443:$JMAP_IP" -H 'Content-Type: application/json' \
    --data-binary "$3" "https://$MAIL_HOST/jmap/api/"
}

# jmap_account is the login's mail account id, from its session as a client
# reads it: the server's id, not the address.
jmap_account() {
  curl_as "$1:$2" --resolve "$MAIL_HOST:443:$JMAP_IP" "https://$MAIL_HOST/.well-known/jmap" |
    sed -n 's/.*"primaryAccounts":{[^}]*"urn:ietf:params:jmap:mail":"\([^"]*\)".*/\1/p'
}

# jmap_send creates a draft and submits it by "#d" in one request, as clients
# do; onSuccessDestroyEmail removes the draft, and a failed send removes it too.
jmap_send() {
  local login="$1" pass="$2" from="$3" to="$4" bcc="$5" marker="$6" using acct inbox ident resp draft
  using='"using":["urn:ietf:params:jmap:core","urn:ietf:params:jmap:mail","urn:ietf:params:jmap:submission"]'
  acct=$(jmap_account "$login" "$pass")
  inbox=$(jmap_post "$login" "$pass" "{$using,\"methodCalls\":[[\"Mailbox/query\",{\"accountId\":\"$acct\",\"filter\":{\"role\":\"inbox\"}},\"q\"]]}" |
    sed -n 's/.*"ids":\["\([^"]*\)".*/\1/p')
  ident="I$(printf '%s' "$from" | tr '[:upper:]' '[:lower:]' | sha256sum | cut -c1-16)"
  resp=$(jmap_post "$login" "$pass" "{$using,\"methodCalls\":[[\"Email/set\",{\"accountId\":\"$acct\",\"create\":{\"d\":{\"mailboxIds\":{\"$inbox\":true},\"keywords\":{\"\$draft\":true},\"from\":[{\"email\":\"$from\"}],\"to\":[{\"email\":\"$to\"}],\"bcc\":[{\"email\":\"$bcc\"}],\"subject\":\"$marker\",\"textBody\":[{\"partId\":\"1\",\"type\":\"text/plain\"}],\"bodyValues\":{\"1\":{\"value\":\"cross-mailbox check\"}}}}},\"e\"],[\"EmailSubmission/set\",{\"accountId\":\"$acct\",\"create\":{\"s\":{\"identityId\":\"$ident\",\"emailId\":\"#d\"}},\"onSuccessDestroyEmail\":[\"#s\"]},\"s\"]]}" || true)
  echo "$resp" > "$OUT/cross/$marker.jmap"
  draft=$(printf '%s' "$resp" | sed -n 's/.*"created":{"d":{[^}]*"id":"\([^"]*\)".*/\1/p')
  if grep -q '"undoStatus":"final"' <<< "$resp" && grep -q "\"destroyed\":\[\"$draft\"\]" <<< "$resp"; then
    return 0
  fi
  [ -z "$draft" ] || jmap_post "$login" "$pass" "{$using,\"methodCalls\":[[\"Email/set\",{\"accountId\":\"$acct\",\"destroy\":[\"$draft\"]},\"x\"]]}" > /dev/null || true
  return 1
}

# delivered waits up to a minute for the marked message in the user's INBOX,
# prints how many copies carry a Bcc header, and expunges every copy.
delivered() {
  local user="$1" marker="$2" out waited=0
  while :; do
    out=$(imap_session "a LOGIN $user $PASSWORD\r\nb SELECT INBOX\r\nc UID SEARCH RETURN (SAVE ALL) HEADER SUBJECT $marker\r\nd UID SEARCH RETURN (COUNT) HEADER SUBJECT $marker HEADER BCC \"\"\r\ne UID STORE \$ +FLAGS.SILENT (\\\\Deleted)\r\nf UID EXPUNGE \$\r\ng LOGOUT\r\n")
    echo "$out" >> "$OUT/cross/$marker.imap"
    if grep -q '^\* ESEARCH (TAG "c") UID ALL' <<< "$out"; then
      echo "$out" | sed -n 's/^\* ESEARCH (TAG "d") UID COUNT \([0-9]*\).*/\1/p'
      return 0
    fi
    [ "$waited" -ge 60 ] && return 1
    sleep 3; waited=$((waited + 3))
  done
}

# cross_check sends one message and reports what reached each recipient.
cross_check() {
  local how="$1" via="$2" login="$3" pass="$4" from="$5" to="$6" bcc="$7" marker bccs who
  marker="xaccept-$(date +%s%N | sha256sum | cut -c1-10)"
  if [ "$via" = smtp ]; then
    smtp_send "$login" "$pass" "$from" "$to" "$marker" || { CROSS_BAD+="$via $how $from->$to: refused ($OUT/cross/$marker.smtp); "; return; }
  else
    jmap_send "$login" "$pass" "$from" "$to" "$bcc" "$marker" || { CROSS_BAD+="$via $how $from->$to: not sent ($OUT/cross/$marker.jmap); "; return; }
  fi
  CROSS_SENT+="$from "
  for who in $to $bcc; do
    if ! bccs=$(delivered "$who" "$marker"); then
      CROSS_BAD+="$via $how $from->$to: nothing reached $who in 60 s; "
    elif [ "$bccs" != 0 ]; then
      CROSS_BAD+="$via $how $from->$to: $who got it with a Bcc header; "
    fi
  done
  CROSS_OK=$((CROSS_OK + 1))
}

# pd runs yarctl policyd in the container with the admin certificate; the
# chart gives it the URL and the token of the admin port (#3009).
pd() { kube exec yarilo-backend-0 -c yarilo-backend-api -- yarctl policyd "$@"; }

# pd_used reads, from `yarctl policyd status -O json` on stdin, what policyd
# counts in the current window in one direction (send or receive).
pd_used() {
  python3 -I -c 'import json, sys; print(json.load(sys.stdin)[sys.argv[1]]["used"])' "$1"
}

# pd_submit sends one message through submission as login with curl -v, so the
# transcript keeps the server's reply lines, enhanced codes included; the
# client's lines, AUTH among them, are left out.
pd_submit() {
  local login="$1" to="$2" marker="$3"
  printf 'From: <%s>\r\nTo: <%s>\r\nSubject: %s\r\nMessage-ID: <%s@accept.invalid>\r\n\r\npolicyd check\r\n' \
    "$login" "$to" "$marker" "$marker" > "$OUT/policyd/$marker.eml"
  curl_as "$login:$PASSWORD" -v --ssl-reqd --resolve "$MAIL_HOST:587:$SUBMISSION_IP" "smtp://$MAIL_HOST:587" \
    --mail-from "$login" --mail-rcpt "$to" --upload-file "$OUT/policyd/$marker.eml" 2>&1 |
    { grep -a -E '^(<|\*) ' || true; } > "$OUT/policyd/$marker.smtp"
}

# submit_refusal prints the first 4xx or 5xx reply of a curl -v transcript.
submit_refusal() {
  tr -d '\r' < "$1" | sed -n 's/^< \([45][0-9][0-9][ -].*\)/\1/p' | head -1
}

# mx_probe sends one letter to relay-mx as an outside client: port 10025 with a
# PROXY header naming 203.0.113.7 (RFC 5737), from a pod the NetworkPolicy of
# relay-mx lets in (job-name=smoketest). Each command waits for the reply to
# the one before: relay-mx refuses a DATA sent ahead of the RCPT reply
# (docs-internal#559). The transcript, read from the pod's log, goes to <out>.
mx_probe() {
  local rcpt="$1" marker="$2" out="$3" from="proxy-probe@${1#*@}" script pod phase="" waited=0
  pod="mx-probe-$(date +%s%N | cut -c1-13)"
  script="w() { i=0; while n=\$(grep -c '^[0-9][0-9][0-9] ' /tmp/replies 2>/dev/null); [ \"\${n:-0}\" -lt \$1 ] && [ \$i -lt 100 ]; do sleep 0.2; i=\$((i + 1)); done; }
  : > /tmp/replies
  { printf 'PROXY TCP4 203.0.113.7 0.0.0.0 12345 10025\r\n'; w 1; printf 'EHLO accept.invalid\r\n'; w 2
  printf 'MAIL FROM:<$from>\r\n'; w 3; printf 'RCPT TO:<$rcpt>\r\n'; w 4; printf 'DATA\r\n'; w 5
  printf 'Subject: $marker\r\nFrom: <$from>\r\nTo: <$rcpt>\r\n\r\n$marker\r\n.\r\n'; w 6; printf 'QUIT\r\n'
  i=0; while [ \$i -lt 20 ] && ! grep -q '^221 ' /tmp/replies; do sleep 1; i=\$((i + 1)); done
  } | nc -w 20 relay-mx.$RELAY_NS 10025 > /tmp/replies || true; cat /tmp/replies"
  # Not attached: a pod that ends before the attach would leave no transcript.
  if kube run "$pod" --restart=Never --quiet --labels=job-name=smoketest \
    --image="$MX_PROBE_IMAGE" --command -- sh -c "$script" > "$out" 2>&1; then
    while phase=$(kube get pod "$pod" -o jsonpath='{.status.phase}' 2> /dev/null || true)
      [ "$phase" != Succeeded ] && [ "$phase" != Failed ] && [ "$waited" -lt "$MX_PROBE_WAIT" ]; do
      sleep 2; waited=$((waited + 2))
    done
    kube logs "$pod" 2>&1 | bash "$REPO/hack/stand/mask-login.sh" > "$out" || true
    [ "$phase" = Succeeded ] || [ "$phase" = Failed ] || echo "mx_probe: pod $pod still '${phase:-unknown}' after ${waited}s" >> "$out"
  fi
  kube delete pod "$pod" --ignore-not-found --wait=false > /dev/null 2>&1 || true
}

# rcpt_reply prints the final reply to RCPT TO of an mx_probe transcript: the
# fourth final reply, after the greeting, EHLO and MAIL; "none" without the greeting.
rcpt_reply() {
  local finals
  finals=$(tr -d '\r' < "$1" | grep -E '^[0-9]{3} ' || true)
  case "$(printf '%s\n' "$finals" | sed -n 1p)" in
    220\ *) printf '%s\n' "$finals" | sed -n 4p ;;
    *) echo none ;;
  esac
}

# pd_landed waits up to a minute for the marked message in INBOX or Junk of
# the user, prints the folder and expunges it there: spam policy files a probe
# from an address without reverse DNS into Junk (docs-internal#559).
pd_landed() {
  local user="$1" marker="$2" out f waited=0
  while :; do
    for f in INBOX Junk; do
      out=$(imap_session "a LOGIN $user $PASSWORD\r\nb SELECT $f\r\nc UID SEARCH RETURN (SAVE ALL) HEADER SUBJECT $marker\r\ne UID STORE \$ +FLAGS.SILENT (\\\\Deleted)\r\nf UID EXPUNGE \$\r\ng LOGOUT\r\n")
      echo "$out" >> "$OUT/policyd/$marker.imap"
      if grep -q '^\* ESEARCH (TAG "c") UID ALL' <<< "$out"; then
        echo "$f"
        return 0
      fi
    done
    [ "$waited" -ge 60 ] && return 1
    sleep 3; waited=$((waited + 3))
  done
}

# accept_chart sets CHART, the checkout whose helm/ and helm_values/ the run
# deploys: ACCEPT_CHART, else this one, so an older image runs with its own chart.
accept_chart() {
  local dirty
  CHART="${ACCEPT_CHART:-$REPO}"
  if [ "$CHART" != "$REPO" ]; then
    dirty=$(git -C "$CHART" status --porcelain 2>&1) || {
      echo "accept: ACCEPT_CHART=$CHART is not a checkout: $dirty" >&2
      return 1
    }
    if [ -n "$dirty" ]; then
      echo "accept: the chart checkout at $CHART is not clean, so the run would deploy a chart nobody reviewed:" >&2
      printf '%s\n' "$dirty" >&2
      return 1
    fi
  fi
  echo "-- chart: $(git -C "$CHART" log --oneline -1) ($CHART) tag=$TAG"
}

echo "-- tooling: $(git -C "$REPO" log --oneline -1) tag=$TAG${ACCEPT_VALUES:+ values+=$ACCEPT_VALUES}"
accept_chart || exit 1
VALUES=(-f "$CHART/helm_values/values-sandbox.yaml")
for v in ${ACCEPT_VALUES:-}; do VALUES+=(-f "$v"); done
echo "-- jmap: $JMAP_RANGES fill=$JMAP_FILL clients=$JMAP_CLIENTS mix=$JMAP_MIX duration=${JMAP_DURATION}s max-errors-in-row=$JMAP_MAX_ERRORS_IN_ROW grace=${JMAP_JOB_GRACE}s baseline=$JMAP_BASELINE min-share=${JMAP_MIN_SHARE}%"

echo "== deploy $(date -u +%FT%TZ)"
. "$REPO/hack/stand/deploy.sh"
stand_deploy "$OUT" "$TAG" "$CHART/helm" "${VALUES[@]}" || { echo "accept: the deploy did not settle ($OUT/deploy.txt)" >&2; exit 1; }
settle >> "$OUT/deploy.txt" 2>&1
START=$(date -u +%FT%TZ)
pod_state > "$OUT/pods-start.txt"
echo "-- pods settled; the run's window starts $START"
# One superblock in both backends is one NFS client, and nothing stale shows.
nfs_superblocks > "$OUT/nfs-mounts.txt"
if [ -s "$OUT/nfs-mounts.txt" ]; then
  nfs_judged=$(nfs_clients_judge < "$OUT/nfs-mounts.txt")
  verdict "each backend is an NFS client of its own" "${nfs_judged%% *}" "${nfs_judged#* }"
  [ "${nfs_judged%% *}" = ok ] || { echo "accept: the run would prove nothing about NFS; stopped" >&2; exit 1; }
fi

# Mail an earlier encrypted run left in the smoketest INBOXes and this
# deployment cannot read fails the smoketest for a reason that is not this
# image's: stop before the run, saying so (docs-internal#386).
. "$REPO/hack/stand/smoke-sealed.sh"
SMOKE_PASSWORD="$PASSWORD"
SMOKE_EVIDENCE="$OUT/smoke-evidence"
SMOKE_TIMES="$OUT/smoke-sealed-times.txt"
if ! smoke_check > "$OUT/smoke-sealed.txt" 2>&1; then
  echo "accept: the smoketest accounts hold mail this deployment cannot read (user, count, the server's answer):" >&2
  cat "$OUT/smoke-sealed.txt" >&2
  if grep -q "no key for this body" "$OUT/smoke-sealed.txt"; then
    echo "accept: the server holds no key for it: run with its key mounted, or remove it with hack/stand/smoke-sealed.sh remove" >&2
  fi
  exit 1
fi
echo "== pre-run check and FETCH times"
cat "$OUT/smoke-sealed.txt" "$SMOKE_TIMES" 2>/dev/null || true
if [ -s "$SMOKE_TIMES" ]; then
  verdict "pre-run FETCH times recorded" ok "$(wc -l < "$SMOKE_TIMES" | tr -d ' ') folders"
else
  verdict "pre-run FETCH times recorded" fail "no time in $SMOKE_TIMES"
fi
lock_hold > "$OUT/lock-hold-start.txt"
watch_stopped_naming &
WATCHER=$!
# The lock and thread metrics a report shows are sampled by the run itself
# from here on, and printed with the verdict.
. "$REPO/hack/stand/run-metrics.sh"
METRICS="$OUT/run-metrics.txt"
rm -f "$OUT/run-metrics.stop"
run_metrics_sample "$METRICS" "$OUT/run-metrics.stop" &
SAMPLER=$!
trap 'kill "$WATCHER" "$SAMPLER" 2>/dev/null || true' EXIT

echo "== the imaptest accounts from a fixed fill of $ACCEPT_FILL"
fill_start
store_sizes | tee "$OUT/store-start.txt"

echo "== aged mailboxes before"
SDBOX_AGED=$(aged_prepare u149@$SDBOX_DOMAIN sdbox)
MAILDIR_AGED=$(aged_prepare u98@$MAILDIR_DOMAIN maildir)
echo "sdbox: $SDBOX_AGED; maildir: $MAILDIR_AGED" | tee "$OUT/aged-before.txt"

uid_pairs | sort > "$OUT/uid-pairs-before.txt"

echo "== over@ over quota"
# The OVERQUOTA row needs the account past its limit, and a run that empties the
# seeded homes leaves it empty: fill it here rather than trust the stand
# (docs-internal#413).
if over=$(KCFG="$KUBECONFIG" YARILO_NS="$NS" bash "$REPO/hack/db/fill-over-quota.sh" 2> "$OUT/over-quota.err" | tee "$OUT/over-quota.txt" | tail -1) &&
  case "$over" in "over quota: "*) true ;; *) false ;; esac; then
  over=${over#over quota: }
  verdict "over@ over quota" ok "${over% (+*}"
else
  verdict "over@ over quota" fail "$(tr '\r\n' '  ' < "$OUT/over-quota.err" | cut -c1-400)"
fi

# welcome_fresh makes welcome-new@<domain> a user with no mailbox yet: its
# row, its home (and with it the METADATA entry the welcome is kept in) and
# its auth cache entries gone, then the row again as a copy of $1's, with the
# same password. welcome_gone removes it once more.
welcome_gone() {
  local u="welcome-new@${1#*@}" pod
  welcome_flush "$u"
  db_sql "DELETE FROM mailbox WHERE username='$u'" > /dev/null
  for pod in $(kube get pods -l app.kubernetes.io/component=backend -o name | cut -d/ -f2); do
    kube exec "$pod" -c yarilo-imap -- rm -rf "$(domain_dir "${1#*@}")/$u" || return 1
  done
}
welcome_fresh() {
  local d="${1#*@}"
  welcome_gone "$1" || return 1
  db_sql "INSERT INTO mailbox (username, password, mbtype, home, maildir, quota_bytes, local_part, domain, active, mpath)
    SELECT 'welcome-new@$d', password, mbtype, home, maildir, quota_bytes, 'welcome-new', domain, 1, '$d/welcome-new@$d'
    FROM mailbox WHERE username='$1'" > /dev/null
}
db_sql() {
  kubectl -n "${DB_NS:-db}" --request-timeout=60s exec mysql-0 -- sh -c "mysql -uroot -p\"\$MYSQL_ROOT_PASSWORD\" yarilo -N -B -e \"$1\"" 2> >(sed '/Using a password/d' >&2)
}
# welcome_flush drops the user's entries in a redis auth cache: one an earlier
# run left would answer for the new row. Nothing to do with the cache in memory.
welcome_flush() {
  local prefix p role
  prefix=$(helm -n "$NS" get values yarilo -a -o json 2>/dev/null |
    awk 'match($0, /"cache":\{[^}]*"driver":"redis"[^}]*\}/) { c = substr($0, RSTART, RLENGTH); if (match(c, /"key_prefix":"[^"]*"/)) print substr(c, RSTART + 14, RLENGTH - 15) }')
  [ -n "$prefix" ] || return 0
  for p in $(kubectl -n "${YARILO_REDIS_NS:-redis}" get pods -o name | cut -d/ -f2); do
    role=$(kubectl -n "${YARILO_REDIS_NS:-redis}" exec "$p" -c valkey -- sh -c 'REDISCLI_AUTH=$VALKEY_PROBE_PASSWORD valkey-cli --no-auth-warning ROLE' 2>/dev/null) || continue
    [ "$(sed -n 1p <<< "$role")" = master ] || continue
    kubectl -n "${YARILO_REDIS_NS:-redis}" exec "$p" -c valkey -- sh -c "REDISCLI_AUTH=\$VALKEY_PROBE_PASSWORD valkey-cli --no-auth-warning EVAL \"for _, k in ipairs(redis.call('KEYS', ARGV[1])) do redis.call('DEL', k) end; return redis.call('ZREM', ARGV[2], ARGV[3])\" 0 '${prefix}*$1' '${prefix}users' '$1'" > /dev/null
  done
}

echo "== smoketest"
for user in u1@$MDBOX_DOMAIN u51@$MAILDIR_DOMAIN u101@$SDBOX_DOMAIN; do
  if ! welcome_fresh "$user" 2> "$OUT/welcome-fresh-$user.err"; then
    verdict "smoketest $user" fail "no new welcome user: $(tr '\n' ' ' < "$OUT/welcome-fresh-$user.err" | cut -c1-300)"
    continue
  fi
  dir=$(mktemp -d)
  cp "$REPO/hack/smoketest/run.sh" "$dir/"
  sed "s/u1@d00001\.test/$user/g; s/welcome-new@d00001\.test/welcome-new@${user#*@}/g" "$REPO/hack/smoketest/job.yaml" > "$dir/job.yaml"
  NAMESPACE="$NS" bash "$dir/run.sh" "$TAG" > "$OUT/smoke-$user.log" 2>&1 || true
  judged=$(smoke_judge "$OUT/smoke-$user.log")
  case "$judged" in
    ok*) verdict "smoketest $user" ok "${judged#ok }" ;;
    *) verdict "smoketest $user" fail "${judged#fail }; $(grep '"smoke: FAIL"' "$OUT/smoke-$user.log" | head -3 | cut -c1-200 | tr '\n' ' ')" ;;
  esac
  welcome_gone "$user" 2>> "$OUT/welcome-fresh-$user.err" || verdict "welcome user removed after $user" fail "$(tr '\n' ' ' < "$OUT/welcome-fresh-$user.err" | cut -c1-300)"
done

for spec in u51@$MAILDIR_DOMAIN:maildir u101@$SDBOX_DOMAIN:sdbox; do
  user=${spec%%:*}
  disk=$(disk_messages "$user" "${spec##*:}")
  index=$(index_messages "$user")
  [ -n "$disk" ] && [ "$disk" = "$index" ] && verdict "disk = index $user" ok "$disk" || verdict "disk = index $user" fail "disk=${disk:-?} index=${index:-?}"
done

echo "== mail between mailboxes"
# Own passwords and the master login, SMTP and JMAP; the relay must see the
# real sender each time, never the master user it logs in as (#2273).
MAIL_HOST=$(kube get cm yarilo -o jsonpath='{.data.yarilo\.yaml}' | sed -n 's/.*jmap_base_url: *"https:\/\/\([^"/]*\)".*/\1/p' || true)
MASTER_USER=$(kube get cm yarilo -o jsonpath='{.data.yarilo\.yaml}' | sed -n 's/.*submission_relay_master_user: *"\([^"]*\)".*/\1/p' || true)
MASTER_PW=$(kube get secret yarilo-submission-relay -o jsonpath='{.data.password}' | base64 -d || true)
SUBMISSION_IP=$(svc_addr yarilo-submission-login)
JMAP_IP=$(svc_addr yarilo-jmap-login)
mkdir -p "$OUT/cross"
CROSS_OK=0 CROSS_BAD="" CROSS_SENT=""
CROSS_START=$(date -u +%FT%TZ)
if [ -z "$MAIL_HOST" ] || [ -z "$MASTER_USER" ] || [ -z "$MASTER_PW" ] || [ -z "$SUBMISSION_IP" ] || [ -z "$JMAP_IP" ]; then
  verdict "mail between mailboxes reaches the relay as its sender" fail "host '$MAIL_HOST', master user '$MASTER_USER', master password $([ -n "$MASTER_PW" ] && echo set || echo missing), submission '$SUBMISSION_IP' (yarilo-submission-login), jmap '$JMAP_IP' (yarilo-jmap-login)"
else
  for spec in u1@$MDBOX_DOMAIN:u51@$MAILDIR_DOMAIN:u101@$SDBOX_DOMAIN u51@$MAILDIR_DOMAIN:u101@$SDBOX_DOMAIN:u1@$MDBOX_DOMAIN u101@$SDBOX_DOMAIN:u1@$MDBOX_DOMAIN:u51@$MAILDIR_DOMAIN; do
    IFS=: read -r from to bcc <<< "$spec"
    cross_check "own password" smtp "$from" "$PASSWORD" "$from" "$to" ""
    cross_check "own password" jmap "$from" "$PASSWORD" "$from" "$to" "$bcc"
  done
  cross_check "as $MASTER_USER" smtp "u1@$MDBOX_DOMAIN*$MASTER_USER" "$MASTER_PW" u1@$MDBOX_DOMAIN u51@$MAILDIR_DOMAIN ""
  cross_check "as $MASTER_USER" jmap "u1@$MDBOX_DOMAIN*$MASTER_USER" "$MASTER_PW" u1@$MDBOX_DOMAIN u51@$MAILDIR_DOMAIN u101@$SDBOX_DOMAIN
  sleep 5
  kubectl -n "$RELAY_NS" --request-timeout=60s logs -l "$RELAY_SELECTOR" --since-time="$CROSS_START" --tail=-1 2>/dev/null |
    grep -a 'sasl_username=' > "$OUT/lines/relay-sasl.txt" || true
  seen=$(grep -ao 'sasl_username=[^ ,]*' "$OUT/lines/relay-sasl.txt" | sed 's/^sasl_username=//' | sort | uniq -c | awk '{ print $2 "x" $1 }' | tr '\n' ' ')
  want=$(printf '%s\n' $CROSS_SENT | sort | uniq -c | awk '{ print $2 "x" $1 }' | tr '\n' ' ')
  [ "$seen" = "$want" ] || CROSS_BAD+="relay saw sasl_username '${seen:-none}', want '$want' (lines/relay-sasl.txt); "
  [ -z "$CROSS_BAD" ] && [ "$CROSS_OK" = 8 ] &&
    verdict "mail between mailboxes reaches the relay as its sender" ok "8 sent and delivered, Bcc removed; relay saw $seen" ||
    verdict "mail between mailboxes reaches the relay as its sender" fail "${CROSS_BAD:-only $CROSS_OK of 8 sent}"
fi
unset MASTER_PW

if ! kubectl -n "$RELAY_NS" --request-timeout=60s get deploy relay-fwd-out >/dev/null 2>&1; then
  verdict "SRS domain is the forwarder's seal domain" skip "no relay-fwd-out in $RELAY_NS"
else
  # relay-fwd-out's own SRS domain: the one its srs-milter rewrites into and
  # it is the MX of.
  srs=$(kubectl -n "$RELAY_NS" --request-timeout=60s get deploy relay-fwd-out \
    -o jsonpath='{.spec.template.spec.containers[0].env[?(@.name=="SRS_DOMAIN")].value}' 2>/dev/null || true)
  seal=$(kubectl -n "$RELAY_NS" --request-timeout=60s get deploy arc-milter \
    -o jsonpath='{.spec.template.spec.containers[0].env[?(@.name=="SEAL_DOMAIN")].value}' 2>/dev/null || true)
  judged=$(srs_judge "$srs" "$seal")
  case "$judged" in
    ok*) verdict "SRS domain is the forwarder's seal domain" ok "${judged#ok }" ;;
    *) verdict "SRS domain is the forwarder's seal domain" fail "${judged#fail }" ;;
  esac
fi

echo "== policyd limits"
# The send limit of u41 at relay-mta, the receive limit of u40 at relay-mx, a
# message to limit40 counted on u40, and reset (docs-internal#559); each row
# starts with its counter reset.
MX_PROBE_IMAGE="${MX_PROBE_IMAGE:-alpine:3.25}"
# How long mx_probe waits for its pod to end; the letter itself takes seconds.
MX_PROBE_WAIT="${MX_PROBE_WAIT:-120}"
PD_SEND_USER=u41@d00001.test PD_RCV_USER=u40@d00001.test PD_ALIAS=limit40@d00001.test PD_TO=u2@d00001.test
mkdir -p "$OUT/policyd"
pd_marker() { echo "xpd-$1-$(date +%s%N | sha256sum | cut -c1-8)"; }

pd_bad=""
if ! pd reset --user "$PD_SEND_USER" --send > "$OUT/policyd/reset-send.txt" 2>&1; then
  pd_bad="reset of $PD_SEND_USER: $(tr '\n' ' ' < "$OUT/policyd/reset-send.txt" | cut -c1-200)"
else
  for i in 1 2 3; do
    m=$(pd_marker "send-$i")
    if ! pd_submit "$PD_SEND_USER" "$PD_TO" "$m"; then
      pd_bad+="send $i of 3 refused: $(submit_refusal "$OUT/policyd/$m.smtp"); "
    elif ! delivered "$PD_TO" "$m" > /dev/null; then
      pd_bad+="send $i did not reach $PD_TO in 60 s; "
    fi
  done
  m=$(pd_marker send-4)
  if pd_submit "$PD_SEND_USER" "$PD_TO" "$m"; then
    pd_bad+="the 4th send was accepted ($m); "
    delivered "$PD_TO" "$m" > /dev/null || true
  fi
  pd_refused=$(submit_refusal "$OUT/policyd/$m.smtp")
  case "$pd_refused" in 450\ 4.7.1*) ;; *) pd_bad+="the 4th send got '${pd_refused:-no refusal}', want 450 4.7.1; " ;; esac
fi
[ -z "$pd_bad" ] && verdict "policyd: a send over the limit of $PD_SEND_USER is refused" ok "3 sent, the 4th: $pd_refused" ||
  verdict "policyd: a send over the limit of $PD_SEND_USER is refused" fail "$pd_bad"

pd_bad="" pd_folder=""
if ! pd reset --user "$PD_RCV_USER" --receive > "$OUT/policyd/reset-receive.txt" 2>&1; then
  pd_bad="reset of $PD_RCV_USER: $(tr '\n' ' ' < "$OUT/policyd/reset-receive.txt" | cut -c1-200)"
else
  before=$(pd status --user "$PD_RCV_USER" -O json | pd_used receive || echo ?)
  m=$(pd_marker alias)
  mx_probe "$PD_ALIAS" "$m" "$OUT/policyd/$m.smtp"
  reply=$(rcpt_reply "$OUT/policyd/$m.smtp")
  after=$(pd status --user "$PD_RCV_USER" -O json | pd_used receive || echo ?)
  case "$reply" in 250\ *) pd_folder=$(pd_landed "$PD_RCV_USER" "$m") || pd_bad+="the message to $PD_ALIAS did not reach $PD_RCV_USER in 60 s; " ;;
    *) pd_bad+="RCPT $PD_ALIAS answered '$reply'; " ;; esac
  [ "$before" != "?" ] && [ "$after" = $((before + 1)) ] || pd_bad+="$PD_RCV_USER receive used $before before, $after after; "
fi
[ -z "$pd_bad" ] && verdict "policyd: a message to $PD_ALIAS counts on $PD_RCV_USER" ok "receive used $before -> $after, the letter in ${pd_folder:-?}" ||
  verdict "policyd: a message to $PD_ALIAS counts on $PD_RCV_USER" fail "$pd_bad"

pd_bad=""
if ! pd reset --user "$PD_RCV_USER" --receive >> "$OUT/policyd/reset-receive.txt" 2>&1; then
  pd_bad="reset of $PD_RCV_USER: $(tail -3 "$OUT/policyd/reset-receive.txt" | tr '\n' ' ' | cut -c1-200)"
else
  for i in 1 2 3; do
    m=$(pd_marker "receive-$i")
    mx_probe "$PD_RCV_USER" "$m" "$OUT/policyd/$m.smtp"
    reply=$(rcpt_reply "$OUT/policyd/$m.smtp")
    case "$reply" in 250\ *) pd_landed "$PD_RCV_USER" "$m" > /dev/null || pd_bad+="receive $i did not reach $PD_RCV_USER in 60 s; " ;;
      *) pd_bad+="receive $i of 3: RCPT answered '$reply'; " ;; esac
  done
  m=$(pd_marker receive-4)
  mx_probe "$PD_RCV_USER" "$m" "$OUT/policyd/$m.smtp"
  pd_refused=$(rcpt_reply "$OUT/policyd/$m.smtp")
  case "$pd_refused" in 450\ 4.7.1*) ;;
    250\ *) pd_bad+="the 4th receive was accepted ($m); "; pd_landed "$PD_RCV_USER" "$m" > /dev/null || true ;;
    *) pd_bad+="the 4th receive got '$pd_refused', want 450 4.7.1; " ;; esac
fi
[ -z "$pd_bad" ] && verdict "policyd: a receive over the limit of $PD_RCV_USER at relay-mx is refused" ok "3 received, the 4th: $pd_refused" ||
  verdict "policyd: a receive over the limit of $PD_RCV_USER at relay-mx is refused" fail "$pd_bad"

pd_bad=""
pd reset --user "$PD_SEND_USER" --send >> "$OUT/policyd/reset-send.txt" 2>&1 || pd_bad+="reset of $PD_SEND_USER failed; "
m=$(pd_marker send-after-reset)
if pd_submit "$PD_SEND_USER" "$PD_TO" "$m"; then
  delivered "$PD_TO" "$m" > /dev/null || pd_bad+="the send after reset did not reach $PD_TO in 60 s; "
else
  pd_bad+="the send after reset got '$(submit_refusal "$OUT/policyd/$m.smtp")'; "
fi
pd reset --user "$PD_RCV_USER" --receive >> "$OUT/policyd/reset-receive.txt" 2>&1 || pd_bad+="reset of $PD_RCV_USER failed; "
m=$(pd_marker receive-after-reset)
mx_probe "$PD_RCV_USER" "$m" "$OUT/policyd/$m.smtp"
reply=$(rcpt_reply "$OUT/policyd/$m.smtp")
case "$reply" in 250\ *) pd_landed "$PD_RCV_USER" "$m" > /dev/null || pd_bad+="the receive after reset did not reach $PD_RCV_USER in 60 s; " ;;
  *) pd_bad+="the receive after reset: RCPT answered '$reply'; " ;; esac
[ -z "$pd_bad" ] && verdict "policyd: reset frees the mailbox" ok "$PD_SEND_USER sends and $PD_RCV_USER receives again" ||
  verdict "policyd: reset frees the mailbox" fail "$pd_bad"

echo "== spam into Junk"
# The stand's spam-junk global script runs before every user's: a message the
# relay marked X-Spam: Yes is filed into Junk, a clean one stays in INBOX.
SPAM_USER="${SPAM_USER:-u2@d00001.test}"
# One token each, neither a prefix of the other: SEARCH is answered by fts,
# which splits on "-" and matches prefixes, so "x-spam" and "x-clean" would
# find each other.
SPAM_SUBJ="spamjunk$(date +%s)s" CLEAN_SUBJ="spamjunk$(date +%s)c"
lmtp_deliver() { # <extra header lines> <subject>
  YARILO_NS="$NS" stand_session yarilo-backend-0 yarilo-imap yarilo-lmtp-login 24 60 \
    "LHLO accept.invalid\r\nMAIL FROM:<accept@test.invalid>\r\nRCPT TO:<$SPAM_USER>\r\nDATA\r\n$1Subject: $2\r\n\r\nx\r\n.\r\nQUIT\r\n" '^221 ' |
    tr -d '\r' | grep -c '^250 2\.0\.0' || true
}
# in_folder prints how many messages in folder carry subject; it reads only.
in_folder() { # <folder> <subject>
  imap_session "a LOGIN $SPAM_USER $PASSWORD\r\nb EXAMINE $1\r\nc UID SEARCH RETURN (COUNT) HEADER SUBJECT $2\r\ng LOGOUT\r\n" |
    sed -n 's/^\* ESEARCH (TAG "c") UID COUNT \([0-9]*\).*/\1/p' | head -1
}
# drop_subject expunges every message in folder that carries subject.
drop_subject() { # <folder> <subject>
  imap_session "a LOGIN $SPAM_USER $PASSWORD\r\nb SELECT $1\r\nc UID SEARCH RETURN (SAVE ALL) HEADER SUBJECT $2\r\ne UID STORE \$ +FLAGS.SILENT (\\\\Deleted)\r\nf UID EXPUNGE \$\r\ng LOGOUT\r\n" > /dev/null
}
spam_ok=$(lmtp_deliver 'X-Spam: Yes\r\n' "$SPAM_SUBJ")
clean_ok=$(lmtp_deliver '' "$CLEAN_SUBJ")
# The index may trail the delivery: wait for both positives, as delivered does,
# and only then read the two negatives.
waited=0
while :; do
  spam_junk=$(in_folder Junk "$SPAM_SUBJ"); clean_inbox=$(in_folder INBOX "$CLEAN_SUBJ")
  { [ "${spam_junk:-0}" -ge 1 ] && [ "${clean_inbox:-0}" -ge 1 ]; } && break
  [ "$waited" -ge 60 ] && break
  sleep 3; waited=$((waited + 3))
done
spam_inbox=$(in_folder INBOX "$SPAM_SUBJ"); clean_junk=$(in_folder Junk "$CLEAN_SUBJ")
for f in INBOX Junk; do drop_subject "$f" "$SPAM_SUBJ"; drop_subject "$f" "$CLEAN_SUBJ"; done
if [ "$spam_ok" = 1 ] && [ "$clean_ok" = 1 ] && [ "${spam_junk:-0}" = 1 ] && [ "${spam_inbox:-0}" = 0 ] &&
  [ "${clean_inbox:-0}" = 1 ] && [ "${clean_junk:-0}" = 0 ]; then
  verdict "spam into Junk, clean mail into INBOX" ok "$SPAM_USER: X-Spam: Yes in Junk, unmarked in INBOX (after ${waited}s)"
else
  verdict "spam into Junk, clean mail into INBOX" fail "$SPAM_USER: delivered spam=$spam_ok clean=$clean_ok; after ${waited}s spam Junk=${spam_junk:-?} INBOX=${spam_inbox:-?}; clean INBOX=${clean_inbox:-?} Junk=${clean_junk:-?}"
fi

echo "== imaptest, one type at a time"
for spec in $MDBOX_DOMAIN:3-20 $MAILDIR_DOMAIN:53-70 $SDBOX_DOMAIN:103-120; do
  dom=${spec%%:*}
  kube delete job imaptest --ignore-not-found > /dev/null
  sed -e "s/u%d@d00001\.test/u%d@$dom/" -e "s/users=1-20/users=${spec##*:}/" "$REPO/hack/imaptest/job.yaml" | kube apply -f - > /dev/null
  kube wait --for=condition=complete --timeout=300s job/imaptest > /dev/null 2>&1 || true
  kube logs job/imaptest -c imaptest 2>&1 | bash "$REPO/hack/stand/mask-login.sh" > "$OUT/imaptest-$dom.log" || true
  errors=$(grep -ac '^Error' "$OUT/imaptest-$dom.log" || true)
  stalls=$(grep -ac 'stalled' "$OUT/imaptest-$dom.log" || true)
  logins=$(tail -1 "$OUT/imaptest-$dom.log" | awk '{print $1}')
  [ "$errors" = 0 ] && [ "$stalls" = 0 ] && [ -n "$logins" ] &&
    verdict "imaptest $dom" ok "logins=$logins" ||
    verdict "imaptest $dom" fail "errors=$errors stalled=$stalls logins=${logins:-?}"
done
kube delete job imaptest --ignore-not-found > /dev/null

echo "== JMAP load, one type at a time"
# jmap_manifest renders the stand's JMAP job for one store's accounts: the mix,
# the fill as -msgs, and the public mail host the session names mapped to the
# JMAP login service, as the curl checks reach it with --resolve.
jmap_manifest() {
  local dom="$1" from="$2" to="$3"
  sed -e "/- -max-errors-in-row=/d" \
      -e "s|- -users=.*|- -users=u${from}@${dom}:$((to - from + 1))|" \
      -e "s|- -concurrency=.*|- -concurrency=$JMAP_CLIENTS|" \
      -e "s|- -duration=.*|- -duration=${JMAP_DURATION}s|" \
      -e "s|- -interval=.*|- -interval=0\n        - -json\n        - -profile=$JMAP_MIX\n        - -msgs=$JMAP_FILL\n        - -max-errors-in-row=$JMAP_MAX_ERRORS_IN_ROW|" \
      -e "s|^      restartPolicy: Never|      restartPolicy: Never\n      hostAliases:\n      - ip: \"$JMAP_IP\"\n        hostnames: [\"$MAIL_HOST\"]|" \
      "$REPO/hack/loadtest/jmap-job.yaml"
}
# jmap_ops prints "<operation>=<count>" for every row of a summary, one line.
jmap_ops() {
  awk '/^  "commands": \{/ { in_cmds = 1; next }
       in_cmds && /^  \}/ { in_cmds = 0 }
       in_cmds && /^    "[^"]*": \{/ { op = $0; sub(/^    "/, "", op); sub(/": \{.*/, "", op) }
       in_cmds && /^      "count": / { n = $2; sub(/,$/, "", n); printf "%s%s=%s", sep, op, n; sep = " " }' "$1"
}
# jmap_floor reads the sum of "<operation>=<count>" pairs and says ok or low
# against the store's baseline: "ok|low total=T baseline=B floor=F", or
# "nobase" when JMAP_BASELINE names no number for the store.
jmap_floor() {
  local dom="$1" ops="$2"
  awk -v dom="$dom" -v ops="$ops" -v base="$JMAP_BASELINE" -v share="$JMAP_MIN_SHARE" 'BEGIN {
    n = split(ops, p, " "); t = 0
    for (i = 1; i <= n; i++) { c = p[i]; sub(/.*=/, "", c); t += c }
    m = split(base, b, " "); want = ""
    for (i = 1; i <= m; i++) if (index(b[i], dom "=") == 1) { want = substr(b[i], length(dom) + 2) }
    if (want !~ /^[0-9]+$/) { print "nobase total=" t; exit }
    floor = int(want * share / 100 + 0.5)
    printf "%s total=%d baseline=%d floor=%d\n", (t >= floor ? "ok" : "low"), t, want, floor
  }'
}
# jmap_row decides a store's JMAP row from the job's result, its errors and
# run time, and its operations: "ok <text>" or "fail <text>".
jmap_row() {
  local dom="$1" result="$2" errors="$3" ran="$4" ops="$5" floor
  floor=$(jmap_floor "$dom" "$ops")
  if [ "$result" = succeeded ] && [ "$errors" = 0 ] && [ -n "$ran" ] && [ "${floor%% *}" = ok ] &&
     awk -v r="$ran" -v d="$JMAP_DURATION" 'BEGIN { exit !(r >= d) }'; then
    echo "ok ${floor#ok }; ran ${ran}s, 0 errors; $ops"
  else
    echo "fail $floor; job $result, ran ${ran:-?}s of ${JMAP_DURATION}s, errors ${errors:-?}; $ops"
  fi
}
for spec in $JMAP_RANGES; do
  IFS=: read -r dom from to <<< "$spec"
  name="JMAP load $dom"
  if [ -z "$MAIL_HOST" ] || [ -z "$JMAP_IP" ]; then
    verdict "$name" fail "mail host '$MAIL_HOST' or JMAP address '$JMAP_IP' of yarilo-jmap-login not read"; continue
  fi
  fill_ranges "$spec" "$JMAP_FILL" "$OUT/fill-jmap.txt"
  jmap_manifest "$dom" "$from" "$to" > "$OUT/jmap-$dom.yaml"
  # A line the job file no longer carries leaves its flag out unnoticed.
  for want in "-users=u${from}@${dom}:" "-concurrency=$JMAP_CLIENTS" "-duration=${JMAP_DURATION}s" \
              "-profile=$JMAP_MIX" "-msgs=$JMAP_FILL" "-max-errors-in-row=$JMAP_MAX_ERRORS_IN_ROW" "hostnames: [\"$MAIL_HOST\"]"; do
    grep -qF -- "$want" "$OUT/jmap-$dom.yaml" || { verdict "$name" fail "'$want' not in the rendered job: hack/loadtest/jmap-job.yaml changed shape"; continue 2; }
  done
  kube delete job yarilo-loadtest-jmap --ignore-not-found --wait=true > /dev/null
  kube apply -f "$OUT/jmap-$dom.yaml" > /dev/null
  start=$(date -u +%FT%TZ)
  deadline=$(( $(date +%s) + JMAP_DURATION + JMAP_JOB_GRACE ))
  result=hung
  while [ "$(date +%s)" -lt "$deadline" ]; do
    [ "$(kube get job yarilo-loadtest-jmap -o jsonpath='{.status.succeeded}' 2>/dev/null)" = 1 ] && { result=succeeded; break; }
    [ "$(kube get job yarilo-loadtest-jmap -o jsonpath='{.status.failed}' 2>/dev/null)" = 1 ] && { result=failed; break; }
    sleep 5
  done
  kube logs job/yarilo-loadtest-jmap 2>&1 | bash "$REPO/hack/stand/mask-login.sh" > "$OUT/jmap-$dom.log" || true
  echo "$dom start $start end $(date -u +%FT%TZ) job=$result" >> "$OUT/jmap-times.txt"
  ran=$(sed -n 's/^  "durationSeconds": \([0-9.]*\),$/\1/p' "$OUT/jmap-$dom.log" | tail -1)
  errors=$(sed -n 's/^  "errors": \([0-9]*\),$/\1/p' "$OUT/jmap-$dom.log" | tail -1)
  ops=$(jmap_ops "$OUT/jmap-$dom.log")
  row=$(jmap_row "$dom" "$result" "$errors" "$ran" "$ops")
  if [ "${row%% *}" = ok ]; then
    verdict "$name" ok "${row#ok }"
  else
    verdict "$name" fail "${row#fail }; $({ grep -m3 '"firstError"' "$OUT/jmap-$dom.log" || true; } | tr -s ' \n' ' ' | cut -c1-300)"
  fi
done
kube delete job yarilo-loadtest-jmap --ignore-not-found > /dev/null

echo "== smoketest rows run after the load"
# The warden unblock row fails a login on purpose: here, after imaptest and the
# JMAP load, its penalty cannot slow them, and the row clears it either way.
dir=$(mktemp -d)
cp "$REPO/hack/smoketest/run.sh" "$dir/"
sed 's|^        - -backend-api-ca=/tls/ca.crt$|&\n        - -only=warden\n        - -warden-unblock|' "$REPO/hack/smoketest/job.yaml" > "$dir/job.yaml"
if grep -q -- '^        - -warden-unblock$' "$dir/job.yaml"; then
  NAMESPACE="$NS" bash "$dir/run.sh" "$TAG" > "$OUT/smoke-later.log" 2>&1 || true
  judged=$(smoke_later_judge "$OUT/smoke-later.log")
  case "$judged" in
    ok*) verdict "smoketest rows run after the load" ok "${judged#ok }" ;;
    *) verdict "smoketest rows run after the load" fail "${judged#fail }; $(grep '"smoke: FAIL"' "$OUT/smoke-later.log" | head -3 | cut -c1-300 | tr '\n' ' ')" ;;
  esac
else
  verdict "smoketest rows run after the load" fail "hack/smoketest/job.yaml no longer carries the -backend-api-ca line the flags go after"
fi

echo "== aged mailboxes after an open"
for spec in "${SDBOX_AGED:-}:sdbox" "${MAILDIR_AGED:-}:maildir"; do
  read -r type what rest <<< "$(aged_target "$spec")"
  if [ "$what" = fail ]; then
    verdict "aged $type mailbox survives an open" fail "the aged account was not made: $rest"
    continue
  fi
  user=$rest
  # Counted right before the open: the smoketest appends to these accounts.
  before=$(disk_messages "$user" "$type")
  imap_session "a LOGIN $user $PASSWORD\r\nb SELECT INBOX\r\nc LOGOUT\r\n" > /dev/null
  sleep 3
  after=$(disk_messages "$user" "$type")
  [ "$after" = "$before" ] && verdict "aged $type mailbox survives an open" ok "$user $after files" ||
    verdict "aged $type mailbox survives an open" fail "$user before=$before after=$after"
done

# A passdb nologin blocks the login with exactly a wrong password's answer and
# keeps the account; the seed sets it on this account only (#2229).
NOLOGIN_USER="${NOLOGIN_USER:-nologin@d00001.test}"
right=$(imap_session "a LOGIN $NOLOGIN_USER $PASSWORD\r\nb LOGOUT\r\n" | grep '^a ' || true)
wrong=$(imap_session "a LOGIN $NOLOGIN_USER wrong-$PASSWORD\r\nb LOGOUT\r\n" | grep '^a ' || true)
case "$right" in
  "a NO "*) [ "$right" = "$wrong" ] && verdict "passdb nologin refused as a wrong password" ok "$NOLOGIN_USER: $right" ||
    verdict "passdb nologin refused as a wrong password" fail "right password '$right', wrong one '$wrong'" ;;
  *) verdict "passdb nologin refused as a wrong password" fail "$NOLOGIN_USER with its password answered '${right:-nothing}'" ;;
esac

# The per-protocol rule (#2227): IMAP off in the password query, delivery off in
# the user query, one probe each; README, acceptance.
RULE_IMAP_USER="${RULE_IMAP_USER:-ruleimap@d00001.test}"
RULE_LMTP_USER="${RULE_LMTP_USER:-rulelmtp@d00001.test}"
right=$(imap_session "a LOGIN $RULE_IMAP_USER $PASSWORD\r\nb LOGOUT\r\n" | grep '^a ' || true)
wrong=$(imap_session "a LOGIN $RULE_IMAP_USER wrong-$PASSWORD\r\nb LOGOUT\r\n" | grep '^a ' || true)
pop=$(YARILO_NS="$NS" stand_session yarilo-backend-0 yarilo-imap yarilo-pop3-login 110 60 "USER $RULE_IMAP_USER\r\nPASS $PASSWORD\r\nQUIT\r\n" '^\+OK (yarilo signing off|Goodbye)' | tr -d '\r' | sed -n 3p)
case "$right|$pop" in
  "a NO "*"|+OK"*) [ "$right" = "$wrong" ] && verdict "protocol rule: IMAP refused as a wrong password, POP3 in" ok "$RULE_IMAP_USER: imap '$right', pop3 '$pop'" ||
    verdict "protocol rule: IMAP refused as a wrong password, POP3 in" fail "right password '$right', wrong one '$wrong'" ;;
  *) verdict "protocol rule: IMAP refused as a wrong password, POP3 in" fail "$RULE_IMAP_USER: imap '${right:-nothing}', pop3 '${pop:-nothing}'" ;;
esac
# Refused at RCPT as an unknown recipient, word for word: the login proxy asks
# userdb on behalf of lmtp. Both are refused, so there is no DATA: with no
# recipient its lines are read as commands, and the server closes on too many
# errors before the QUIT (docs-internal#442).
replies=$(YARILO_NS="$NS" stand_session yarilo-backend-0 yarilo-imap yarilo-lmtp-login 24 60 "LHLO accept.invalid\r\nMAIL FROM:<accept@test.invalid>\r\nRCPT TO:<$RULE_LMTP_USER>\r\nRCPT TO:<nosuch-accept@d00001.test>\r\nQUIT\r\n" '^221 ' | tr -d '\r' | grep -E '^5[0-9][0-9] ' || true)
ruled=$(echo "$replies" | sed -n 1p); unknown=$(echo "$replies" | sed -n 2p)
login=$(imap_session "a LOGIN $RULE_LMTP_USER $PASSWORD\r\nb LOGOUT\r\n" | grep '^a ' || true)
case "$ruled|$login" in
  "550 "*"|a OK"*) [ "${ruled/$RULE_LMTP_USER/X}" = "${unknown/nosuch-accept@d00001.test/X}" ] &&
    verdict "protocol rule: delivery refused as an unknown recipient" ok "$ruled; unknown '$unknown'; imap '$login'" ||
    verdict "protocol rule: delivery refused as an unknown recipient" fail "rule '$ruled', unknown '$unknown'" ;;
  *) verdict "protocol rule: delivery refused as an unknown recipient" fail "$RULE_LMTP_USER: delivery '${ruled:-nothing}', imap '${login:-nothing}'" ;;
esac

uid_pairs | sort > "$OUT/uid-pairs-after.txt"
new_pairs=$(comm -13 "$OUT/uid-pairs-before.txt" "$OUT/uid-pairs-after.txt" | tee "$OUT/lines/uid-pairs-new.txt" | wc -l | tr -d ' ')
[ "$new_pairs" = 0 ] && verdict "no new vanished-and-present uid" ok "0" || verdict "no new vanished-and-present uid" fail "$new_pairs (lines/uid-pairs-new.txt)"

echo "== explicit domain rebalance"
# A pod still terminating after the rollout is listed but refuses exec.
DIRECTORS=$(kube get pods -l app.kubernetes.io/component=director -o go-template='{{range .items}}{{if not .metadata.deletionTimestamp}}{{.metadata.name}}{{"\n"}}{{end}}{{end}}' | tr '\n' ' ' || true)
DIRECTOR=${DIRECTORS%% *}
UP=$(kube exec "$DIRECTOR" -- yarctl director backends list 2>/dev/null | awk '$0 ~ /[[:space:]]up[[:space:]]/ {print $1}' | sort || true)
: > "$OUT/rebalance.txt"
if [ -z "$DIRECTOR" ] || [ "$(echo "$UP" | grep -c .)" -lt 2 ]; then
  verdict "explicit domain rebalance" fail "need a director and two up backends: directors='$DIRECTORS' up='$(echo $UP)'"
else
  # The move names its source in the reply; a no-op means the domain already
  # sits on the backend asked for, so the other one is the move.
  first=$(echo "$UP" | sed -n 1p); second=$(echo "$UP" | sed -n 2p)
  reply=$(move_domain $MDBOX_DOMAIN "$second")
  case "$reply" in *" false") reply=$(move_domain $MDBOX_DOMAIN "$first") ;; esac
  echo "move: $reply" >> "$OUT/rebalance.txt"
  set -- $reply
  if [ "${3:-}" != true ]; then
    verdict "explicit domain rebalance" fail "$MDBOX_DOMAIN did not move: $reply"
  else
    login_lands "explicit domain rebalance" u1@$MDBOX_DOMAIN "$2"
    back=$(move_domain $MDBOX_DOMAIN "$1")
    echo "back: $back" >> "$OUT/rebalance.txt"
    login_lands "domain moved back" u1@$MDBOX_DOMAIN "$1"
  fi
fi

kill "$WATCHER" 2>/dev/null || true

echo "== list lock hold over the run"
lock_hold > "$OUT/lock-hold-end.txt"
hold_quantiles "$OUT/lock-hold-start.txt" "$OUT/lock-hold-end.txt" | tee "$OUT/lock-hold.txt"
# The list wait gives up at 10 s: every site's p99 must sit well under it.
over=$(awk '$4 == "+Inf" || ($4 != "-" && $4 + 0 >= 10) { print $1 "=" $4 "s" }' "$OUT/lock-hold.txt" | tr '\n' ' ')
if [ ! -s "$OUT/lock-hold.txt" ]; then
  verdict "list hold p99 under the 10 s wait" fail "no lock hold histogram read"
elif [ -n "$over" ]; then
  verdict "list hold p99 under the 10 s wait" fail "$over"
else
  verdict "list hold p99 under the 10 s wait" ok "$(awk '{ printf "%s n=%s p50<=%ss p99<=%ss; ", $1, $2, $3, $4 }' "$OUT/lock-hold.txt")"
fi

echo "== logs of every pod since $START"
pod_state > "$OUT/pods-end.txt"
for pod in $(kube get pods -o jsonpath='{range .items[*]}{.metadata.name}{"\n"}{end}'); do
  for c in $(kube get pod "$pod" -o jsonpath='{.spec.containers[*].name}'); do
    kube logs "$pod" -c "$c" --since-time="$START" 2>/dev/null | bash "$REPO/hack/stand/mask-login.sh" > "$OUT/logs/$pod.$c.log" || true
    kube logs "$pod" -c "$c" --previous 2>/dev/null | bash "$REPO/hack/stand/mask-login.sh" > "$OUT/logs/$pod.$c.previous.log" || rm -f "$OUT/logs/$pod.$c.previous.log"
  done
done

terminations > "$OUT/terminations.txt"
echo "== store at the end"
store_sizes | tee "$OUT/store-end.txt"
changed=$(diff "$OUT/pods-start.txt" "$OUT/pods-end.txt" | grep '^[<>]' || true)
[ -z "$changed" ] && verdict "no pod restarted or replaced" ok "$(wc -l < "$OUT/pods-end.txt" | tr -d ' ') pods" ||
  verdict "no pod restarted or replaced" fail "$(echo "$changed" | tr '\n' ' ' | cut -c1-300); $(tr '\n' ' ' < "$OUT/terminations.txt" | cut -c1-300)"

for spec in \
  "panic|panic: |fatal error: " \
  "stopped-naming|the list stopped naming this record" \
  "reconcile-unfinished|the reconcile did not finish" \
  "append-failed|handling APPEND command" \
  "list-rename|uidlist: rename" \
  "reactive-heal|reactive heal\"|corrupt message flagged" \
  "message-swept|removed a save that never got a name.*\"file\":\"u\\."; do
  name=${spec%%|*}
  n=$(count_lines "$name" "${spec#*|}")
  kicked=""
  if [ "$name" = append-failed ] && [ "$n" != 0 ]; then
    grep -ahE "domain moved, kicking its sessions" "$OUT"/logs/yarilo-director-*.log > "$OUT/lines/domain-kicks.txt" 2>/dev/null || true
    not_kicked "$OUT/lines/domain-kicks.txt" "$OUT/lines/$name.txt" > "$OUT/lines/$name-unkicked.txt"
    left=$(wc -l < "$OUT/lines/$name-unkicked.txt" | tr -d ' ')
    kicked=", $((n - left)) by a domain move left out (lines/domain-kicks.txt)"
    n=$left
  fi
  file=$name.txt
  [ -n "$kicked" ] && file=$name-unkicked.txt
  [ "$n" = 0 ] && verdict "no $name lines" ok "0$kicked" || verdict "no $name lines" fail "$n (lines/$file)$kicked"
done


# The directors on their own: #2187 was a director panic on a domain move.
n=0
for d in $DIRECTORS; do
  n=$((n + $(cat "$OUT"/logs/"$d".*.log 2>/dev/null | grep -acE "panic: |fatal error: " || true)))
done
[ "$n" = 0 ] && verdict "no director panic" ok "0 in $(echo $DIRECTORS | wc -w | tr -d ' ') directors" ||
  verdict "no director panic" fail "$n (lines/panic.txt)"

# Last: a run containerd restarted under measured a stand that was not there.
if stand_round_end > "$OUT/containerd.txt" 2>&1; then
  verdict "containerd not restarted during the run" ok "$(cat "$OUT/containerd-end.txt" | tr '\n' ' ')"
else
  verdict "containerd not restarted during the run" fail "$(cat "$OUT/containerd.txt")"
fi

# A run that wrote encrypted mail leaves the smoketest accounts in plaintext
# while its key is still mounted, so the next run, without it, reads them;
# the disk, not the server, says whether a sealed file is left.
if [ -n "${ACCEPT_VALUES:-}" ] && grep -qE '^[[:space:]]*write:[[:space:]]*"?age' $ACCEPT_VALUES; then
  if smoke_unseal > "$OUT/smoke-unseal.txt" 2>&1; then
    verdict "smoketest accounts left in plaintext" ok "sealed files on disk $(grep -E '^-- sealed|@' "$OUT/smoke-unseal.txt" | grep -v reencrypt | tr '\n' ' ')"
  else
    verdict "smoketest accounts left in plaintext" fail "$(tail -5 "$OUT/smoke-unseal.txt" | tr '\n' ' ')"
  fi
fi

# Last of the run: the metrics sampled over it. Two samples at least make a
# difference; fewer means the report has no metrics to show.
touch "$OUT/run-metrics.stop"
wait "$SAMPLER" 2>/dev/null || true
echo "== metrics"
run_metrics_summary "$METRICS" | tee "$OUT/run-metrics-summary.txt"
samples=$(run_metrics_samples "$METRICS")
if [ "$samples" -ge 2 ]; then
  verdict "lock and thread metrics sampled over the run" ok "$samples samples"
else
  verdict "lock and thread metrics sampled over the run" fail "$samples samples ($METRICS)"
fi

echo "== $(date -u +%FT%TZ) $FAILS failed, $SKIPS skipped" | tee -a "$OUT/verdict.txt"
# Explicit: a bare test as the last command would fire the ERR trap on a
# failed run and print a line that names no fault.
[ "$FAILS" = 0 ] || exit 1
exit 0
