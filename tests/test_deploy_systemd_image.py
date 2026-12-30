"""以假 docker、systemctl、curl 验证 systemd 部署脚本的切换与切回。"""
import os
import subprocess
import tempfile
import unittest
from pathlib import Path

SCRIPT = Path(__file__).resolve().parent.parent / "deploy" / "deploy-systemd-image"
OLDER, OLD, NEW = "a" * 40, "b" * 40, "c" * 40
FAKES = {
    "docker": """echo "docker $*" >>"$T/calls"
case "$1" in
  pull) [ ! -e "$T/no-image" ] ;;
  image) cat "$T/revision" ;;
  create) echo box ;;
  cp) [ ! -e "$T/no-files" ] && mkdir "$4" && echo new >"$4/app.js" && echo sample >"$4/config.yaml" ;;
esac""",
    "systemctl": 'echo "systemctl $*" >>"$T/calls"; [ "$1" != show ] || cat "$T/restarts-$(basename "$(readlink "$T/opt/current")")" 2>/dev/null || echo 0',
    "journalctl": "echo log",
    "curl": """! grep -q "$(cat "$T/broken" 2>/dev/null || echo none)" <<X
$(readlink "$T/opt/current")
X""",
}


@unittest.skipIf(os.name == "nt", "部署脚本只在 Linux 主机运行")
class DeploySystemdImageTest(unittest.TestCase):
    def setUp(self):
        tmp = tempfile.TemporaryDirectory()
        self.addCleanup(tmp.cleanup)
        self.t = Path(tmp.name)
        self.opt = self.t / "opt"
        (self.t / "bin").mkdir()
        for name, body in FAKES.items():
            path = self.t / "bin" / name
            path.write_text("#!/bin/sh\n" + body + "\n", encoding="utf-8")
            path.chmod(0o755)
        for sha in (OLDER, OLD):
            (self.opt / "releases" / sha).mkdir(parents=True)
        (self.opt / "shared").mkdir()
        (self.opt / "shared" / "config.yaml").write_text("real")
        (self.opt / "current").symlink_to("releases/" + OLD)
        (self.t / "revision").write_text(NEW)

    def deploy(self, *args, version=NEW):
        env = dict(os.environ, T=str(self.t), PATH="%s:%s" % (self.t / "bin", os.environ["PATH"]),
                   DEPLOYHUB_VERSION=version, RETRY_DELAY="0", SETTLE="0")
        r = subprocess.run(["sh", str(SCRIPT), "--image", "ghcr.io/example-org/demo", "--dir", str(self.opt),
                            "--unit", "demo-api", "--unit", "demo-web", "--health", "http://127.0.0.1:1/health",
                            "--link", "config.yaml", "--timeout", "0"] + list(args),
                           env=env, stdout=subprocess.PIPE, stderr=subprocess.STDOUT)
        return r.returncode, r.stdout.decode()

    def current(self):
        return os.readlink(str(self.opt / "current"))

    def releases(self):
        return sorted(p.name for p in (self.opt / "releases").iterdir())

    def test_switches_and_keeps_previous_release(self):
        code, out = self.deploy("--before", "test -e app.js")
        self.assertEqual(code, 0, out)
        self.assertEqual(self.current(), "releases/" + NEW)
        self.assertEqual((self.opt / "current" / "config.yaml").read_text(), "real")
        self.assertEqual(self.releases(), [OLD, NEW])
        self.assertIn("systemctl restart demo-api demo-web", (self.t / "calls").read_text())

    def test_switches_back_when_unhealthy(self):
        (self.t / "broken").write_text(NEW)
        code, out = self.deploy()
        self.assertEqual((code, self.current()), (1, "releases/" + OLD))
        self.assertIn("已切回", out)

    def test_switches_back_when_service_keeps_restarting(self):
        (self.t / ("restarts-" + NEW)).write_text("1")
        code, out = self.deploy()
        self.assertEqual((code, self.current()), (1, "releases/" + OLD))
        self.assertIn("没有稳定运行", out)

    def test_leaves_service_untouched_when_not_ready(self):
        for name, prepare, args in (
            ("镜像不存在", lambda: (self.t / "no-image").touch(), ()),
            ("提交号不符", lambda: (self.t / "revision").write_text(OLD), ()),
            ("取出失败", lambda: (self.t / "no-files").touch(), ()),
            ("缺少配置", lambda: (self.opt / "shared" / "config.yaml").unlink(), ()),
            ("切换前命令失败", lambda: None, ("--before", "false")),
        ):
            with self.subTest(name):
                self.setUp()
                prepare()
                self.assertEqual(self.deploy(*args)[0], 1)
                self.assertEqual(self.current(), "releases/" + OLD)
                calls = self.t / "calls"
                self.assertNotIn("systemctl", calls.read_text() if calls.exists() else "")
                self.assertFalse([n for n in self.releases() if n.endswith(".tmp")])

    def test_rejects_invalid_version(self):
        for version in ("", "main", "c" * 39, "c" * 39 + ";"):
            self.assertEqual(self.deploy(version=version)[0], 64, version)


if __name__ == "__main__":
    unittest.main()
