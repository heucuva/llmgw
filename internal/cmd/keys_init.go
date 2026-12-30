package cmd

import "github.com/spf13/cobra"

var keysInitCmd = cobra.Command{
	Use:   "init",
	Short: "Create a new encrypted vault",
	Args:  cobra.NoArgs,
	RunE: func(cmd *cobra.Command, args []string) error {
		config, err := keyConfig(cmd)
		if err != nil {
			return err
		}

		usePassphrase, err := usesPassphrase(cmd, config)
		if err != nil {
			return err
		}

		if !usePassphrase {
			return config.Init(nil)
		}

		secret, err := readPassphrase(cmd, true)
		if err != nil {
			return err
		}

		defer clear(secret)
		return config.Init(secret)
	},
}

func init() {
	keyCommands.register(keysInitCmd)
}
