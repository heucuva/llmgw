package cmd

import (
	"encoding/json"
	"errors"

	"github.com/heucuva/llmgw/internal/apikey"
	"github.com/heucuva/llmgw/internal/gateway"
	"github.com/spf13/cobra"
)

func openAssistantVault(cmd *cobra.Command, vault *apikey.Config, initialize bool) (*apikey.AssistantStore, error) {
	prompt, err := cmd.Flags().GetBool("assistant-passphrase")
	if err != nil {
		return nil, err
	}

	var passphrase []byte
	if prompt || vault.UnlockFile == "" {
		cmd.PrintErrln("Assistant data vault")
		passphrase, err = readPassphrase(cmd, initialize)
		if err != nil {
			return nil, err
		}

		defer clear(passphrase)
	}

	if initialize {
		if err := vault.InitAssistant(passphrase); err != nil {
			return nil, err
		}
	}

	return vault.OpenAssistant(passphrase)
}

func (application *app) assistant() *cobra.Command {
	group := &cobra.Command{Use: "assistant", Short: "Manage encrypted assistant data locally"}
	var apply, rollback string
	run := func(cmd *cobra.Command, args []string) error {
		config, err := gateway.Load(application.path)
		if err != nil {
			return err
		}

		if err := authorizeAdmin(cmd, config); err != nil {
			return err
		}

		if config.AssistantVault == nil {
			return errors.New("configure assistant_vault first")
		}

		store, err := openAssistantVault(cmd, config.AssistantVault, cmd.Name() == "init")
		if err != nil {
			return err
		}

		switch cmd.Name() {
		case "init":
			if config.Sessions != nil {
				return config.Sessions.Initialize(store)
			}

			return nil
		case "rekey", "remove-slot":
			remove := cmd.Name() == "remove-slot"
			var secret []byte
			if !remove && args[0] == "passphrase" {
				secret, err = readPassphrase(cmd, true)
				if err != nil {
					return err
				}

				defer clear(secret)
			}

			return store.Slot(args[0], secret, remove)
		}

		if config.Sessions == nil {
			return errors.New("configure sessions first")
		}

		switch cmd.Name() {
		case "init-state":
			return config.Sessions.Initialize(store)
		case "relink":
			keys, err := openVault(cmd, config.APIKeys)
			if err != nil {
				return err
			}

			var selected string
			if len(args) == 2 {
				selected = args[1]
			}

			items, err := config.RelinkSession(store, keys, args[0], selected, apply)
			if err != nil {
				return err
			}

			return json.NewEncoder(cmd.OutOrStdout()).Encode(items)
		case "backup":
			if err := config.CheckArchivePath(args[0]); err != nil {
				return err
			}

			return config.Sessions.Backup(store, args[0])
		case "restore":
			if err := config.CheckArchivePath(args[0]); err != nil {
				return err
			}

			if rollback != "" {
				if err := config.CheckArchivePath(rollback); err != nil {
					return err
				}
			}

			if rollback != "" && apply == "" {
				return errors.New("--rollback requires --apply REVISION")
			}

			result, err := config.Sessions.RestoreState(store, args[0], apply, rollback)
			if err != nil {
				return err
			}

			return json.NewEncoder(cmd.OutOrStdout()).Encode(result)
		}

		return errors.New("unknown assistant command")
	}
	restore := &cobra.Command{Use: "restore FILE", Short: "Preview an encrypted assistant-state restore", Args: cobra.ExactArgs(1), RunE: run}
	restore.Flags().StringVar(&apply, "apply", "", "Apply an unchanged preview revision")
	restore.Flags().StringVar(&rollback, "rollback", "", "New file for the previous state when replacing existing data")
	relink := &cobra.Command{Use: "relink USER [SESSION]", Short: "Preview or recover one former session for the same username", Args: cobra.RangeArgs(1, 2), RunE: run}
	relink.Flags().StringVar(&apply, "apply", "", "Apply a reviewed session recovery revision")
	relink.Flags().Bool("passphrase", false, "Unlock the listener vault with a hidden prompt")
	group.AddCommand(
		relink,
		restore,
		&cobra.Command{Use: "init-state", Short: "Create empty state for an existing assistant vault", Args: cobra.NoArgs, RunE: run},
		&cobra.Command{Use: "backup FILE", Short: "Write a new encrypted data-only backup", Args: cobra.ExactArgs(1), RunE: run},
		&cobra.Command{Use: "init", Short: "Create the independent assistant data vault", Args: cobra.NoArgs, RunE: run},
		&cobra.Command{Use: "rekey file|passphrase", Short: "Add or replace an assistant unlock slot", Args: cobra.ExactArgs(1), RunE: run},
		&cobra.Command{Use: "remove-slot file|passphrase", Short: "Remove an assistant unlock slot", Args: cobra.ExactArgs(1), RunE: run})
	return group
}
