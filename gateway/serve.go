// Package gateway embeds the normal profile-based llmgw server.
package gateway

import (
	"context"
	"io"

	"github.com/heucuva/llmgw/internal/cmd"
)

// Serve binds the configured listeners, calls ready once after startup and
// drains on cancellation. The host owns signals and the log destination.
func Serve(ctx context.Context, profile string, log io.Writer, ready func()) error {
	if log == nil {
		log = io.Discard
	}
	return cmd.RunProfile(ctx, profile, log, ready)
}
