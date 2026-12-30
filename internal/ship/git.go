// Package ship 从本地仓库推送当前提交，并等待代码平台的 CI 通过。
package ship

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"regexp"
	"strings"
)

// Commit 描述待发布的提交及其推送目标。
type Commit struct {
	Dir     string
	SHA     string
	Branch  string
	Remote  string
	URL     string
	Message string
	Author  string
	Dirty   bool
}

func git(ctx context.Context, dir string, args ...string) (string, error) {
	cmd := exec.CommandContext(ctx, "git", args...)
	cmd.Dir = dir
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		return "", fmt.Errorf("git %s: %w %s", args[0], err, strings.TrimSpace(stderr.String()))
	}
	return strings.TrimSpace(string(out)), nil
}

// Inspect 读取 dir 所在仓库的当前提交。
func Inspect(ctx context.Context, dir string) (*Commit, error) {
	c := &Commit{Dir: dir}
	var err error
	if c.Branch, err = git(ctx, dir, "symbolic-ref", "--short", "HEAD"); err != nil {
		return nil, fmt.Errorf("需要在仓库的某个分支上执行: %w", err)
	}
	if c.SHA, err = git(ctx, dir, "rev-parse", "HEAD"); err != nil {
		return nil, err
	}
	if c.Remote, err = git(ctx, dir, "config", "branch."+c.Branch+".remote"); err != nil || c.Remote == "" {
		c.Remote = "origin"
	}
	if c.URL, err = git(ctx, dir, "remote", "get-url", "--push", c.Remote); err != nil {
		return nil, err
	}
	if c.Message, err = git(ctx, dir, "log", "-1", "--format=%s"); err != nil {
		return nil, err
	}
	if c.Author, err = git(ctx, dir, "log", "-1", "--format=%an"); err != nil {
		return nil, err
	}
	status, err := git(ctx, dir, "status", "--porcelain")
	c.Dirty = status != ""
	return c, err
}

// Push 只推送已检查的提交，不带标签；远端有本地没有的提交时失败。
func (c *Commit) Push(ctx context.Context, out io.Writer) error {
	cmd := exec.CommandContext(ctx, "git", "push", c.Remote, c.SHA+":refs/heads/"+c.Branch)
	cmd.Dir, cmd.Stdout, cmd.Stderr = c.Dir, out, out
	return cmd.Run()
}

var repoNameRE = regexp.MustCompile(`([^/:\\]+?)(?:\.git)?/?$`)

// RepoName 返回小写仓库名，作为默认应用名。
func (c *Commit) RepoName() string {
	if m := repoNameRE.FindStringSubmatch(c.URL); m != nil {
		return strings.ToLower(m[1])
	}
	return ""
}

var githubRE = regexp.MustCompile(`^(?:https://(?:[^@/]+@)?|ssh://git@|git@)(?:ssh\.)?github\.com(?::\d+/|[:/])([^/]+/[^/]+?)(?:\.git)?/?$`)

// GitHubRepo 返回 owner/name；远端不是 GitHub 时返回空字符串。
func (c *Commit) GitHubRepo() string {
	if m := githubRE.FindStringSubmatch(c.URL); m != nil {
		return m[1]
	}
	return ""
}

// GitHubToken 依次取环境变量、gh 登录态与 git 凭据；公开仓库没有令牌也可查询。
func GitHubToken(ctx context.Context, getenv func(string) string) string {
	for _, name := range []string{"GH_TOKEN", "GITHUB_TOKEN"} {
		if v := getenv(name); v != "" {
			return v
		}
	}
	if out, err := exec.CommandContext(ctx, "gh", "auth", "token").Output(); err == nil {
		if v := strings.TrimSpace(string(out)); v != "" {
			return v
		}
	}
	cmd := exec.CommandContext(ctx, "git", "credential", "fill")
	cmd.Stdin = strings.NewReader("protocol=https\nhost=github.com\n\n")
	cmd.Env = append(os.Environ(), "GIT_TERMINAL_PROMPT=0", "GCM_INTERACTIVE=never")
	out, err := cmd.Output()
	if err != nil {
		return ""
	}
	for _, line := range strings.Split(string(out), "\n") {
		if v, ok := strings.CutPrefix(strings.TrimSpace(line), "password="); ok {
			return v
		}
	}
	return ""
}

var errNoRuns = errors.New("未发现该提交触发的 GitHub Actions 运行；仓库没有 CI 时使用 --no-ci")
