#!/usr/bin/env python3
"""deployhub 发布端：推送并上线、发布版本、查询状态。单文件，只依赖 Python 3.8+ 标准库。

宿主机订阅守护端是独立的 Go 程序（deployhub sub），不在本文件中。
"""
import argparse
import base64
import http.client
import json
import os
import re
import signal
import subprocess
import sys
import time
import urllib.error
import urllib.parse
import urllib.request

VERSION = "0.3.0"

EXIT_OK, EXIT_FAILED, EXIT_NO_SUBSCRIBERS, EXIT_USAGE = 0, 1, 2, 64

REQUEST_TIMEOUT = 40
POLL_WAIT_MS = 15000
MAX_OUTAGE = 120  # 轮询连续失败超过该秒数即放弃，避免中继不可达时空等
CREATE_RETRIES = 4

BRANCH_RE = re.compile(r"[a-zA-Z0-9._/-]{1,64}")
APP_RE = re.compile(r"[a-z0-9][a-z0-9._-]{0,63}")
VERSION_RE = re.compile(r"[a-zA-Z0-9._+-]{1,64}")


class CommandError(Exception):
    def __init__(self, message, code=EXIT_FAILED):
        super().__init__(message)
        self.code = code


class HTTPStatusError(Exception):
    def __init__(self, status, message):
        super().__init__("HTTP %d: %s" % (status, message))
        self.status = status


def valid_branch(s):
    return bool(BRANCH_RE.fullmatch(s)) and ".." not in s and not s.startswith("/") and not s.endswith("/")


def valid_app(s):
    return bool(APP_RE.fullmatch(s))


def valid_version(s):
    return bool(VERSION_RE.fullmatch(s))


def say(text, stream=None):
    print(text, file=stream or sys.stdout, flush=True)


def first_line(s):
    return s.strip().split("\n", 1)[0].strip()[:500]


# ---- HTTP ----


class _NoRedirect(urllib.request.HTTPRedirectHandler):
    """不跟随重定向，避免把令牌带到其他地址。"""

    def redirect_request(self, *args, **kwargs):
        return None


def http_json(method, url, token="", payload=None, timeout=REQUEST_TIMEOUT, accept="application/json"):
    headers = {"User-Agent": "deployhub", "Accept": accept}
    if token:
        headers["Authorization"] = "Bearer " + token
    data = None
    if payload is not None:
        data = json.dumps(payload, ensure_ascii=False).encode("utf-8")
        headers["Content-Type"] = "application/json; charset=utf-8"
    handlers = [_NoRedirect()]
    if urllib.parse.urlsplit(url).hostname in ("localhost", "127.0.0.1", "::1"):
        handlers.append(urllib.request.ProxyHandler({}))
    req = urllib.request.Request(url, data=data, headers=headers, method=method)
    try:
        with urllib.request.build_opener(*handlers).open(req, timeout=timeout) as res:
            return json.loads(res.read().decode("utf-8"))
    except urllib.error.HTTPError as e:
        message = e.reason
        try:
            message = json.loads(e.read().decode("utf-8"))["error"]["message"] or message
        except (ValueError, KeyError, TypeError, OSError):
            pass
        raise HTTPStatusError(e.code, message) from None


# urllib 的网络错误、超时与连接中断均为 OSError 或 HTTPException；响应截断表现为 ValueError
TRANSIENT = (OSError, http.client.HTTPException, ValueError)


def retryable(err):
    return not isinstance(err, HTTPStatusError) or err.status >= 500 or err.status == 429


class Deadline:
    def __init__(self, seconds):
        self.seconds, self.end = seconds, time.monotonic() + seconds

    def sleep(self, seconds):
        self.check()
        time.sleep(max(0, min(seconds, self.end - time.monotonic())))
        self.check()

    def check(self):
        if time.monotonic() >= self.end:
            raise CommandError("等待超过 %d 秒，部署可能仍在进行" % self.seconds)


# ---- 令牌 ----


