//go:build unix

// Package e2e 以真实守护端二进制与 Python 发布端验证发布、执行、回执与追平全链路。
// 默认连接内存版中继；设置 DEPLOYHUB_E2E_URL 时改为连接真实 Worker（见 scripts/e2e-worker.sh）。
package e2e

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/shellus/deployhub/internal/fakehub"
	"github.com/shellus/deployhub/internal/protocol"
)

const publishToken = "e2e-publish-token"

var (
	bin        string
	client     string
	hubURL     string
	hostTokens = map[string]string{"e2e-node-1": "e2e-host-token-1", "e2e-node-2": "e2e-host-token-2"}
)

func TestMain(m *testing.M) {
	dir, err := os.MkdirTemp("", "deployhub-e2e-")
	if err != nil {
		panic(err)
	}
	bin = filepath.Join(dir, "deployhub")
	if client, err = filepath.Abs("../../skills/deployhub/deployhub.py"); err != nil {
		panic(err)
	}
	// 竞态检测版进程默认退出前休眠 1 秒，会让频繁启动的 CLI 极慢
	_ = os.Setenv("GORACE", "atexit_sleep_ms=0")
	if out, err := exec.Command("go", append(append([]string{"build"}, buildFlags...), "-o", bin, "../../cmd/deployhub")...).CombinedOutput(); err != nil {
		panic(string(out))
	}
	if hubURL = os.Getenv("DEPLOYHUB_E2E_URL"); hubURL == "" {
		hub := fakehub.New(publishToken, hostTokens)
		hubURL = hub.URL
	}
	code := m.Run()
	_ = os.RemoveAll(dir)
	os.Exit(code)
}

type node struct {
	t    *testing.T
	id   string
	dir  string
	app  string
	cmd  *exec.Cmd
	logs *bytes.Buffer
	// crashy 表示守护端可能随时退出，启动后不等待上线
	crashy bool
}

// newNode 写入宿主机配置；script 是部署脚本正文。
func newNode(t *testing.T, id, app, script, extra string) *node {
	n := &node{t: t, id: id, app: app, dir: t.TempDir(), logs: &bytes.Buffer{}}
	n.script(script)
	cfg := fmt.Sprintf(`server_url: %q
host_id: %q
host_token: %q
state_file: %q
subscriptions:
  - branch: main
    app: %s
    working_dir: %q
    timeout_seconds: 30
    exec: ["./deploy.sh"]
%s
`, strings.Replace(hubURL, "http", "ws", 1)+"/ws", id, hostTokens[id], filepath.Join(n.dir, "state.json"), app, n.dir, extra)
	n.write("config.yaml", cfg, 0o600)
	return n
}

func (n *node) script(body string) { n.write("deploy.sh", "#!/bin/sh\n"+body, 0o700) }

func (n *node) write(name, body string, mode os.FileMode) {
	n.t.Helper()
	// 先写临时文件再替换，避免改写正在执行的脚本
	tmp := filepath.Join(n.dir, name+".tmp")
	if err := os.WriteFile(tmp, []byte(body), mode); err != nil {
		n.t.Fatal(err)
	}
	if err := os.Rename(tmp, filepath.Join(n.dir, name)); err != nil {
		n.t.Fatal(err)
	}
}

func (n *node) read(name string) string {
	data, _ := os.ReadFile(filepath.Join(n.dir, name))
	return string(data)
}

func (n *node) start() *node {
	n.t.Helper()
	n.cmd = exec.Command(bin, "sub", "--config", filepath.Join(n.dir, "config.yaml"))
	n.cmd.Stderr = n.logs
	n.cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	_ = os.Remove(filepath.Join(n.dir, "pid"))
	if err := n.cmd.Start(); err != nil {
		n.t.Fatal(err)
	}
	n.write("pid", fmt.Sprint(n.cmd.Process.Pid), 0o600)
	n.t.Cleanup(func() {
		n.stop(syscall.SIGTERM)
		if strings.Contains(n.logs.String(), "DATA RACE") {
			n.t.Error("守护端存在数据竞争")
		}
		if n.t.Failed() {
			n.t.Logf("%s 日志:\n%s", n.id, n.logs)
		}
	})
	if !n.crashy {
		n.waitOnline(true)
	}
	return n
}

