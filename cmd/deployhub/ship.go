package main

import (
	"errors"
	"flag"
	"fmt"
	"io"
	"strconv"
	"time"

	"github.com/shellus/deployhub/internal/protocol"
	"github.com/shellus/deployhub/internal/publisher"
	"github.com/shellus/deployhub/internal/ship"
)

// shipCommand 在本地仓库中完成推送、等待 CI、发布与跟随部署结果。
func shipCommand(args []string, getenv func(string) string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("ship", flag.ContinueOnError)
	hubURL := fs.String("url", getenv("DEPLOYHUB_URL"), "中继服务端地址")
	app := fs.String("app", "", "应用名（默认为小写仓库名）")
	noCI := fs.Bool("no-ci", false, "不等待 CI，推送后直接发布；用于没有 CI 或非 GitHub 仓库，此时不检查版本新旧")
	allowNone := fs.Bool("allow-no-subscribers", false, "无在线订阅主机时仍返回 0")
	timeout := fs.Duration("timeout", 30*time.Minute, "等待 CI 与部署结果的总上限")
	if code, exit := parse(fs, args, stderr); exit {
		return code
	}
	fail := func(code int, err error) int {
		fmt.Fprintln(stderr, err)
		return code
	}
	token, err := publishToken("ship", getenv)
	if err != nil {
		return fail(exitUsage, err)
	}
	client, err := publisher.NewClient(*hubURL, token)
	if err != nil {
		return fail(exitUsage, err)
	}
	ctx, cancel := commandContext(*timeout)
	defer cancel()

	commit, err := ship.Inspect(ctx, ".")
	if err != nil {
		return fail(exitUsage, err)
	}
	if *app == "" {
		*app = commit.RepoName()
	}
	if !protocol.ValidApp(*app) || !protocol.ValidBranch(commit.Branch) {
		return fail(exitUsage, fmt.Errorf("应用名 %q 或分支名 %q 不合规", *app, commit.Branch))
	}
	repo := commit.GitHubRepo()
	if repo == "" && !*noCI {
		return fail(exitUsage, errors.New("目前只能等待 GitHub 的 CI；其他平台请自行确认 CI 通过后加 --no-ci"))
	}
	// 推送前先确认服务端可达且令牌有效，避免等完 CI 才失败
	if _, err := client.Status(ctx); err != nil {
		return fail(exitFailed, fmt.Errorf("无法访问中继服务端，尚未推送: %w", err))
	}
	if commit.Dirty {
		fmt.Fprintln(stderr, "注意: 工作区有未提交的修改，不会包含在本次发布中")
	}

	fmt.Fprintf(stdout, "推送 %s@%s\n", commit.Branch, short(commit.SHA))
	if err := commit.Push(ctx, stdout); err != nil {
		return fail(exitFailed, fmt.Errorf("推送失败: %w", err))
	}
	req := protocol.PublishRequest{
		Branch: commit.Branch, App: *app, Version: commit.SHA, Author: publisher.Truncate(commit.Author, 128),
		Message: publisher.Truncate(commit.Message, 500), Metadata: map[string]any{},
	}
	if !*noCI {
		runID, err := ship.NewGitHub(ship.GitHubToken(ctx, getenv)).WaitCI(ctx, repo, commit.Branch, commit.SHA, stdout)
		if err != nil {
			return fail(exitFailed, fmt.Errorf("已推送但未发布: %w", err))
		}
		fmt.Fprintln(stdout, "CI 已通过")
		req.Metadata["run_id"] = strconv.FormatInt(runID, 10)
		req.RejectStale = true
	}
	return deliver(ctx, client, req, false, *allowNone, stdout, stderr)
}