def github_oidc(env):
    """返回取令牌函数：向 Actions 运行时申请短期 OIDC 令牌，临近过期时自动续取。"""
    endpoint, request_token = env.get("ACTIONS_ID_TOKEN_REQUEST_URL"), env.get("ACTIONS_ID_TOKEN_REQUEST_TOKEN")
    if not endpoint or not request_token:
        raise CommandError("未获得 OIDC 能力：请在 Workflow 声明 permissions: { id-token: write }，或设置 DEPLOYHUB_TOKEN", EXIT_USAGE)
    parts = urllib.parse.urlsplit(endpoint)
    query = [(k, v) for k, v in urllib.parse.parse_qsl(parts.query) if k != "audience"] + [("audience", "deployhub")]
    url = urllib.parse.urlunsplit(parts._replace(query=urllib.parse.urlencode(query)))
    cache = {"token": "", "expires": 0}

    def source(refresh):
        if refresh or not cache["token"] or cache["expires"] - time.time() <= 60:
            token = http_json("GET", url, request_token).get("value")
            if not token:
                raise CommandError("申请 OIDC 令牌: 响应无效")
            cache.update(token=token, expires=jwt_expiry(token))
        return cache["token"]

    return source


def jwt_expiry(token):
    try:
        claims = token.split(".")[1]
        return int(json.loads(base64.urlsafe_b64decode(claims + "=" * (-len(claims) % 4)))["exp"])
    except (IndexError, ValueError, KeyError, TypeError):
        return 0


def token_source(command, env):
    # 不提供 --token 参数，避免令牌出现在进程列表与命令回显中
    token = env.get("DEPLOYHUB_TOKEN")
    if token:
        return lambda refresh: token
    if command == "gh-pub":
        return github_oidc(env)
    raise CommandError("缺少环境变量 DEPLOYHUB_TOKEN", EXIT_USAGE)


# ---- 中继服务端 ----


class Client:
    retry_delay = 2

    def __init__(self, url, token):
        parts = urllib.parse.urlsplit(url or "")
        if parts.scheme not in ("http", "https") or not parts.hostname:
            raise CommandError("中继地址必须是 https:// 地址（--url 或 DEPLOYHUB_URL）", EXIT_USAGE)
        if parts.scheme == "http" and parts.hostname not in ("localhost", "127.0.0.1", "::1"):
            raise CommandError("仅对本机地址允许明文 http://", EXIT_USAGE)
        self.base, self.token = url.rstrip("/"), token

    def call(self, method, path, payload=None):
        try:
            return http_json(method, self.base + path, self.token(False), payload)
        except HTTPStatusError as e:
            if e.status != 401:
                raise
            # GitHub OIDC 令牌有效期仅数分钟，长部署期间过期后刷新重试一次
            return http_json(method, self.base + path, self.token(True), payload)

    def status(self):
        return self.call("GET", "/api/v1/status")

    def create(self, request, deadline):
        for attempt in range(1, CREATE_RETRIES + 1):
            # 重试可能产生重复发布单，但宿主机按已部署基线跳过相同版本，不会重复部署
            try:
                return self.call("POST", "/api/v1/publications", request)["publication"]
            except (HTTPStatusError,) + TRANSIENT as e:
                if attempt == CREATE_RETRIES or not retryable(e):
                    raise
            deadline.sleep(self.retry_delay)

    def follow(self, publication_id, deadline, out):
        """持续输出日志，直至发布单得出结论且日志读尽。"""
        printer, offset, outage = Printer(out), 0, None
        path = "/api/v1/publications/%s?offset=%%d&wait_ms=%d" % (urllib.parse.quote(publication_id, safe=""), POLL_WAIT_MS)
        try:
            while True:
                deadline.check()
                try:
                    snap = self.call("GET", path % offset)
                except (HTTPStatusError,) + TRANSIENT as e:
                    outage = outage or time.monotonic()
                    if not retryable(e) or time.monotonic() - outage > MAX_OUTAGE:
                        raise
                    deadline.sleep(self.retry_delay)
                    continue
                outage = None
                printer.show(snap, offset)
                offset = snap["next_offset"]
                if snap["publication"]["status"] != "running" and offset >= snap["log_bytes"]:
                    return snap
        finally:
            printer.flush()


