"""发布端单元测试：python3 -m unittest discover -s tests"""
import base64
import contextlib
import importlib.util
import io
import json
import os
import subprocess
import tempfile
import threading
import time
import unittest
from http.server import BaseHTTPRequestHandler, HTTPServer
from pathlib import Path
from urllib.parse import parse_qs, urlsplit

SCRIPT = Path(__file__).resolve().parent.parent / "skills" / "deployhub" / "deployhub.py"
spec = importlib.util.spec_from_file_location("deployhub", str(SCRIPT))
dh = importlib.util.module_from_spec(spec)
spec.loader.exec_module(dh)


@contextlib.contextmanager
def server(handle):
    """handle(method, url, headers, body) 返回 (状态码, 对象)。"""

    class Handler(BaseHTTPRequestHandler):
        def _serve(self):
            body = self.rfile.read(int(self.headers.get("Content-Length") or 0))
            code, obj = handle(self.command, urlsplit(self.path), self.headers, json.loads(body or b"null"))
            data = json.dumps(obj).encode()
            self.send_response(code)
            if code == 302:
                self.send_header("Location", obj["location"])
            self.send_header("Content-Length", str(len(data)))
            self.end_headers()
            self.wfile.write(data)

        do_GET = do_POST = _serve

        def log_message(self, *args):
            pass

    srv = HTTPServer(("127.0.0.1", 0), Handler)
    threading.Thread(target=srv.serve_forever, kwargs={"poll_interval": 0.01}, daemon=True).start()
    try:
        yield "http://127.0.0.1:%d" % srv.server_port
    finally:
        srv.shutdown()
        srv.server_close()


def run_main(argv, env):
    out, err = io.StringIO(), io.StringIO()
    with contextlib.redirect_stdout(out), contextlib.redirect_stderr(err):
        try:
            code = dh.main(argv, env)
        except SystemExit as e:
            code = e.code
    return code, out.getvalue(), err.getvalue()


class CollectTest(unittest.TestCase):
    def test_from_github(self):
        with tempfile.TemporaryDirectory() as d:
            event = Path(d, "event.json")
            event.write_text(json.dumps({"head_commit": {"message": "fix: health check\n\nbody"}}), encoding="utf-8")
            env = {"GITHUB_REPOSITORY": "example-org/Demo-API", "GITHUB_SHA": "7e03646", "GITHUB_ACTOR": "octocat",
                   "GITHUB_RUN_ID": "1024", "GITHUB_REF_TYPE": "branch", "GITHUB_REF_NAME": "main", "GITHUB_EVENT_PATH": str(event)}
            self.assertEqual(dh.from_github(env), {
                "app": "demo-api", "branch": "main", "version": "7e03646", "author": "octocat",
                "message": "fix: health check", "metadata": {"run_id": "1024"}})
            self.assertEqual(dh.from_github(dict(env, GITHUB_REF_TYPE="tag"))["branch"], "")

    def test_from_cnb(self):
        env = {"CNB_REPO_SLUG": "example-org/group/demo-api", "CNB_BRANCH": "main", "CNB_COMMIT": "abc",
               "CNB_BUILD_USER": "octocat", "CNB_COMMIT_MESSAGE": "feat: x\n\ny", "CNB_BUILD_ID": "b1"}
        self.assertEqual(dh.from_cnb(env), {
            "app": "demo-api", "branch": "main", "version": "abc", "author": "octocat", "message": "feat: x", "metadata": {"build_id": "b1"}})
        self.assertEqual(dh.from_cnb(dict(env, CNB_IS_TAG="true"))["branch"], "")

    def test_remote_urls(self):
        for url, want in {
            "https://github.com/example-org/Demo-API.git": ("example-org/Demo-API", "demo-api"),
            "https://user@github.com/example-org/demo-api": ("example-org/demo-api", "demo-api"),
            "git@github.com:example-org/demo-api.git": ("example-org/demo-api", "demo-api"),
            "ssh://git@ssh.github.com:443/example-org/demo-api.git": ("example-org/demo-api", "demo-api"),
            "https://git.example.com/example-org/demo-api.git": ("", "demo-api"),
            "https://git.example.com/github.com/example-org/api.git": ("", "api"),
            "https://github.com.example.com/example-org/api.git": ("", "api"),
        }.items():
            self.assertEqual((dh.github_repo(url), dh.repo_name(url)), want, url)

    def test_identifiers(self):
        self.assertTrue(dh.valid_branch("feature/x") and dh.valid_app("demo-api") and dh.valid_version("v1.0+1"))
        for bad in ("", "../x", "/x", "x/", "a b", "main\n"):
            self.assertFalse(dh.valid_branch(bad), bad)
        self.assertFalse(dh.valid_app("Demo") or dh.valid_app("a\n") or dh.valid_version("a;b"))


