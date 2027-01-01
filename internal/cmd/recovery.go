package cmd

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"

	"github.com/heucuva/llmgw/internal/adminauth"
	"github.com/heucuva/llmgw/internal/apikey"
	"github.com/heucuva/llmgw/internal/gateway"
	"github.com/spf13/cobra"
)

const (
	defaultProfileBytes = 4 << 20
	recoveryPresent     = "present"
	recoveryMissing     = "missing"
	recoveryUnavailable = "unavailable"
	recoveryExternal    = "external"
)

type recoveryInventory struct {
	Components map[string]string `json:"components"`
	Present    int               `json:"present"`
	External   int               `json:"external"`
	Gaps       int               `json:"gaps"`
}

func (report *recoveryInventory) record(component, status string) {
	report.Components[component] = status
	switch status {
	case recoveryPresent:
		report.Present++
	case recoveryExternal:
		report.External++
	default:
		report.Gaps++
	}
}

func recoveryFile(path string) string {
	if gateway.ValidateLocalPath(path) != nil {
		return recoveryUnavailable
	}

	path = filepath.Clean(path)
	root := filepath.VolumeName(path) + string(filepath.Separator)
	remaining := strings.TrimPrefix(path, root)
	if !filepath.IsLocal(remaining) {
		return recoveryUnavailable
	}

	current := root
	for part := range strings.SplitSeq(remaining, string(filepath.Separator)) {
		current = filepath.Join(current, part)
		info, err := os.Lstat(current)
		if errors.Is(err, os.ErrNotExist) {
			return recoveryMissing
		}

		if err != nil || info.Mode()&os.ModeSymlink != 0 {
			return recoveryUnavailable
		}

		if current == path && info.Mode().IsRegular() && info.Size() > 0 {
			return recoveryPresent
		}

		if !info.IsDir() {
			return recoveryUnavailable
		}
	}

	return recoveryUnavailable
}

func (report *recoveryInventory) vault(name string, config *apikey.Config) {
	if config == nil {
		return
	}

	report.record(name+"_vault", recoveryFile(config.Vault))
	if config.UnlockFile == "" {
		report.record(name+"_passphrase", recoveryExternal)
		return
	}

	report.record(name+"_unlock_file", recoveryFile(config.UnlockFile))
}

func offlineProfile(path string, limit int64) (gateway.Config, string) {
	if path == "" || strings.HasPrefix(filepath.ToSlash(path), "//") {
		return gateway.Config{}, recoveryUnavailable
	}

	absolute, err := filepath.Abs(path)
	if err != nil {
		return gateway.Config{}, recoveryUnavailable
	}

	if status := recoveryFile(absolute); status != recoveryPresent {
		return gateway.Config{}, status
	}

	data, err := gateway.ReadLocalFile(absolute, limit)
	if err != nil {
		return gateway.Config{}, recoveryUnavailable
	}

	defer clear(data)
	config, err := gateway.DecodeForSetup(absolute, data)
	if err != nil || config.ValidateProfile(absolute) != nil {
		return gateway.Config{}, "invalid"
	}

	return config, recoveryPresent
}

func inventoryProfile(path string, limit int64) recoveryInventory {
	report := recoveryInventory{Components: make(map[string]string)}
	config, status := offlineProfile(path, limit)
	if status == recoveryPresent && config.CheckArchivePath(path) != nil {
		status = "invalid"
	}

	report.record("profile", status)
	if status != recoveryPresent {
		return report
	}

	report.vault("listener", config.APIKeys)
	if config.APIKeys != nil {
		owners := recoveryFile(config.APIKeys.OwnerPath())
		if owners != recoveryMissing || config.AssistantVault != nil {
			report.record("listener_owners", owners)
		}
	}

	report.vault("provider", config.ProviderVault)
	report.vault("assistant", config.AssistantVault)
	if config.AssistantVault != nil {
		report.record("assistant_state", recoveryFile(config.AssistantVault.AssistantStatePath()))
	}

	if admin := config.Admin; admin != nil {
		report.vault("admin", admin.Vault)
		if admin.Mode == adminauth.RSA {
			report.record("admin_public_key", recoveryFile(admin.PublicKey))
			report.record("admin_private_key", recoveryExternal)
		}

		if admin.PasskeysFile != "" {
			report.record("admin_passkeys", recoveryFile(admin.PasskeysFile))
		}

		if admin.ConsoleSettingsFile != "" {
			report.record("admin_console_settings", recoveryFile(admin.ConsoleSettingsFile))
		}

		if admin.OIDC != nil {
			report.record("admin_oidc", recoveryExternal)
		}
	}

	return report
}

func recoveryCommand() *cobra.Command {
	var limit int64
	inventory := &cobra.Command{
		Use:   "inventory PROFILE",
		Short: "Report local recovery file presence without unlocking or copying data",
		Long: "Read one explicit local JSON or YAML profile. Global flags are not accepted.\n" +
			"Print redacted JSON and exit nonzero for gaps. Presence does not verify recoverability.",
		Args:              cobra.ExactArgs(1),
		PersistentPreRunE: offlineInspection,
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
	inventory.SetFlagErrorFunc(func(*cobra.Command, error) error {
		return errors.New("invalid recovery inventory flags")
	})
	recovery := &cobra.Command{Use: "recovery", Short: "Inspect recovery requirements offline"}
	recovery.AddCommand(inventory)
	return recovery
}
