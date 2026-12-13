#!/bin/sh
set -eu

if [ -z "${KUBECONFIG:-}" ] && [ -r /tmp/dba-toolbox-kubeconfig ]; then
  export KUBECONFIG=/tmp/dba-toolbox-kubeconfig
fi

exec /usr/bin/kubectl "$@"
