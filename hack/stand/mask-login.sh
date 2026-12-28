#!/usr/bin/env bash
# Filter for a saved log: the password of a LOGIN, and the credentials of an
# AUTHENTICATE PLAIN, become <PW> (#3062). imaptest prints the whole command
# of a stalled session, LOGIN included. Commands match in any case, as IMAP
# reads them (#3063).
#
# Usage: kube logs job/imaptest | bash hack/stand/mask-login.sh > imaptest.log
exec sed -E \
  -e 's/([Ll][Oo][Gg][Ii][Nn] +(\\"[^"\\]*\\"|"([^"\\]|\\.)*"|[^ "\\]+) +)(\\"[^"\\]*\\"|"([^"\\]|\\.)*"|[^ "\\]+)/\1<PW>/g' \
  -e 's/([Aa][Uu][Tt][Hh][Ee][Nn][Tt][Ii][Cc][Aa][Tt][Ee] +[Pp][Ll][Aa][Ii][Nn] +)[A-Za-z0-9+\/=]+/\1<PW>/g'
