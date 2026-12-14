#!/usr/bin/env bash
# first_pod prints the name of the first pod of a component that is not
# terminating, through the caller's kube function. The whole list is read
# before the first name is taken: kubectl piped into head dies of SIGPIPE when
# head leaves before the second name, and under pipefail that ended a script
# with no line saying why (docs-internal#458). No pod, or a failed listing,
# says so on stderr and returns 1.
first_pod() {
  local names
  names=$(kube get pods -l "app.kubernetes.io/component=$1" \
    -o go-template='{{range .items}}{{if not .metadata.deletionTimestamp}}{{.metadata.name}}{{"\n"}}{{end}}{{end}}') || {
    echo "first_pod: listing the $1 pods failed" >&2
    return 1
  }
  if [ -z "$names" ]; then
    echo "first_pod: no running $1 pod" >&2
    return 1
  fi
  printf '%s\n' "${names%%$'\n'*}"
}
