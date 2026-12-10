#!/bin/sh
# Usage: state.sh <snapshot|verify> <instance>...
set -eu

mode=$1
shift
state="/tmp/provider-mariadb-upgrade-$NAMESPACE"
mkdir -p "$state"

for instance in "$@"; do
  prefix="$state/$instance"
  mariadb_uid=$(kubectl -n "$NAMESPACE" get mariadb "$instance" -o jsonpath='{.metadata.uid}')
  pod_state=$(kubectl -n "$NAMESPACE" get pods -l "app.kubernetes.io/instance=$instance" -o json |
    jq -S '[.items[] | {
      name: .metadata.name,
      uid: .metadata.uid,
      restarts: [.status.containerStatuses[]?.restartCount]
    }] | sort_by(.name)')
  secret_data=$(kubectl -n "$NAMESPACE" get secret "$instance-conn" -o json |
    jq -S '.data')

  if [ "$mode" = snapshot ]; then
    printf '%s' "$mariadb_uid" > "$prefix.mariadb-uid"
    printf '%s' "$pod_state" > "$prefix.pods"
    printf '%s' "$secret_data" > "$prefix.connection"
    continue
  fi

  test "$mode" = verify
  test "$mariadb_uid" = "$(cat "$prefix.mariadb-uid")"
  test "$pod_state" = "$(cat "$prefix.pods")"
  test "$secret_data" = "$(cat "$prefix.connection")"
done
