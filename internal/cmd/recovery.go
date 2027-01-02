package cmd

import (
	"encoding/json"
	"errors"

	"github.com/heucuva/llmgw/internal/gateway"
	"github.com/heucuva/llmgw/internal/recovery"
	"github.com/spf13/cobra"
)

const (
	defaultProfileBytes = 4 << 20
	recoveryPresent     = "present"
)

type recoveryInventory = recovery.Inventory

var (
	recoveryFile     = recovery.File
	recoveryPath     = recovery.Path
	offlineProfile   = recovery.OfflineProfile
	inventoryProfile = recovery.Inspect
	hasOwnerRecords  = recovery.HasOwnerRecords
)

type recoveryPaths struct {
	files, external map[string]string
	locks           []string
}

func corePaths(config gateway.Config, owners bool) recoveryPaths {
	p := recovery.CorePaths(config, owners)
	return recoveryPaths{p.Files, p.External, p.Locks}
}

func recoveryCommand() *cobra.Command {
	var limit int64
	inventory := &cobra.Command{
		Use: "inventory PROFILE", Short: "Report local recovery file presence without unlocking or copying data",
		Long: "Read one explicit local JSON or YAML profile. Global flags are not accepted.\n" +
			"Print redacted JSON and exit nonzero for gaps. Presence does not verify recoverability.",
		Args: cobra.ExactArgs(1), PersistentPreRunE: offlineInspection,
		RunE: func(cmd *cobra.Command, args []string) error {
			report := inventoryProfile(args[0], limit)
			if err := json.NewEncoder(cmd.OutOrStdout()).Encode(report); err != nil {
				return errors.New("cannot write recovery inventory")
			}
			if report.Gaps != 0 {
				return errors.New("recovery inventory has gaps")
			}
			return nil
		},
	}
	inventory.Flags().Int64Var(&limit, "profile-bytes", defaultProfileBytes, "Maximum local profile size in bytes")
	inventory.SetFlagErrorFunc(func(*cobra.Command, error) error { return errors.New("invalid recovery inventory flags") })
	cmd := &cobra.Command{Use: "recovery", Short: "Inspect, back up and restore gateway files offline"}
	cmd.AddCommand(inventory, recoveryBackupCommand(), recoveryRestoreCommand())
	instanceCommands(cmd)
	return cmd
}
