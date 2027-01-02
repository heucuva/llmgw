package cmd

import (
	"encoding/json"
	"errors"
	"maps"
	"path/filepath"
	"slices"

	"github.com/heucuva/llmgw/internal/apikey"
	"github.com/heucuva/llmgw/internal/gateway"
	"github.com/heucuva/llmgw/internal/migration"
	"github.com/spf13/cobra"
)

func migrationCommand() *cobra.Command {
	var kind, apply, pass, against string
	cmd := &cobra.Command{Use: "migrate FORMAT EXPORT NEW-STAGE", Short: "Preview OpenClaw, Claude, Codex or Hermes exports; stage inert encrypted records", Args: cobra.ExactArgs(3), PersistentPreRunE: offlineInspection,
		RunE: func(cmd *cobra.Command, args []string) error {
			source, err := recoveryLocation(args[1])
			if err != nil || recoveryFile(source) != recoveryPresent {
				return errCoreFiles
			}
			target, err := recoveryDestination(args[2])
			if err != nil {
				return err
			}
			var existing []string
			if against != "" {
				cfg, status := offlineProfile(against, defaultProfileBytes)
				if status != recoveryPresent {
					return errCoreFiles
				}
				existing = slices.Sorted(maps.Keys(cfg.Agents))
				for _, model := range cfg.Models {
					existing = append(existing, model.Name, model.Model)
				}
				slices.Sort(existing)
			}
			data, err := gateway.ReadLocalFile(filepath.Clean(source), 16<<20)
			if err != nil {
				return errCoreFiles
			}
			defer clear(data)
			report, stage, err := migration.Preview(args[0], kind, target, data, existing)
			if err != nil {
				return err
			}
			if cmd.Flags().Changed("apply") {
				if apply != report.Revision || len(stage.Records) == 0 {
					return errors.New("no compatible records or stale migration preview")
				}
				secret, err := archivePassphrase(cmd, pass, true)
				if err != nil {
					return err
				}
				defer clear(secret)
				plain, err := json.Marshal(stage)
				if err != nil {
					return err
				}
				defer clear(plain)
				sealed, err := apikey.SealRecovery(plain, secret)
				if err != nil {
					return err
				}
				if err := writeCoreFile(target, sealed); err != nil {
					return err
				}
				report.Applied = true
			}
			return json.NewEncoder(cmd.OutOrStdout()).Encode(report)
		}}
	cmd.Flags().StringVar(&kind, "kind", "json", "json, jsonl, memory or skill")
	cmd.Flags().StringVar(&against, "against", "", "Explicit profile to check for name conflicts")
	cmd.Flags().StringVar(&apply, "apply", "", "Stage the exact reviewed revision without activating anything")
	cmd.Flags().StringVar(&pass, "passphrase-file", "", "Separate local passphrase for encrypted staging")
	return cmd
}
