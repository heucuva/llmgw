package cmd

import (
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"maps"
	"os"
	"path/filepath"

	"github.com/heucuva/llmgw/internal/apikey"
	"github.com/heucuva/llmgw/internal/gateway"
	"github.com/spf13/cobra"
)

func unpackCore(data []byte) (gateway.Config, map[string][]byte, error) {
	var config gateway.Config
	if len(data) < 1+4*len(coreSlots) || len(data) > 1+4*len(coreSlots)+maxCoreBytes || data[0] > 1 {
		return config, nil, errCoreArchive
	}

	format := restoredProfile
	if data[0] == 1 {
		format = "config.yaml"
	}

	data = data[1:]
	files := make(map[string][]byte)
	for _, name := range coreSlots {
		if len(data) < 4 {
			return config, nil, errCoreArchive
		}

		size := binary.LittleEndian.Uint32(data)
		data = data[4:]
		if size > uint32(len(data)) {
			return config, nil, errCoreArchive
		}

		if size != 0 {
			files[name] = data[:size:size]
			data = data[size:]
		}
	}

	if len(data) != 0 || len(files["profile"]) == 0 || len(files["profile"]) > defaultProfileBytes {
		return config, nil, errCoreArchive
	}

	config, err := gateway.DecodeForSetup(format, files["profile"])
	if err != nil || config.Validate() != nil {
		return config, nil, errCoreArchive
	}

	encoded, err := config.ProfileJSON()
	clear(encoded)
	if err != nil || len(encoded) > defaultProfileBytes {
		return config, nil, errors.New("cannot represent the recovered profile as JSON within 4 MiB")
	}

	paths := corePaths(config, config.AssistantVault != nil || files["listener_owners"] != nil)
	if len(files) != len(paths.files)+1 {
		return config, nil, errCoreArchive
	}

	for name := range paths.files {
		if !checkCoreFile(name, files[name]) {
			return config, nil, errCoreArchive
		}
	}

	return config, files, nil
}

func relocateCore(config gateway.Config, directory string, owners bool) (recoveryPaths, []byte, error) {
	move := func(name string, vault *apikey.Config) {
		if vault != nil {
			vault.Vault = filepath.Join(directory, name+".vault")
			if vault.UnlockFile != "" {
				vault.UnlockFile = filepath.Join(directory, name+".unlock")
			}
		}
	}
	move("listener", config.APIKeys)
	move("assistant", config.AssistantVault)
	move("provider", config.ProviderVault)
	if admin := config.Admin; admin != nil {
		move("admin", admin.Vault)
		if admin.PublicKey != "" {
			admin.PublicKey = filepath.Join(directory, "admin-public.pem")
		}

		if admin.PasskeysFile != "" {
			admin.PasskeysFile = filepath.Join(directory, "admin-passkeys.json")
		}

		if admin.ConsoleSettingsFile != "" {
			admin.ConsoleSettingsFile = filepath.Join(directory, "admin-console.json")
		}
	}

	path := filepath.Join(directory, restoredProfile)
	data, err := config.ProfileJSON()
	if err != nil || len(data) > defaultProfileBytes {
		clear(data)
		return recoveryPaths{}, nil, errCoreArchive
	}

	restored, err := gateway.DecodeForSetup(path, data)
	if err != nil || restored.ValidateProfile(path) != nil || restored.CheckArchivePath(path) != nil {
		clear(data)
		return recoveryPaths{}, nil, errCoreArchive
	}

	paths := corePaths(restored, owners)
	expected := corePaths(config, owners)
	if !maps.Equal(paths.files, expected.files) || !maps.Equal(paths.external, expected.external) {
		clear(data)
		return recoveryPaths{}, nil, errCoreArchive
	}

	return paths, data, nil
}

func publishCore(directory string, paths recoveryPaths, files map[string][]byte, profile []byte) (err error) {
	if os.Mkdir(directory, 0700) != nil {
		return errCoreTarget
	}

	var written []string
	defer func() {
		if err == nil {
			return
		}

		for _, path := range written {
			if os.Remove(path) != nil {
				err = errors.New("restore failed; check the new directory for incomplete files")
			}
		}

		if os.Remove(directory) != nil {
			err = errors.New("restore failed; check the new directory for incomplete files")
		}
	}()

	// Publish the profile last, after every dependency has verified.
	for name, path := range paths.files {
		if err := writeCoreFile(path, files[name]); err != nil {
			return err
		}

		written = append(written, path)
	}

	return writeCoreFile(filepath.Join(directory, restoredProfile), profile)
}

func restoreCore(cmd *cobra.Command, archive, directory, secretFile, revision string) (coreReport, error) {
	var report coreReport
	source, err := recoveryLocation(archive)
	if err != nil || recoveryFile(source) != recoveryPresent {
		return report, errCoreArchive
	}

	target, err := recoveryDestination(directory)
	if err != nil {
		return report, err
	}

	sealed, err := gateway.ReadLocalFile(source, maxArchiveBytes)
	if err != nil {
		return report, errCoreArchive
	}

	secret, err := archivePassphrase(cmd, secretFile, false)
	if err != nil {
		return report, err
	}

	defer clear(secret)
	plain, err := apikey.OpenRecovery(sealed, secret)
	if err != nil {
		return report, errCoreArchive
	}

	defer clear(plain)
	config, files, err := unpackCore(plain)
	if err != nil {
		return report, err
	}

	paths, profile, err := relocateCore(config, target, files["listener_owners"] != nil)
	if err != nil {
		return report, err
	}

	defer clear(profile)
	report = paths.report()
	hash := sha256.New()
	hash.Write(sealed)
	hash.Write([]byte(target))
	hash.Write([]byte{0})
	hash.Write(profile)
	report.Revision = hex.EncodeToString(hash.Sum(nil))
	if !cmd.Flags().Changed("apply") {
		return report, nil
	}

	if revision != report.Revision {
		return report, errors.New("restore preview changed; preview the archive and destination again")
	}

	if err := publishCore(target, paths, files, profile); err != nil {
		return report, err
	}

	report.Applied = true
	return report, nil
}

func recoveryRestoreCommand() *cobra.Command {
	var secretFile, revision string
	restore := &cobra.Command{
		Use:   "restore ARCHIVE NEW-DIRECTORY",
		Short: "Preview a core archive or restore it into a new local directory",
		Long: "Authenticate and preview the core files without writing. Apply only a reviewed revision to a new directory.\n" +
			"Keep unlock material separate. Review external resources before starting the restored profile.",
		Args:              cobra.ExactArgs(2),
		PersistentPreRunE: offlineInspection,
		RunE: func(cmd *cobra.Command, args []string) error {
			report, err := restoreCore(cmd, args[0], args[1], secretFile, revision)
			if err != nil {
				return err
			}

			return json.NewEncoder(cmd.OutOrStdout()).Encode(report)
		},
	}
	restore.Flags().StringVar(&secretFile, "passphrase-file", "", "Separate local archive passphrase file instead of a hidden prompt")
	restore.Flags().StringVar(&revision, "apply", "", "Restore only this exact preview revision")
	restore.SetFlagErrorFunc(func(*cobra.Command, error) error { return errors.New("invalid recovery restore flags") })
	return restore
}
