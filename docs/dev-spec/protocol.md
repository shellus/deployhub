# HTTP / WebSocket 协议与环境变量契约

## 背景

定义触发端 CLI、中继总台（Cloudflare Worker + Durable Object）与宿主机订阅守护端之间的精确通信协议，以及宿主机执行子进程时的环境变量契约。

## 规则

- 除 WebSocket 升级端点 `/ws` 外，所有 HTTP 接口均使用 `application/json; charset=utf-8`，时间戳均为 UTC 毫秒（`int64`）。
- 标识符字符集强约束（服务端与宿主机双重校验，拒绝任何不合规输入以消除路径穿越与 shell 注入面）：
  - `branch`：`^[a-zA-Z0-9._/-]{1,64}$`（禁止包含 `..` 或以 `/` 开头结尾）
  - `app`：`^[a-z0-9][a-z0-9._-]{0,63}$`
  - `version`：`^[a-zA-Z0-9._+-]{1,64}$`
  - `host_id`：`^[a-z0-9][a-z0-9._-]{0,63}$`

## 鉴权机制

### 1. 发布与查询端鉴权（`Authorization: Bearer <token>`）

服务端按以下顺序识别 Bearer 令牌：

1. **静态管理/发布令牌**：匹配 Worker Secret `PUBLISH_TOKENS_JSON`（支持配置全局发布令牌、只读令牌或限定 `allowed_apps` 的项目级令牌，适用于 CNB 或其他 CI 平台）。Secret 只保存令牌的 SHA-256 摘要：
   ```json
   [
     { "name": "ops", "scope": "publish", "sha256": "<64 位十六进制>" },
     { "name": "viewer", "scope": "read", "sha256": "<64 位十六进制>" },
     { "name": "cnb-demo", "scope": "publish", "allowed_apps": ["demo-api"], "sha256": "<64 位十六进制>" }
   ]
   ```
   限定 `allowed_apps` 的令牌只能看到对应应用的状态与发布单；访问其他应用的发布单返回 `404`。
2. **GitHub Actions OIDC JWT 免密鉴权**：当令牌为三段式 JWT 且 `iss == "https://token.actions.githubusercontent.com"` 时：
   - 向 `https://token.actions.githubusercontent.com/.well-known/jwks` 获取并缓存公钥验证 RS256 签名、`exp` 与 `aud == "deployhub"`（客户端请求 OIDC 令牌时指定 `audience=deployhub`）；
   - 校验 `repository_owner` 属于 Worker 配置的 `ALLOWED_GITHUB_OWNERS` 白名单；
   - 默认校验声明的应用名 `app` 与仓库名（小写）一致，或命中 Worker 变量 `GITHUB_APP_MAP_JSON`（如 `{"example-org/demo-monorepo":["demo-api","demo-web"]}`）；
   - 仅允许 `refs/heads/*` 引用发布同名 `branch` 主题，并拒绝全部 `pull_request*` 事件，防止分支伪造越权触发 `main` 生产环境；
   - OIDC 令牌有效期仅数分钟，发布端在长部署期间须自动续取。

### 2. GitHub Webhook 签名

`POST /api/v1/webhooks/github` 不使用 Bearer 令牌，以 Worker Secret `GITHUB_WEBHOOK_SECRET` 校验 `X-Hub-Signature-256`（请求体的 HMAC-SHA256）；未配置该 Secret 时接口返回 `404`。

### 3. 宿主机 WebSocket 鉴权

宿主机连接 `wss://<domain>/ws` 时通过请求头提供：

- `X-Deployhub-Host: <host_id>`
- `Authorization: Bearer <host_token>`

Worker 在升级 WebSocket 前校验 Secret `HOST_TOKENS_JSON`（`{"prod-node-1":"<sha256(host_token) 十六进制>"}`）中的绑定关系；校验失败直接拒绝升级并返回 `401`，不唤醒或污染连接池。

---

## HTTP 接口规范

| 方法与路径 | 权限 | 说明 |
| --- | --- | --- |
| `GET /api/v1/health` | 公开 | 返回 `{ "status": "ok", "server_time": 1798443289332 }` |
| `GET /api/v1/status` | 发布或只读令牌 | 返回在线/离线主机清单、各主题保留版本与各主机当前已部署基线 |
| `POST /api/v1/publications` | 发布令牌 / GitHub OIDC | 创建发布单、刷新主题保留版本并唤醒全部订阅该主题的在线主机 |
| `POST /api/v1/webhooks/github` | Webhook 签名 | 接收 GitHub `workflow_run` 事件并创建发布单 |
| `GET /api/v1/publications/{id}` | 发布或只读令牌 | 查询发布单汇总状态及各主机增量日志（支持 `?offset=<int>&wait_ms=<0..20000>`） |

### `POST /api/v1/publications` 请求与响应

请求体：

```json
{
  "branch": "main",
  "app": "demo-api",
  "version": "7e03646476210c9d507216481624c9106a761c45",
  "message": "feat: add health commit metadata",
  "author": "octocat",
  "metadata": {
    "migrate": false
  }
}
```

