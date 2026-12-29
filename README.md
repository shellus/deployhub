# deployhub

面向多主机自托管服务的轻量发布广播与双向回执系统：将 CI 的“构建物发布”与目标主机的“拉取部署执行”解耦，实时回传订阅主机的部署终端日志与退出码。

## 架构

系统由无状态边缘入口 + 单例有状态协调器（Cloudflare Worker & Durable Object）与零依赖单二进制客户端（`deployhub`）组成；中继层仅流转结构化发布信号与执行回执，不存储也不转发任何构建产物或仓库拉取凭据。

```text
deployhub/
├── worker/                 # Cloudflare Worker + SQLite Durable Object 中继服务端
├── cmd/deployhub/          # Go 单二进制入口（同时包含 pub / gh-pub / cnb-pub / sub / status）
├── internal/               # 协议模型、WebSocket 自动重连客户端、本地状态幂等与子进程执行器
├── deploy/                 # 宿主机 systemd 单元与安装脚本
├── scripts/                # 发布构建与真实 Worker 端到端测试
├── config.example.yaml     # 宿主机订阅守护端（deployhub sub）只读白名单配置示例
└── docs/                   # 功能流程、技术规范、协议契约、架构决策记录与实施计划
```

## 运行

### 1. 宿主机订阅守护端（`sub`）

从 GitHub Release 安装（自动校验 SHA-256 并注册 systemd 服务）：

```bash
curl -fsSLO https://github.com/shellus/deployhub/releases/latest/download/install-sub.sh
sudo sh install-sub.sh
```

部署主机以系统服务方式运行 `deployhub sub`，主动向中继服务端保持出站 WebSocket 长连接，仅执行本机白名单配置文件中预定义的部署命令：

```bash
deployhub sub --config /etc/deployhub/config.yaml
```

### 2. CI 发布端（`gh-pub` / `cnb-pub` / `pub`）

CI 流水线按自身生态完成镜像推送或构建物归档后，向中继服务端发送 `<branch>/<app>` 更新信号，默认同步打印所有在线订阅主机的实时输出并以汇总退出码结束：

```bash
# GitHub Actions（支持原生 OIDC 免静态密钥鉴权，自动采集分支、应用名、提交号与作者）
deployhub gh-pub

# CNB 流水线（自动采集 CNB 环境变量）
deployhub cnb-pub

# 显式参数发布（加 --no-wait 可退化为异步广播）
deployhub pub --branch main --app demo-api --version 7e03646 --message "fix: health check"
```

### 3. GitHub Webhook 触发

代码仓库无需包含任何部署步骤：指定的 GitHub Actions 工作流在默认分支推送后运行成功，GitHub 即通知中继服务端发布 `<branch>/<app>`。配置方法见[架构规范](docs/dev-spec/architecture.md#维护流程)。

### 4. 版本与在线状态查询（`status`）

```bash
deployhub status          # 加 --json 输出结构化结果
```

### 5. 退出码

| 退出码 | 含义 |
|--------|------|
| `0` | 全部目标主机部署成功（或版本已部署） |
| `1` | 任一主机部署失败，或请求、等待出错 |
| `2` | 发布时没有在线订阅主机 |
| `64` | 参数或环境变量错误 |

## 配置

| 配置项 / 环境变量 | 适用端 | 说明 |
|--------|--------|------|
| `DEPLOYHUB_URL` | `pub` / `status` | 中继服务端 HTTPS 地址（如 `https://cd.example.com`） |
| `DEPLOYHUB_TOKEN` | `pub` / `status` | 静态发布或只读查询令牌；GitHub Actions 启用 OIDC 时无需配置 |
| `server_url` | `sub`（`config.yaml`） | 中继服务端 WebSocket 地址（如 `wss://cd.example.com/ws`） |
| `host_id` / `host_token` | `sub`（`config.yaml`） | 宿主机唯一标识与专属接入令牌 |
| `state_file` | `sub`（`config.yaml`） | 本机已部署版本记录路径（默认 `/var/lib/deployhub/state.json`） |
| `subscriptions` | `sub`（`config.yaml`） | `<branch>/<app>` 订阅规则、本地锁定 `exec` 命令链与 `finally` 通知钩子 |

## 开发

```bash
cd worker && npm ci && npm test && npm run typecheck && cd ..
go vet ./... && go test -race -count=1 ./...
scripts/e2e-worker.sh            # 以真实 Worker 运行同一套端到端测试
scripts/build-release.sh dev     # 交叉编译全部平台静态二进制
```

推送 `v*` 标签后由 CI 发布多平台二进制到 GitHub Release。服务端部署见[架构规范](docs/dev-spec/architecture.md#服务端部署)。

## 维护

- 所有生产变更须经 Git 提交与 CI 流水线触发发布；默认不提供绕过版本控制的本地脏工作区直推入口。
- 宿主机拉取镜像、制品或源码所需的地址与只读凭据完全由宿主机本地脚本维护，禁止通过发布消息动态传入外部下载 URL 或认证密钥。
- 订阅端重连后自动比对中继保留的最新期望 `version` 与本机 `state.json` 中的 `last_version`：版本一致则静默跳过，不一致则自动补追停机期间遗漏的更新。
- 公开仓库的一切受跟踪文件（含测试夹具与工作流示例）严禁包含真实域名、真实 IP、主机名、账号或密钥。

## 文档

- [领域术语表](GLOSSARY.md)
- [协作与安全规则](AGENTS.md)
- [功能说明：发布广播、离线追平与双向回执](docs/features/release-broadcast-and-ack.md)
- [架构与状态机技术规范](docs/dev-spec/architecture.md)
- [HTTP / WebSocket 协议与环境变量契约](docs/dev-spec/protocol.md)
- [ADR 0001：仅传递发布信号与回执，不托管构建物与源地址](docs/adr/0001-signal-only-no-artifact-storage.md)
- [ADR 0002：采用独立 Cloudflare Durable Object 作为中继总台](docs/adr/0002-cloudflare-durable-object-hub.md)
- [v1 实施计划](docs/plans/v1.md)
