package cmd

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os/exec"
	"runtime"
	"time"

	"github.com/heucuva/llmgw/internal/console"
	"github.com/heucuva/llmgw/internal/gateway"
	"github.com/heucuva/llmgw/internal/workflow/setup"
	"github.com/spf13/cobra"
)

func openDefaultBrowser(address string) error {
	switch runtime.GOOS {
	case "windows":
		return exec.Command("rundll32.exe", "url.dll,FileProtocolHandler", address).Run()
	case "darwin":
		return exec.Command("open", address).Run()
	default:
		return exec.Command("xdg-open", address).Run()
	}
}

func (application *app) webSetup(cmd *cobra.Command, options setup.Options) (setup.Result, error) {
	local, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		return setup.Result{}, fmt.Errorf("start setup wizard: %w", err)
	}

	defer local.Close()
	wizard, err := console.NewSetupWizard(local.Addr().String(), options)
	if err != nil {
		return setup.Result{}, err
	}

	err = application.serveLocalPage(cmd.Context(), cmd.ErrOrStderr(), local, wizard.Handler, "Setup wizard", wizard.URL, wizard.Done)
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return setup.Result{}, setup.ErrCanceled
	}

	if err != nil {
		return setup.Result{}, err
	}

	return wizard.Result, wizard.Err
}

func (application *app) serveLocalPage(ctx context.Context, out io.Writer, local net.Listener, handler http.Handler, title, address string, done <-chan struct{}) error {
	timing := gateway.Runtime{}.WithDefaults()
	server := &http.Server{
		Handler: handler, BaseContext: func(net.Listener) context.Context { return ctx },
		MaxHeaderBytes: int(timing.HeaderBytes), ReadHeaderTimeout: time.Duration(timing.HeaderTimeout),
		ReadTimeout: time.Duration(timing.ReadTimeout), IdleTimeout: time.Duration(timing.IdleTimeout),
	}
	stopped := make(chan error, 1)
	go func() { stopped <- server.Serve(local) }()
	defer drainServer(context.WithoutCancel(ctx), time.Duration(timing.HeaderTimeout), server)

	fmt.Fprintf(out, "%s (private link): %s\nKeep this terminal open. Press Ctrl+C to cancel.\n", title, address)
	open := application.openBrowser
	if open == nil {
		open = openDefaultBrowser
	}

	launched := make(chan error, 1)
	go func() { launched <- open(address) }()
	for {
		select {
		case err := <-launched:
			if err != nil {
				fmt.Fprintf(out, "Could not open the browser: %v. Open the link above manually.\n", err)
			}

		case <-done:
			return nil

		case err := <-stopped:
			return err

		case <-ctx.Done():
			return ctx.Err()
		}
	}
}
