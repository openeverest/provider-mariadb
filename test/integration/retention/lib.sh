#!/bin/sh
# Helpers for the storage retention suite. Every function takes the Instance
# name as its first argument; NAMESPACE is set by chainsaw.

root_password() {
  kubectl -n "$NAMESPACE" get secret "everest-secrets-$1-root" \
    -o jsonpath='{.data.root-password}' | base64 -d
}

user_password() {
  kubectl -n "$NAMESPACE" get secret "everest-secrets-$1" \
    -o jsonpath='{.data.password}' | base64 -d
}

sql() {
  pod=$1
  instance=$2
  query=$3
  kubectl -n "$NAMESPACE" exec "$pod" -c mariadb -- \
    env MYSQL_PWD="$(root_password "$instance")" mariadb -uroot -Nse "$query"
}

# Waits until each of the three nodes returns the marker row.
check_data() {
  for i in 0 1 2; do
    for attempt in $(seq 1 60); do
      out=$(sql "$1-$i" "$1" "SELECT v FROM everest.retention WHERE id=1;" 2>&1 || true)
      [ "$out" = "kept" ] && break
      sleep 5
    done
    echo "$1-$i: $out"
    [ "$out" = "kept" ] || return 1
  done
}

write_data() {
  primary=$(kubectl -n "$NAMESPACE" get mariadb "$1" -o jsonpath='{.status.currentPrimary}')
  sql "${primary:-$1-0}" "$1" "CREATE DATABASE IF NOT EXISTS everest;
    CREATE TABLE everest.retention (id INT PRIMARY KEY, v VARCHAR(16));
    INSERT INTO everest.retention VALUES (1, 'kept');"
  check_data "$1"
  kubectl -n "$NAMESPACE" create secret generic "snapshot-$1" \
    --from-literal=root="$(root_password "$1")" --from-literal=user="$(user_password "$1")"
}

check_passwords() {
  for key in root user; do
    old=$(kubectl -n "$NAMESPACE" get secret "snapshot-$1" -o jsonpath="{.data.$key}" | base64 -d)
    new=$("${key}_password" "$1")
    [ -n "$new" ] && [ "$new" = "$old" ] || { echo "$key password of $1 changed" >&2; return 1; }
  done
}

# PVCs of the MariaDB nodes and of MaxScale.
pvcs() {
  kubectl -n "$NAMESPACE" get pvc \
    -l "app.kubernetes.io/instance in ($1, $1-maxscale)" -o name
}

delete_instance() {
  kubectl -n "$NAMESPACE" delete instances.core.openeverest.io "$1" --timeout=5m
  # The same name is only safe to reuse once the old pods released the volumes.
  for attempt in $(seq 1 60); do
    pods=$(kubectl -n "$NAMESPACE" get pods \
      -l "app.kubernetes.io/instance in ($1, $1-maxscale)" -o name)
    [ -z "$pods" ] && return 0
    sleep 5
  done
  echo "pods of $1 were not removed: $pods" >&2
  return 1
}

# assert_retained NAME PVC...
assert_retained() {
  name=$1
  shift
  # Leave garbage collection time to act on anything still owned by the Instance.
  sleep 30
  for pvc in "$@"; do
    kubectl -n "$NAMESPACE" get pvc "$pvc" || return 1
  done
  kubectl -n "$NAMESPACE" get secret "everest-secrets-$name" "everest-secrets-$name-root"
}

assert_deleted() {
  for attempt in $(seq 1 36); do
    left=$(pvcs "$1")
    left="$left$(kubectl -n "$NAMESPACE" get secret "everest-secrets-$1" "everest-secrets-$1-root" \
      --ignore-not-found -o name)"
    [ -z "$left" ] && return 0
    sleep 5
  done
  echo "left behind by $1: $left" >&2
  return 1
}
