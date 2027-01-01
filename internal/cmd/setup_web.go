package cmd

import (
	"context"
	"fmt"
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

	ctx := cmd.Context()
	timing := gateway.Runtime{}.WithDefaults()
	server := &http.Server{
		Handler: wizard.Handler, BaseContext: func(net.Listener) context.Context { return ctx },
		MaxHeaderBytes: int(timing.HeaderBytes), ReadHeaderTimeout: time.Duration(timing.HeaderTimeout),
		ReadTimeout: time.Duration(timing.ReadTimeout), IdleTimeout: time.Duration(timing.IdleTimeout),
	}
	stopped := make(chan error, 1)
	go func() { stopped <- server.Serve(local) }()
	defer drainServer(context.WithoutCancel(ctx), time.Duration(timing.HeaderTimeout), server)

	fmt.Fprintf(cmd.ErrOrStderr(), "Setup wizard (private link): %s\nKeep this terminal open. Press Ctrl+C to cancel.\n", wizard.URL)
	open := application.openBrowser
	if open == nil {
		open = openDefaultBrowser
	}

	launched := make(chan error, 1)
	go func() { launched <- open(wizard.URL) }()
	for {
		select {
		case err := <-launched:
			if err != nil {
				fmt.Fprintf(cmd.ErrOrStderr(), "Could not open the browser: %v. Open the link above manually.\n", err)
			}

		case <-wizard.Done:
			return wizard.Result, wizard.Err

		case err := <-stopped:
			return setup.Result{}, err

		case <-ctx.Done():
			return setup.Result{}, setup.ErrCanceled
		}
	}
}
