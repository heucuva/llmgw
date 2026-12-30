package cmd

import (
	"errors"

	"github.com/spf13/cobra"
)

var keysRemoveSlotCmd = cobra.Command{
	Use:   "remove-slot file|passphrase",
	Short: "Disable an unlock slot, leaving its external file alone",
	Args:  cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		config, err := keyConfig(cmd)
		if err != nil {
			return err
		}

		store, err := openVault(cmd, config)
		if err != nil {
			return err
		}

		usePassphrase, err := usesPassphrase(cmd, config)
		if err != nil {
			return err
		}

		if (args[0] == "passphrase") == usePassphrase {
			return errors.New("unlock with the other slot before removing this one")
		}

		return store.Slot(args[0], nil, true)
	},
}

func init() {
	keyCommands.register(keysRemoveSlotCmd)
}
