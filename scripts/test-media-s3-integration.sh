#!/usr/bin/env bash
set -euo pipefail

# A real adapter gate: use only a disposable synthetic, loopback-bound store.
# Do not accept an external endpoint or inherit provider credentials.
docker_binary="${DOCKER_BINARY:-docker}"
go_binary="${GO_BINARY:-go}"
image="planext4u-local/minio:release.2025-10-15t17-29-55z"
container_name="p4u-media-s3-$$-${RANDOM}"
container_id=""
cleanup() {
  if [[ -n "$container_id" ]]; then
    "$docker_binary" rm --force "$container_id" >/dev/null
  fi
}
trap cleanup EXIT

"$docker_binary" build --tag "$image" deploy/local/minio
container_id="$("$docker_binary" run --detach --name "$container_name" \
  --publish 127.0.0.1::9000 \
  --cap-drop ALL --security-opt no-new-privileges \
  --env MINIO_ROOT_USER=p4u-synthetic-validation \
  --env MINIO_ROOT_PASSWORD=p4u-synthetic-test-password \
  --env MINIO_BROWSER=off "$image" server /data)"
binding="$("$docker_binary" port "$container_id" 9000/tcp)"
if [[ ! "$binding" =~ ^127\.0\.0\.1:[0-9]+$ ]]; then
  printf 'Synthetic S3 gate requires one loopback-only API port.\n' >&2
  exit 1
fi
endpoint="http://${binding}"
healthy=false
for ((attempt = 0; attempt < 60; attempt++)); do
  if curl --fail --silent "$endpoint/minio/health/live" >/dev/null; then
    healthy=true
    break
  fi
  sleep 1
done
if [[ "$healthy" != true ]]; then
  "$docker_binary" logs "$container_id" >&2
  printf 'Synthetic S3 fixture did not become healthy.\n' >&2
  exit 1
fi

MEDIA_S3_TEST_ENDPOINT="$endpoint" \
MEDIA_S3_TEST_ACCESS_KEY=p4u-synthetic-validation \
MEDIA_S3_TEST_SECRET_KEY=p4u-synthetic-test-password \
MEDIA_S3_TEST_BUCKET="p4u-media-integration-$$-${RANDOM}" \
  "$go_binary" test -tags=integration -count=1 -v ./internal/media \
    -run '^Test(S3AdapterPresignInspectAndDeleteAgainstObjectStore|PrivateStoragePreflightAgainstObjectStore|S3ConditionalBarrierAgainstMinIO|S3BarrierPolicyBoundaryAgainstMinIO)$'
