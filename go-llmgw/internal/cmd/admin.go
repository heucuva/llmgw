package cmd

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"time"

	"github.com/heucuva/go-llmgw/internal/adminauth"
	"github.com/heucuva/go-llmgw/internal/console"
	"github.com/heucuva/go-llmgw/internal/gateway"
	"github.com/spf13/cobra"
	"golang.org/x/term"
)

func adminCommand() *cobra.Command {
	admin := &cobra.Command{Use: "admin", Short: "Manage console administration credentials"}
	admin.AddCommand(&cobra.Command{
		Use:   "sign CHALLENGE",
		Short: "Sign a console challenge with --admin-key-file (RSA private PEM)",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			path, _ := cmd.Flags().GetString("admin-key-file")
			proof, err := adminauth.Sign(path, args[0])
			if err != nil {
				return err
			}

			_, err = fmt.Fprintln(cmd.OutOrStdout(), proof)
			return err
		},
	})
	return admin
}

func openAdmin(cmd *cobra.Command, config adminauth.Config, initialize bool) (*adminauth.Primary, error) {
	var passphrase []byte
	usePassphrase, _ := cmd.Flags().GetBool("admin-passphrase")
	if config.Vault != nil && (usePassphrase || config.Vault.UnlockFile == "") {
		cmd.PrintErrln("Administration vault:")
		var err error
		passphrase, err = readPassphrase(cmd, initialize)
		if err != nil {
			return nil, err
		}

		defer clear(passphrase)
	}

	if initialize {
		if err := config.Vault.Init(passphrase); err != nil {
			return nil, fmt.Errorf("initialize admin vault: %w", err)
		}
	}

	return adminauth.Open(config, passphrase)
}

func approveInBrowser(cmd *cobra.Command, policy adminauth.Config, timing gateway.Runtime) error {
	if policy.PasskeysFile == "" && policy.OIDC == nil {
		return errors.New("--admin-browser requires admin.passkeys_file or admin.oidc")
	}

	local, err := net.Listen("tcp4", fmt.Sprintf("127.0.0.1:%d", policy.CLIPort))
	if err != nil {
		return err
	}

	defer local.Close()
	host := fmt.Sprintf("localhost:%d", local.Addr().(*net.TCPAddr).Port)
	login := adminauth.NewLogin(policy, nil, host, int64(timing.ConsoleBytes))
	address, approved := login.ForCommand(cmd.CommandPath())
	ctx, cancel := context.WithTimeout(cmd.Context(), time.Duration(policy.ChallengeTTL))
	defer cancel()
	server := &http.Server{
		Handler: console.CommandLogin(host, login), BaseContext: func(net.Listener) context.Context { return ctx },
		MaxHeaderBytes: int(timing.HeaderBytes), ReadHeaderTimeout: time.Duration(timing.HeaderTimeout),
		ReadTimeout: time.Duration(timing.ReadTimeout), IdleTimeout: time.Duration(timing.IdleTimeout),
	}
	done := make(chan error, 1)
	go func() { done <- server.Serve(local) }()
	defer server.Close()
	fmt.Fprintf(cmd.ErrOrStderr(), "Approve %s in a browser: %s\n", cmd.CommandPath(), address)
	select {
	case <-approved:
		return server.Shutdown(ctx)
	case err := <-done:
		return err
	case <-ctx.Done():
		return fmt.Errorf("admin approval: %w", ctx.Err())
	}
}

func authorizeAdmin(cmd *cobra.Command, profile gateway.Config) error {
	config := profile.Admin
	if config == nil || config.Mode == adminauth.Ephemeral {
		return nil
	}

	browser, _ := cmd.Flags().GetBool("admin-browser")
	if !cmd.Flags().Changed("admin-browser") && !cmd.Flags().Changed("admin-key-file") {
		browser = config.CLIBrowser
	}

	if browser {
		return approveInBrowser(cmd, config.WithDefaults(), profile.Runtime.WithDefaults())
	}

	primary, err := openAdmin(cmd, *config, false)
	if err != nil {
		return err
	}

	path, _ := cmd.Flags().GetString("admin-key-file")
	if config.Mode == adminauth.RSA {
		if path == "" {
			return errors.New("RSA administration requires --admin-key-file with a private PEM key")
		}

		challenge := adminauth.Challenge()
		proof, err := adminauth.Sign(path, challenge)
		if err != nil {
			return err
		}

		if !primary.Verify(challenge, proof) {
			return errors.New("admin RSA key does not match this profile")
		}

		return nil
	}

	var token []byte
	if path != "" {
		token, err = os.ReadFile(path)
	} else {
		input, ok := cmd.InOrStdin().(*os.File)
		if !ok || !term.IsTerminal(int(input.Fd())) {
			return errors.New("administration requires a terminal or --admin-key-file")
		}

		cmd.PrintErr("Admin key: ")
		token, err = term.ReadPassword(int(input.Fd()))
		cmd.PrintErrln()
	}

	defer clear(token)
	if err != nil {
		return err
	}

	if !primary.Authenticate(string(bytes.TrimSpace(token))) {
		return errors.New("invalid admin key")
	}

	return nil
}

func setupAdmin(cmd *cobra.Command, previous, next *adminauth.Config, rotate bool) error {
	if rotate && (previous == nil || previous.Mode != adminauth.Vault) {
		return errors.New("--rotate-admin-key requires an existing admin vault")
	}

	if next == nil || next.Mode == adminauth.Ephemeral {
		return nil
	}

	initialize := next.Vault != nil && (previous == nil || previous.Vault == nil || previous.Vault.Vault != next.Vault.Vault)
	primary, err := openAdmin(cmd, *next, initialize)
	if err != nil {
		return err
	}

	if !initialize && !rotate {
		return nil
	}

	key, err := primary.Issue(rotate)
	if err != nil {
		return err
	}

	defer clear(key)
	_, err = fmt.Fprintf(cmd.OutOrStdout(), "Admin key (shown once): %s\n", key)
	return err
}