class Printer:
    """逐行输出并附加主机前缀；前缀同时使日志无法在行首伪造 CI 工作流指令。"""

    def __init__(self, out):
        self.out, self.partial, self.statuses = out, {}, {}

    def show(self, snap, offset):
        for r in snap.get("receipts") or []:
            if r["status"] == "running" and self.statuses.get(r["host_id"]) != "running":
                self.line(r["host_id"], "开始部署")
            self.statuses[r["host_id"]] = r["status"]
        for c in snap.get("logs") or []:
            if c["offset"] > offset:
                self.line(c["host_id"], "[中继已省略 %d 字节日志]" % (c["offset"] - offset))
            offset = c["offset"] + len(c["text"].encode("utf-8", "surrogatepass"))
            lines = (self.partial.get(c["host_id"], "") + c["text"]).split("\n")
            self.partial[c["host_id"]] = lines.pop()
            for text in lines:
                self.line(c["host_id"], text)

    def line(self, host, text):
        # 进度条类输出只保留最后一次刷新，避免裸 \r 造成行首内容
        say("[%s] %s" % (host, text.rstrip("\r").rsplit("\r", 1)[-1]), self.out)

    def flush(self):
        for host, text in self.partial.items():
            if text:
                self.line(host, text)
        self.partial = {}


def deliver(client, request, deadline, no_wait=False, allow_none=False):
    """创建发布单，跟随部署日志，并按目标主机结论返回退出码。"""
    try:
        pub = client.create(request, deadline)
    except (HTTPStatusError,) + TRANSIENT as e:
        raise CommandError("发布失败: %s" % e)
    say("已发布 %s@%s（%s），目标主机: %s" % (pub["topic"], pub["version"], pub["id"], ", ".join(pub["target_hosts"]) or "-"))
    if no_wait:
        return EXIT_OK
    if pub["status"] == "no_subscribers":
        say("没有在线主机订阅该主题；版本已保留，主机上线后会自动追平", sys.stderr)
        return EXIT_OK if allow_none else EXIT_NO_SUBSCRIBERS
    try:
        snap = client.follow(pub["id"], deadline, sys.stdout)
    except (CommandError, HTTPStatusError) + TRANSIENT as e:
        raise CommandError("无法确认部署结果: %s" % e)
    say("\n部署结果:")
    for r in snap["receipts"]:
        if not r["targeted"]:
            continue
        line = "  %s: %s" % (r["host_id"], r["status"])
        if r["status"] == "failed" and r.get("exit_code") is not None:
            line += "（退出码 %d）" % r["exit_code"]
        if r.get("detail"):
            line += " " + r["detail"].replace("\n", " ")
        say(line)
    return EXIT_OK if snap["publication"]["status"] == "succeeded" else EXIT_FAILED


# ---- CI 参数采集 ----


def _metadata(env, keys):
    return {k: env[name] for k, name in keys.items() if env.get(name)}


def _base_name(slug):
    return slug.rstrip("/").rsplit("/", 1)[-1].lower()


def from_github(env):
    request = {
        "app": _base_name(env.get("GITHUB_REPOSITORY", "")), "version": env.get("GITHUB_SHA", ""),
        "author": env.get("GITHUB_ACTOR", ""), "message": "",
        "branch": env.get("GITHUB_REF_NAME", "") if env.get("GITHUB_REF_TYPE") == "branch" else "",
        "metadata": _metadata(env, {"run_id": "GITHUB_RUN_ID", "run_attempt": "GITHUB_RUN_ATTEMPT", "workflow": "GITHUB_WORKFLOW"}),
    }
    try:
        with open(env.get("GITHUB_EVENT_PATH", ""), encoding="utf-8") as f:
            request["message"] = first_line(json.load(f)["head_commit"]["message"])
    except (OSError, ValueError, KeyError, TypeError):
        pass
    return request


def from_cnb(env):
    return {
        "app": _base_name(env.get("CNB_REPO_SLUG", "")), "version": env.get("CNB_COMMIT", ""),
        "author": env.get("CNB_BUILD_USER", ""), "message": first_line(env.get("CNB_COMMIT_MESSAGE", "")),
        # 标签构建时 CNB_BRANCH 是标签名，不能当作分支发布
        "branch": "" if env.get("CNB_IS_TAG") == "true" else env.get("CNB_BRANCH", ""),
        "metadata": _metadata(env, {"build_id": "CNB_BUILD_ID"}),
    }


# ---- 本地仓库 ----

GITHUB_REMOTE_RE = re.compile(
    r"(?:https://(?:[^@/]+@)?|ssh://git@|git@)(?:ssh\.)?github\.com(?::\d+/|[:/])([^/]+/[^/]+?)(?:\.git)?/?")


