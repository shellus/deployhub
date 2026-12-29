#!/usr/bin/env bash
# 交叉编译全部平台的静态二进制，并附带宿主机安装所需文件与校验和。
set -euo pipefail
cd "$(dirname "$0")/.."
version="${1:?用法: build-release.sh <版本>}"
rm -rf dist && mkdir dist
for target in linux/amd64 linux/arm64 darwin/arm64 windows/amd64; do
  os="${target%/*}" arch="${target#*/}" ext=""
  [ "$os" = windows ] && ext=".exe"
  CGO_ENABLED=0 GOOS="$os" GOARCH="$arch" go build -trimpath -ldflags "-s -w -X main.version=$version" \
    -o "dist/deployhub-$os-$arch$ext" ./cmd/deployhub
done
cp deploy/install-sub.sh deploy/deployhub-sub.service config.example.yaml dist/
(cd dist && sha256sum -- * >SHA256SUMS)
