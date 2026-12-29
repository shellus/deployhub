# 采用独立 Cloudflare Durable Object 作为中继总台

将 `deployhub` 中继总台作为完全独立的 Cloudflare Worker + SQLite Durable Object 服务部署，不集成进任何自托管业务容器或资产管理服务内部。

## Considered Options

- **方案 1（不采用）**：将发布中继端点合并进现有的自托管资产服务进程。缺点是存在“自更新死锁”——当通过该通道升级该自托管服务自身时，容器重启会当场掐断正在回传日志的 WebSocket 与 CI 等待连接；若新版本启动崩溃，发布控制面本身随之瘫痪导致无法远程自救，且扩大了静态资产库的安全爆炸半径。
- **方案 2（不采用）**：在每台部署主机为每个代码仓库运行官方自托管 CI Runner。缺点是个人代码托管账号不支持多仓库共享同一 Runner，每个 `.NET` Runner 常驻消耗超过 110 MB 内存，在 2 GiB 等小内存机器上难以扩展。
- **方案 3（已选定）**：中继总台独立运行于 Cloudflare Worker + 单例 SQLite Durable Object（开启 WebSocket Hibernation 与底层自动 `ping`/`pong` 保活）；每台部署主机仅运行一个常驻约 6 MB 内存的静态 Go 守护进程 `deployhub sub` 同时服务本机所有项目。

## Consequences

- 中继总台对所有自托管主机与业务服务保持零依赖，任意服务器断电、重启或业务容器发布失败均不影响发布总台在线；空闲期无计算计费，长期维持零成本运行。
- CI 触发采用“异步创建发布单 + 按字节偏移增量拉取日志”的两段式 HTTP 协议，避免长时间部署撞上边缘网关单次请求约 100 秒的超时限制。