def github_repo(url):
    """返回 owner/name；远端不是 GitHub 时返回空字符串。"""
    m = GITHUB_REMOTE_RE.fullmatch(url)
    return m.group(1) if m else ""


def repo_name(url):
    m = re.search(r"([^/:\\]+?)(?:\.git)?/?$", url)
    return m.group(1).lower() if m else ""


def git(*args, check=True):
    try:
        r = subprocess.run(["git"] + list(args), stdout=subprocess.PIPE, stderr=subprocess.PIPE)
    except FileNotFoundError:
        raise CommandError("未找到 git 命令", EXIT_USAGE)
    if r.returncode and check:
        raise CommandError("git %s: %s" % (args[0], r.stderr.decode("utf-8", "replace").strip()), EXIT_USAGE)
    return r.stdout.decode("utf-8", "replace").strip() if r.returncode == 0 else ""


def inspect_commit():
    branch = git("symbolic-ref", "--short", "-q", "HEAD", check=False)
    if not branch:
        raise CommandError("需要在 git 仓库的某个分支上执行", EXIT_USAGE)
    remote = git("config", "branch.%s.remote" % branch, check=False) or "origin"
    return {
        "branch": branch, "sha": git("rev-parse", "HEAD"), "remote": remote, "url": git("remote", "get-url", "--push", remote),
        "message": git("log", "-1", "--format=%s"), "author": git("log", "-1", "--format=%an"),
        "dirty": bool(git("status", "--porcelain")),
    }


def push_commit(commit):
    # 只推送已检查的提交，不带标签；远端有本地没有的提交时失败
    refspec = "%s:refs/heads/%s" % (commit["sha"], commit["branch"])
    if subprocess.run(["git", "push", commit["remote"], refspec], stderr=subprocess.STDOUT).returncode:
        raise CommandError("推送失败，未发布")


# ---- GitHub Actions ----


def github_token(env):
    """依次取环境变量、gh 登录态与 git 凭据；公开仓库没有令牌也可查询。"""
    for name in ("GH_TOKEN", "GITHUB_TOKEN"):
        if env.get(name):
            return env[name]
    try:
        r = subprocess.run(["gh", "auth", "token"], stdout=subprocess.PIPE, stderr=subprocess.DEVNULL)
        if r.returncode == 0 and r.stdout.strip():
            return r.stdout.decode().strip()
    except OSError:
        pass
    r = subprocess.run(["git", "credential", "fill"], input=b"protocol=https\nhost=github.com\n\n", stdout=subprocess.PIPE,
                       stderr=subprocess.DEVNULL, env=dict(os.environ, GIT_TERMINAL_PROMPT="0", GCM_INTERACTIVE="never"))
    for line in r.stdout.decode("utf-8", "replace").splitlines():
        if line.startswith("password="):
            return line[len("password="):].strip()
    return ""


class GitHubCI:
    api, appear, outage = "https://api.github.com", 120, 120

    def __init__(self, token):
        self.token = token
        self.poll = 5 if token else 30  # 匿名查询每小时限 60 次

    def runs(self, repo, branch, sha):
        query = urllib.parse.urlencode({"head_sha": sha, "event": "push", "per_page": 100})
        body = http_json("GET", "%s/repos/%s/actions/runs?%s" % (self.api, repo, query), self.token, accept="application/vnd.github+json")
        # 标签推送的 event 同为 push，以 head_branch 区分
        return [r for r in body["workflow_runs"] if r["head_branch"] == branch]

    def wait(self, repo, branch, sha, deadline):
        """等待提交在该分支上的全部推送运行结束，全部通过时返回最大的 run_id。"""
        started = last_ok = time.monotonic()
        announced = set()
        while True:
            try:
                runs = self.runs(repo, branch, sha)
            except (HTTPStatusError,) + TRANSIENT as e:
                if isinstance(e, HTTPStatusError) and e.status in (401, 404):
                    raise CommandError("GitHub API 返回 %s，请检查 GitHub 令牌对 %s 的 Actions 读取权限" % (e, repo))
                if time.monotonic() - last_ok > self.outage:
                    raise CommandError("查询 CI 失败: %s" % e)
                deadline.sleep(self.poll)
                continue
            last_ok = time.monotonic()
            if not runs and last_ok - started > self.appear:
                raise CommandError("未发现该提交触发的 GitHub Actions 运行；仓库没有 CI 时使用 --no-ci")
            for r in runs:
                if r["id"] not in announced:
                    announced.add(r["id"])
                    say("等待 CI: %s %s" % (r.get("name"), r.get("html_url")))
                if r["status"] == "completed" and r["conclusion"] not in ("success", "skipped", "neutral"):
                    raise CommandError("CI 未通过（%s）: %s" % (r["conclusion"], r.get("html_url")))
            if runs and all(r["status"] == "completed" for r in runs):
                if not any(r["conclusion"] == "success" for r in runs):
                    raise CommandError("CI 全部被跳过，没有可发布的构建")
                return max(r["id"] for r in runs)
            deadline.sleep(self.poll)


