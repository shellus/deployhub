// Package config 读取并严格校验宿主机订阅守护端的 config.yaml。
package config

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"strings"
	"time"

	"go.yaml.in/yaml/v3"

	"github.com/shellus/deployhub/internal/protocol"
)

const (
	InitialSyncSkip   = "skip"
	InitialSyncDeploy = "deploy"

	defaultStateFile   = "/var/lib/deployhub/state.json"
	defaultTimeoutSecs = 300
	defaultParallel    = 2
	maxSubscriptions   = 200
	maxFileBytes       = 1 << 20
)

type Subscription struct {
	Branch         string   `yaml:"branch"`
	App            string   `yaml:"app"`
	WorkingDir     string   `yaml:"working_dir"`
	TimeoutSeconds int      `yaml:"timeout_seconds"`
	InitialSync    string   `yaml:"initial_sync"`
	Exec           []string `yaml:"exec"`
	Finally        string   `yaml:"finally"`
}

func (s Subscription) Topic() string          { return protocol.Topic(s.Branch, s.App) }
func (s Subscription) Timeout() time.Duration { return time.Duration(s.TimeoutSeconds) * time.Second }

type Config struct {
	ServerURL          string         `yaml:"server_url"`
	HostID             string         `yaml:"host_id"`
	HostToken          string         `yaml:"host_token"`
	StateFile          string         `yaml:"state_file"`
	WSFallbackProxyURL string         `yaml:"ws_fallback_proxy_url"`
	MaxParallel        int            `yaml:"max_parallel"`
	Subscriptions      []Subscription `yaml:"subscriptions"`
}

// Load 读取配置；文件含凭据与以守护端权限执行的命令，因此拒绝其他用户可读写的文件。
func Load(path string) (*Config, error) {
	info, err := os.Stat(path)
	if err != nil {
		return nil, err
	}
	if info.Size() > maxFileBytes {
		return nil, fmt.Errorf("%s 超过 1 MiB", path)
	}
	if err := checkOwnership(path, info); err != nil {
		return nil, err
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	cfg, err := Parse(data)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	return cfg, nil
}

func Parse(data []byte) (*Config, error) {
	var c Config
	dec := yaml.NewDecoder(bytes.NewReader(data))
	dec.KnownFields(true)
	if err := dec.Decode(&c); err != nil {
		return nil, fmt.Errorf("解析 YAML: %w", err)
	}
	if err := dec.Decode(new(any)); !errors.Is(err, io.EOF) {
		return nil, errors.New("只允许单个 YAML 文档")
	}
	if c.StateFile == "" {
		c.StateFile = defaultStateFile
	}
	if c.MaxParallel == 0 {
		c.MaxParallel = defaultParallel
	}
	for i := range c.Subscriptions {
		s := &c.Subscriptions[i]
		if s.TimeoutSeconds == 0 {
			s.TimeoutSeconds = defaultTimeoutSecs
		}
		if s.InitialSync == "" {
			s.InitialSync = InitialSyncSkip
		}
	}
	return &c, c.validate()
}

func (c *Config) validate() error {
	var errs []error
	add := func(format string, args ...any) { errs = append(errs, fmt.Errorf(format, args...)) }

	if u, err := url.Parse(c.ServerURL); err != nil || u.Host == "" || (u.Scheme != "wss" && u.Scheme != "ws") {
		add("server_url 必须是 wss:// 或 ws:// 地址")
	} else if h := u.Hostname(); u.Scheme == "ws" && h != "localhost" && h != "127.0.0.1" && h != "::1" {
		add("server_url 仅对本机地址允许明文 ws://")
	}
	if !protocol.ValidHostID(c.HostID) {
		add("host_id 不合规")
	}
	if c.HostToken == "" || strings.ContainsAny(c.HostToken, " \t\r\n") {
		add("host_token 不能为空或含空白字符")
	}
	if !isAbsPath(c.StateFile) {
		add("state_file 必须是绝对路径")
	}
	if c.WSFallbackProxyURL != "" {
		u, err := url.Parse(c.WSFallbackProxyURL)
		if err != nil || u.Host == "" || (u.Scheme != "http" && u.Scheme != "https" && u.Scheme != "socks5") {
			add("ws_fallback_proxy_url 必须是 http://、https:// 或 socks5:// 地址")
		}
	}
	if c.MaxParallel < 1 || c.MaxParallel > 32 {
		add("max_parallel 必须在 1 到 32 之间")
	}
	if n := len(c.Subscriptions); n == 0 || n > maxSubscriptions {
		add("subscriptions 必须包含 1 到 %d 项", maxSubscriptions)
	}
	seen := map[string]bool{}
	for i, s := range c.Subscriptions {
		at := fmt.Sprintf("subscriptions[%d]", i)
		if !protocol.ValidBranch(s.Branch) {
			add("%s.branch 不合规", at)
		}
		if !protocol.ValidApp(s.App) {
			add("%s.app 不合规", at)
		}
		if seen[s.Topic()] {
			add("%s 主题 %s 重复", at, s.Topic())
		}
		seen[s.Topic()] = true
		if s.WorkingDir != "" && !isAbsPath(s.WorkingDir) {
			add("%s.working_dir 必须是绝对路径", at)
		}
		if s.TimeoutSeconds < 1 || s.TimeoutSeconds > 7200 {
			add("%s.timeout_seconds 必须在 1 到 7200 之间", at)
		}
		if s.InitialSync != InitialSyncSkip && s.InitialSync != InitialSyncDeploy {
			add("%s.initial_sync 只能是 skip 或 deploy", at)
		}
		if len(s.Exec) == 0 {
			add("%s.exec 不能为空", at)
		}
		for j, cmd := range s.Exec {
			if strings.TrimSpace(cmd) == "" {
				add("%s.exec[%d] 不能为空", at, j)
			}
		}
	}
	return errors.Join(errs...)
}

func isAbsPath(p string) bool {
	return path.IsAbs(p) || filepath.IsAbs(p)
}
