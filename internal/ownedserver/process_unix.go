//go:build linux || darwin

package ownedserver

import (
	"context"
	"os/exec"
	"sync"
	"syscall"
)

func Start(ctx context.Context, cmd *exec.Cmd) (int, func(), error) {
	if err := ctx.Err(); err != nil {
		return 0, nil, err
	}

	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := cmd.Start(); err != nil {
		return 0, nil, err
	}

	pid := cmd.Process.Pid
	kill := sync.OnceFunc(func() { syscall.Kill(-pid, syscall.SIGKILL) })
	cancel := context.AfterFunc(ctx, kill)
	return pid, func() {
		cmd.Wait()
		cancel()
		kill()
	}, nil
}