响应（`201 Created`）：

```json
{
  "publication": {
    "id": "pub_01j...",
    "topic": "main/demo-api",
    "branch": "main",
    "app": "demo-api",
    "version": "7e03646476210c9d507216481624c9106a761c45",
    "actor": "github:example-org/demo-api#run_1024",
    "status": "running",
    "target_hosts": ["prod-node-1"],
    "created_at": 1798443289332,
    "completed_at": null
  }
}
```

请求体约束：拒绝未知字段；`message` 不超过 1024 字符，`author` 不超过 128 字符；`metadata` 为最多 32 项的扁平对象，值仅限不超过 256 字符的字符串、数字或布尔值，且字符串不得包含 `://`。

可选布尔字段 `reject_stale`（默认 `false`）为 `true` 时，`metadata.run_id` 必须为数字；若该主题的保留版本来自 `run_id` 更大的运行，返回 `409` 且不改变任何状态。`deployhub.py ship` 使用该字段防止并行发布时旧构建后到而覆盖新版本。

### `POST /api/v1/webhooks/github`

仅当以下条件全部满足时创建发布单，返回 `201` 与 `{ "publications": [...] }`：

- 事件为 `workflow_run`，`action` 为 `completed` 且 `conclusion` 为 `success`；
- 仓库与工作流文件路径命中 Worker 变量 `GITHUB_WEBHOOK_WORKFLOWS_JSON`（如 `{"example-org/demo-api":".github/workflows/ci.yml"}`）；
- 运行由本仓库默认分支的 `push` 触发，外部 PR、标签与其他分支的运行不会发布；
- 对应主题的保留版本不是来自 `run_id` 更大的运行，避免乱序完成或重复投递使线上回退。

其余签名有效的事件返回 `200` 与 `{ "ignored": "<原因>" }`，原因取 `event`、`not_successful`、`workflow`、`not_push`、`branch` 或 `stale`。请求体上限为 `1 MiB`。

发布单字段：`branch`、`version` 取运行的 `head_branch` 与 `head_sha`；`app` 规则与 OIDC 相同（`GITHUB_APP_MAP_JSON` 或仓库名），映射多个应用时逐个发布；`metadata` 含 `run_id`、`run_attempt` 与 `workflow`，与 `gh-pub` 一致。

### `GET /api/v1/publications/{id}` 响应

```json
{
  "publication": { "id": "pub_01j...", "status": "running" },
  "receipts": [
    {
      "host_id": "prod-node-1",
      "targeted": true,
      "status": "running",
      "exit_code": null,
      "detail": "",
      "log_dropped_bytes": 0,
      "started_at": 1798443289400,
      "completed_at": null
    }
  ],
  "logs": [{ "host_id": "prod-node-1", "offset": 0, "text": "拉取镜像...\n" }],
  "next_offset": 16,
  "log_bytes": 16
}
```

- `offset` 是整张发布单内跨主机统一递增的 UTF-8 字节偏移；下一次请求直接传入 `next_offset`。
- 单次响应最多返回约 `256 KiB` 日志；仅当 `status` 不为 `running` 且 `next_offset >= log_bytes` 时读取完毕。
- 分片的 `offset` 大于预期值时，差值即为中继已淘汰的日志字节数。
- `wait_ms` 期间一旦出现新日志或任一回执状态变化即提前返回。
- `targeted` 为 `false` 的回执来自发布时离线、事后追平的主机，不影响发布单结论。

### 错误响应

非 2xx 响应统一为 `{ "error": { "code": "forbidden", "message": "..." } }`，`code` 取值：`invalid_request`（400）、`unauthorized`（401）、`forbidden`（403）、`not_found`（404）、`method_not_allowed`（405）、`stale`（409）、`payload_too_large`（413）、`upgrade_required`（426）、`internal` / `server_misconfigured`（500）、`jwks_unavailable`（503）。

---

## WebSocket 帧协议（`/ws`）

保活帧采用纯文本 `"ping"` / `"pong"`（匹配 Durable Object `setWebSocketAutoResponse` 免唤醒规则）；其余业务帧均为含 `type` 字段的 UTF-8 JSON：

### 1. 宿主机 -> 中继总台

- **`hello`**（建连后首帧上报订阅表与本地基线）：
  ```json
  {
    "type": "hello",
    "app_version": "0.1.0",
    "subscriptions": ["main/demo-api", "staging/billing-worker"],
    "baselines": {
      "main/demo-api": "91eca1c..."
    },
    "active_publications": ["pub_01j..."]
  }
  ```
  `active_publications` 列出本进程仍在执行、排队或回执尚未确认的发布单。中继据此对账：未列出的未完成回执若仍对应保留版本，则在 `welcome` 中以 `awaiting_receipt: true` 要求重跑；已被新版本取代的记为 `skipped`；不再订阅的记为 `failed`。
