# deployhub

面向多主机自托管服务的轻量发布广播与双向回执系统：将 CI 的“构建物发布”与目标主机的“拉取部署执行”解耦，实时回传订阅主机的部署终端日志与退出码。

![DeployHub 架构：CI、Agent 或 GitHub Webhook 发布版本号，服务端通知订阅主机；主机自行从制品仓库取构建物并执行本机预设的部署脚本，再传回日志和退出码](docs/images/architecture.svg)

- **发布方**只说明“哪个应用有了哪个版本”，不能指定主机执行什么命令，也不能指定下载地址。
- **服务端**核对身份、通知主机、汇总结果，不存储也不转发构建物。
- **订阅主机**主动连接服务端，无需开放入站端口；从哪里取构建物、如何部署，都写在主机本地。

## 三种发布方式

| 方式 | 触发者 | 代码仓库是否含发布步骤 | 发布方能否直接看到部署结果 |
|------|--------|------------------------|----------------------------|
| A：CI 构建步骤 | `gh-pub` / `cnb-pub` | 是 | 能，显示在 CI 日志中 |
| B：Agent 或人 | `ship`（推送并等待 CI）或 `pub`（只发布） | 否 | 能，显示在终端并返回退出码 |
| C：GitHub Webhook | GitHub，指定工作流在默认分支推送后成功时 | 否 | 不能，用 `status` 查询或由收尾钩子通知 |

`ship` 只在 CI 通过后发布，且不会用较早的构建覆盖较新的版本；`pub` 不做这两项检查，可用于回退到指定版本。在网页上合并代码后，任意一个拉取了最新提交的环境执行 `ship` 即可上线。

三种方式都只处理更新；首次部署所需的域名、反向代理、部署脚本和订阅配置须预先在主机上准备好。

## 凭据

| 凭据 | 持有者 | 能做什么 | 不能做什么 |
|------|--------|----------|------------|
| 发布令牌 | CI、Agent 或人 | 发布版本，查看状态和部署日志；用 `allowed_apps` 限定应用，不设则可发布全部应用 | 接入为主机、指定执行命令或下载地址 |
| 只读令牌 | 需要查看状态的人或程序 | 查看状态和部署日志，同样可用 `allowed_apps` 限定 | 发布 |
| GitHub OIDC | GitHub Actions 运行时自动获得，无需保存 | 发布本仓库对应的应用和当前分支 | 发布其他仓库的应用 |
| Webhook 密钥 | GitHub 与服务端 | 证明通知来自 GitHub | 用于其他接口 |
| 主机令牌（即订阅端令牌） | 单台订阅主机 | 以该主机身份接入，接收所订阅主题的通知并回传结果 | 发布、以其他主机身份接入 |
| 拉取凭据 | 订阅主机，由部署脚本使用 | 从制品仓库下载构建物；公开制品不需要 | 访问 DeployHub；服务端不接触该凭据 |

