#!/usr/bin/env bash
# 交叉编译全部平台的静态二进制，并附带宿主机安装所需文件与校验和。
set -euo pipefail
cd "$(dirname "$0")/.."
version="${1:?用法: build-release.sh <版本>}"
client="$(sed -n 's/^VERSION = "\(.*\)"$/\1/p' skills/deployhub/deployhub.py)"
case "$version" in
  v[0-9]*) [ "$version" = "v$client" ] || { echo "标签 $version 与 deployhub.py 的版本 $client 不一致" >&2; exit 1; } ;;
esac
rm -rf dist && mkdir dist
for target in linux/amd64 linux/arm64 darwin/arm64 windows/amd64; do
  os="${target%/*}" arch="${target#*/}" ext=""
  [ "$os" = windows ] && ext=".exe"
  CGO_ENABLED=0 GOOS="$os" GOARCH="$arch" go build -trimpath -ldflags "-s -w -X main.version=$version" \
    -o "dist/deployhub-$os-$arch$ext" ./cmd/deployhub
done
cp deploy/install-sub.sh deploy/deploy-compose-image deploy/deploy-systemd-image deploy/deployhub-sub.service config.example.yaml skills/deployhub/deployhub.py dist/
(cd dist && sha256sum -- * >SHA256SUMS)
