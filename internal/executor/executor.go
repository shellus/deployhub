// Package executor 按序运行本机配置中预置的执行链与收尾钩子。
package executor

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strings"
	"time"
)

const (
	ExitTimeout = 124
	ExitAborted = 130

	killGrace = 10 * time.Second
	// 主进程退出后，等待遗留后台子进程释放输出管道的时长
	pipeGrace = 2 * time.Second
)

type Result struct {
	ExitCode    int
	FailedIndex int // 从 1 起；成功时为 0
	Error       string
}

func (r Result) OK() bool { return r.ExitCode == 0 }

// Chain 依次执行 commands，任一步失败立即中止；timeout 约束整条执行链。
// 命令文本只来自本机配置，发布元数据仅经 env 传入。
func Chain(ctx context.Context, dir string, commands, env []string, timeout time.Duration, out io.Writer) Result {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	for i, command := range commands {
		if len(commands) > 1 {
			fmt.Fprintf(out, "==> 步骤 %d/%d\n", i+1, len(commands))
		}
		err := run(ctx, dir, command, env, out)
		if err == nil {
			continue
		}
		res := Result{ExitCode: 1, FailedIndex: i + 1, Error: err.Error()}
		var exit *exec.ExitError
		switch {
		case errors.Is(ctx.Err(), context.DeadlineExceeded):
			res.ExitCode, res.Error = ExitTimeout, fmt.Sprintf("执行超过 %s 上限", timeout)
		case ctx.Err() != nil:
			res.ExitCode, res.Error = ExitAborted, "守护端退出，执行被中止"
		case errors.As(err, &exit) && exit.ExitCode() > 0:
			res.ExitCode, res.Error = exit.ExitCode(), fmt.Sprintf("第 %d 步执行失败", i+1)
		}
		return res
	}
	return Result{}
}

func run(ctx context.Context, dir, command string, env []string, out io.Writer) error {
	cmd := shellCommand(ctx, command)
	cmd.Dir = dir
	cmd.Env = append(baseEnv(), env...)
	cmd.Stdout, cmd.Stderr = out, out
	stop := isolate(cmd)
	defer stop()
	cmd.WaitDelay = killGrace + pipeGrace
	err := cmd.Run()
	if errors.Is(err, exec.ErrWaitDelay) && ctx.Err() == nil {
		return nil // 命令本身已成功，仅遗留后台进程占用管道
	}
	if err == nil && ctx.Err() != nil {
		return ctx.Err()
	}
	return err
}

// baseEnv 去除外部带入的 DEPLOYHUB_*，保证子进程只看到本次发布的取值。
func baseEnv() []string {
	var env []string
	for _, kv := range os.Environ() {
		if !strings.HasPrefix(kv, "DEPLOYHUB_") {
			env = append(env, kv)
		}
	}
	return env
}
