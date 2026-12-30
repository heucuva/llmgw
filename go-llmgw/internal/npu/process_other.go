//go:build !windows

package npu

import (
	"context"
	"os/exec"
)

func startServer(_ context.Context, cmd *exec.Cmd) (int, func(), error) {
	if err := cmd.Start(); err != nil {
		return 0, nil, err
	}

	return cmd.Process.Pid, func() { cmd.Wait() }, nil
}
