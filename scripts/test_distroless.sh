#!/usr/bin/env bash
# Copyright The Prometheus Authors
# Licensed under the Apache License, Version 2.0 (the "License");
# you may not use this file except in compliance with the License.
# You may obtain a copy of the License at
#
# http://www.apache.org/licenses/LICENSE-2.0
#
# Unless required by applicable law or agreed to in writing, software
# distributed under the License is distributed on an "AS IS" BASIS,
# WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
# See the License for the specific language governing permissions and
# limitations under the License.

# Smoke-test the distroless Prometheus container image:
# verifies startup, logs, /-/ready, and /api/v1/status/buildinfo.
set -euo pipefail

IMAGE="${1:-prometheus-distroless:test}"
CONTAINER_NAME="prometheus-distroless-test-$$"
PORT="${PROMETHEUS_TEST_PORT:-19090}"

cleanup() {
  docker rm -f "${CONTAINER_NAME}" >/dev/null 2>&1 || true
}
trap cleanup EXIT

echo "Verifying --version in ${IMAGE}..."
docker run --rm "${IMAGE}" --version

echo "Starting ${IMAGE} on port ${PORT}..."
docker run -d --name "${CONTAINER_NAME}" -p "${PORT}:9090" "${IMAGE}"

for i in $(seq 1 30); do
  if curl -fsS "http://127.0.0.1:${PORT}/-/ready" >/dev/null 2>&1; then
    break
  fi
  sleep 1
done

echo "Checking /-/ready..."
curl -fsS "http://127.0.0.1:${PORT}/-/ready"
echo ""

echo "Checking /api/v1/status/buildinfo..."
curl -fsS "http://127.0.0.1:${PORT}/api/v1/status/buildinfo" | grep -q '"status":"success"'

echo "Checking container logs..."
docker logs "${CONTAINER_NAME}" 2>&1 | head -n 20

echo "Distroless smoke test passed!"
