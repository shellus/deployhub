// deployhub 是宿主机订阅守护端；发布端见 skills/deployhub/deployhub.py。
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/signal"
	"runtime"
	"syscall"

	"github.com/shellus/deployhub/internal/config"
	"github.com/shellus/deployhub/internal/state"
	"github.com/shellus/deployhub/internal/subscriber"
)

// version 由构建参数 -ldflags "-X main.version=..." 注入。
var version = "dev"

const (
	exitOK     = 0
	exitFailed = 1
	exitUsage  = 64
)

const usage = `用法: deployhub <命令> [参数]

命令:
  sub       运行宿主机订阅守护端
  version   显示版本

发布与查询使用 deployhub.py。
`

func main() { os.Exit(run(os.Args[1:], os.Stdout, os.Stderr)) }

func run(args []string, stdout, stderr io.Writer) int {
	if len(args) == 0 {
		fmt.Fprint(stderr, usage)
		return exitUsage
	}
	switch cmd := args[0]; cmd {
	case "sub":
		return subscribe(args[1:], stderr)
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
