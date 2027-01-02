package cmd

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"sync"

	"github.com/heucuva/llmgw/internal/service"
	"github.com/spf13/cobra"
)

func serviceCheck(profile string) error {
	config, status := offlineProfile(profile, defaultProfileBytes)
	inventory := inventoryProfile(profile, defaultProfileBytes)
	// A fresh assistant may not have accepted its first owner yet. Backups
	// still require the owner file; a missing vault or state always blocks start.
	if inventory.Components["listener_owners"] == "missing" {
		inventory.Gaps--
	}
	if status != recoveryPresent || inventory.Gaps != 0 {
		return errors.New("invalid service profile or missing dependency; run recovery inventory")
	}
	if config.APIKeys != nil && config.APIKeys.UnlockFile == "" ||
		config.ProviderVault != nil && config.ProviderVault.UnlockFile == "" ||
		config.Sessions != nil && config.AssistantVault.UnlockFile == "" {
		return errors.New("unattended service requires file unlock for all active vaults")
	}
	return nil
}

func RunProfile(ctx context.Context, profile string, log io.Writer, ready func()) error {
	if err := serviceCheck(profile); err != nil {
		return err
	}
	app := &app{supervised: true}
	if ready != nil {
		app.ready = sync.OnceFunc(ready)
	}
	root := app.root()
	root.SetArgs([]string{"--config", profile, "serve", "--web=false"})
	root.SetErr(log)
	root.SetOut(log)
	return root.ExecuteContext(ctx)
}

func serviceCommand() *cobra.Command {
	return &cobra.Command{Use: "service check|install|start|stop|restart|status|uninstall|run PROFILE", Short: "Manage this explicit profile under the native supervisor", Args: cobra.ExactArgs(2), PersistentPreRunE: offlineInspection,
		RunE: func(cmd *cobra.Command, args []string) error {
			profile, err := filepath.Abs(args[1])
			if err != nil {
				return err
			}
			exe, err := os.Executable()
			if err != nil {
				return err
			}
			spec, err := service.New(exe, profile)
			if err != nil {
				return err
			}
			action := args[0]
			switch action {
			case "install", "check", "start", "restart":
				if err := serviceCheck(profile); err != nil {
					return err
				}
				if action == "check" {
					return json.NewEncoder(cmd.OutOrStdout()).Encode(spec)
				}
			case "stop", "uninstall", "run", "status":
			default:
				return errors.New("invalid service action")
			}
			state, err := spec.Manage(cmd.Context(), action, func(ctx context.Context, ready func()) error {
				return RunProfile(ctx, profile, cmd.ErrOrStderr(), ready)
			})
			if err != nil {
				return err
			}
			return json.NewEncoder(cmd.OutOrStdout()).Encode(map[string]string{"name": spec.Name, "action": action, "state": state})
		}}
}
