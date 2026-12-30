package cmd

import (
	"errors"
	"time"

	"github.com/heucuva/go-llmgw/internal/units"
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

		lifetime, err := keyDuration(duration)
		if err != nil {
			return err
		}

		return issueKey(cmd, args[0], lifetime, false)
	},
}

func init() {
	keyCommands.register(keysCreateCmd, addKeyUserFlag, func(cmd *cobra.Command) {
		cmd.Flags().String("duration", "30d", "Lifetime, e.g. 12h, 90d or forever")
	})
}

func keyDuration(text string) (time.Duration, error) {
	if text == "forever" {
		return 0, nil
	}

	lifetime, err := units.ParseDuration(text)
	if err != nil || lifetime < time.Second {
		return 0, errors.New("use a duration of at least 1s (e.g. 12h or 30d), or forever")
	}

	return lifetime, nil
}
