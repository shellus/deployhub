# deployhub 项目协作与安全规则

- **公开仓库零隐私泄露红线**：本仓库为 GitHub 公开仓库。真实域名、IP、端口、主机名、内部项目清单、账号及任何密钥严禁进入 Git（含测试夹具、注释、提交历史与 CI 配置）；测试与示例一律使用合成数据（如 `cd.example.com`、`prod-node-1`、`demo-api`）。本机开发与私有部署拓扑仅写入被 `.gitignore` 忽略的 `README.local.md`。
- **术语一致性**：代码标识符、接口字段与文档严格遵循 `GLOSSARY.md` 定义的领域术语。
- **信号与制品彻底解耦**：`deployhub` 只传输版本更新通知（`<branch>/<app>@<version>`）、执行状态和终端日志流，不提供构建物对象存储、二进制上传中转或制品代理能力；构建物由触发方按其所在生态（如 GHCR、GitHub Release、CNB 制品库、Git 仓库）自行存储。
- **零动态命令与零外部 URL 注入**：发布消息严禁携带可执行 shell 字符串或动态下载/仓库 URL。宿主机 `deployhub sub` 只读取本机 `root` 持有的只读 `config.yaml`，校验 `branch`、`app`、`version` 满足严格安全字符集（`^[a-zA-Z0-9._-]{1,64}$`）后，仅通过 `DEPLOYHUB_*` 环境变量向本机白名单预置命令传递元数据。
- **双向回执避免单向盲发**：`pub` / `gh-pub` / `cnb-pub` 默认须等待目标主题下所有预期或在线订阅主机完成 `exec` 链并实时流式输出宿主机日志；任一订阅主机返回非零退出码时，发布命令必须以非零状态码退出，确保 CI 流水线与自动化编码 Agent 准确感知部署失败，仅显式传入 `--no-wait` 时允许异步返回。GitHub Webhook 触发不经过发布命令，部署结果由 `status` 与收尾钩子提供。
- **保留态与本地状态幂等**：服务端为每个 `<branch>/<app>` 保留最新一条期望版本记录；订阅端必须在本地 `state.json` 原子记录各主题最近一次成功部署的 `version`，在重连同步保留态或收到重复消息时自动跳过已成功部署的相同版本，无需人工开关“跳过保留消息”参数。
- **平台运行时边界**：服务端采用 Cloudflare Worker + SQLite Durable Object 并启用 WebSocket Hibernation API 与底层 `ping`/`pong` 自动应答以保持零空闲计费；发布任务采用异步创建任务单（`POST /api/v1/publications`）加偏移量增量拉取日志（`GET /api/v1/publications/{id}`）的两段式交互，规避边缘网关单次 HTTP 请求约 100 秒的墙钟超时限制。
- **零第三方运行时依赖**：宿主机订阅守护端编译为纯静态 Go 单二进制（`CGO_ENABLED=0`）；发布端为单文件 Python（`skills/deployhub/deployhub.py`），只用标准库并兼容 Python 3.8+，同时作为技能分发给 Agent。发布逻辑只在该文件实现，不在 Go 中重复。
- **提交规范**：提交前必须执行 `git status`、`git diff`、自动化单元测试及公开仓库敏感词扫描；提交消息使用 `feat:`、`fix:`、`docs:` 等前缀写明具体行为变化，严禁添加任何 AI 署名。
