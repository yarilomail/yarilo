#!/usr/bin/env bash
# One protocol conversation from a pod, through nc, for the stand's tools.
#
# A client that closes its side of the connection is taken by the login
# proxies for a client gone: the backend gets 5 s more and is then cut
# (clientGoneGrace, yarilo#1404). `printf … | nc` closes it as soon as the
# conversation is written, so any answer longer than 5 s came back cut
# (docs-internal#390). stand_session keeps its side open until the answer to
# the last command has arrived, or the limit has passed, and only then
# closes it.
#
# Sourced. Usage:
#   stand_session <pod> <container> <host> <port> <limit-seconds> <conversation> [done-regex]
# The conversation is written with printf %b; "-" takes it from stdin as it
# is, bytes unchanged. done-regex is the line that
# answers the last command; left out, it is the IMAP tagged answer to the
# last command's tag. An empty one waits for the server to close, as after
# a POP3 or LMTP QUIT. The replies go to stdout as the server sent them.
# YARILO_NS names the namespace (yarilo-sb), KCFG a kubeconfig when set.

stand_session() {
  local pod=$1 ctr=$2 host=$3 port=$4 limit=$5 conv=$6 done_re dir conn end to
  dir=$(mktemp -d)
  if [ "$conv" = - ]; then
    cat >"$dir/conv"
  else
    printf '%b' "$conv" >"$dir/conv"
  fi
  if [ $# -ge 7 ]; then
    done_re=$7
  else
    done_re="^$(tr -d '\r' <"$dir/conv" | awk 'NF { t = $1 } END { print t }') (OK|NO|BAD)( |$)"
  fi
  mkfifo "$dir/to"
  kubectl ${KCFG:+--kubeconfig="$KCFG"} -n "${YARILO_NS:-yarilo-sb}" exec -i "$pod" -c "$ctr" -- nc "$host" "$port" <"$dir/to" >"$dir/out" 2>&1 &
  conn=$!
  exec {to}>"$dir/to"
  cat "$dir/conv" >&"$to"
  end=$((SECONDS + limit))
  # The answer is kept byte for byte in a file, read for the line that answers
  # the last command; the connection ending first ends the wait too.
  while kill -0 "$conn" 2>/dev/null; do
    if [ -n "$done_re" ] && tr -d '\r' <"$dir/out" | grep -aqE "$done_re"; then
      break
    fi
    if [ "$SECONDS" -ge "$end" ]; then
      echo "stand_session: no answer to the last command in ${limit}s" >&2
      break
    fi
    sleep 0.1
  done
  # Only now the client's side closes; what the server still sends before it
  # closes is kept within what is left of the limit.
  exec {to}>&-
  while kill -0 "$conn" 2>/dev/null && [ "$SECONDS" -lt "$end" ]; do
    sleep 0.1
  done
  kill "$conn" 2>/dev/null || true
  wait "$conn" 2>/dev/null || true
  cat "$dir/out"
  rm -rf "$dir"
}
