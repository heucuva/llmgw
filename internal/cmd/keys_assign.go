package cmd

import (
	"cmp"

	"github.com/spf13/cobra"
)

var keysAssignCmd = cobra.Command{
	Use:   "assign NAME",
	Short: "Assign an unowned key to a user without changing its token",
	Args:  cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		store, username, err := openUserKeyStore(cmd)
		if err != nil {
			return err
		}

		newName, err := cmd.Flags().GetString("name")
		if err != nil {
			return err
		}

		return store.Assign(args[0], username, cmp.Or(newName, args[0]))
	},
}

func init() {
	keyCommands.register(keysAssignCmd, addKeyUserFlag, func(cmd *cobra.Command) {
		cmd.Flags().String("name", "", "New key name within the user's namespace (default: preserve the old name)")
		cmd.MarkFlagRequired("user")
	})
}
