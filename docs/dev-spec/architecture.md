# 架构与状态机技术规范

## 背景

自托管服务器跨公网、家庭宽带 NAT 或企业内网接收自动发布时，传统方案存在两类典型缺陷：

1. **官方自托管 CI Runner 资源与权限过重**：单实例常驻占用百兆级内存，个人代码托管账号下无法跨多仓库共享同一 Runner，且默认允许云端流水线配置在宿主机执行任意 shell 命令。
2. **传统单向消息队列缺乏回执闭环**：基于单向 MQTT 广播的更新系统在发出通知后立即返回成功，CI 与编码 Agent 无法获知宿主机实际部署是否报错回滚，且缺少本机版本基线对比导致重启时面临“重复部署旧版”或“漏掉停机更新”的两难。

`deployhub` 采用 **“云端单点状态协调（Cloudflare Worker + SQLite Durable Object）+ 宿主机零依赖白名单守护进程（Go 单二进制）”** 解决上述问题，并与具体制品存储和业务系统完全解耦。

## 规则

- **无制品存储**：Worker 与 Durable Object 不绑定对象存储桶，不接收任何构建二进制或压缩包上传，单条控制请求体上限固定为 `64 KiB`。
- **单主题串行、跨主题受控并发**：同一订阅主机对同一 `<branch>/<app>` 的执行严格串行；若执行期间同一主题又到达更新的 `version`，仅保留最新一条待执行版本（合并中间过时排队项），执行完毕后立即追平至该最新版本。
- **WebSocket 休眠零空载消耗**：Durable Object 必须使用 `ctx.acceptWebSocket(ws, tags)` 接管连接，并通过 `ctx.setWebSocketAutoResponse(new WebSocketRequestResponsePair("ping", "pong"))` 由边缘底层自动应答保活帧，确保无发布任务期间不唤醒 Durable Object 计算实例。
- **两段式异步发布规避网关超时**：禁止以单条长阻塞 HTTP POST 等待宿主机执行完成；发布端先通过 `POST /api/v1/publications` 创建发布单，再以短轮询（`GET /api/v1/publications/{id}?offset=<byte_offset>&wait_ms=15000`）增量读取日志，彻底规避边缘网关 100 秒单请求超时上限。
- **本地基线原子落盘**：订阅主机仅在执行链（`exec`）全部步骤退出码为 `0` 后，以临时文件加 `rename` 原子更新 `state.json` 中对应主题的 `last_version`；执行失败时不更新 `last_version`，以便修复环境或重发后可再次触发。
- **日志体积上限与环形截断**：单台订阅主机对单张发布单最多回传 `512 KiB` UTF-8 终端输出（超出时保留头部 `64 KiB` 与尾部 `448 KiB` 并插入截断标记）；Durable Object 自动清理超过 100 张或超过 7 天的历史发布单及其日志分片，保证 SQLite 存储体积恒定在数兆字节以内。

## 数据与状态模型

### 1. Durable Object（单例 `DeployHubCoordinator`）SQLite 表

| 表名 | 关键字段 | 说明 |
|------|----------|------|
| `retained_topics` | `topic`（主键 `<branch>/<app>`）、`branch`、`app`、`version`、`message`、`author`、`metadata_json`、`publication_id`、`updated_at` | 每个主题当前最新的保留版本快照，永久保留最新一条 |
| `host_states` | `host_id`（主键）、`subscriptions_json`、`baselines_json`、`connected`、`last_seen_at`、`app_version` | 各订阅主机的注册订阅列表、本机已部署基线摘要与最近在线时间 |
| `publications` | `id`（主键）、`topic`、`branch`、`app`、`version`、`message`、`author`、`actor`、`metadata_json`、`status`（`running`/`succeeded`/`failed`/`no_subscribers`）、`target_hosts_json`、`created_at`、`completed_at` | 单次发布单主记录（最多保留最近 100 条） |
| `publication_receipts` | `publication_id`、`host_id`（联合主键）、`status`（`pending`/`running`/`succeeded`/`failed`/`skipped`）、`exit_code`、`log_text`、`started_at`、`completed_at` | 各目标订阅主机对该发布单的执行回执与聚合日志文本 |

所有时间戳统一采用 **UTC 毫秒（`int64`）**。

### 2. 发布单与单机回执状态机

```mermaid
stateDiagram-v2
    [*] --> pending: 发布单匹配到在线订阅主机
    pending --> skipped: 主机回报该 version 已在本地基线部署成功
    pending --> running: 主机开始执行 exec 命令链
    running --> succeeded: 全部 exec 步骤 exit_code == 0 (更新本地 state.json)
    running --> failed: 任一 exec 步骤非 0 或超过 timeout_seconds
    skipped --> [*]
    succeeded --> [*]
    failed --> [*]
```

无论单机回执进入 `succeeded` 还是 `failed`，只要配置了 `finally` 收尾钩子，宿主机均在状态确定后执行一次 `finally`（`finally` 自身的退出码记入宿主机本地日志，不反转已成功的 `exec` 状态）。

### 3. 宿主机本地 `state.json` 结构

```json
{
  "schema_version": 1,
  "topics": {
    "main/demo-api": {
      "last_version": "7e03646476210c9d507216481624c9106a761c45",
      "deployed_at": 1798443289332,
      "publication_id": "pub_01j..."
    }
  }
}
```

## 低成本迁移出口

`deployhub` 的 Cloudflare 专有 API 调用严格限制在 `worker/src/` 目录（Durable Object 存储与 WebSocket Hibernation）。客户端与服务端之间仅使用标准 HTTPS JSON 与标准 RFC 6455 WebSocket JSON 帧通信：若未来需要脱离 Cloudflare 自托管中继总台，只需在 Go 代码库中以标准 `net/http` + SQLite 实现相同的 4 个 HTTP 端点与 1 个 `/ws` 端点，所有宿主机 `deployhub sub` 与 CI `deployhub pub` 无需修改任何代码即可切换 `DEPLOYHUB_URL`。

## 维护流程

1. **新增订阅项目**：在目标宿主机编写并测试幂等部署脚本（如 `/usr/local/sbin/deploy-<app>`），将其加入宿主机 `/etc/deployhub/config.yaml` 的 `subscriptions` 列表并重载 `deployhub-sub.service`。
2. **接入 CI 发布**：在对应代码仓库的流水线构建推送步骤之后追加一行 `deployhub gh-pub`（GitHub Actions 声明 `id-token: write`）或 `deployhub cnb-pub`。
3. **验证闭环**：推送主干提交，确认 CI 日志实时打印出目标宿主机的部署与健康检查输出，且 `deployhub status` 显示该主题各订阅主机基线已对齐新版本号。

## 常见问题

| 现象 | 处理 |
|------|------|
| `deployhub pub` 返回退出码 `2`（`no_subscribers`） | 执行 `deployhub status` 核对目标主机是否在线、宿主机 `config.yaml` 中的 `branch` 与 `app` 拼写是否与发布参数完全一致 |
| 宿主机重连后未自动部署当前保留版本 | 检查宿主机 `state.json` 是否已记录相同 `last_version`，或首次初始化时 `initial_sync` 是否处于默认的 `skip` 安全模式 |
| GitHub OIDC 发布返回 `401 unauthorized` | 确认 Workflow 已声明 `permissions: { id-token: write }`，且仓库所属组织/用户名在 Worker 的 `ALLOWED_GITHUB_OWNERS` 白名单内 |