服务端只保存发布令牌、只读令牌和主机令牌的 SHA-256 摘要。签发与配置方法见[协议契约](docs/dev-spec/protocol.md#鉴权机制)。

## 组成

系统由无状态边缘入口 + 单例有状态协调器（Cloudflare Worker & Durable Object）、单文件 Python 发布端（`deployhub.py`）与 Go 单二进制订阅守护端（`deployhub sub`）组成；中继层仅流转结构化发布信号与执行回执，不存储也不转发任何构建产物或仓库拉取凭据。

```text
deployhub/
├── worker/                 # Cloudflare Worker + SQLite Durable Object 中继服务端
├── skills/deployhub/       # 单文件 Python 发布端（ship / pub / gh-pub / cnb-pub / status）与 Agent 技能说明
├── cmd/deployhub/          # Go 单二进制订阅守护端入口（sub）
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

### 2. 从本地仓库发布（`ship`）

发布端是单个 Python 文件，需要 Python 3.8+ 与 git，适用于 Windows、macOS 和 Linux：

```bash
curl -fsSLO https://github.com/shellus/deployhub/releases/latest/download/deployhub.py
```

使用 AI Agent 时，也可把 `skills/deployhub` 目录安装为技能。在代码仓库目录中执行以下命令，依次推送当前分支、等待该提交的 GitHub Actions 全部通过、发布版本，并显示部署日志和结果：

```bash
python3 deployhub.py ship                 # 应用名默认为小写仓库名，可用 --app 指定
python3 deployhub.py ship --no-ci         # 没有 CI，或代码不在 GitHub 上
```

查询 CI 使用的 GitHub 令牌依次取自 `GH_TOKEN`、`GITHUB_TOKEN`、`gh` 登录态和 git 凭据；公开仓库可以没有令牌。只推送当前提交，不推送标签；远端有本地没有的提交时停止。

### 3. CI 发布端（`gh-pub` / `cnb-pub` / `pub`）

CI 流水线按自身生态完成镜像推送或构建物归档后，向中继服务端发送 `<branch>/<app>` 更新信号，默认同步打印所有在线订阅主机的实时输出并以汇总退出码结束：

```bash
# GitHub Actions（支持原生 OIDC 免静态密钥鉴权，自动采集分支、应用名、提交号与作者）
python3 deployhub.py gh-pub

# CNB 流水线（自动采集 CNB 环境变量）
python3 deployhub.py cnb-pub

# 显式参数发布（加 --no-wait 可退化为异步广播）
python3 deployhub.py pub --branch main --app demo-api --version 7e03646 --message "fix: health check"
```

### 4. GitHub Webhook 触发

代码仓库无需包含任何部署步骤：指定的 GitHub Actions 工作流在默认分支推送后运行成功，GitHub 即通知中继服务端发布 `<branch>/<app>`。配置方法见[架构规范](docs/dev-spec/architecture.md#维护流程)。

### 5. 版本与在线状态查询（`status`）

```bash
python3 deployhub.py status          # 加 --json 输出结构化结果
```

### 6. 退出码

| 退出码 | 含义 |
|--------|------|
| `0` | 全部目标主机部署成功（或版本已部署） |
| `1` | 任一主机部署失败，CI 未通过，版本已过时，或请求、等待出错 |
| `2` | 发布时没有在线订阅主机 |
| `64` | 参数或环境变量错误 |

## 配置

| 配置项 / 环境变量 | 适用端 | 说明 |
|--------|--------|------|
| `DEPLOYHUB_URL` | `ship` / `pub` / `status` | 中继服务端 HTTPS 地址（如 `https://cd.example.com`） |
| `DEPLOYHUB_TOKEN` | `ship` / `pub` / `status` | 静态发布或只读查询令牌；GitHub Actions 启用 OIDC 时无需配置 |
| `server_url` | `sub`（`config.yaml`） | 中继服务端 WebSocket 地址（如 `wss://cd.example.com/ws`） |
| `host_id` / `host_token` | `sub`（`config.yaml`） | 宿主机唯一标识与专属接入令牌 |
| `state_file` | `sub`（`config.yaml`） | 本机已部署版本记录路径（默认 `/var/lib/deployhub/state.json`） |
| `subscriptions` | `sub`（`config.yaml`） | `<branch>/<app>` 订阅规则、本地锁定 `exec` 命令链与 `finally` 通知钩子 |

## 开发

```bash
cd worker && npm ci && npm test && npm run typecheck && cd ..
go vet ./... && go test -race -count=1 ./...
python3 -m unittest discover -s tests
scripts/e2e-worker.sh            # 以真实 Worker 运行同一套端到端测试
scripts/build-release.sh dev     # 交叉编译全部平台静态二进制
```

推送 `v*` 标签后由 CI 发布守护端二进制、`deployhub.py` 与主机部署脚本 `deploy-compose-image`、`deploy-systemd-image` 到 GitHub Release；标签须与 `deployhub.py` 中的 `VERSION` 一致。服务端部署见[架构规范](docs/dev-spec/architecture.md#服务端部署)。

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
