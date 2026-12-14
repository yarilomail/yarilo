#!/usr/bin/env bash
# compress-report.sh: the COMPRESS window's figures from the login metrics the
# arms saved (YARILO_ARM_LOGIN_MID=1). Per arm: the imap-login pods' CPU over
# the run and per login, and at 30 s and 60 s the sessions, the compressed
# sessions and the memory the Go runtime holds against its limit; the guard's
# refusals and the compressor's bytes over the run. Then what one compressed
# session costs: arm C less arm M at the same second, over C's compressed
# sessions. For Cp, the arm with the login pod's limit cut: the guard's
# refusals, the sessions that went on without compression, the restarts, and
# the room left under the container's limit. Last, the room the guard's line
# leaves before the kernel kills, on the stand's limit and on Cp's.
#
# Usage: bash hack/stand/compress-report.sh <out-dir> [type]

set -euo pipefail
W="${1:?output directory}"
TYPE="${2:-mdbox}"

# sum <file glob tag> <awk condition on $1>: the value summed over the
# imap-login pods' pages for that tag.
sum() {
  local tag="$1" cond="$2" f total=0 v
  for f in "$W/loginmetrics-$tag-yarilo-imap-login-"*.txt; do
    [ -f "$f" ] || { echo "compress-report: no imap-login page for $tag" >&2; return 1; }
    v=$(awk -v c="$cond" 'index($1, "#") != 1 && $1 ~ c { s += $2 } END { printf "%.6f", s + 0 }' "$f")
    total=$(awk -v a="$total" -v b="$v" 'BEGIN { printf "%.6f", a + b }')
  done
  echo "$total"
}

# held: the most the runtime holds of its limit on one pod, as bytes and share.
held_max() {
  local tag="$1" f
  for f in "$W/loginmetrics-$tag-yarilo-imap-login-"*.txt; do
    awk '$1 == "go_memstats_sys_bytes" { sys = $2 }
         $1 == "go_memstats_heap_released_bytes" { rel = $2 }
         $1 == "go_gc_gomemlimit_bytes" { lim = $2 }
         END { h = sys - rel; printf "%.0f %.0f\n", h, lim }' "$f"
  done | awk '{ if ($1 > h) { h = $1; l = $2 } } END {
      if (l > 0 && l < 9e18) printf "held_max=%.1fMiB limit=%.0fMiB share=%.3f", h / 1048576, l / 1048576, h / l
      else printf "held_max=%.1fMiB limit=none", h / 1048576 }'
}

d() { awk -v a="$1" -v b="$2" 'BEGIN { printf "%.6f", b - a }'; }

SHARE="${YARILO_COMPRESS_SHARE:-0.8}"

# restarted <arm>: restarts the arm added on the imap-login containers, and
# any container whose last end was not a plain exit.
restarted() {
  awk 'FNR == NR { split($2, r, ","); for (i in r) b[$1] += r[i]; next }
       { split($2, r, ","); n = 0; for (i in r) n += r[i]; d += n - b[$1]
         if ($3 != "<none>" && $3 != "Completed") why = why " " $1 ":" $3 }
       END { printf "restarts=%d%s", d, (why == "" ? "" : " last_end:" why) }' \
    "$W/restarts-$1-before.txt" "$W/restarts-$1-after.txt"
}

for arm in N M C Cp; do
  set -- "$W/loginmetrics-$arm-$TYPE-before-yarilo-imap-login-"*.txt
  [ -f "$1" ] || { echo "$arm: no metrics"; continue; }
  b="$arm-$TYPE-before" a="$arm-$TYPE-after"
  cpu=$(d "$(sum "$b" '^process_cpu_seconds_total$')" "$(sum "$a" '^process_cpu_seconds_total$')")
  logins=$(d "$(sum "$b" '^yarilo_login_result_total[{].*result="ok"')" "$(sum "$a" '^yarilo_login_result_total[{].*result="ok"')")
  refused=$(d "$(sum "$b" '^yarilo_login_compress_refused_total[{].*reason="memory"')" "$(sum "$a" '^yarilo_login_compress_refused_total[{].*reason="memory"')")
  bin=$(d "$(sum "$b" '^yarilo_login_compress_bytes_total[{].*direction="in"')" "$(sum "$a" '^yarilo_login_compress_bytes_total[{].*direction="in"')")
  bout=$(d "$(sum "$b" '^yarilo_login_compress_bytes_total[{].*direction="out"')" "$(sum "$a" '^yarilo_login_compress_bytes_total[{].*direction="out"')")
  awk -v arm="$arm" -v cpu="$cpu" -v l="$logins" -v r="$refused" -v bi="$bin" -v bo="$bout" 'BEGIN {
    printf "%s cpu=%.2fs logins=%d cpu_per_login=%s no_limit=%d bytes_in=%d bytes_out=%d ratio=%s\n",
      arm, cpu, l, (l > 0 ? sprintf("%.3fms", cpu * 1000 / l) : "-"), r, bi, bo, (bi > 0 ? sprintf("%.3f", bo / bi) : "-") }'
  [ -f "$W/restarts-$arm-after.txt" ] && echo "$arm $(restarted "$arm")"
  for s in mid30 mid60; do
    t="$arm-$TYPE-$s"
    sess=$(sum "$t" '^yarilo_login_sessions[{].*protocol="imap"')
    comp=$(sum "$t" '^yarilo_login_compress_sessions[{]')
    heldsum=$(for f in "$W/loginmetrics-$t-yarilo-imap-login-"*.txt; do
      awk '$1 == "go_memstats_sys_bytes" { s = $2 } $1 == "go_memstats_heap_released_bytes" { r = $2 } END { printf "%.0f\n", s - r }' "$f"
    done | awk '{ h += $1 } END { printf "%.0f", h }')
    printf -v "HELD_${arm}_$s" %s "$heldsum"
    printf -v "COMP_${arm}_$s" %s "$comp"
    awk -v arm="$arm" -v s="$s" -v n="$sess" -v c="$comp" -v h="$heldsum" -v hm="$(held_max "$t")" 'BEGIN {
      printf "%s %s sessions=%d compressed=%d uncompressed=%d held=%.1fMiB per_session=%s %s\n",
        arm, s, n, c, n - c, h / 1048576, (n > 0 ? sprintf("%.1fKiB", h / n / 1024) : "-"), hm }'
  done
