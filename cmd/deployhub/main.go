// deployhub 是发布端（pub / gh-pub / cnb-pub / status）与宿主机订阅守护端（sub）的统一入口。
package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/signal"
	"runtime"
	"strings"
	"syscall"
	"text/tabwriter"
	"time"

	"github.com/shellus/deployhub/internal/config"
	"github.com/shellus/deployhub/internal/protocol"
	"github.com/shellus/deployhub/internal/publisher"
	"github.com/shellus/deployhub/internal/state"
	"github.com/shellus/deployhub/internal/subscriber"
)

// version 由构建参数 -ldflags "-X main.version=..." 注入。
var version = "dev"

const (
	exitOK            = 0
	exitFailed        = 1
	exitNoSubscribers = 2
	exitUsage         = 64
)

const usage = `用法: deployhub <命令> [参数]

命令:
  ship      推送当前分支，等待 CI 通过后发布，并显示部署结果
  pub       以显式参数发布版本更新
  gh-pub    在 GitHub Actions 中发布（自动采集参数，默认使用 OIDC 鉴权）
  cnb-pub   在 CNB 流水线中发布（自动采集参数）
  sub       运行宿主机订阅守护端
  status    查询主机在线状态与各主题版本
  version   显示版本

退出码: 0 成功；1 部署失败或请求错误；2 无在线订阅主机；64 参数错误
`

func main() { os.Exit(run(os.Args[1:], os.Getenv, os.Stdout, os.Stderr)) }

func run(args []string, getenv func(string) string, stdout, stderr io.Writer) int {
	if len(args) == 0 {
		fmt.Fprint(stderr, usage)
		return exitUsage
	}
	switch cmd := args[0]; cmd {
	case "ship":
		return shipCommand(args[1:], getenv, stdout, stderr)
	case "pub":
		return publish(cmd, protocol.PublishRequest{Metadata: map[string]any{}}, args[1:], getenv, stdout, stderr)
	case "gh-pub":
		return publish(cmd, publisher.FromGitHub(getenv), args[1:], getenv, stdout, stderr)
	case "cnb-pub":
		return publish(cmd, publisher.FromCNB(getenv), args[1:], getenv, stdout, stderr)
	case "sub":
		return subscribe(args[1:], stderr)
	case "status":
		return status(args[1:], getenv, stdout, stderr)
	case "version", "--version":
		fmt.Fprintf(stdout, "deployhub %s %s/%s\n", version, runtime.GOOS, runtime.GOARCH)
		return exitOK
	case "help", "-h", "--help":
		fmt.Fprint(stdout, usage)
		return exitOK
	default:
		fmt.Fprintf(stderr, "未知命令: %s\n\n%s", cmd, usage)
		return exitUsage
	}
}

// parse 返回 (退出码, 是否应立即退出)。
func parse(fs *flag.FlagSet, args []string, stderr io.Writer) (int, bool) {
	fs.SetOutput(stderr)
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return exitOK, true
		}
		return exitUsage, true
	}
	if fs.NArg() > 0 {
		fmt.Fprintf(stderr, "多余的参数: %s\n", fs.Arg(0))
		return exitUsage, true
	}
	return exitOK, false
}

