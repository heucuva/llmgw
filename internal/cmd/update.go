package cmd

import (
	"encoding/json"

	"github.com/heucuva/llmgw/internal/updates"
	"github.com/spf13/cobra"
)

func updateCommand() *cobra.Command {
	var options updates.Options
	cmd := &cobra.Command{Use: "update check|stage|install|apply|status|rollback|recover|uninstall DIRECTORY", Short: "Manage signed releases in a dedicated directory; stop services before switching", Args: cobra.ExactArgs(2), PersistentPreRunE: offlineInspection,
		RunE: func(cmd *cobra.Command, args []string) error {
			options.Directory = args[1]
			result, err := options.Run(cmd.Context(), args[0])
			if err != nil {
				return err
			}
			return json.NewEncoder(cmd.OutOrStdout()).Encode(result)
		}}
	cmd.Flags().StringVar(&options.Channel, "channel", "stable", "Pinned stable or preview channel")
	cmd.Flags().StringVar(&options.Key, "key", "", "Pinned Ed25519 public key (hex)")
	cmd.Flags().StringToStringVar(&options.Publishers, "publisher", nil, "Additional independent extension publisher pins (NAME=HEX)")
	cmd.Flags().StringVar(&options.Source, "manifest", "", "Local signed manifest file or HTTPS URL")
	cmd.Flags().StringVar(&options.Revision, "revision", "", "Exact staged manifest digest to install or apply")
	return cmd
}
