#!/bin/bash

set -euo pipefail

reject_unsafe_arg "${BACKUP_NAME}"
source_composite=$(resolve_source_composite vshnredis.vshn.appcat.vshn.io "${SOURCE_CLAIM_NAME}")
source_namespace=$(kubectl get xvshnredis.vshn.appcat.vshn.io "${source_composite}" -ojson | jq -r '.status.instanceNamespace')

echo "copy secret"

secret_name=$(kubectl -n "${source_namespace}" get secret -oname | grep backup-bucket-credentials | cut -d"/" -f2 )

access_key=$(kubectl -n "${source_namespace}" get secret "${secret_name}" -o template='{{ .data.AWS_ACCESS_KEY_ID | base64decode }}')
secret_key=$(kubectl -n "${source_namespace}" get secret "${secret_name}" -o template='{{ .data.AWS_SECRET_ACCESS_KEY | base64decode }}')
restic_password=$(kubectl -n "${source_namespace}" get secret k8up-repository-password -o template='{{ .data.password | base64decode }}')
restic_repository=$(kubectl -n "${source_namespace}" get snapshots.k8up.io "${BACKUP_NAME}" -o jsonpath='{.spec.repository}')
backup_path=$(kubectl -n "${source_namespace}" get snapshots.k8up.io "${BACKUP_NAME}" -o jsonpath='{.spec.paths[0]}')
backup_name=$(kubectl -n "${source_namespace}" get snapshots.k8up.io "${BACKUP_NAME}" -o jsonpath='{.spec.id}')
num_replicas=$(kubectl -n "${TARGET_NAMESPACE}" get statefulset redis-node -o jsonpath='{.spec.replicas}')
kubectl -n "${TARGET_NAMESPACE}" create secret generic "restore-credentials-${BACKUP_NAME}" --from-literal AWS_ACCESS_KEY_ID="${access_key}" --from-literal AWS_SECRET_ACCESS_KEY="${secret_key}" --from-literal RESTIC_PASSWORD="${restic_password}" --from-literal RESTIC_REPOSITORY="${restic_repository}" --from-literal BACKUP_PATH="${backup_path}" --from-literal BACKUP_NAME="${backup_name}"
kubectl create secret generic "statefulset-replicas-${SOURCE_CLAIM_NAME}-${BACKUP_NAME}" --from-literal NUM_REPLICAS="${num_replicas}"
echo "scaling down redis"

until kubectl -n "${TARGET_NAMESPACE}" get statefulset redis-node > /dev/null 2>&1
do
  sleep 1
done

kubectl -n "${TARGET_NAMESPACE}" scale statefulset redis-node --replicas 0