class ClientTest(unittest.TestCase):
    def client(self, url, token=lambda refresh: "t"):
        c = dh.Client(url, token)
        c.retry_delay = 0.001
        return c

    def test_oidc_token_is_cached_and_refreshed(self):
        state = {"issued": 0, "life": 300}

        def handle(method, url, headers, body):
            q = parse_qs(url.query)
            if q != {"audience": ["deployhub"], "api-version": ["2.0"]} or headers["Authorization"] != "Bearer req":
                return 400, {}
            state["issued"] += 1
            claims = json.dumps({"exp": int(time.time()) + state["life"], "n": state["issued"]}).encode()
            return 200, {"value": "h.%s.s" % base64.urlsafe_b64encode(claims).decode().rstrip("=")}

        with server(handle) as url:
            source = dh.github_oidc({"ACTIONS_ID_TOKEN_REQUEST_URL": url + "?api-version=2.0", "ACTIONS_ID_TOKEN_REQUEST_TOKEN": "req"})
            self.assertEqual(source(False), source(False))
            self.assertEqual(state["issued"], 1)
            state["life"] = 10  # 临近过期的令牌下次必须续取
            source(True)
            source(False)
            self.assertEqual(state["issued"], 3)
        with self.assertRaises(dh.CommandError):
            dh.github_oidc({})

    def test_follow_survives_transient_errors_and_expired_token(self):
        calls = []

        def handle(method, url, headers, body):
            calls.append(1)
            if len(calls) == 1:
                return 502, {}
            if headers["Authorization"] != "Bearer fresh":
                return 401, {}
            return 200, {"publication": {"status": "succeeded"}, "receipts": [], "next_offset": 7, "log_bytes": 7,
                         "logs": [{"host_id": "n1", "offset": 0, "text": "完成\n"}]}

        with server(handle) as url:
            out = io.StringIO()
            self.client(url, lambda refresh: "fresh" if refresh else "stale").follow("pub_1", dh.Deadline(10), out)
            self.assertEqual(out.getvalue(), "[n1] 完成\n")

    def test_create_retries_only_transient_errors(self):
        for codes, want_calls, ok in (([500, 429, 201], 3, True), ([403], 1, False), ([409], 1, False), ([500], 4, False)):
            calls = []

            def handle(method, url, headers, body):
                calls.append(1)
                return codes[min(len(calls), len(codes)) - 1], {"publication": {}, "error": {"message": "原因"}}

            with server(handle) as url:
                if ok:
                    self.client(url).create({}, dh.Deadline(10))
                else:
                    with self.assertRaisesRegex(dh.HTTPStatusError, "原因"):
                        self.client(url).create({}, dh.Deadline(10))
            self.assertEqual(len(calls), want_calls, codes)

    def test_deadline(self):
        running = {"publication": {"status": "running"}, "receipts": [], "logs": [], "next_offset": 0, "log_bytes": 0}
        with server(lambda *a: (200, running)) as url, self.assertRaisesRegex(dh.CommandError, "等待超过"):
            self.client(url).follow("pub_1", dh.Deadline(0.1), io.StringIO())

    def test_redirect_does_not_carry_token(self):
        with server(lambda *a: self.fail("不应访问重定向目标")) as other:
            with server(lambda *a: (302, {"location": other})) as url, self.assertRaises(dh.HTTPStatusError):
                self.client(url).status()

    def test_rejects_plain_http_remote(self):
        for url in ("", None, "http://cd.example.com", "ftp://cd.example.com", "cd.example.com"):
            with self.assertRaises(dh.CommandError, msg=url):
                dh.Client(url, None)

    def test_printer_prefixes_every_line(self):
        out = io.StringIO()
        p = dh.Printer(out)
        p.show({"logs": [
            {"host_id": "a", "offset": 0, "text": "::set-output x\nhal"}, {"host_id": "b", "offset": 18, "text": "10%\r100%\n"},
            {"host_id": "a", "offset": 40, "text": "f\n"}, {"host_id": "a", "offset": 42, "text": "end"}]}, 0)
        p.flush()
        self.assertEqual(out.getvalue(), "[a] ::set-output x\n[b] 100%\n[a] [中继已省略 13 字节日志]\n[a] half\n[a] end\n")


