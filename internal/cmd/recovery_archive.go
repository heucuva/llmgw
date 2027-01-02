package cmd

import (
	"bytes"
	"encoding/binary"
	"encoding/json"
	"errors"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/gofrs/flock"
	"github.com/heucuva/llmgw/internal/apikey"
	"github.com/heucuva/llmgw/internal/gateway"
	"github.com/heucuva/llmgw/internal/recovery"
	"github.com/spf13/cobra"
)

const (
	maxCoreBytes       = recovery.MaxCoreBytes
	maxArchiveBytes    = maxCoreBytes + 1024
	maxPassphraseBytes = 4096
	restoredProfile    = "config.json"
)

var (
	errCoreFiles   = errors.New("missing, unsafe or invalid core files; check recovery inventory")
	errCoreSize    = errors.New("core files exceed 64 MiB or the profile exceeds 4 MiB")
	errCoreArchive = recovery.ErrArchive
	errCoreTarget  = errors.New("choose a new local destination in an existing unlinked directory")
)

type coreReport struct {
	Locked     bool     `json:"locked,omitempty"`
	Resources  int      `json:"resources,omitempty"`
	Components []string `json:"components"`
	External   []string `json:"external"`
	Revision   string   `json:"revision,omitempty"`
	Applied    bool     `json:"applied"`
}

func (paths recoveryPaths) report() coreReport {
	return coreReport{
		Components: append([]string{"profile"}, slices.Sorted(maps.Keys(paths.files))...),
		External:   append([]string{}, slices.Sorted(maps.Keys(paths.external))...),
	}
}

func recoveryLocation(path string) (string, error) {
	if path == "" || strings.HasPrefix(filepath.ToSlash(path), "//") {
		return "", errCoreTarget
	}

	absolute, err := filepath.Abs(path)
	if err != nil || gateway.ValidateLocalPath(absolute) != nil || !filepath.IsLocal(filepath.Base(absolute)) ||
		strings.Contains(filepath.Base(absolute), ":") || recoveryPath(filepath.Dir(absolute), true) != recoveryPresent {
		return "", errCoreTarget
	}

	return absolute, nil
}

func recoveryDestination(path string) (string, error) {
	absolute, err := recoveryLocation(path)
	if err != nil {
		return "", err
	}

	if _, err := os.Lstat(absolute); !errors.Is(err, os.ErrNotExist) {
		return "", errCoreTarget
	}

	return absolute, nil
}

func archivePassphrase(cmd *cobra.Command, path string, create bool) ([]byte, error) {
	if !cmd.Flags().Changed("passphrase-file") {
		return promptPassphrase(cmd, create, "archive")
	}

	absolute, err := recoveryLocation(path)
	if err != nil || recoveryFile(absolute) != recoveryPresent {
		return nil, errors.New("expected a local archive passphrase file")
	}

	data, err := gateway.ReadLocalFile(absolute, maxPassphraseBytes)
	if err != nil {
		return nil, errors.New("cannot read archive passphrase file")
	}

	secret := bytes.TrimSuffix(bytes.TrimSuffix(data, []byte("\n")), []byte("\r"))
	if len(secret) == 0 || bytes.ContainsAny(secret, "\r\n\x00") {
		clear(data)
		return nil, errors.New("expected one nonempty archive passphrase line")
	}

	return secret, nil
}

func lockCoreFiles(paths recoveryPaths, run func() error) error {
	for _, name := range paths.locks {
		if _, err := recoveryLocation(name); err != nil {
			return errCoreFiles
		}

		info, err := os.Lstat(name)
		if err == nil && !info.Mode().IsRegular() || err != nil && !errors.Is(err, os.ErrNotExist) {
			return errCoreFiles
		}

		lock := flock.New(name)
		defer lock.Close()
		if ok, err := lock.TryLock(); err != nil || !ok {
			return errors.New("core files busy; stop the gateway and other writers before backup")
		}
	}

	return run()
}