func publish(cmd string, req protocol.PublishRequest, args []string, getenv func(string) string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet(cmd, flag.ContinueOnError)
	hubURL := fs.String("url", getenv("DEPLOYHUB_URL"), "中继服务端地址")
	fs.StringVar(&req.Branch, "branch", req.Branch, "分支名")
	fs.StringVar(&req.App, "app", req.App, "应用名")
	fs.StringVar(&req.Version, "version", req.Version, "版本号或提交 SHA")
	fs.StringVar(&req.Message, "message", req.Message, "变更摘要")
	fs.StringVar(&req.Author, "author", req.Author, "作者")
	fs.Func("metadata", "附加元数据 key=value，可重复", func(v string) error {
		key, value, ok := strings.Cut(v, "=")
		if !ok || key == "" {
			return errors.New("格式应为 key=value")
		}
		req.Metadata[key] = value
		return nil
	})
	noWait := fs.Bool("no-wait", false, "仅广播，不等待部署结果")
	allowNone := fs.Bool("allow-no-subscribers", false, "无在线订阅主机时仍返回 0")
	timeout := fs.Duration("timeout", 30*time.Minute, "等待部署结果的上限")
	if code, exit := parse(fs, args, stderr); exit {
		return code
	}
	for name, ok := range map[string]bool{
		"branch": protocol.ValidBranch(req.Branch), "app": protocol.ValidApp(req.App), "version": protocol.ValidVersion(req.Version),
	} {
		if !ok {
			fmt.Fprintf(stderr, "--%s 缺失或不合规\n", name)
			return exitUsage
		}
	}

	token, err := publishToken(cmd, getenv)
	if err != nil {
		fmt.Fprintln(stderr, err)
		return exitUsage
	}
	client, err := publisher.NewClient(*hubURL, token)
	if err != nil {
		fmt.Fprintln(stderr, err)
		return exitUsage
	}

	ctx, cancel := commandContext(*timeout)
	defer cancel()
	return deliver(ctx, client, req, *noWait, *allowNone, stdout, stderr)
}

// commandContext 在收到终止信号或超时后取消。
func commandContext(timeout time.Duration) (context.Context, context.CancelFunc) {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	ctx, cancel := context.WithTimeoutCause(ctx, timeout, fmt.Errorf("等待超过 %s，部署可能仍在进行", timeout))
	return ctx, func() { cancel(); stop() }
}

// deliver 创建发布单，跟随部署日志，并按目标主机结论返回退出码。
func deliver(ctx context.Context, client *publisher.Client, req protocol.PublishRequest, noWait, allowNone bool, stdout, stderr io.Writer) int {
	pub, err := client.Create(ctx, req)
	if err != nil {
		fmt.Fprintf(stderr, "发布失败: %v\n", err)
		return exitFailed
	}
	fmt.Fprintf(stdout, "已发布 %s@%s（%s），目标主机: %s\n", pub.Topic, pub.Version, pub.ID, orNone(strings.Join(pub.TargetHosts, ", ")))
	if noWait {
		return exitOK
	}
	if pub.Status == protocol.StatusNoSubscribers {
		fmt.Fprintln(stderr, "没有在线主机订阅该主题；版本已保留，主机上线后会自动追平")
		if allowNone {
			return exitOK
		}
		return exitNoSubscribers
	}

	snap, err := client.Follow(ctx, pub.ID, stdout)
	if err != nil {
		fmt.Fprintf(stderr, "无法确认部署结果: %v\n", err)
		return exitFailed
	}
	fmt.Fprintln(stdout, "\n部署结果:")
	for _, r := range snap.Receipts {
		if !r.Targeted {
			continue
		}
		line := fmt.Sprintf("  %s: %s", r.HostID, r.Status)
		if r.ExitCode != nil && r.Status == protocol.StatusFailed {
			line += fmt.Sprintf("（退出码 %d）", *r.ExitCode)
		}
		if r.Detail != "" {
			line += " " + strings.ReplaceAll(r.Detail, "\n", " ")
		}
		fmt.Fprintln(stdout, line)
	}
	if snap.Publication.Status != protocol.StatusSucceeded {
		return exitFailed
	}
	return exitOK
}

// publishToken 不提供 --token 参数，避免令牌出现在进程列表与 CI 命令回显中。
func publishToken(cmd string, getenv func(string) string) (publisher.TokenSource, error) {
	if token := getenv("DEPLOYHUB_TOKEN"); token != "" {
		return publisher.StaticToken(token), nil
	}
	if cmd == "gh-pub" {
		return publisher.GitHubOIDC(getenv)
	}
	return nil, errors.New("缺少环境变量 DEPLOYHUB_TOKEN")
}

