---
name: deployhub
description: Use when deploying or releasing a project through DeployHub, shipping committed code to production, checking which version each host runs, or rolling back to an earlier version. Provides a single-file Python CLI (ship / pub / status) that pushes, waits for CI, publishes the version and streams deployment logs.
---

# DeployHub 发布

`<skill-dir>/deployhub.py` 是单文件工具，只需要 Python 3.8+ 和 git，适用于 Windows、macOS 与 Linux。`<skill-dir>` 为本技能的安装目录；Windows 用 `python`，其他系统用 `python3`。

运行前需要环境变量 `DEPLOYHUB_URL` 与 `DEPLOYHUB_TOKEN`。令牌按项目签发，从本环境的凭据库注入，不写入命令行参数或仓库文件。

## 上线

提交完成后，在代码仓库目录执行：

```sh
python3 <skill-dir>/deployhub.py ship
```

依次推送当前分支、等待该提交的 GitHub Actions 全部通过、发布版本，并实时显示部署日志。

- 退出码 `0` 才算上线完成。只执行 `git push` 不会上线。
- 代码在网页上合并后，拉取最新提交，再执行同一命令。
- 仓库名与应用名不同时加 `--app <应用名>`。
- 代码不在 GitHub 上或没有 CI 时加 `--no-ci`，并先自行确认构建物已经发布。

| 退出码 | 含义 | 处理 |
|---|---|---|
| `1` | 推送失败、CI 未通过、版本已过时或部署失败 | 按输出定位；提示版本已过时说明已有更新的构建上线，不要强行覆盖 |
| `2` | 没有在线主机订阅该应用 | 用 `status` 检查主机是否在线、是否订阅 |
| `64` | 参数、环境变量或所在目录不正确 | 按提示修正 |

等待期间中断命令，不会停止主机上已经开始的部署，用 `status` 查看结果。

## 查询与回退

```sh
python3 <skill-dir>/deployhub.py status
python3 <skill-dir>/deployhub.py pub --branch main --app <应用名> --version <完整提交号>
```

`pub` 不推送代码，也不检查 CI 和版本新旧，用于回退到指定版本；该版本的构建物必须仍然存在。

## 限制

- 只负责更新。首次部署所需的域名、反向代理、部署脚本和主机订阅须预先配好。
- 只传递版本号，构建物由主机上的部署脚本自行拉取。
