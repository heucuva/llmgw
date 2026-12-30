package cmd

import (
	"fmt"

	"github.com/heucuva/go-llmgw/internal/apikey"
	"github.com/spf13/cobra"
)

var keysUpgradeCmd = cobra.Command{
	Use:   "upgrade",
	Short: "Back up and upgrade the vault after stopping older gateways",
	Args:  cobra.NoArgs,
	RunE: func(cmd *cobra.Command, args []string) error {
		store, err := openKeyStore(cmd)
		if err != nil {
			return err
		}

		backup, err := store.Upgrade()
		if err != nil {
			return err
		}

		if backup == "" {
			_, err = fmt.Fprintf(cmd.OutOrStdout(), "Vault already at v%d; no changes.\n", apikey.CurrentVersion)
			return err
		}

		_, err = fmt.Fprintf(cmd.OutOrStdout(), "Upgraded vault to v%d. Encrypted backup: %s\n",
			apikey.CurrentVersion,
			backup)
		return err
	},
}

func init() {
	keyCommands.register(keysUpgradeCmd)
}
