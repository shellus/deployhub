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

1. **静态管理/发布令牌**：匹配 Worker Secret `PUBLISH_TOKENS_JSON`（支持配置全局发布令牌、只读 `status` 令牌或限定 `allowed_apps` 的项目级令牌，适用于 CNB 或其他 CI 平台）。
2. **GitHub Actions OIDC JWT 免密鉴权**：当令牌为三段式 JWT 且 `iss == "https://token.actions.githubusercontent.com"` 时：
   - 向 `https://token.actions.githubusercontent.com/.well-known/jwks` 获取并缓存公钥验证 RS256 签名、`exp` 与 `aud == "deployhub"`（客户端请求 OIDC 令牌时指定 `audience=deployhub`）；
   - 校验 `repository_owner` 属于 Worker 配置的 `ALLOWED_GITHUB_OWNERS` 白名单；
   - 默认校验声明的应用名 `app` 与仓库名一致（或满足映射表），且仅允许分支引用（`ref_type == "branch"`）发布对应 `branch` 主题，防止分支伪造越权触发 `main` 生产环境。

### 2. 宿主机 WebSocket 鉴权

宿主机连接 `wss://<domain>/ws` 时通过请求头提供：

- `X-Deployhub-Host: <host_id>`
- `Authorization: Bearer <host_token>`

Worker 在升级 WebSocket 前校验 `HOST_TOKENS_JSON` 中 `host_id -> sha256(host_token)` 的绑定关系；校验失败直接拒绝升级并返回 `401`，不唤醒或污染连接池。

---

## HTTP 接口规范

| 方法与路径 | 权限 | 说明 |
| --- | --- | --- |
| `GET /api/v1/health` | 公开 | 返回 `{ "status": "ok", "server_time": 1798443289332 }` |
| `GET /api/v1/status` | 发布或只读令牌 | 返回在线/离线主机清单、各主题保留版本与各主机当前已部署基线 |
| `POST /api/v1/publications` | 发布令牌 / GitHub OIDC | 创建发布单、刷新主题保留版本并唤醒全部订阅该主题的在线主机 |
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
    "created_at": 1798443289332
  }
}
```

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
    }
  }
  ```
- **`receipt_start`**：`{ "type": "receipt_start", "publication_id": "pub_01j...", "topic": "main/demo-api", "version": "7e03646..." }`
- **`receipt_log`**：`{ "type": "receipt_log", "publication_id": "pub_01j...", "chunk": "线上健康检查通过...\n" }`
- **`receipt_done`**：
  ```json
  {
    "type": "receipt_done",
    "publication_id": "pub_01j...",
    "topic": "main/demo-api",
    "version": "7e03646...",
    "status": "succeeded",
    "exit_code": 0
  }
  ```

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
        "publication_id": "pub_01j..."
      }
    ]
  }
  ```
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
