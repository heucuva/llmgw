package cmd

import (
	"fmt"

	"github.com/heucuva/go-llmgw/internal/apikey"
	"github.com/spf13/cobra"
)

var keysVersionCmd = cobra.Command{
	Use:   "version",
	Short: "Show the vault header version and supported write format",
	Args:  cobra.NoArgs,
	RunE: func(cmd *cobra.Command, args []string) error {
		config, err := keyConfig(cmd)
		if err != nil {
			return err
		}

		version, err := config.Version()
		if err != nil {
			return err
		}

		mode := "current"
		if version != apikey.CurrentVersion {
			mode = "read-only; run keys upgrade to enable writes"
		}

		_, err = fmt.Fprintf(cmd.OutOrStdout(), "Vault v%d (%s); gateway format v%d\n",
			version,
			mode,
			apikey.CurrentVersion)
		return err
	},
}

func init() {
	keyCommands.register(keysVersionCmd)
}
