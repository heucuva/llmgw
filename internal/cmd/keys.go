package cmd

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"time"

	"github.com/heucuva/llmgw/internal/apikey"
	"github.com/heucuva/llmgw/internal/gateway"
	"github.com/spf13/cobra"
	"golang.org/x/term"
)

var keysCmd = cobra.Command{
	Use:   "keys",
	Short: "Manage main listener credentials locally",
}

var keyCommands commandGroup

func init() {
	rootCommands.register(keysCmd, func(cmd *cobra.Command) {
		cmd.PersistentFlags().Bool("passphrase", false, "Unlock with a hidden prompt, or add a recovery slot during init")
		keyCommands.addTo(cmd)
	})
}

func readPassphrase(cmd *cobra.Command, create bool) ([]byte, error) {
	return promptPassphrase(cmd, create, "vault")
}

func promptPassphrase(cmd *cobra.Command, create bool, purpose string) ([]byte, error) {
	input, ok := cmd.InOrStdin().(*os.File)
	if !ok || !term.IsTerminal(int(input.Fd())) {
		return nil, errors.New("passphrase entry requires an interactive terminal")
	}

	read := func(label string) ([]byte, error) {
		cmd.PrintErr(label)
		value, err := term.ReadPassword(int(input.Fd()))
		cmd.PrintErrln()
		if err != nil || len(value) == 0 {
			clear(value)
			return nil, errors.New("passphrase required")
		}

		return value, nil
	}
	if !create {
		if purpose == "archive" {
			return read("Archive passphrase: ")
		}

		return read("Vault passphrase: ")
	}

	first, err := read("New " + purpose + " passphrase: ")
	if err != nil {
		return nil, err
	}

	confirm, err := read("Repeat passphrase: ")
	defer clear(confirm)
	if err != nil || !bytes.Equal(first, confirm) {
		clear(first)
		return nil, errors.New("passphrases did not match")
	}

	return first, nil
}

func usesPassphrase(cmd *cobra.Command, config *apikey.Config) (bool, error) {
	usePassphrase, err := cmd.Flags().GetBool("passphrase")
	return usePassphrase || config.UnlockFile == "", err
}

func openVault(cmd *cobra.Command, config *apikey.Config) (*apikey.Store, error) {
	usePassphrase, err := usesPassphrase(cmd, config)
	if err != nil {
		return nil, err
	}

	if !usePassphrase {
		return config.Open(nil)
	}

	passphrase, err := readPassphrase(cmd, false)
	if err != nil {
		return nil, err
	}

	defer clear(passphrase)
	return config.Open(passphrase)
}

func keyConfig(cmd *cobra.Command) (*apikey.Config, error) {
	path, err := cmd.Flags().GetString("config")
	if err != nil {
		return nil, err
	}

	config, err := gateway.Load(path)
	if err != nil {
		return nil, err
	}

	if err := authorizeAdmin(cmd, config); err != nil {
		return nil, err
	}

	if config.APIKeys == nil {
		return nil, errors.New("configure api_keys.vault and optionally api_keys.unlock_file first")
	}

	return config.APIKeys, nil
}

func openKeyStore(cmd *cobra.Command) (*apikey.Store, error) {
	config, err := keyConfig(cmd)
	if err != nil {
		return nil, err
	}

	return openVault(cmd, config)
}

func addKeyUserFlag(cmd *cobra.Command) {
	cmd.Flags().String("user", "", "Username for the key, or owner filter for list")
}

func openUserKeyStore(cmd *cobra.Command) (*apikey.Store, string, error) {
	username, err := cmd.Flags().GetString("user")
	if err != nil {
		return nil, "", err
	}

	if cmd.Flags().Changed("user") && username == "" {
		return nil, "", errors.New("--user requires a nonempty username")
	}

	store, err := openKeyStore(cmd)
	return store, username, err
}

func issueKey(cmd *cobra.Command, name string, lifetime time.Duration, rotate bool) error {
	store, username, err := openUserKeyStore(cmd)
	if err != nil {
		return err
	}

	if !rotate && !cmd.Flags().Changed("duration") {
		lifetime, err = apikey.ParseLifetime(store.DefaultDuration())
		if err != nil {
			return err
		}
	}

	token, err := store.IssueFor(username, name, lifetime, rotate)
	if err != nil {
		return err
	}

	defer clear(token)
	if _, err := cmd.OutOrStdout().Write(token); err != nil {
		return err
	}

	_, err = fmt.Fprintln(cmd.OutOrStdout())
	return err
}
