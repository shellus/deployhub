"""以假 docker 验证主机部署脚本的切换与回滚。"""
import os
import stat
import subprocess
import tempfile
import unittest
from pathlib import Path

SCRIPT = Path(__file__).resolve().parent.parent / "deploy" / "deploy-compose-image"
IMAGE, OLD, NEW = "ghcr.io/example-org/demo-api", "a" * 40, "b" * 40
DOCKER = """#!/bin/sh
echo "$*" >>calls
case "$1" in
  pull) [ ! -e no-image ] ;;
  image) cat revision ;;
  images) printf '%s\\n' "{image}:{old}" "{image}:{new}" "{image}:stale" "{image}-worker:x" ;;
  compose) case "$2" in up) ! grep -q "$(cat broken 2>/dev/null || echo none)" docker-compose.yml ;; esac ;;
esac
""".replace("{image}", IMAGE).replace("{old}", OLD).replace("{new}", NEW)
COMPOSE = "services:\n  web:\n    image: %s:{0}\n  worker:\n    image: %s:{0}\n  helper:\n    image: %s-helper:{0}\n  db:\n    image: postgres:16\n" % (IMAGE, IMAGE, IMAGE)


@unittest.skipIf(os.name == "nt", "部署脚本只在 Linux 主机运行")
class DeployComposeImageTest(unittest.TestCase):
    def setUp(self):
        tmp = tempfile.TemporaryDirectory()
        self.addCleanup(tmp.cleanup)
        self.dir = Path(tmp.name)
        docker = self.dir / "bin" / "docker"
        docker.parent.mkdir()
        docker.write_text(DOCKER, encoding="utf-8")
        docker.chmod(docker.stat().st_mode | stat.S_IXUSR)
        self.write("docker-compose.yml", COMPOSE.format(OLD))
        self.write("revision", NEW)

    def write(self, name, text):
        (self.dir / name).write_text(text, encoding="utf-8")

    def deploy(self, *args, version=NEW):
        env = dict(os.environ, PATH="%s:%s" % (self.dir / "bin", os.environ["PATH"]), DEPLOYHUB_VERSION=version, RETRY_DELAY="0")
        r = subprocess.run(["sh", str(SCRIPT), "--image", IMAGE, "--image", IMAGE + "-helper"] + list(args), cwd=str(self.dir), env=env,
                           stdout=subprocess.PIPE, stderr=subprocess.STDOUT)
        return r.returncode, r.stdout.decode()

    def used(self):
        return (self.dir / "docker-compose.yml").read_text(encoding="utf-8")

    def calls(self):
        path = self.dir / "calls"
        return path.read_text(encoding="utf-8") if path.exists() else ""

    def test_switches_every_service_and_keeps_previous_image(self):
        code, out = self.deploy("--before", "echo saved >backup")
        self.assertEqual(code, 0, out)
        self.assertEqual(self.used(), COMPOSE.format(NEW))
        self.assertTrue((self.dir / "backup").exists())
        self.assertEqual([c for c in self.calls().splitlines() if c.startswith("rmi")], ["rmi %s:stale" % IMAGE])

    def test_rolls_back_when_unhealthy(self):
        self.write("broken", NEW)
        code, out = self.deploy()
        self.assertEqual((code, self.used()), (1, COMPOSE.format(OLD)))
        self.assertIn("已回滚", out)

    def test_uses_given_compose_command(self):
        self.write("wrapper", '#!/bin/sh\necho wrapped >>calls\nexec docker compose "$@"\n')
        code, out = self.deploy("--compose", "sh ./wrapper")
        self.assertEqual(code, 0, out)
        self.assertEqual(self.calls().count("wrapped"), self.calls().count("compose up"))

    def test_leaves_service_untouched_when_not_ready(self):
        cases = {"镜像不存在": ("no-image", "", ()), "提交号不符": ("revision", OLD, ()), "切换前命令失败": ("x", "", ("--before", "false"))}
        for name, (path, text, args) in cases.items():
            with self.subTest(name):
                self.setUp()
                self.write(path, text)
                self.assertEqual(self.deploy(*args)[0], 1)
                self.assertEqual(self.used(), COMPOSE.format(OLD))
                self.assertNotIn("compose up", self.calls())

    def test_rejects_invalid_version(self):
        for version in ("", "main", "b" * 39, "b" * 39 + ";"):
            self.assertEqual(self.deploy(version=version)[0], 64, version)
        self.assertEqual(self.calls(), "")


if __name__ == "__main__":
    unittest.main()