done

for s in mid30 mid60; do
  hc="HELD_C_$s" hm="HELD_M_$s" cc="COMP_C_$s"
  [ -n "${!hc:-}" ] && [ -n "${!hm:-}" ] || continue
  awk -v s="$s" -v c="${!hc}" -v m="${!hm}" -v n="${!cc}" 'BEGIN {
    printf "compressed session %s: %s held over M, per compressed session %s\n", s,
      sprintf("%.1fMiB", (c - m) / 1048576), (n > 0 ? sprintf("%.1fKiB", (c - m) / n / 1024) : "-") }'
done

# The guard's line is SHARE of GOMEMLIMIT, and the chart sets GOMEMLIMIT to
# 90 % of the container's limit: the room left at the line, in MiB and in
# compressed sessions at C's per-session figure for that second.
for s in mid30 mid60; do
  hc="HELD_C_$s" hm="HELD_M_$s" cc="COMP_C_$s"
  [ -n "${!hc:-}" ] && [ -n "${!hm:-}" ] && [ "${!cc:-0}" != "0" ] || continue
  per=$(awk -v c="${!hc}" -v m="${!hm}" -v n="${!cc}" 'BEGIN { printf "%.0f", (c - m) / n }')
  for arm in C Cp; do
    set -- "$W/loginmetrics-$arm-$TYPE-$s-yarilo-imap-login-"*.txt
    [ -f "$1" ] || continue
    awk -v arm="$arm" -v s="$s" -v sh="$SHARE" -v per="$per" '$1 == "go_gc_gomemlimit_bytes" { l = $2 } END {
      if (!(l > 0 && l < 9e18)) { printf "%s %s: no GOMEMLIMIT\n", arm, s; exit }
      c = l / 0.9; line = sh * l
      printf "%s %s: container=%.0fMiB line=%.0fMiB (%.0f%% of the container) room_to_oom=%.0fMiB = %s compressed sessions\n",
        arm, s, c / 1048576, line / 1048576, line / c * 100, (c - line) / 1048576, (per > 0 ? sprintf("%d", (c - line) / per) : "-") }' "$1"
  done
done

# Over the run (YARILO_ARM_LOGIN_SAMPLE): per arm, the sample where one pod
# held the most, with the sessions and compressed sessions at that moment.
for arm in N M C Cp; do
  set -- "$W/loginmetrics-$arm-$TYPE-s"[0-9][0-9][0-9]"-yarilo-imap-login-"*.txt
  [ -f "$1" ] || continue
  for f in "$@"; do
    t=${f#"$W/loginmetrics-$arm-$TYPE-"}; t=${t%%-*}
    awk -v t="$t" '$1 == "go_memstats_sys_bytes" { sys = $2 } $1 == "go_memstats_heap_released_bytes" { rel = $2 }
      $1 == "go_gc_gomemlimit_bytes" { lim = $2 }
      $1 ~ /^yarilo_login_sessions[{].*protocol="imap"/ { n += $2 } $1 ~ /^yarilo_login_compress_sessions[{]/ { c += $2 }
      END { printf "%s %.0f %.0f %d %d\n", t, sys - rel, lim, n, c }' "$f"
  done | awk -v arm="$arm" '{ if ($2 > h) { h = $2; l = $3; t = $1; n = $4; c = $5 }; k++ } END {
      printf "%s over the run: %d samples, held_max=%.1fMiB at %s", arm, k, h / 1048576, t
      if (l > 0 && l < 9e18) printf " (share=%.3f of %.0fMiB)", h / l, l / 1048576
      printf " sessions=%d compressed=%d\n", n, c }'
done

# The guard's answers as imaptest saw them: COMPRESS answered OK (its Comp
# total) and refused with NO [LIMIT].
for arm in C Cp; do
  log="$W/ab-$arm-$TYPE.log"
  [ -f "$log" ] || continue
  ok=$(awk '/^Totals:/ { tot = 1; next } tot && /^Logi/ { for (i = 1; i <= NF; i++) if ($i == "Comp") col = i; next } tot && col && $1 ~ /^[0-9]+$/ { print $col; exit }' "$log")
  no=$(grep -c 'COMPRESS failed: .* NO \[LIMIT\]' "$log" || true)
  echo "$arm compress answers: ok=${ok:-?} refused=$no"
done
