# 发布广播、离线追平与双向回执

## 功能概述

`deployhub` 负责在构建流水线与一台或多台目标服务器之间完成三件事：

1. **按主题广播更新宣告**：触发方在制品上传完成后向 `<branch>/<app>` 发布新版本号与变更摘要；所有订阅该主题的主机同时收到通知。
2. **同步回传终端日志与成败状态**：触发命令默认持续读取各订阅主机执行部署脚本的实时输出，并按所有目标主机的最终退出码决定本次 CI 步骤的成功或失败。
3. **离线主机重连自动追平**：订阅主机维护或重启期间错过的版本更新，在重新连上中继总台后自动与本机已部署基线比对并补追最新版本，已成功部署过的相同版本不重复执行。

## 核心用户流程

### 1. CI 触发同步发布并验明结果

```mermaid
sequenceDiagram
    participant CI as CI 流水线 (deployhub.py gh-pub)
    participant Hub as 中继总台 (Worker + DO)
    participant Host as 订阅主机 (deployhub sub)

    CI->>CI: 按原生生态推送镜像或归档构建物
    CI->>Hub: POST /api/v1/publications (branch, app, version, metadata)
    Hub->>Hub: 更新该主题保留版本并登记发布单
    Hub-->>CI: 201 Created (publication_id, matched_hosts)
    Hub->>Host: WebSocket 下发 publish 事件
    Host->>Host: 核对已部署基线 -> 按序运行 exec 执行链
    loop 执行期间
        Host->>Hub: WebSocket 上报日志分片 (log_chunk)
        CI->>Hub: GET /api/v1/publications/{id}?offset=N
        Hub-->>CI: 返回新增日志与各主机状态
    end
    Host->>Host: 运行 finally 收尾钩子
    Host->>Hub: WebSocket 上报完成回执 (exit_code, status)
    CI->>Hub: GET /api/v1/publications/{id}?offset=M
    Hub-->>CI: status = succeeded / failed
```

判定规则：

- 当目标主题下至少有一台在线订阅主机且全部在线订阅主机的执行链返回 `exit_code == 0` 时，发布单状态记为 `succeeded`，`deployhub.py pub` 以退出码 `0` 结束。
- 任一订阅主机执行链返回非零退出码或执行超时，发布单状态记为 `failed`，`deployhub.py pub` 输出失败主机名称及末尾错误日志并以退出码 `1` 结束。
- 主机因版本已部署或排队期间被更新的版本取代而回报 `skipped` 时，不视为失败。
- 若触发时目标主题无任何在线订阅主机：默认判定为失败（退出码 `2`）以防无人接收时误报上线成功；仅在显式指定 `--allow-no-subscribers` 或 `--no-wait` 时仅更新保留版本并返回 `0`。

### 2. 从本地仓库发布

`deployhub.py ship` 在代码仓库目录中执行：

1. 确认中继总台可达且令牌有效，否则不推送；
2. 推送当前提交，远端有本地没有的提交时停止；
3. 等待该提交在当前分支触发的 GitHub Actions 全部结束，任一失败或被取消即停止，不发布；
4. 创建发布单并跟随部署，判定规则与上文相同；期间若已有较新的构建发布，则本次发布被拒绝。

### 3. GitHub Webhook 触发

代码仓库不含部署配置时，由 GitHub 在指定工作流成功后通知中继总台，总台校验签名与来源后创建发布单，后续广播与执行流程相同。工作流不等待部署结果，结果通过 `deployhub.py status` 查询，或由宿主机收尾钩子主动通知。

### 4. 订阅主机启动与断线重连追平

订阅主机启动或网络闪断重连时，中继总台在握手确认帧中下发该主机所订阅全部主题当前的保留版本（Retained Version）：

| 本机 `state.json` 已部署基线 | 中继总台当前保留版本 | 订阅主机行为 |
| --- | --- | --- |
| 无记录，且配置 `initial_sync: skip`（默认） | `v1.2.0` | 将 `v1.2.0` 记作初始基线，避免新装守护进程误触发未经授权的重部署 |
| 无记录，且配置 `initial_sync: deploy` | `v1.2.0` | 立即拉取并部署 `v1.2.0`，成功后写入基线 |
| `v1.2.0` | `v1.2.0` | 版本一致，静默跳过，不重复执行部署脚本 |
| `v1.1.0` | `v1.2.0` | 判定停机期间存在遗漏更新，自动创建追平执行并更新基线至 `v1.2.0` |

无记录指该主题从未执行过：若首次执行即失败，后续按“存在遗漏更新”处理，不会把失败版本登记为基线。`initial_sync` 在 `config.yaml` 的每条订阅中单独设置。

### 5. 全局状态盘点（`deployhub.py status`）

运维人员或自动化 Agent 执行 `deployhub.py status` 时，服务端汇总返回：

- 当前在线与离线的订阅主机清单、最后心跳时间与各自订阅的主题；
- 每个主题当前的保留版本号、发布时间、发布者，以及各订阅主机最后一次上报的已部署基线版本号与部署状态（一眼识别是否存在版本漂移主机）。