func (n *node) stop(sig syscall.Signal) {
	if n.cmd == nil {
		return
	}
	_ = n.cmd.Process.Signal(sig)
	_ = n.cmd.Wait()
	n.cmd = nil
}

func (n *node) waitOnline(want bool) {
	n.t.Helper()
	eventually(n.t, fmt.Sprintf("%s online=%v", n.id, want), func() bool {
		h := n.status()
		return h != nil && h.Online == want && (!want || strings.Join(h.Subscriptions, "") == "main/"+n.app)
	})
}

func (n *node) status() *protocol.HostStatus {
	out, code := deployhub("status", "--json")
	if code != 0 {
		return nil
	}
	var st protocol.Status
	if json.Unmarshal([]byte(out), &st) != nil {
		return nil
	}
	for _, h := range st.Hosts {
		if h.HostID == n.id {
			return &h
		}
	}
	return nil
}

func eventually(t *testing.T, what string, ok func() bool) {
	t.Helper()
	for deadline := time.Now().Add(20 * time.Second); time.Now().Before(deadline); time.Sleep(50 * time.Millisecond) {
		if ok() {
			return
		}
	}
	t.Fatalf("等待超时: %s", what)
}

func deployhub(args ...string) (string, int) { return deployhubIn("", args...) }

func deployhubIn(dir string, args ...string) (string, int) {
	cmd := exec.Command("python3", append([]string{client}, args...)...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "DEPLOYHUB_URL="+hubURL, "DEPLOYHUB_TOKEN="+publishToken)
	out, _ := cmd.CombinedOutput()
	return string(out), cmd.ProcessState.ExitCode()
}

func pub(app, version string, args ...string) (string, int) {
	return deployhub(append([]string{"pub", "--branch", "main", "--app", app, "--version", version, "--timeout", "60s"}, args...)...)
}

func appName() string {
	return fmt.Sprintf("e2e-%x", time.Now().UnixNano())
}

func expect(t *testing.T, out string, code, wantCode int, contains ...string) {
	t.Helper()
	if code != wantCode {
		t.Fatalf("退出码 %d，期望 %d\n%s", code, wantCode, out)
	}
	for _, s := range contains {
		if !strings.Contains(out, s) {
			t.Fatalf("输出缺少 %q:\n%s", s, out)
		}
	}
}

func TestShipPushesThenDeploys(t *testing.T) {
	app := appName()
	n := newNode(t, "e2e-node-1", app, `echo "部署 $DEPLOYHUB_VERSION: $DEPLOYHUB_MESSAGE"`, "").start()
	root := t.TempDir()
	remote, work := filepath.Join(root, app+".git"), filepath.Join(root, "work")
	git := func(dir string, args ...string) string {
		t.Helper()
		cmd := exec.Command("git", append([]string{"-c", "user.name=octocat", "-c", "user.email=octocat@example.com"}, args...)...)
		cmd.Dir = dir
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
		return strings.TrimSpace(string(out))
	}
	git(root, "init", "-q", "--bare", "-b", "main", remote)
	git(root, "init", "-q", "-b", "main", work)
	git(work, "remote", "add", "origin", remote)
	git(work, "commit", "-q", "--allow-empty", "-m", "feat: first")
	sha := git(work, "rev-parse", "HEAD")

	out, code := deployhubIn(work, "ship")
	expect(t, out, code, 64, "--no-ci")
	out, code = deployhubIn(work, "ship", "--no-ci", "--url", "http://127.0.0.1:1")
	expect(t, out, code, 1, "尚未推送")
	if git(remote, "branch") != "" {
		t.Fatal("服务端不可达时不应推送")
	}
	out, code = deployhubIn(work, "ship", "--no-ci", "--timeout", "60s")
	expect(t, out, code, 0, "[e2e-node-1] 部署 "+sha+": feat: first", "e2e-node-1: succeeded")
	if git(remote, "rev-parse", "main") != sha {
		t.Fatal("提交未推送")
	}

	n.script("exit 3")
	git(work, "commit", "-q", "--allow-empty", "-m", "feat: broken")
	out, code = deployhubIn(work, "ship", "--no-ci", "--timeout", "60s")
	expect(t, out, code, 1, "e2e-node-1: failed（退出码 3）")
}

