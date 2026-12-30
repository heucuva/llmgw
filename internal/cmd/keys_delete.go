package cmd

import "github.com/spf13/cobra"

var keysDeleteCmd = cobra.Command{
	Use:   "delete NAME",
	Short: "Revoke one token",
	Args:  cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		store, username, err := openUserKeyStore(cmd)
		if err != nil {
			return err
		}

		return store.DeleteFor(username, args[0])
	},
}

func init() {
	keyCommands.register(keysDeleteCmd, addKeyUserFlag)
}
