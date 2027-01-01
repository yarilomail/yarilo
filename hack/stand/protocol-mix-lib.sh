#!/usr/bin/env bash
# The figures of the POP3 and ManageSieve mix (protocol-mix.sh) and their
# comparison across the arms of a window (release-window.sh).

# mix_rates prints the figures of one job's summary: for pop3 the logins (PASS)
# and RETR per second, for managesieve the commands per second, the login and
# the client's own checks left out; then the command errors and the wrong
# answers (the errors of the check rows).
mix_rates() {
  awk -v proto="$2" '
    /^  "commands": \{/ { in_cmds = 1; next }
    in_cmds && /^  \}/ { in_cmds = 0 }
    in_cmds && /^    "[^"]*": \{/ { op = $0; sub(/^    "/, "", op); sub(/": \{.*/, "", op) }
    in_cmds && /^      "errors": / { e = $2; sub(/,$/, "", e); if (op ~ / (check|pair)$/) wrong += e; else errs += e }
    in_cmds && /^      "perSecond": / {
      r = $2; sub(/,$/, "", r)
      if (op == "PASS") logins = r
      if (op == "RETR") retr = r
      if (op !~ / (check|pair)$/ && op !~ /^(connect|greeting|STARTTLS|AUTHENTICATE)$/) cmds += r
      seen = 1
    }
    END {
      if (!seen) { print "no summary"; exit 1 }
      if (proto == "pop3") printf "logins_per_s %.3f\nretr_per_s %.3f\n", logins, retr
      else printf "commands_per_s %.3f\n", cmds
      printf "errors %d\nwrong %d\n", errs, wrong
    }' "$1"
}

# mix_compare prints, per protocol and rate, A1, A2, B and B against the lower
# A in per cent, and FAIL when B is more than 10 % under it (docs-internal#652
# §8.3). It reads the "<label> <protocol> <figure> <value>" lines of mix.txt.
mix_compare() {
  awk '
    $3 ~ /_per_s$/ { v[$2 " " $3, $1] = $4; k[$2 " " $3] = 1 }
    END {
      for (x in k) {
        a1 = v[x, "A1"]; a2 = v[x, "A2"]; b = v[x, "B"]
        if (a1 == "" || a2 == "" || b == "") { printf "%s: incomplete (A1=%s A2=%s B=%s) FAIL\n", x, a1, a2, b; continue }
        lo = (a1 + 0 < a2 + 0) ? a1 : a2
        pct = lo > 0 ? (b - lo) * 100 / lo : 0
        printf "%s: A1=%s A2=%s B=%s B vs lower A %+.1f%%%s\n", x, a1, a2, b, pct, (lo <= 0 || pct < -10) ? " FAIL" : ""
      }
    }' "$1" | sort
}

# mix_verdict prints, from the figures on its input, why a run failed; nothing
# when it passed.
mix_verdict() {
  awk '$1 == "errors" && $2 > 0 { r = r sep "command errors " $2; sep = "; " }
       $1 == "wrong" && $2 > 0 { r = r sep "wrong answers " $2; sep = "; " }
       END { printf "%s", r }'
}

# mix_clients_fit prints why a run has more clients than accounts in its
# "domain:from:to" ranges, nothing when they fit.
mix_clients_fit() {
  local clients="$1" n=0 r dom from to
  shift
  for r in "$@"; do
    IFS=: read -r dom from to <<< "$r"
    n=$((n + to - from + 1))
  done
  [ "$clients" -le "$n" ] || printf '%s clients for the %s accounts of %s\n' "$clients" "$n" "$*"
}
