#!/bin/sh

set -o errexit
set -o nounset

DOCKERHUB_IMAGE=chigusa/bililive-go
GHCR_IMAGE=ghcr.io/bililive-go/bililive-go
VERSION=$(git describe --tags --always)

# 同时为 Docker Hub 和 GHCR 生成镜像标签（非 rc 版本额外推送 latest）
set -- -t "${DOCKERHUB_IMAGE}:${VERSION}" -t "${GHCR_IMAGE}:${VERSION}"
if ! echo "$VERSION" | grep -q "rc"; then
  set -- "$@" -t "${DOCKERHUB_IMAGE}:latest" -t "${GHCR_IMAGE}:latest"
fi

docker buildx build \
  --platform=linux/amd64,linux/arm64/v8,linux/arm/v7 \
  "$@" \
  --build-arg "tag=${VERSION}" \
  --progress plain \
  --push \
  ./