func TestBroadcastSucceedsAndIsIdempotent(t *testing.T) {
	app := appName()
	script := `echo "部署 $DEPLOYHUB_VERSION by $DEPLOYHUB_AUTHOR on $DEPLOYHUB_HOST_ID"; echo "$DEPLOYHUB_METADATA_JSON"; echo x >> runs`
	finally := `    finally: 'echo "$DEPLOYHUB_EXEC_STATUS $DEPLOYHUB_EXEC_EXIT_CODE $DEPLOYHUB_EXEC_TOTAL" > finally.txt'`
	n1 := newNode(t, "e2e-node-1", app, script, finally).start()
	n2 := newNode(t, "e2e-node-2", app, script, "").start()

	out, code := pub(app, "v1", "--author", "octocat; touch pwned", "--metadata", "migrate=no")
	expect(t, out, code, 0, "[e2e-node-1] 部署 v1 by octocat; touch pwned on e2e-node-1", "[e2e-node-2] 部署 v1", `{"migrate":"no"}`, "e2e-node-1: succeeded")
	if n1.read("finally.txt") != "succeeded 0 1\n" || n1.read("pwned") != "" {
		t.Fatalf("finally=%q", n1.read("finally.txt"))
	}

	out, code = pub(app, "v1")
	expect(t, out, code, 0, "e2e-node-1: skipped", "e2e-node-2: skipped")
	if n1.read("runs") != "x\n" || n2.read("runs") != "x\n" {
		t.Fatal("相同版本被重复部署")
	}
}

func TestAnyHostFailureFailsPublish(t *testing.T) {
	app := appName()
	newNode(t, "e2e-node-1", app, "echo fine", "").start()
	n2 := newNode(t, "e2e-node-2", app, "echo 健康检查失败 >&2; exit 7", "").start()
	out, code := pub(app, "v1")
	expect(t, out, code, 1, "[e2e-node-2] 健康检查失败", "e2e-node-2: failed（退出码 7）", "e2e-node-1: succeeded")
	if strings.Contains(n2.read("state.json"), "last_version") {
		t.Fatal("失败版本不应写入基线")
	}
	// 修复后重新发布同一版本可再次触发
	n2.script("echo repaired")
	out, code = pub(app, "v1")
	expect(t, out, code, 0, "[e2e-node-2] repaired", "e2e-node-1: skipped")
}

func TestNoSubscribers(t *testing.T) {
	app := appName()
	out, code := pub(app, "v1")
	expect(t, out, code, 2)
	_, code = pub(app, "v1", "--allow-no-subscribers")
	expect(t, "", code, 0)
	_, code = pub(app, "v1", "--no-wait")
	expect(t, "", code, 0)
}

func TestInitialSyncSkipThenOfflineCatchUp(t *testing.T) {
	app := appName()
	pub(app, "v1")
	n := newNode(t, "e2e-node-1", app, `echo "$DEPLOYHUB_VERSION" >> runs`, "").start()
	eventually(t, "登记初始基线", func() bool { h := n.status(); return h != nil && h.Baselines["main/"+app] == "v1" })
	if n.read("runs") != "" {
		t.Fatal("首次订阅不应触发部署")
	}

	n.stop(syscall.SIGTERM)
	n.waitOnline(false)
	pub(app, "v2")
	pub(app, "v3")
	n.start()
	eventually(t, "追平至 v3", func() bool { h := n.status(); return h != nil && h.Baselines["main/"+app] == "v3" })
	n.stop(syscall.SIGTERM)
	n.waitOnline(false)
	n.start()
	time.Sleep(500 * time.Millisecond)
	if got := n.read("runs"); got != "v3\n" {
		t.Fatalf("执行记录 %q，期望仅 v3 一次", got)
	}
}

func TestInitialSyncDeploy(t *testing.T) {
	app := appName()
	pub(app, "v1")
	n := newNode(t, "e2e-node-1", app, `echo "$DEPLOYHUB_VERSION" >> runs`, "    initial_sync: deploy").start()
	eventually(t, "部署保留版本", func() bool { return n.read("runs") == "v1\n" })
}