# ---- 命令 ----


def cmd_ship(args, env):
    client = Client(args.url, token_source("ship", env))
    deadline = Deadline(args.timeout)
    commit = inspect_commit()
    app = args.app or repo_name(commit["url"])
    if not valid_app(app) or not valid_branch(commit["branch"]):
        raise CommandError("应用名 %r 或分支名 %r 不合规" % (app, commit["branch"]), EXIT_USAGE)
    repo = github_repo(commit["url"])
    if not repo and not args.no_ci:
        raise CommandError("目前只能等待 GitHub 的 CI；其他平台请自行确认 CI 通过后加 --no-ci", EXIT_USAGE)
    # 推送前先确认服务端可达且令牌有效，避免等完 CI 才失败
    try:
        client.status()
    except (HTTPStatusError,) + TRANSIENT as e:
        raise CommandError("无法访问中继服务端，尚未推送: %s" % e)
    if commit["dirty"]:
        say("注意: 工作区有未提交的修改，不会包含在本次发布中", sys.stderr)

    say("推送 %s@%s" % (commit["branch"], commit["sha"][:12]))
    push_commit(commit)
    request = {"branch": commit["branch"], "app": app, "version": commit["sha"],
               "author": commit["author"][:128], "message": commit["message"][:500], "metadata": {}}
    if not args.no_ci:
        try:
            run_id = GitHubCI(github_token(env)).wait(repo, commit["branch"], commit["sha"], deadline)
        except CommandError as e:
            raise CommandError("已推送但未发布: %s" % e)
        say("CI 已通过")
        request["metadata"]["run_id"] = str(run_id)
        request["reject_stale"] = True
    return deliver(client, request, deadline, allow_none=args.allow_no_subscribers)


def cmd_publish(args, env):
    request = {"gh-pub": from_github, "cnb-pub": from_cnb}.get(args.command, lambda _: {"metadata": {}})(env)
    for key in ("branch", "app", "version", "message", "author"):
        value = getattr(args, key)
        request[key] = value if value is not None else request.get(key, "")
    request["metadata"].update(args.metadata or [])
    for key, valid in (("branch", valid_branch), ("app", valid_app), ("version", valid_version)):
        if not valid(request[key]):
            raise CommandError("--%s 缺失或不合规" % key, EXIT_USAGE)
    client = Client(args.url, token_source(args.command, env))
    return deliver(client, request, Deadline(args.timeout), args.no_wait, args.allow_no_subscribers)


def cmd_status(args, env):
    client = Client(args.url, token_source("status", env))
    try:
        st = client.status()
    except (HTTPStatusError,) + TRANSIENT as e:
        raise CommandError("查询失败: %s" % e)
    if args.json:
        say(json.dumps(st, ensure_ascii=False, indent=2))
        return EXIT_OK

    def at(ms):
        return time.strftime("%Y-%m-%d %H:%M:%S", time.localtime(ms / 1000))

    def yes(v):
        return "yes" if v else "no"

    def short(v):
        return (v[:12] if len(v) == 40 else v) if v else "-"

    def table(rows):
        widths = [max(len(r[i]) for r in rows) for i in range(len(rows[0]))]
        for r in rows:
            say("  ".join(c.ljust(w) for c, w in zip(r, widths)).rstrip())

    table([("HOST", "ONLINE", "LAST SEEN", "CLIENT", "TOPICS")] + [
        (h["host_id"], yes(h["online"]), at(h["last_seen_at"]), h["app_version"] or "-", str(len(h["subscriptions"]))) for h in st["hosts"]])
    rows = [("TOPIC", "RETAINED", "UPDATED", "HOST", "BASELINE", "IN SYNC", "LAST RECEIPT")]
    for t in st["topics"]:
        head = (t["topic"], short(t["version"]), at(t["updated_at"]))
        rows += [head + (h["host_id"], short(h["baseline_version"]), yes(h["in_sync"]), (h["last_receipt"] or {}).get("status", "-"))
                 for h in t["hosts"]] or [head + ("-",) * 4]
    say("")
    table(rows)
    return EXIT_OK


