#!/bin/sh
# Usage: s3.sh <aws-cli arguments...>
set -eu

access=$(kubectl -n "$NAMESPACE" get secret seaweedfs-credentials \
  -o jsonpath='{.data.AWS_ACCESS_KEY_ID}' | base64 -d)
secret=$(kubectl -n "$NAMESPACE" get secret seaweedfs-credentials \
  -o jsonpath='{.data.AWS_SECRET_ACCESS_KEY}' | base64 -d)
pod="s3-cli-$(date +%s%N)"

kubectl -n "$NAMESPACE" run "$pod" \
  --rm -i --restart=Never \
  --pod-running-timeout=5m \
  --image=amazon/aws-cli:2.43.6 \
  --env="AWS_ACCESS_KEY_ID=$access" \
  --env="AWS_SECRET_ACCESS_KEY=$secret" \
  --command -- aws \
  --endpoint-url http://seaweedfs.seaweedfs.svc.cluster.local \
  --region us-east-1 \
  --no-cli-pager "$@"
