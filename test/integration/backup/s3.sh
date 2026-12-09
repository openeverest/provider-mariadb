#!/bin/sh
# Usage: s3.sh <aws-cli arguments...>
set -eu

access=$(kubectl -n "$NAMESPACE" get secret seaweedfs-credentials \
  -o jsonpath='{.data.AWS_ACCESS_KEY_ID}' | base64 -d)
secret=$(kubectl -n "$NAMESPACE" get secret seaweedfs-credentials \
  -o jsonpath='{.data.AWS_SECRET_ACCESS_KEY}' | base64 -d)
pod="s3-cli-$(date +%s%N)"
cleanup() {
  kubectl -n "$NAMESPACE" delete pod "$pod" --ignore-not-found --wait=true >/dev/null 2>&1 || true
}
trap cleanup EXIT

kubectl -n "$NAMESPACE" run "$pod" \
  --restart=Never \
  --pod-running-timeout=5m \
  --image=amazon/aws-cli:2.43.6 \
  --env="AWS_ACCESS_KEY_ID=$access" \
  --env="AWS_SECRET_ACCESS_KEY=$secret" \
  --command -- aws \
  --endpoint-url http://seaweedfs.seaweedfs.svc.cluster.local \
  --region us-east-1 \
  --no-cli-pager "$@" >/dev/null

deadline=$(( $(date +%s) + 300 ))
while :; do
  phase=$(kubectl -n "$NAMESPACE" get pod "$pod" -o jsonpath='{.status.phase}' 2>/dev/null || true)
  case "$phase" in
    Succeeded)
      kubectl -n "$NAMESPACE" logs "$pod"
      exit 0
      ;;
    Failed)
      kubectl -n "$NAMESPACE" logs "$pod" >&2
      exit 1
      ;;
  esac
  [ "$(date +%s)" -lt "$deadline" ] || {
    kubectl -n "$NAMESPACE" get pod "$pod" -o wide >&2
    exit 1
  }
  sleep 2
done
