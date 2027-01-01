#!/usr/bin/env bash
# Shared by the backend-restart scenarios survival-jmap.sh, survival-imap.sh,
# survival-pop3.sh and survival-managesieve.sh; sourced, after NS is set.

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

# pod_of names the pod holding a backend address, empty when none does.
pod_of() { kube get pods -o wide --no-headers | awk -v ip="${1%%:*}" '$6 == ip {print $1}' | head -1; }

# login_counters prints the series of one login component's metrics that match
# a pattern, each summed over its pods.
login_counters() {
  local p port
  for p in $(kube get pods -l app.kubernetes.io/component="$1" -o name | sed 's#pod/##'); do
    for port in $(kube get pod "$p" -o jsonpath='{range .spec.containers[*].ports[*]}{.containerPort}{"\n"}{end}' | grep -E '^80[0-9]{2}$' | sort -u); do
      kubectl --request-timeout=20s get --raw "/api/v1/namespaces/$NS/pods/$p:$port/proxy/metrics" 2>/dev/null |
        grep -E "$2" || true
    done
  done | awk '{ s[$1] += $2 } END { for (k in s) print k, s[k] }' | sort
}

# pod_counters prints the series of one component's metrics that match a
# pattern, per pod: "pod/series value", summed over the pod's ports. A space in
# a label value becomes "_", so the series stays one field.
pod_counters() {
  local p port
  for p in $(kube get pods -l app.kubernetes.io/component="$1" -o name | sed 's#pod/##'); do
    for port in $(kube get pod "$p" -o jsonpath='{range .spec.containers[*].ports[*]}{.containerPort}{"\n"}{end}' | grep -E '^80[0-9]{2}$' | sort -u); do
      kubectl --request-timeout=20s get --raw "/api/v1/namespaces/$NS/pods/$p:$port/proxy/metrics" 2>/dev/null |
        grep -E "$2" | sed "s#^#$p/#" || true
    done
  done | awk '{ v = $NF; k = substr($0, 1, length($0) - length(v) - 1); gsub(/ /, "_", k); s[k] += v }
    END { for (k in s) print k, s[k] }' | LC_ALL=C sort
}

