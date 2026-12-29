#!/bin/sh
# 安装或升级宿主机订阅守护端。
#   install-sub.sh [--version vX.Y.Z] [--binary /path/to/deployhub]
# 未指定 --binary 时从 GitHub Release 下载并校验 SHA-256；下载遵循 HTTPS_PROXY。
set -eu

repo="shellus/deployhub"
version="latest"
binary=""
while [ $# -gt 0 ]; do
  case "$1" in
    --version) version="${2:?--version 缺少取值}"; shift 2 ;;
    --binary) binary="${2:?--binary 缺少取值}"; shift 2 ;;
    *) echo "未知参数: $1" >&2; exit 64 ;;
  esac
done

[ "$(id -u)" = 0 ] || { echo "请以 root 运行" >&2; exit 1; }
[ "$(uname -s)" = Linux ] || { echo "仅支持 Linux" >&2; exit 1; }
command -v systemctl >/dev/null || { echo "需要 systemd" >&2; exit 1; }
case "$(uname -m)" in
  x86_64) arch=amd64 ;;
  aarch64) arch=arm64 ;;
  *) echo "不支持的架构: $(uname -m)" >&2; exit 1 ;;
esac

tmp="$(mktemp -d)"
trap 'rm -rf "$tmp"' EXIT
fetch() { curl -fsSL --retry 3 --proto '=https' -o "$2" "$1"; }

if [ -n "$binary" ]; then
  here="$(cd "$(dirname "$0")" && pwd)"
  cp "$binary" "$tmp/deployhub"
  cp "$here/deployhub-sub.service" "$here/../config.example.yaml" "$tmp/"
else
  if [ "$version" = latest ]; then
    base="https://github.com/$repo/releases/latest/download"
  else
    base="https://github.com/$repo/releases/download/$version"
  fi
  asset="deployhub-linux-$arch"
  for f in "$asset" deployhub-sub.service config.example.yaml SHA256SUMS; do fetch "$base/$f" "$tmp/$f"; done
  (cd "$tmp" && sha256sum --check --strict --ignore-missing SHA256SUMS)
  mv "$tmp/$asset" "$tmp/deployhub"
fi

chmod 755 "$tmp/deployhub"
"$tmp/deployhub" version
install -d -m 755 /etc/deployhub
if [ -e /etc/deployhub/config.yaml ]; then
  # 先用新版本校验现有配置，失败则保持旧版本继续运行
  "$tmp/deployhub" sub --check --config /etc/deployhub/config.yaml
  configured=1
else
  install -m 600 "$tmp/config.example.yaml" /etc/deployhub/config.yaml
  configured=""
fi
install -m 755 "$tmp/deployhub" /usr/local/bin/deployhub.new
mv -f /usr/local/bin/deployhub.new /usr/local/bin/deployhub
install -m 644 "$tmp/deployhub-sub.service" /etc/systemd/system/deployhub-sub.service
systemctl daemon-reload

if [ -n "$configured" ]; then
  systemctl enable deployhub-sub.service
  systemctl restart deployhub-sub.service
  systemctl --no-pager --lines=5 status deployhub-sub.service
else
  echo "已写入配置模板 /etc/deployhub/config.yaml。填写后执行: systemctl enable --now deployhub-sub.service"
fi
