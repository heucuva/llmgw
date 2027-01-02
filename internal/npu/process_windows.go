package npu

import (
	"context"
	"os/exec"

	"github.com/heucuva/llmgw/internal/ownedserver"
)

func startServer(ctx context.Context, cmd *exec.Cmd) (int, func(), error) {
	return ownedserver.Start(ctx, cmd)
}