class Parser(argparse.ArgumentParser):
    def error(self, message):
        self.print_usage(sys.stderr)
        self.exit(EXIT_USAGE, "参数错误: %s\n" % message)


def duration(text):
    m = re.fullmatch(r"(\d+)([smh]?)", text)
    if not m or int(m.group(1)) == 0:
        raise argparse.ArgumentTypeError("格式应为 90s、30m 或 1h")
    return int(m.group(1)) * {"": 1, "s": 1, "m": 60, "h": 3600}[m.group(2)]


def key_value(text):
    key, sep, value = text.partition("=")
    if not sep or not key:
        raise argparse.ArgumentTypeError("格式应为 key=value")
    return key, value


def build_parser(env):
    parser = Parser(prog="deployhub.py", description="deployhub 发布端",
                    epilog="退出码: 0 成功；1 部署失败、CI 未通过或请求错误；2 无在线订阅主机；64 参数错误")
    sub = parser.add_subparsers(dest="command", required=True, metavar="<命令>", parser_class=Parser)

    def add(name, help_text, run, deploys=True):
        p = sub.add_parser(name, help=help_text, description=help_text)
        p.set_defaults(run=run)
        p.add_argument("--url", default=env.get("DEPLOYHUB_URL", ""), help="中继服务端地址（默认取 DEPLOYHUB_URL）")
        if deploys:
            p.add_argument("--allow-no-subscribers", action="store_true", help="无在线订阅主机时仍返回 0")
            p.add_argument("--timeout", type=duration, default=1800, help="等待结果的总上限，默认 30m")
        return p

    p = add("ship", "推送当前分支，等待 CI 通过后发布，并显示部署结果", cmd_ship)
    p.add_argument("--app", default="", help="应用名（默认为小写仓库名）")
    p.add_argument("--no-ci", action="store_true", help="不等待 CI，推送后直接发布；用于没有 CI 或非 GitHub 仓库，此时不检查版本新旧")
    for name, text in (("pub", "以显式参数发布版本"), ("gh-pub", "在 GitHub Actions 中发布（自动采集参数，默认使用 OIDC 鉴权）"),
                       ("cnb-pub", "在 CNB 流水线中发布（自动采集参数）")):
        p = add(name, text, cmd_publish)
        for key, label in (("branch", "分支名"), ("app", "应用名"), ("version", "版本号或提交 SHA"), ("message", "变更摘要"), ("author", "作者")):
            p.add_argument("--" + key, help=label)
        p.add_argument("--metadata", type=key_value, action="append", help="附加元数据 key=value，可重复")
        p.add_argument("--no-wait", action="store_true", help="仅广播，不等待部署结果")
    p = add("status", "查询主机在线状态与各主题版本", cmd_status, deploys=False)
    p.add_argument("--json", action="store_true", help="输出 JSON")
    parser.add_argument("--version", action="version", version="deployhub.py " + VERSION)
    return parser


def main(argv=None, env=None):
    env = os.environ if env is None else env
    for stream in (sys.stdout, sys.stderr):
        if hasattr(stream, "reconfigure"):
            stream.reconfigure(encoding="utf-8", errors="replace")
    args = build_parser(env).parse_args(argv)
    try:
        return args.run(args, env)
    except CommandError as e:
        say(str(e), sys.stderr)
        return e.code


def _terminate(*_):
    raise KeyboardInterrupt


if __name__ == "__main__":
    signal.signal(signal.SIGTERM, _terminate)
    try:
        sys.exit(main())
    except KeyboardInterrupt:
        say("已中断；已发布的部署会继续在主机上执行", sys.stderr)
        sys.exit(EXIT_FAILED)