# survival_reconciles counts the count-check reconciles of yarilo-fts in backend
# logs from $1 (UTC; empty for the whole logs), per pod, as count first last
# pod excess_1 excess_more max_excess; "none" when there are none (#3103).
survival_reconciles() {
  local from=$1; shift
  { cat "$@" 2>/dev/null || true; } |
    { grep -F '"msg":"fts: folder index holds documents of messages that are gone"' || true; } | awk '!seen[$0]++' |
    awk -v from="${from:0:19}" '
      function f(k) { if (match($0, "\"" k "\":[^,}]*")) { v = substr($0, RSTART + length(k) + 3, RLENGTH - length(k) - 3); gsub(/"/, "", v); return v }; return "" }
      {
        t = substr(f("time"), 1, 19); if (from != "" && t < from) next
        pod = $1; sub(/^\[pod\//, "", pod); sub(/\/.*/, "", pod)
        x = f("documents") - f("messages")
        if (!(pod in n) || t < fi[pod]) fi[pod] = t
        if (t > la[pod]) la[pod] = t
        n[pod]++; c++
        if (x == 1) one[pod]++; else more[pod]++
        if (x > mx[pod]) mx[pod] = x
      } END { for (p in n) print n[p], fi[p] "Z", la[p] "Z", p, one[p] + 0, more[p] + 0, mx[p]; if (!c) print "none" }' | sort -k4
}

# survival_reconcile_follow prints, for each count-check reconcile of yarilo-fts
# with an excess of one in backend logs, the nearest EXPUNGE notice yarilo-fts
# logged for the same user and folder, before or after it: time pod user folder
# ms kind, with ms signed (negative: the notice came first) and kind removed or
# deferred; "none none" when the logs have no such notice. The notice lines are
# Debug, so this reads a run with yarilo-fts at debug (#3103).
survival_reconcile_follow() {
  { cat "$@" 2>/dev/null || true; } |
    { grep -E '"msg":"fts: (folder index holds documents of messages that are gone|expunge document|expunge deferred to the folder.s next pass, the index is held)"' || true; } | awk '!seen[$0]++' |
    awk '
      function f(k) { if (match($0, "\"" k "\":[^,}]*")) { v = substr($0, RSTART + length(k) + 3, RLENGTH - length(k) - 3); gsub(/"/, "", v); return v }; return "" }
      function ms(t) { return ((substr(t, 1, 4) * 372 + substr(t, 6, 2) * 31 + substr(t, 9, 2)) * 86400 + substr(t, 12, 2) * 3600 + substr(t, 15, 2) * 60 + substr(t, 18, 6)) * 1000 }
      {
        t = f("time"); k = f("user") " " f("folder")
        pod = $1; sub(/^\[pod\//, "", pod); sub(/\/.*/, "", pod)
        if (index($0, "expunge deferred")) { n++; et[n] = ms(t); ek[n] = k; ekind[n] = "deferred"; next }
        if (index($0, "expunge document")) { if (f("ok") != "true") next; n++; et[n] = ms(t); ek[n] = k; ekind[n] = "removed"; next }
        if (f("documents") - f("messages") != 1) next
        r++; rt[r] = ms(t); rs[r] = t; rk[r] = k; rp[r] = pod
      } END {
        for (i = 1; i <= r; i++) {
          best = -1; bd = 0; bk = ""
          for (j = 1; j <= n; j++) {
            if (ek[j] != rk[i]) continue
            d = et[j] - rt[i]; a = d < 0 ? -d : d
            if (best < 0 || a < best) { best = a; bd = d; bk = ekind[j] }
          }
          if (best < 0) print rs[i], rp[i], rk[i], "none", "none"
          else print rs[i], rp[i], rk[i], sprintf("%d", bd < 0 ? bd - 0.5 : bd + 0.5), bk
        }
        if (!r) print "none"
      }' | sort
}

# survival_follow_summary sums the lines of survival_reconcile_follow by the
# distance to the nearest notice: count within_100ms within_1s within_10s
# farther none; "none" when there was no reconcile.
survival_follow_summary() {
  awk '$1 == "none" && NF == 1 { next }
    { c++ }
    $(NF - 1) == "none" { z++; next }
    { d = $(NF - 1); if (d < 0) d = -d
      if (d <= 100) a++; else if (d <= 1000) b++; else if (d <= 10000) e++; else g++ }
    END { if (!c) { print "none"; exit } print c, a + 0, b + 0, e + 0, g + 0, z + 0 }' "$1"
}

# survival_giving_up counts the searches that stopped waiting for the index in
# backend logs from the load start ($1, UTC), per reason with its first and last
# time; "none" when there are none.
survival_giving_up() {
  local from=$1; shift
  { cat "$@" 2>/dev/null || true; } | { grep -F '"search: fts catch-up giving up"' || true; } | awk '!seen[$0]++' |
    sed -n 's/.*"time":"\([^"]*\)".*"reason":"\([^"]*\)".*/\1 \2/p' |
    awk -v from="${from:0:19}" '{
      t = substr($1, 1, 19); if (t < from) next
      r = $0; sub(/^[^ ]* /, "", r)
      if (!(r in n) || t < f[r]) f[r] = t
      if (t > l[r]) l[r] = t
      n[r]++; c++
    } END { for (r in n) print n[r], f[r] "Z", l[r] "Z", r; if (!c) print "none" }' | sort -k4
}

# survival_move moves domain $2 off pod $3 to another live backend through
# director $1, and prints the address it moved to, or why it did not.
survival_move() {
  local to reply
  to=$(kube get pods -l app.kubernetes.io/component=backend -o wide --no-headers | awk -v p="$3" '$1 != p && $6 ~ /^[0-9]/ { print $6; exit }')
  [ -n "$to" ] || { echo "no other backend than $3"; return 1; }
  reply=$(kube exec "$1" -- yarctl -O json director domains move "$2" "$to" 2>&1) || true
  grep -q '"moved": *"true"' <<< "$reply" || { echo "$2 did not move to $to: $(tr '\n' ' ' <<< "$reply")"; return 1; }
  echo "$to"
}

# survival_fts_lost prints what yarilo-fts left out of the index in backend logs
# from the load start ($1, UTC): the messages it skipped and the passes it gave
# up, each as "count first last what"; nothing when it lost none (#3133).
survival_fts_lost() {
  local from=$1; shift
  { cat "$@" 2>/dev/null || true; } | { grep -E '"msg":"fts: (message skipped, |index job dropped )' || true; } | awk '!seen[$0]++' |
    awk -v from="${from:0:19}" '
      function field(k,  v) { if (!match($0, "\"" k "\":(\"[^\"]*\"|[0-9]+)")) return ""
        v = substr($0, RSTART + length(k) + 3, RLENGTH - length(k) - 3); gsub(/"/, "", v); return v }
      { t = substr(field("time"), 1, 19); if (t < from) next
        if (index($0, "\"fts: message skipped, ")) {
          what = "messages skipped by indexing"; id = field("user") " " field("folder") " " field("uid")
          if (id in had) next
          had[id] = 1
        } else what = "index passes dropped"
        if (!(what in n) || t < f[what]) f[what] = t
        if (t > l[what]) l[what] = t
        n[what]++ }
      END { for (w in n) print n[w], f[w] "Z", l[w] "Z", w }' | sort -k4
}

# survival_lock_holders prints the index lock refusals in backend logs from the
# load start ($1, UTC): EXPUNGE notices refused busy and passes dropped, per
# kind, user, folder and holder, as count first last kind user folder holder
# site from held_for (the last); "none" when there are none (#3092).
survival_lock_holders() {
  local from=$1; shift
  { cat "$@" 2>/dev/null || true; } |
    { grep -E '"msg":"(imap: fts notify failed|fts: index job dropped after repeated lock contention)"' || true; } | awk '!seen[$0]++' |
    awk -v from="${from:0:19}" '
      function f(k) { if (match($0, "\"" k "\":\"[^\"]*\"")) return substr($0, RSTART + length(k) + 4, RLENGTH - length(k) - 5); return "" }
      {
        t = substr(f("time"), 1, 19); if (t < from) next
        if (index($0, "fts notify failed")) {
          e = f("err"); if (!index(e, "resource is busy")) next
          kind = "expunge"; who = "unknown"; site = "unknown"; src = "unknown"; held = "unknown"
          if (match(e, /held by [^ ]+ \(site [^,]+, from [^)]+\) for [^ ]+/)) {
            split(substr(e, RSTART, RLENGTH), w, " ")
            who = w[3]; site = w[5]; sub(/,$/, "", site); src = w[7]; sub(/\)$/, "", src); held = w[9]
          }
        } else {
          kind = "dropped"; who = f("held_by"); site = f("held_site"); src = f("held_from"); held = f("held_for")
        }
        k = kind " " f("user") " " f("folder") " " who " " site " " src
        if (!(k in n) || t < fi[k]) fi[k] = t
        if (t >= la[k]) { la[k] = t; lh[k] = held }
        n[k]++; c++
      } END { for (k in n) print n[k], fi[k] "Z", la[k] "Z", k, lh[k]; if (!c) print "none" }' | sort -k4
}

# survival_search_rows prints the SEARCH row of the rows and its first error.
survival_search_rows() {
  awk '$1 == "first" { if (s) print; next } { s = ($1 == "SEARCH") } s' "$1"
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

# survival_resume_window prints login.backend_resume_window from a rendered
# yarilo.yaml on stdin; nothing when the release has no such key.
survival_resume_window() {
  sed -n 's/^ *backend_resume_window: *\([0-9][0-9]*\).*/\1/p' | head -1
}

# survival_resumes prints a login component's resume lines: time, message,
# user, and the reason of a session not resumed or a refusal.
survival_resumes() {
  local l f v out
  { grep -E '"login: (session resumed|session not resumed|resume refused)"' "$1" || true; } | while IFS= read -r l; do
    out=""
    for f in time msg user reason; do
      v=$(sed -n 's/.*"'"$f"'":"\([^"]*\)".*/\1/p' <<< "$l")
      [ -n "$v" ] && out="${out:+$out }${v#login: }"
    done
    printf '%s\n' "$out"
  done
}

# survival_follow follows a job's or a pod's log into a file from its first
# line, a pod's with one stream per container; SURV_FOLLOWER is its pid.
survival_follow() {
  local n=1 args=()
  case "$1" in
    pod/*)
      n=$(kube get "$1" -o jsonpath='{range .spec.initContainers[*]}x{end}{range .spec.containers[*]}x{end}' | wc -c | tr -d ' ')
      [ "${n:-0}" -gt 0 ] || n=1
      args=(--all-containers=true --prefix) ;;
  esac
  kubectl -n "$NS" logs -f "$1" ${args[@]+"${args[@]}"} --tail=-1 --max-log-requests="$n" > "$2" 2>&1 &
  SURV_FOLLOWER=$!
}

# fts_follow_scan follows the yarilo-fts log of each running backend container
# that has no follower yet: one file per pod, uid and restart, each line
# prefixed as kube logs --prefix does. A rotated log file is past kube logs'
# reach (#3116); a stream taken from the container's start keeps every line.
fts_follow_scan() {
  local dir=$1 name uid restarts running
  while read -r name uid restarts running; do
    [ -n "$name" ] && [ -n "$running" ] || continue
    [ -e "$dir/fts-$name-${uid:0:8}-$restarts.log" ] && continue
    kubectl -n "$NS" logs -f "pod/$name" -c yarilo-fts --prefix --tail=-1 > "$dir/fts-$name-${uid:0:8}-$restarts.log" 2>&1 &
    echo "$!" >> "$dir/followers.pids"
  done < <(kube get pods -l app.kubernetes.io/component=backend -o jsonpath='{range .items[*]}{.metadata.name} {.metadata.uid} {range .status.containerStatuses[?(@.name=="yarilo-fts")]}{.restartCount} {.state.running.startedAt}{end}{"\n"}{end}' 2>/dev/null || true)
}

# fts_kept_logs prints each kept file's bytes, lines and the times of its first
# and last line: a stream that broke early shows as a last line before its pod
# ended, one past a rotation as a first line at the container's start.
fts_kept_logs() {
  local f
  for f in "$@"; do
    [ -e "$f" ] || continue
    printf '%s %s %s %s %s\n' "$(basename "$f")" "$(wc -c < "$f" | tr -d ' ')" "$(wc -l < "$f" | tr -d ' ')" \
      "$(head -1 "$f" | sed -n 's/.*"time":"\([^"]*\)".*/\1/p')" "$(tail -1 "$f" | sed -n 's/.*"time":"\([^"]*\)".*/\1/p')"
  done
}

# fts_follow_start scans for new yarilo-fts containers each
# SURV_FTS_FOLLOW_EVERY seconds until fts_follow_stop.
fts_follow_start() {
  local dir=$1
  mkdir -p "$dir"
  rm -f "$dir/stop"
  ( while [ ! -e "$dir/stop" ]; do
    fts_follow_scan "$dir"
    sleep "${SURV_FTS_FOLLOW_EVERY:-5}"
  done ) > /dev/null 2>&1 &
  echo "$!" > "$dir/scan.pid"
}

# fts_follow_stop ends the scan, then gives each follower $2 seconds to end
# with its stream.
fts_follow_stop() {
  local dir=$1 pid
  touch "$dir/stop"
  [ -s "$dir/scan.pid" ] && survival_unfollow "$(cat "$dir/scan.pid")" "${2:-5}"
  [ -s "$dir/followers.pids" ] || return 0
  while read -r pid; do survival_unfollow "$pid" "${2:-5}"; done < "$dir/followers.pids"
}

# survival_unfollow gives a follower $2 seconds to end with its stream, then stops it.
survival_unfollow() {
  local i
  for ((i = 0; i < $2; i++)); do
    kill -0 "$1" 2> /dev/null || break
    sleep 1
  done
  kill "$1" 2> /dev/null || true
  wait "$1" 2> /dev/null || true
}

# survival_whole_log says a job log starts with the driver's start line.
survival_whole_log() {
  head -1 "$1" | grep -q '"loadtest: starting"'
}

# survival_wrong sums the errors of the check rows: the wrong answers.
survival_wrong() {
  awk '$1 != "first" { op = $0; sub(/ +[0-9.]+ +[0-9.]+ +[0-9.]+$/, "", op); if (op ~ / check$/) n += $(NF - 1) } END { print n + 0 }' "$1"
}

# survival_resume_series is the pattern of a protocol's login resume series,
# its implicit-TLS twin (imaps, pop3s) included, for login_counters.
survival_resume_series() {
  printf '^yarilo_login_(sessions_resumed_total|sessions_dropped_total|resume_seconds_(count|sum)|leave_wait_closed_total|resume_skipped_total|sessions_unresumable_total|handshakes_backend_removed_total)\\{[^}]*protocol="%ss?"' "$1"
}