OK_RUN = {"id": 7, "name": "ci", "head_branch": "main", "status": "completed", "conclusion": "success", "html_url": "u"}


class WaitCITest(unittest.TestCase):
    def wait(self, *responses):
        calls = []

        def handle(method, url, headers, body):
            if url.path != "/repos/example-org/demo-api/actions/runs" or parse_qs(url.query)["head_sha"] != ["abc"]:
                return 404, {}
            calls.append(1)
            runs = responses[min(len(calls), len(responses)) - 1]
            return (502, {}) if runs is None else (200, {"workflow_runs": runs})

        with server(handle) as url, contextlib.redirect_stdout(io.StringIO()):
            ci = dh.GitHubCI("t")
            ci.api, ci.poll, ci.appear, ci.outage = url, 0.001, 0.05, 0.05
            return ci.wait("example-org/demo-api", "main", "abc", dh.Deadline(10))

    def test_waits_for_every_run(self):
        running = dict(OK_RUN, id=9, status="in_progress", conclusion=None)
        self.assertEqual(self.wait([], None, [OK_RUN, running], [OK_RUN, dict(OK_RUN, id=9)]), 9)

    def test_does_not_pass(self):
        for name, runs in {
            "失败": [OK_RUN, dict(OK_RUN, conclusion="failure")], "取消": [dict(OK_RUN, conclusion="cancelled")],
            "全部跳过": [dict(OK_RUN, conclusion="skipped")], "没有运行": [], "只有标签": [dict(OK_RUN, head_branch="v1.0.0")], "持续故障": None,
        }.items():
            with self.assertRaises(dh.CommandError, msg=name):
                self.wait(runs)