func checkCoreSources(paths recoveryPaths, profile, secretFile, adminKey string) error {
	var seen []os.FileInfo
	check := func(path string) bool {
		if recoveryFile(path) != recoveryPresent {
			return false
		}

		info, err := os.Lstat(path)
		if err != nil || slices.ContainsFunc(seen, func(other os.FileInfo) bool { return os.SameFile(info, other) }) {
			return false
		}

		seen = append(seen, info)
		return true
	}
	for _, path := range []string{profile, secretFile, adminKey} {
		if path != "" {
			absolute, err := recoveryLocation(path)
			if err != nil || !check(absolute) {
				return errCoreFiles
			}
		}
	}

	for _, path := range paths.external {
		if path != "" && !check(path) {
			return errCoreFiles
		}
	}

	for _, path := range paths.files {
		if !check(path) {
			return errCoreFiles
		}
	}

	return nil
}

func collectCore(profile string, original []byte, paths recoveryPaths) ([]byte, error) {
	files := map[string][]byte{"profile": original}
	defer func() {
		for name, data := range files {
			if name != "profile" {
				clear(data)
			}
		}
	}()
	total := len(original)
	for name, path := range paths.files {
		info, err := os.Lstat(path)
		if err != nil || !info.Mode().IsRegular() || info.Size() == 0 {
			return nil, errCoreFiles
		}

		if info.Size() > int64(maxCoreBytes-total) {
			return nil, errCoreSize
		}

		data, err := gateway.ReadLocalFile(path, info.Size())
		files[name] = data
		if err != nil || int64(len(data)) != info.Size() || !recovery.CheckCoreFile(name, data) {
			return nil, errCoreFiles
		}

		total += len(data)
	}

	// The profile and console settings have no shared writer lock.
	for name, data := range files {
		path := paths.files[name]
		if name == "profile" {
			path = profile
		}

		current, err := gateway.ReadLocalFile(path, int64(len(data)))
		unchanged := err == nil && bytes.Equal(data, current)
		clear(current)
		if !unchanged {
			return nil, errors.New("core files changed during backup")
		}
	}

	payload := make([]byte, 1, 1+4*len(recovery.Slots(3))+total)
	switch strings.ToLower(filepath.Ext(profile)) {
	case ".yaml", ".yml":
		payload[0] = 1
	}

	if files["operations_vault"] != nil {
		payload[0] += 2
	}
	for _, name := range recovery.Slots(payload[0]) {
		payload = binary.LittleEndian.AppendUint32(payload, uint32(len(files[name])))
		payload = append(payload, files[name]...)
	}

	return payload, nil
}