func TestQueuedVersionsAreMerged(t *testing.T) {
	app := appName()
	n := newNode(t, "e2e-node-1", app, `echo "$DEPLOYHUB_VERSION" >> runs; while [ ! -e go ]; do sleep 0.05; done`, "").start()
	type result struct {
		out  string
		code int
	}
	run := func(v string) chan result {
		ch := make(chan result, 1)
		go func() { o, c := pub(app, v); ch <- result{o, c} }()
		return ch
	}
	r1 := run("v1")
	eventually(t, "v1 开始", func() bool { return n.read("runs") == "v1\n" })
	r2 := run("v2")
	eventually(t, "v2 入队", func() bool { return retained(app) == "v2" })
	r3 := run("v3")
	got2 := <-r2 // v2 在 v3 到达时立即以 skipped 终结
	expect(t, got2.out, got2.code, 0, "e2e-node-1: skipped", "取代")
	n.write("go", "", 0o600)
	got1, got3 := <-r1, <-r3
	expect(t, got1.out, got1.code, 0, "succeeded")
	expect(t, got3.out, got3.code, 0, "succeeded")
	if got := n.read("runs"); got != "v1\nv3\n" {
		t.Fatalf("执行记录 %q", got)
	}
}

// retained 返回主题当前的保留版本。
func retained(app string) string {
	out, _ := deployhub("status", "--json")
	var st protocol.Status
	_ = json.Unmarshal([]byte(out), &st)
	for _, tp := range st.Topics {
		if tp.Topic == "main/"+app {
			return tp.Version
		}
	}
	return ""
}

func TestCrashDuringDeployIsRerunAndPublisherSeesResult(t *testing.T) {
	app := appName()
	n := newNode(t, "e2e-node-1", app, `echo x >> runs; [ -e go ] || sleep 5; echo finished`, "").start()
	type result struct {
		out  string
		code int
	}
	done := make(chan result, 1)
	go func() { o, c := pub(app, "v1"); done <- result{o, c} }()
	eventually(t, "开始执行", func() bool { return n.read("runs") == "x\n" })
	n.stop(syscall.SIGKILL)
	n.write("go", "", 0o600)
	n.start()
	got := <-done
	expect(t, got.out, got.code, 0, "[e2e-node-1] finished", "succeeded")
	if n.read("runs") != "x\nx\n" {
		t.Fatalf("执行记录 %q", n.read("runs"))
	}
}

func TestGracefulStopFinishesRunningDeploy(t *testing.T) {
	app := appName()
	n := newNode(t, "e2e-node-1", app, `echo x >> runs; sleep 1; echo finished`, "").start()
	done := make(chan int, 1)
	go func() { _, c := pub(app, "v1"); done <- c }()
	eventually(t, "开始执行", func() bool { return n.read("runs") == "x\n" })
	n.stop(syscall.SIGTERM)
	if code := <-done; code != 0 {
		t.Fatalf("退出码 %d", code)
	}
	if !strings.Contains(n.read("state.json"), `"last_version": "v1"`) {
		t.Fatal("基线未写入")
	}
}

func TestLargeOutputIsBounded(t *testing.T) {
	app := appName()
	newNode(t, "e2e-node-1", app, `head -c 3000000 /dev/zero | tr '\0' 'a' | fold -w 100; echo; echo THE-END; exit 3`, "").start()
	out, code := pub(app, "v1")
	expect(t, out, code, 1, "已省略", "THE-END", "退出码 3")
	if len(out) > 1_300_000 {
		t.Fatalf("输出 %d 字节，未受限", len(out))
	}
}

func TestBadToken(t *testing.T) {
	cmd := exec.Command("python3", client, "status")
	cmd.Env = append(os.Environ(), "DEPLOYHUB_URL="+hubURL, "DEPLOYHUB_TOKEN=wrong")
	out, _ := cmd.CombinedOutput()
	expect(t, string(out), cmd.ProcessState.ExitCode(), 1, "401")
}

func TestRepeatedInterruptionStopsRetrying(t *testing.T) {
	app := appName()
	// 部署脚本杀死守护端自身，模拟脚本内重启 deployhub 服务
	n := newNode(t, "e2e-node-1", app, `echo x >> runs; while [ ! -s pid ]; do sleep 0.02; done; kill -9 "$(cat pid)"; sleep 5`, "").start()
	done := make(chan int, 1)
	var out string
	go func() { o, c := pub(app, "v1"); out = o; done <- c }()
	n.crashy = true
	for range 3 {
		_ = n.cmd.Wait()
		n.start()
	}
	code := <-done
	expect(t, out, code, 1, "重启中断")
	if got := n.read("runs"); got != "x\nx\nx\n" {
		t.Fatalf("执行记录 %q", got)
	}
}
