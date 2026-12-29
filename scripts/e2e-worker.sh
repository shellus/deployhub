#!/usr/bin/env bash
# 在本机启动真实 Worker + Durable Object（wrangler dev），用同一套端到端测试验证跨语言协议。
set -euo pipefail
set -m # 后台任务独占进程组，便于整组清理 wrangler 与 workerd
cd "$(dirname "$0")/.."
port="${E2E_PORT:-8797}"
work="$(mktemp -d)"
sha() { printf %s "$1" | sha256sum | cut -d' ' -f1; }

(
  cd worker
  exec npx wrangler dev --port "$port" --persist-to "$work/state" --show-interactive-dev-session=false \
    --var "PUBLISH_TOKENS_JSON:[{\"name\":\"e2e\",\"scope\":\"publish\",\"sha256\":\"$(sha e2e-publish-token)\"}]" \
    --var "HOST_TOKENS_JSON:{\"e2e-node-1\":\"$(sha e2e-host-token-1)\",\"e2e-node-2\":\"$(sha e2e-host-token-2)\"}"
) >"$work/wrangler.log" 2>&1 &
pid=$!
trap 'exit 143' TERM INT
trap 'kill -- "-$pid" 2>/dev/null || true; wait "$pid" 2>/dev/null || true; rm -rf "$work"' EXIT

for _ in $(seq 60); do
  curl -fsS --noproxy '*' "http://127.0.0.1:$port/api/v1/health" >/dev/null 2>&1 && ready=1 && break
  sleep 0.5
done
if [ -z "${ready:-}" ]; then
  cat "$work/wrangler.log"
  exit 1
fi
DEPLOYHUB_E2E_URL="http://127.0.0.1:$port" go test -count=1 "$@" ./internal/e2e || { tail -50 "$work/wrangler.log"; exit 1; }