class ShipTest(unittest.TestCase):
    def setUp(self):
        tmp = tempfile.TemporaryDirectory()
        cwd = os.getcwd()
        self.addCleanup(tmp.cleanup)
        self.addCleanup(os.chdir, cwd)
        self.root = Path(tmp.name)
        self.remote, self.work = self.root / "demo-api.git", self.root / "work"
        self.git(self.root, "init", "-q", "--bare", "-b", "main", str(self.remote))
        self.git(self.root, "init", "-q", "-b", "main", str(self.work))
        self.git(self.work, "remote", "add", "origin", str(self.remote))
        self.git(self.work, "commit", "-q", "--allow-empty", "-m", "feat: 首次\n\nbody")
        self.git(self.work, "tag", "private-tag")
        os.chdir(str(self.work))

    @staticmethod
    def git(cwd, *args):
        return subprocess.run(["git", "-c", "user.name=octocat", "-c", "user.email=octocat@example.com"] + list(args), cwd=str(cwd),
                              check=True, stdout=subprocess.PIPE, stderr=subprocess.PIPE).stdout.decode().strip()

    def hub(self, requests, conclusion="succeeded"):
        def handle(method, url, headers, body):
            if url.path == "/api/v1/status":
                return 200, {"hosts": [], "topics": []}
            if method == "POST":
                requests.append(body)
                return 201, {"publication": {"id": "pub_1", "topic": "main/demo-api", "version": body["version"], "status": "running", "target_hosts": ["n1"]}}
            return 200, {"publication": {"status": conclusion}, "logs": [], "next_offset": 0, "log_bytes": 0,
                         "receipts": [{"host_id": "n1", "targeted": True, "status": conclusion, "exit_code": 3, "detail": ""}]}

        return server(handle)

    def test_pushes_only_the_commit_then_publishes(self):
        requests, sha = [], self.git(self.work, "rev-parse", "HEAD")
        with self.hub(requests) as url:
            code, out, err = run_main(["ship", "--no-ci"], {"DEPLOYHUB_URL": url, "DEPLOYHUB_TOKEN": "t"})
        self.assertEqual((code, err), (0, ""), out + err)
        self.assertEqual(requests, [{"branch": "main", "app": "demo-api", "version": sha, "author": "octocat", "message": "feat: 首次", "metadata": {}}])
        self.assertEqual((self.git(self.remote, "rev-parse", "main"), self.git(self.remote, "tag")), (sha, ""))

    def test_publishes_with_run_id_after_ci(self):
        self.git(self.work, "remote", "set-url", "origin", "https://github.com/example-org/demo-api.git")
        requests, original = [], (dh.push_commit, dh.GitHubCI.wait)
        dh.push_commit, dh.GitHubCI.wait = lambda commit: None, lambda self, repo, branch, sha, deadline: 1024
        try:
            with self.hub(requests, "failed") as url:
                code, out, _ = run_main(["ship"], {"DEPLOYHUB_URL": url, "DEPLOYHUB_TOKEN": "t", "GH_TOKEN": "g"})
        finally:
            dh.push_commit, dh.GitHubCI.wait = original
        self.assertEqual((code, requests[0]["metadata"], requests[0]["reject_stale"]), (1, {"run_id": "1024"}, True))
        self.assertIn("n1: failed（退出码 3）", out)

    def test_does_not_push_when_not_ready(self):
        good = {"DEPLOYHUB_URL": "http://127.0.0.1:1", "DEPLOYHUB_TOKEN": "t"}
        for argv, env, want, message in ((["ship"], good, 64, "--no-ci"), (["ship", "--no-ci"], good, 1, "尚未推送"),
                                         (["ship", "--no-ci"], {"DEPLOYHUB_URL": "http://127.0.0.1:1"}, 64, "DEPLOYHUB_TOKEN")):
            code, _, err = run_main(argv, env)
            self.assertEqual(code, want, err)
            self.assertIn(message, err)
        self.git(self.work, "checkout", "-q", "--detach")
        self.assertEqual(run_main(["ship", "--no-ci"], good)[0], 64)
        self.assertEqual(self.git(self.remote, "branch"), "")

    def test_stops_when_remote_is_ahead(self):
        other, requests = self.root / "other", []
        self.git(self.work, "push", "-q", "origin", "main")
        self.git(self.root, "clone", "-q", str(self.remote), str(other))
        self.git(other, "commit", "-q", "--allow-empty", "-m", "other")
        self.git(other, "push", "-q", "origin", "main")
        self.git(self.work, "commit", "-q", "--allow-empty", "-m", "mine")
        with self.hub(requests) as url:
            code, _, err = run_main(["ship", "--no-ci"], {"DEPLOYHUB_URL": url, "DEPLOYHUB_TOKEN": "t"})
        self.assertEqual((code, requests), (1, []))
        self.assertIn("推送失败", err)


class UsageTest(unittest.TestCase):
    def test_usage_errors(self):
        for argv in ([], ["nope"], ["pub", "--branch", "main"], ["pub", "--metadata", "x"], ["ship", "--timeout", "x"], ["pub", "extra"]):
            self.assertEqual(run_main(argv, {"DEPLOYHUB_TOKEN": "t"})[0], 64, argv)


if __name__ == "__main__":
    unittest.main()
