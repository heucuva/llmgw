package cmd

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"

	"github.com/heucuva/llmgw/internal/apikey"
	"github.com/heucuva/llmgw/internal/gateway"
	"github.com/spf13/cobra"
	"golang.org/x/term"
)

func openProviderVault(cmd *cobra.Command, vault *apikey.Config, initialize bool) (*apikey.ProviderStore, error) {
	prompt, err := cmd.Flags().GetBool("provider-passphrase")
	if err != nil {
		return nil, err
	}

	var passphrase []byte
	if prompt || vault.UnlockFile == "" {
		cmd.PrintErrln("Provider vault")
		passphrase, err = readPassphrase(cmd, initialize)
		if err != nil {
			return nil, err
		}

		defer clear(passphrase)
	}

	if initialize {
		return nil, vault.InitProviders(passphrase)
	}

	return vault.OpenProviders(passphrase)
}

func bindProviders(cmd *cobra.Command, config *gateway.Config) error {
	store, err := openProviderVault(cmd, config.ProviderVault, false)
	if err != nil {
		return err
	}

	return config.BindProviderStore(store)
}

func setProviderKey(cmd *cobra.Command, config gateway.Config, name string, piped bool) error {
	file, ok := cmd.InOrStdin().(*os.File)
	terminal := ok && term.IsTerminal(int(file.Fd()))
	if piped == terminal {
		return errors.New("use a hidden terminal prompt or --key-stdin with redirected input")
	}

	limit := int64(config.Runtime.WithDefaults().ConsoleKeyBytes)
	var key []byte
	var err error
	if piped {
		key, err = io.ReadAll(io.LimitReader(cmd.InOrStdin(), limit+3))
	} else {
		cmd.PrintErr("Provider API key: ")
		key, err = term.ReadPassword(int(file.Fd()))
		cmd.PrintErrln()
	}

	defer clear(key)
	key = bytes.TrimSuffix(bytes.TrimSuffix(key, []byte("\n")), []byte("\r"))
	if err != nil || len(key) == 0 || int64(len(key)) > limit {
		return errors.New("expected a provider key within runtime.console_key_bytes")
	}

	return config.SetProviderKey(name, key)
}

func (application *app) providers() *cobra.Command {
	group := &cobra.Command{Use: "providers", Short: "Manage the independent provider credential vault"}
	var piped bool
	run := func(cmd *cobra.Command, args []string) error {
		config, err := gateway.Load(application.path)
		if err != nil {
			return err
		}

		if err := authorizeAdmin(cmd, config); err != nil {
			return err
		}

		if config.ProviderVault == nil {
			return errors.New("configure provider_vault first")
		}

		if cmd.Name() == "init" {
			_, err := openProviderVault(cmd, config.ProviderVault, true)
			return err
		}

		if cmd.Name() == "statement" {
			if err := bindProviders(cmd, &config); err != nil {
				return err
			}

			const limit = 16 << 10
			data, err := io.ReadAll(io.LimitReader(cmd.InOrStdin(), limit+1))
			defer clear(data)
			if err != nil || len(data) > limit {
				return errors.New("expected a JSON account statement of at most 16 KiB on standard input")
			}

			return config.ImportProviderStatement(args[0], data)
		}

		if !config.ProviderAccounts[args[0]].Vault {
			return errors.New("expected an account with vault: true")
		}

		if err := bindProviders(cmd, &config); err != nil {
			return err
		}

		name := args[0]
		switch cmd.Name() {
		case "login":
			return config.LoginProvider(cmd.Context(), name, func(uri, code string) error {
				_, err := fmt.Fprintf(cmd.ErrOrStderr(), "Open %s and enter code %s to authorize %s.\n",
					uri,
					code,
					name)
				return err
			})
		case "revoke":
			return config.RevokeProvider(cmd.Context(), name)
		case "remove":
			return config.SetProviderKey(name, nil)
		}

		if config.ProviderAccounts[name].OAuth != nil {
			return errors.New("use providers login for an OAuth account")
		}

		return setProviderKey(cmd, config, name, piped)
	}
	set := &cobra.Command{Use: "set ACCOUNT", Short: "Store or replace an account's API key locally", Args: cobra.ExactArgs(1), RunE: run}
	set.Flags().BoolVar(&piped, "key-stdin", false, "Read one provider key from redirected standard input")
	group.AddCommand(set,
		&cobra.Command{Use: "statement ACCOUNT", Short: "Import a quota or billing snapshot from standard input into the encrypted provider vault", Args: cobra.ExactArgs(1), RunE: run},
		&cobra.Command{Use: "init", Short: "Create a separate encrypted provider vault", Args: cobra.NoArgs, RunE: run},
		&cobra.Command{Use: "login ACCOUNT", Short: "Sign in using the configured provider's OAuth device flow", Args: cobra.ExactArgs(1), RunE: run},
		&cobra.Command{Use: "revoke ACCOUNT", Short: "Revoke a stored OAuth grant at its configured issuer, then remove it locally", Args: cobra.ExactArgs(1), RunE: run},
		&cobra.Command{Use: "remove ACCOUNT", Short: "Forget a stored credential locally without revoking it at the provider", Args: cobra.ExactArgs(1), RunE: run})
	return group
}
