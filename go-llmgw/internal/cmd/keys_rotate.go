package cmd

import "github.com/spf13/cobra"

var keysRotateCmd = cobra.Command{
	Use:   "rotate NAME",
	Short: "Replace one token, retaining its user and expiration",
	Args:  cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		return issueKey(cmd, args[0], 0, true)
	},
}

func init() {
	keyCommands.register(keysRotateCmd, addKeyUserFlag)
}
