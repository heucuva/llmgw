package cmd

import (
	"github.com/heucuva/llmgw/internal/apikey"
	"github.com/spf13/cobra"
)

var keysCreateCmd = cobra.Command{
	Use:   "create NAME",
	Short: "Issue one bearer token and display it once",
	Args:  cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		duration, err := cmd.Flags().GetString("duration")
		if err != nil {
			return err
		}

		lifetime, err := apikey.ParseLifetime(duration)
		if err != nil {
			return err
		}

		return issueKey(cmd, args[0], lifetime, false)
	},
}

func init() {
	keyCommands.register(keysCreateCmd, addKeyUserFlag, func(cmd *cobra.Command) {
		cmd.Flags().String("duration", apikey.DefaultDuration, "Override api_keys.default_duration, e.g. 12h, 90d or forever")
	})
}
