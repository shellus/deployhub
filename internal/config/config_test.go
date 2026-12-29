package config

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func TestExampleConfigIsValid(t *testing.T) {
	data, err := os.ReadFile("../../config.example.yaml")
	if err != nil {
		t.Fatal(err)
	}
	c, err := Parse(data)
	if err != nil {
		t.Fatal(err)
	}
	if c.Subscriptions[0].Topic() != "main/demo-api" || c.Subscriptions[0].InitialSync != InitialSyncSkip || c.MaxParallel != 2 {
		t.Fatalf("%+v", c)
	}
}

const base = `server_url: wss://cd.example.com/ws
host_id: prod-node-1
host_token: secret
subscriptions:
  - {branch: main, app: demo-api, exec: ["true"]}
`

func TestRejectsInvalid(t *testing.T) {
	for name, edit := range map[string][2]string{
		"未知字段": {"host_id:", "hostid: x\nhost_id:"},
		"明文远程": {"wss://", "ws://"},
		"非法分支": {"branch: main", "branch: ../main"},
		"非法应用": {"app: demo-api", "app: Demo"},
		"空执行链": {`exec: ["true"]`, "exec: []"},
		"空命令":  {`exec: ["true"]`, `exec: [" "]`},
		"超时越界": {"app: demo-api", "app: demo-api, timeout_seconds: 99999"},
		"同步模式": {"app: demo-api", "app: demo-api, initial_sync: maybe"},
		"缺少令牌": {"host_token: secret", "host_token: ''"},
		"相对路径": {"app: demo-api", "app: demo-api, working_dir: srv"},
		"重复主题": {"subscriptions:", "subscriptions:\n  - {branch: main, app: demo-api, exec: [\"true\"]}"},
		"多文档":  {"host_id: prod-node-1", "host_id: prod-node-1\n---\na: 1"},
		"非法代理": {"host_id:", "ws_fallback_proxy_url: ftp://x\nhost_id:"},
	} {
		if _, err := Parse([]byte(strings.Replace(base, edit[0], edit[1], 1))); err == nil {
			t.Errorf("%s: 应被拒绝", name)
		}
	}
	if _, err := Parse([]byte(base)); err != nil {
		t.Fatal(err)
	}
}

func TestLoadRequiresPrivateFile(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Windows 不使用 POSIX 权限位")
	}
	path := filepath.Join(t.TempDir(), "config.yaml")
	if err := os.WriteFile(path, []byte(base), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := Load(path); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(path, 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := Load(path); err == nil {
		t.Fatal("其他用户可读的配置应被拒绝")
	}
}