func backupCore(cmd *cobra.Command, profile, archive, secretFile string) (coreReport, error) {
	var report coreReport
	source, err := recoveryLocation(profile)
	if err != nil || recoveryFile(source) != recoveryPresent {
		return report, errCoreFiles
	}

	target, err := recoveryDestination(archive)
	if err != nil {
		return report, err
	}

	data, err := gateway.ReadLocalFile(source, defaultProfileBytes)
	if err != nil {
		return report, errCoreFiles
	}

	defer clear(data)
	config, err := gateway.DecodeForSetup(source, data)
	if err != nil || config.ValidateProfile(source) != nil || config.CheckArchivePath(source) != nil || config.CheckArchivePath(target) != nil {
		return report, errCoreFiles
	}

	paths := corePaths(config, hasOwnerRecords(config))
	adminKey, _ := cmd.Flags().GetString("admin-key-file")
	if err := checkCoreSources(paths, source, secretFile, adminKey); err != nil {
		return report, err
	}

	authorization := config
	if config.Admin != nil {
		local := *config.Admin
		local.CLIBrowser = false
		authorization.Admin = &local
	}

	if err := authorizeAdmin(cmd, authorization); err != nil {
		return report, errors.New("local administrator authorization failed")
	}

	secret, err := archivePassphrase(cmd, secretFile, true)
	if err != nil {
		return report, err
	}

	defer clear(secret)
	whole, _ := cmd.Flags().GetBool("instance")
	roots := make(map[string]string)
	for _, kind := range []string{"workspace", "history", "artifact"} {
		if cmd.Flags().Changed(kind) {
			if !whole {
				return report, errors.New("external roots require --instance")
			}
			roots[kind], err = cmd.Flags().GetString(kind)
			if err != nil || roots[kind] == "" {
				return report, errCoreFiles
			}
		}
	}
	report = paths.report()
	report.Locked = whole
	var plain []byte
	err = lockCoreFiles(paths, func() error {
		if _, owners := paths.files["listener_owners"]; owners != hasOwnerRecords(config) {
			return errors.New("ownership inventory changed during backup")
		}

		var err error
		plain, err = collectCore(source, data, paths)
		if err == nil && whole {
			defer clear(plain)
			excluded := []string{source, target, secretFile, adminKey}
			if config.Sessions != nil && config.Sessions.Control != nil {
				excluded = append(excluded, config.Sessions.Control.PrivateKey)
			}
			excluded = append(excluded, slices.Collect(maps.Values(paths.external))...)
			excluded = append(excluded, slices.Collect(maps.Values(paths.files))...)
			plain, report.Resources, err = recovery.Pack(plain, roots, excluded, singleDeviceFile)
		}
		return err
	})
	if err != nil {
		return report, err
	}

	defer clear(plain)
	// Check the restore representation before publishing a backup. Expanding
	// YAML defaults or templates can produce a larger JSON profile.
	instance, _, err := recovery.Unpack(plain)
	if err != nil {
		return report, err
	}
	if _, _, err := recovery.UnpackCore(instance.Core); err != nil {
		return report, err
	}

	sealed, err := apikey.SealRecovery(plain, secret)
	if err != nil {
		return report, err
	}

	check, err := apikey.OpenRecovery(sealed, secret)
	verified := err == nil && bytes.Equal(check, plain)
	clear(check)
	if !verified {
		return report, errCoreArchive
	}

	if err := writeCoreFile(target, sealed); err != nil {
		return report, err
	}

	return report, nil
}

func writeCoreFile(path string, data []byte) error {
	if err := apikey.WriteRecoveryFile(path, data); err != nil {
		return errors.New("cannot create new recovery file")
	}

	stored, err := gateway.ReadLocalFile(path, int64(len(data)))
	defer clear(stored)
	if err != nil || !bytes.Equal(stored, data) {
		if os.Remove(path) != nil {
			return errors.New("recovery file failed verification and could not be removed")
		}

		return errors.New("recovery file failed verification")
	}

	return nil
}

func recoveryBackupCommand() *cobra.Command {
	var secretFile string
	backup := &cobra.Command{
		Use:   "backup PROFILE ARCHIVE",
		Short: "Create an encrypted core archive from a stopped local instance",
		Long: "Stop the gateway and other writers first. Use local admin authorization and a separate archive passphrase.\n" +
			"Configured unlock files must exist but are never included. Preserve them separately. Maximum combined input: 64 MiB.",
		Args: cobra.ExactArgs(2),
		PersistentPreRunE: func(cmd *cobra.Command, _ []string) error {
			for _, name := range []string{"config", "admin-browser", "provider-passphrase", "assistant-passphrase"} {
				if cmd.Flags().Changed(name) {
					return errors.New("unsupported global flag for offline backup")
				}
			}

			return nil
		},
		RunE: func(cmd *cobra.Command, args []string) error {
			report, err := backupCore(cmd, args[0], args[1], secretFile)
			if err != nil {
				return err
			}

			return json.NewEncoder(cmd.OutOrStdout()).Encode(report)
		},
	}
	backup.Flags().StringVar(&secretFile, "passphrase-file", "", "Separate local archive passphrase file instead of a hidden prompt")
	backup.Flags().Bool("instance", false, "Create a locked whole-instance snapshot")
	for _, kind := range []string{"workspace", "history", "artifact"} {
		backup.Flags().String(kind, "", "Explicit absolute "+kind+" root for --instance (no links or secrets)")
	}
	backup.SetFlagErrorFunc(func(*cobra.Command, error) error { return errors.New("invalid recovery backup flags") })
	return backup
}
