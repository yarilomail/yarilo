#!/usr/bin/env bash
# Filter for a saved log: the password of a LOGIN, and the credentials of an
# AUTHENTICATE PLAIN, become <PW> (#3062). imaptest prints the whole command
# of a stalled session, LOGIN included.
#
# Usage: kube logs job/imaptest | bash hack/stand/mask-login.sh > imaptest.log
exec sed -E \
  -e 's/(LOGIN +(\\"[^"\\]*\\"|"([^"\\]|\\.)*"|[^ "\\]+) +)(\\"[^"\\]*\\"|"([^"\\]|\\.)*"|[^ "\\]+)/\1<PW>/g' \
  -e 's/(AUTHENTICATE +PLAIN +)[A-Za-z0-9+\/=]+/\1<PW>/g'
