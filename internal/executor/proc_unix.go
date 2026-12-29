//go:build unix

package executor

import (
	"context"
	"os/exec"
	"sync"
	"syscall"
	"time"
)

func shellCommand(ctx context.Context, command string) *exec.Cmd {
	return exec.CommandContext(ctx, "/bin/sh", "-c", command)
}

// isolate 让命令独占进程组；取消时先 SIGTERM 整组，宽限期后 SIGKILL，避免遗留部署子进程。
func isolate(cmd *exec.Cmd) (stop func()) {
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	var mu sync.Mutex
	var cancelled bool
	var timer *time.Timer
	kill := func(sig syscall.Signal) error { return syscall.Kill(-cmd.Process.Pid, sig) }
	cmd.Cancel = func() error {
		mu.Lock()
		defer mu.Unlock()
		cancelled = true
		timer = time.AfterFunc(killGrace, func() { _ = kill(syscall.SIGKILL) })
		return kill(syscall.SIGTERM)
	}
	return func() {
		mu.Lock()
		defer mu.Unlock()
		if cancelled {
			timer.Stop()
			_ = kill(syscall.SIGKILL)
		}
	}
}
