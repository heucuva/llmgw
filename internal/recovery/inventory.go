package recovery

import (
	"errors"
	"os"
	"path/filepath"
	"strings"

	"github.com/heucuva/llmgw/internal/adminauth"
	"github.com/heucuva/llmgw/internal/apikey"
	"github.com/heucuva/llmgw/internal/gateway"
)

const (
	defaultProfileBytes = 4 << 20
	recoveryPresent     = "present"
	recoveryMissing     = "missing"
	recoveryUnavailable = "unavailable"
	recoveryExternal    = "external"
)

type Inventory struct {
	Components map[string]string `json:"components"`
	Present    int               `json:"present"`
	External   int               `json:"external"`
	Gaps       int               `json:"gaps"`
}

func (report *Inventory) record(component, status string) {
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

func File(path string) string {
	return Path(path, false)
}

func Path(path string, directory bool) string {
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

func OfflineProfile(path string, limit int64) (gateway.Config, string) {
	if path == "" || strings.HasPrefix(filepath.ToSlash(path), "//") {
		return gateway.Config{}, recoveryUnavailable
	}

	absolute, err := filepath.Abs(path)
	if err != nil {
		return gateway.Config{}, recoveryUnavailable
	}

	if status := File(absolute); status != recoveryPresent {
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

func Inspect(path string, limit int64) Inventory {
	report := Inventory{Components: make(map[string]string)}
	config, status := OfflineProfile(path, limit)
	if status == recoveryPresent && config.CheckArchivePath(path) != nil {
		status = "invalid"
	}

	report.record("profile", status)
	if status != recoveryPresent {
		return report
	}

	paths := CorePaths(config, HasOwnerRecords(config))
	for name, file := range paths.Files {
		report.record(name, File(file))
	}

	for name, file := range paths.External {
		status := recoveryExternal
		if file != "" {
			status = File(file)
		}

		report.record(name, status)
	}

	return report
}

func HasOwnerRecords(config gateway.Config) bool {
	return config.APIKeys != nil && (config.AssistantVault != nil || File(config.APIKeys.OwnerPath()) != recoveryMissing)
}

func CorePaths(config gateway.Config, owners bool) Paths {
	paths := Paths{Files: make(map[string]string), External: make(map[string]string)}
	vault := func(name string, store *apikey.Config) {
		if store == nil {
			return
		}

		paths.Files[name+"_vault"] = store.Vault
		paths.Locks = append(paths.Locks, store.Vault+".lock")
		if store.UnlockFile != "" {
			paths.External[name+"_unlock_file"] = store.UnlockFile
		} else {
			paths.External[name+"_passphrase"] = ""
		}
	}
	vault("listener", config.APIKeys)
	vault("provider", config.ProviderVault)
	vault("assistant", config.AssistantVault)
	if config.Operations != nil {
		ledger := config.Operations.Vault
		vault("operations", &ledger)
		paths.Files["operations_state"] = ledger.AssistantStatePath()
		paths.Locks = append(paths.Locks, ledger.AssistantLockPath())
	}
	if config.APIKeys != nil && owners {
		paths.Files["listener_owners"] = config.APIKeys.OwnerPath()
	}

	if config.ProviderVault != nil {
		paths.Locks = append(paths.Locks, config.ProviderVault.OAuthLockPath())
	}

	if config.AssistantVault != nil {
		paths.Files["assistant_state"] = config.AssistantVault.AssistantStatePath()
		paths.Locks = append(paths.Locks, config.AssistantVault.AssistantLockPath())
	}

	if admin := config.Admin; admin != nil {
		vault("admin", admin.Vault)
		if admin.Mode == adminauth.RSA {
			paths.Files["admin_public_key"] = admin.PublicKey
			paths.External["admin_private_key"] = ""
		}

		if admin.PasskeysFile != "" {
			paths.Files["admin_passkeys"] = admin.PasskeysFile
			paths.Locks = append(paths.Locks, admin.PasskeysFile+".lock")
		}

		if admin.ConsoleSettingsFile != "" {
			paths.Files["admin_console_settings"] = admin.ConsoleSettingsFile
		}

		if admin.OIDC != nil {
			paths.External["admin_oidc"] = ""
		}
	}

	return paths
}
