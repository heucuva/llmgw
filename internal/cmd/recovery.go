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
	return recoveryPath(path, false)
}

func recoveryPath(path string, directory bool) string {
	if gateway.ValidateLocalPath(path) != nil {
		return recoveryUnavailable
	}

	path = filepath.Clean(path)
	root := filepath.VolumeName(path) + string(filepath.Separator)
	if directory && path == root {
		return recoveryPresent
	}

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

		if current == path && (directory && info.IsDir() || !directory && info.Mode().IsRegular() && info.Size() > 0) {
			return recoveryPresent
		}

		if !info.IsDir() {
			return recoveryUnavailable
		}
	}

	return recoveryUnavailable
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

	paths := corePaths(config, hasOwnerRecords(config))
	for name, file := range paths.files {
		report.record(name, recoveryFile(file))
	}

	for name, file := range paths.external {
		status := recoveryExternal
		if file != "" {
			status = recoveryFile(file)
		}

		report.record(name, status)
	}

	return report
}

type recoveryPaths struct {
	files    map[string]string
	external map[string]string
	locks    []string
}

func hasOwnerRecords(config gateway.Config) bool {
	return config.APIKeys != nil && (config.AssistantVault != nil || recoveryFile(config.APIKeys.OwnerPath()) != recoveryMissing)
}

func corePaths(config gateway.Config, owners bool) recoveryPaths {
	paths := recoveryPaths{files: make(map[string]string), external: make(map[string]string)}
	vault := func(name string, store *apikey.Config) {
		if store == nil {
			return
		}

		paths.files[name+"_vault"] = store.Vault
		paths.locks = append(paths.locks, store.Vault+".lock")
		if store.UnlockFile != "" {
			paths.external[name+"_unlock_file"] = store.UnlockFile
		} else {
			paths.external[name+"_passphrase"] = ""
		}
	}
	vault("listener", config.APIKeys)
	vault("provider", config.ProviderVault)
	vault("assistant", config.AssistantVault)
	if config.APIKeys != nil && owners {
		paths.files["listener_owners"] = config.APIKeys.OwnerPath()
	}

	if config.ProviderVault != nil {
		paths.locks = append(paths.locks, config.ProviderVault.OAuthLockPath())
	}

	if config.AssistantVault != nil {
		paths.files["assistant_state"] = config.AssistantVault.AssistantStatePath()
		paths.locks = append(paths.locks, config.AssistantVault.AssistantLockPath())
	}

	if admin := config.Admin; admin != nil {
		vault("admin", admin.Vault)
		if admin.Mode == adminauth.RSA {
			paths.files["admin_public_key"] = admin.PublicKey
			paths.external["admin_private_key"] = ""
		}

		if admin.PasskeysFile != "" {
			paths.files["admin_passkeys"] = admin.PasskeysFile
			paths.locks = append(paths.locks, admin.PasskeysFile+".lock")
		}

		if admin.ConsoleSettingsFile != "" {
			paths.files["admin_console_settings"] = admin.ConsoleSettingsFile
		}

		if admin.OIDC != nil {
			paths.external["admin_oidc"] = ""
		}
	}

	return paths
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
	recovery := &cobra.Command{Use: "recovery", Short: "Inspect, back up and restore core gateway files offline"}
	recovery.AddCommand(inventory, recoveryBackupCommand(), recoveryRestoreCommand())
	return recovery
}
