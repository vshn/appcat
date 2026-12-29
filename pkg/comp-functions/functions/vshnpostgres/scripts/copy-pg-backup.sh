#!/bin/sh

set -e

reject_unsafe_arg "${BACKUP_NAME}"
xrdname=$(resolve_source_postgresql "${CLAIM_TYPE}" "${CLAIM_NAME}")
source_namespace=$(kubectl get xvshnpostgresqls.vshn.appcat.vshn.io "${xrdname}" -ojson | jq -r '.status.instanceNamespace')

echo "copy secret"
kubectl -n "${source_namespace}" get secret "pgbucket-${xrdname}" -ojson | jq 'del(.metadata.namespace) | del(.metadata.ownerReferences)' | kubectl -n "${TARGET_NAMESPACE}" apply -f -
echo "copy sgObjectStorage"
kubectl -n "${source_namespace}" get sgobjectstorages.stackgres.io "sgbackup-${xrdname}" -ojson | jq 'del(.metadata.namespace) | del(.metadata.ownerReferences)' | kubectl -n "$TARGET_NAMESPACE" apply -f -
echo "copy sgBackup"
kubectl -n "${source_namespace}" get sgbackups.stackgres.io "${BACKUP_NAME}" -ojson | jq '.spec.sgCluster = .metadata.namespace + "." + .spec.sgCluster | del(.metadata.namespace) | del(.metadata.ownerReferences)' | kubectl -n "${TARGET_NAMESPACE}" apply -f -