func subscribe(args []string, stderr io.Writer) int {
	fs := flag.NewFlagSet("sub", flag.ContinueOnError)
	path := fs.String("config", "/etc/deployhub/config.yaml", "配置文件路径")
	check := fs.Bool("check", false, "仅校验配置后退出")
	if code, exit := parse(fs, args, stderr); exit {
		return code
	}
	cfg, err := config.Load(*path)
	if err != nil {
		fmt.Fprintf(stderr, "配置无效: %v\n", err)
		return exitFailed
	}
	if *check {
		fmt.Fprintf(stderr, "配置有效: host_id=%s，订阅 %d 个主题\n", cfg.HostID, len(cfg.Subscriptions))
		return exitOK
	}
	store, err := state.Open(cfg.StateFile)
	if err != nil {
		fmt.Fprintln(stderr, err)
		return exitFailed
	}

	stop, cancelStop := context.WithCancel(context.Background())
	abort, cancelAbort := context.WithCancel(context.Background())
	defer cancelAbort()
	signals := make(chan os.Signal, 2)
	signal.Notify(signals, os.Interrupt, syscall.SIGTERM)
	go func() {
		<-signals
		cancelStop()
		<-signals // 第二次信号立即中止执行中的部署
		cancelAbort()
	}()

	logger := slog.New(slog.NewTextHandler(stderr, nil))
	logger.Info("启动订阅守护端", "version", version, "host_id", cfg.HostID, "topics", len(cfg.Subscriptions))
	subscriber.New(cfg, store, subscriber.Options{AppVersion: version, Logger: logger}).Run(stop, abort)
	return exitOK
}

func status(args []string, getenv func(string) string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("status", flag.ContinueOnError)
	hubURL := fs.String("url", getenv("DEPLOYHUB_URL"), "中继服务端地址")
	asJSON := fs.Bool("json", false, "输出 JSON")
	if code, exit := parse(fs, args, stderr); exit {
		return code
	}
	token, err := publishToken("status", getenv)
	if err != nil {
		fmt.Fprintln(stderr, err)
		return exitUsage
	}
	client, err := publisher.NewClient(*hubURL, token)
	if err != nil {
		fmt.Fprintln(stderr, err)
		return exitUsage
	}
	st, err := client.Status(context.Background())
	if err != nil {
		fmt.Fprintf(stderr, "查询失败: %v\n", err)
		return exitFailed
	}
	if *asJSON {
		enc := json.NewEncoder(stdout)
		enc.SetIndent("", "  ")
		_ = enc.Encode(st)
		return exitOK
	}
	printStatus(stdout, st)
	return exitOK
}

func printStatus(out io.Writer, st *protocol.Status) {
	at := func(ms int64) string { return time.UnixMilli(ms).Local().Format("2006-01-02 15:04:05") }
	w := tabwriter.NewWriter(out, 0, 0, 2, ' ', 0)
	fmt.Fprintln(w, "HOST\tONLINE\tLAST SEEN\tCLIENT\tTOPICS")
	for _, h := range st.Hosts {
		fmt.Fprintf(w, "%s\t%s\t%s\t%s\t%d\n", h.HostID, yesNo(h.Online), at(h.LastSeenAt), orNone(h.AppVersion), len(h.Subscriptions))
	}
	fmt.Fprintln(w, "\nTOPIC\tRETAINED\tUPDATED\tHOST\tBASELINE\tIN SYNC\tLAST RECEIPT")
	for _, t := range st.Topics {
		if len(t.Hosts) == 0 {
			fmt.Fprintf(w, "%s\t%s\t%s\t-\t-\t-\t-\n", t.Topic, short(t.Version), at(t.UpdatedAt))
		}
		for _, h := range t.Hosts {
			baseline, receipt := "-", "-"
			if h.BaselineVersion != nil {
				baseline = short(*h.BaselineVersion)
			}
			if h.LastReceipt != nil {
				receipt = h.LastReceipt.Status
			}
			fmt.Fprintf(w, "%s\t%s\t%s\t%s\t%s\t%s\t%s\n", t.Topic, short(t.Version), at(t.UpdatedAt), h.HostID, baseline, yesNo(h.InSync), receipt)
		}
	}
	w.Flush()
}

func yesNo(v bool) string {
	if v {
		return "yes"
	}
	return "no"
}

func orNone(s string) string {
	if s == "" {
		return "-"
	}
	return s
}

func short(v string) string {
	if len(v) == 40 {
		return v[:12]
	}
	return v
}