- **`baselines`**（首次订阅登记初始基线后上报）：`{ "type": "baselines", "baselines": { "main/demo-api": "7e03646..." } }`
- 三种回执帧均携带 `attempt_id`（单次执行的随机标识）与 `seq`（该次执行内从 `1` 递增）。中继忽略 `seq` 不大于已收到值的帧，宿主机重连后据此补发且不会产生重复日志；新的 `attempt_id` 从 `seq` 为 `1` 开始并覆盖该主机此前的回执。
- **`receipt_start`**：`{ "type": "receipt_start", "publication_id": "pub_01j...", "attempt_id": "K7Q...", "seq": 1 }`
- **`receipt_log`**：`{ "type": "receipt_log", "publication_id": "pub_01j...", "attempt_id": "K7Q...", "seq": 2, "chunk": "线上健康检查通过...\n" }`（单片不超过 `8 KiB` 原始输出，单帧不超过 `64 KiB`）
- **`receipt_done`**：
  ```json
  {
    "type": "receipt_done",
    "publication_id": "pub_01j...",
    "attempt_id": "K7Q...",
    "seq": 3,
    "topic": "main/demo-api",
    "version": "7e03646...",
    "status": "succeeded",
    "exit_code": 0,
    "detail": ""
  }
  ```
  `status` 取 `succeeded`、`failed` 或 `skipped`；跳过原因（已部署或已被更新的版本取代）写入 `detail`。

### 2. 中继总台 -> 宿主机

- **`welcome`**（返回当前订阅主题的保留版本快照，供宿主机启动或重连时比对追平）：
  ```json
  {
    "type": "welcome",
    "server_time": 1798443289332,
    "retained": [
      {
        "topic": "main/demo-api",
        "branch": "main",
        "app": "demo-api",
        "version": "7e03646...",
        "message": "feat: add health commit metadata",
        "author": "octocat",
        "metadata": {},
        "publication_id": "pub_01j...",
        "awaiting_receipt": false
      }
    ],
    "receipts": [{ "publication_id": "pub_01j...", "attempt_id": "K7Q...", "last_seq": 2 }]
  }
  ```
  `receipts` 返回 `active_publications` 中各执行已收到的最大 `seq`，宿主机从其后续传。
- **`publish`**（实时广播新发布单）：
  ```json
  {
    "type": "publish",
    "publication_id": "pub_01j...",
    "topic": "main/demo-api",
    "branch": "main",
    "app": "demo-api",
    "version": "7e03646...",
    "message": "feat: add health commit metadata",
    "author": "octocat",
    "actor": "github:example-org/demo-api#run_1024",
    "metadata": {}
  }
  ```
- **`receipt_ack`**（确认 `receipt_done` 已入库，宿主机随后释放缓存）：`{ "type": "receipt_ack", "publication_id": "pub_01j...", "attempt_id": "K7Q..." }`

关闭码 `4000` 表示同一 `host_id` 的新连接已取代当前连接。

---

## 宿主机子进程环境变量契约（`DEPLOYHUB_*`）

`deployhub sub` 调用 `exec` 执行链与 `finally` 收尾钩子时，不通过动态拼接 shell 命令行传参，统一通过子进程环境变量传递上下文：

| 环境变量 | 适用阶段 | 说明 |
| --- | --- | --- |
| `DEPLOYHUB_PUBLICATION_ID` | `exec` & `finally` | 当前发布单唯一 ID |
| `DEPLOYHUB_TOPIC` | `exec` & `finally` | `<branch>/<app>` |
| `DEPLOYHUB_BRANCH` | `exec` & `finally` | 分支名称（如 `main`） |
| `DEPLOYHUB_APP` | `exec` & `finally` | 应用名称（如 `demo-api`） |
| `DEPLOYHUB_VERSION` | `exec` & `finally` | 目标版本号或完整 Git Commit SHA |
| `DEPLOYHUB_MESSAGE` | `exec` & `finally` | 版本提交摘要 |
| `DEPLOYHUB_AUTHOR` | `exec` & `finally` | 提交作者 |
| `DEPLOYHUB_ACTOR` | `exec` & `finally` | 触发身份标识 |
| `DEPLOYHUB_METADATA_JSON` | `exec` & `finally` | 序列化后的 `metadata` JSON 字符串 |
| `DEPLOYHUB_HOST_ID` | `exec` & `finally` | 当前宿主机 `host_id` |
| `DEPLOYHUB_EXEC_STATUS` | 仅 `finally` | `succeeded` 或 `failed` |
| `DEPLOYHUB_EXEC_EXIT_CODE` | 仅 `finally` | 最终退出码（成功为 `0`，超时为 `124`） |
| `DEPLOYHUB_EXEC_FAILED_INDEX` | 仅 `finally` | 失败步骤序号（从 `1` 起；成功时为空字符串） |
| `DEPLOYHUB_EXEC_TOTAL` | 仅 `finally` | `exec` 步骤总数 |
| `DEPLOYHUB_EXEC_ERROR` | 仅 `finally` | 错误原因或末尾失败日志摘要（截断至 2048 字符） |
