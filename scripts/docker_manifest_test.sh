#!/usr/bin/env bash
#
# Description: Regression tests for the Docker variant recipes in Makefile.common.
# Run from anywhere; Docker calls are recorded by a stub, not sent to a daemon.

set -euo pipefail

makefile="$(cd "$(dirname "$0")/.." && pwd)/Makefile.common"
tmpdir="$(mktemp -d)"
trap 'rm -rf "${tmpdir}"' EXIT

total=0
failures=0

# Run each case in a fresh directory so variant discovery and the Docker log
# cannot carry state between invocations.
check() {
  local name="$1" target="$2" variant="$3" tag="$4" archs="$5" fail_at="$6" expected="$7"
  local dir output status=0 problems=""
  total=$((total + 1))
  dir="$(mktemp -d "${tmpdir}/case.XXXXXX")"
  printf 'FROM scratch\n' >"${dir}/Dockerfile"
  if [[ -n "${variant}" ]]; then
    printf 'LABEL io.prometheus.image.variant="%s"\n' "${variant}" >>"${dir}/Dockerfile"
  fi
  printf 'FROM scratch\nLABEL io.prometheus.image.variant="distroless"\n' >"${dir}/Dockerfile.distroless"
  if [[ "${target}" == common-docker-amd64 ]]; then
    # Leave another build after the non-default variant's build.
    printf 'FROM scratch\nLABEL io.prometheus.image.variant="extra"\n' >"${dir}/Dockerfile.extra"
  fi
  printf '3.16.0\n' >"${dir}/VERSION"
  : >"${dir}/docker.log"
  cat >"${dir}/docker" <<'EOF'
#!/bin/sh
set -eu
printf '%s\n' "$*" >> "$DOCKER_LOG"
if [ "$(wc -l < "$DOCKER_LOG")" -eq "$FAIL_AT" ]; then
  echo 'injected Docker failure' >&2
  exit 23
fi
EOF
  chmod +x "${dir}/docker"
  output="$(cd "${dir}" && PATH="${dir}:${PATH}" DOCKER_LOG="${dir}/docker.log" FAIL_AT="${fail_at}" MAKEFLAGS='' \
    make --no-print-directory -f "${makefile}" "${target}" \
    GO=true GOHOSTOS=linux GOHOSTARCH=amd64 \
    DOCKER_REPO=example.test DOCKER_IMAGE_NAME=prometheus \
    "DOCKER_IMAGE_TAG=${tag}" "DOCKER_ARCHS=${archs}" 2>&1)" || status=$?

  if [[ "${fail_at}" -gt 0 ]]; then
    [[ "${output}" == *"injected Docker failure"* ]] || problems="${problems} Docker fault was not reached;"
    [[ "${status}" -ne 0 ]] || problems="${problems} make returned success after Docker failed;"
  else
    [[ "${status}" -eq 0 ]] || problems="${problems} make exited ${status}, want 0;"
  fi
  printf '%s' "${expected}" >"${dir}/expected.log"
  if ! diff -u "${dir}/expected.log" "${dir}/docker.log" >"${dir}/diff"; then
    problems="${problems} unexpected Docker calls;"
  fi
  if [[ -n "${problems}" ]]; then
    failures=$((failures + 1))
    echo "FAIL: ${name}:${problems}"
    printf '%s\n' "${output}"
    cat "${dir}/diff"
  fi
}

manifest_calls() {
  local archs="$1" tag arch
  shift
  [[ -n "${archs}" ]] || return 0
  for tag in "$@"; do
    printf 'buildx imagetools create -t example.test/prometheus:%s' "${tag}"
    for arch in ${archs}; do
      printf ' example.test/prometheus-linux-%s:%s' "${arch}" "${tag}"
    done
    printf '\n'
  done
}

# A named default at latest reaches all four manifest command sites, with
# publications left in the second variant to detect continued execution.
tags=(latest-busybox latest v3-busybox v3 latest-distroless v3-distroless)
for ((i = 1; i <= 4; i++)); do
  check "manifest/publication-${i}" common-docker-manifest busybox latest 'amd64 arm64' "${i}" \
    "$(manifest_calls 'amd64 arm64' "${tags[@]:0:i}")"$'\n'
done

# Successful and empty-architecture runs must retain their tag plans.
for plan in named/main named/latest default/main default/latest sanitized; do
  variant=busybox
  tag="${plan#*/}"
  case "${plan}" in
    named/main) tags=(main-busybox main main-distroless) ;;
    named/latest) tags=(latest-busybox latest v3-busybox v3 latest-distroless v3-distroless) ;;
    default/main) variant=''; tags=(main main-distroless) ;;
    default/latest) variant=''; tags=(latest v3 latest-distroless v3-distroless) ;;
    sanitized) tag=v3.16.0+build.1; tags=(v3.16.0-build.1-busybox v3.16.0-build.1 v3.16.0-build.1-distroless) ;;
  esac
  check "manifest/${plan}" common-docker-manifest "${variant}" "${tag}" 'amd64 arm64' 0 \
    "$(manifest_calls 'amd64 arm64' "${tags[@]}")"$'\n'
  check "manifest/${plan}/empty-archs" common-docker-manifest "${variant}" "${tag}" '' 0 ''
done

image=example.test/prometheus-linux-amd64:
build_args=' --platform linux/amd64 --build-arg ARCH=amd64 --build-arg OS=linux --build-arg DISTROLESS_ARCH=amd64 ./'
for target in common-docker-amd64 common-docker-publish-amd64 common-docker-tag-latest-amd64; do
  tag=main
  case "${target}" in
    common-docker-amd64)
      calls=(
        "build -t ${image}main -f Dockerfile${build_args}"
        "tag ${image}main ${image}main-busybox"
        "build -t ${image}main-distroless -f Dockerfile.distroless${build_args}"
      ) ;;
    common-docker-publish-amd64)
      tag=latest
      calls=("push ${image}latest-busybox" "push ${image}latest" "push ${image}v3-busybox" "push ${image}v3") ;;
    common-docker-tag-latest-amd64)
      calls=(
        "tag ${image}main-busybox ${image}latest-busybox"
        "tag ${image}main-busybox ${image}v3-busybox"
        "tag ${image}main ${image}latest"
        "tag ${image}main ${image}v3"
      ) ;;
  esac
  for ((i = 1; i <= ${#calls[@]}; i++)); do
    check "${target}/command-${i}" "${target}" busybox "${tag}" amd64 "${i}" \
      "$(printf '%s\n' "${calls[@]:0:i}")"$'\n'
  done
done

if [[ "${failures}" -ne 0 ]]; then
  echo "${failures} of ${total} cases failed"
  exit 1
fi
echo "${total} cases passed"
