package cmd

import "github.com/spf13/cobra"

var keysRekeyCmd = cobra.Command{
	Use:   "rekey file|passphrase",
	Short: "Add or replace a vault unlock slot",
	Args:  cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		store, err := openKeyStore(cmd)
		if err != nil {
			return err
		}

		var secret []byte
		if args[0] == "passphrase" {
			secret, err = readPassphrase(cmd, true)
			if err != nil {
				return err
			}

			defer clear(secret)
		}

		return store.Slot(args[0], secret, false)
	},
}

func init() {
	keyCommands.register(keysRekeyCmd)
}
