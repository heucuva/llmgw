package cmd

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"maps"
	"path/filepath"
	"slices"

	"github.com/heucuva/llmgw/internal/gateway"
	"github.com/heucuva/llmgw/internal/recovery"
	"github.com/spf13/cobra"
)

func reviewInstance(cmd *cobra.Command, dir, revision string) (coreReport, error) {
	var report coreReport
	directory, err := filepath.Abs(dir)
	if err != nil || recoveryPath(directory, true) != recoveryPresent {
		return report, errCoreTarget
	}
	path, err := recoveryDestination(filepath.Join(directory, restoredProfile))
	if err != nil {
		return report, err
	}
	raw, err := gateway.ReadLocalFile(filepath.Join(directory, "profile.locked"), defaultProfileBytes+64)
	if err != nil {
		return report, errCoreFiles
	}
	defer clear(raw)
	data, ok := bytes.CutPrefix(raw, []byte("llmgw/locked/v2\n"))
	if !ok {
		return report, errCoreArchive
	}
	cfg, err := gateway.DecodeForSetup(path, data)
	if err != nil || cfg.ValidateProfile(path) != nil {
		return report, errCoreFiles
	}
	paths, relocated, err := relocateCore(cfg, directory, hasOwnerRecords(cfg))
	if err != nil || !bytes.Equal(data, relocated) {
		return report, errCoreFiles
	}
	defer clear(relocated)
	local := cfg.RecoveryProfile()
	if err := local.ValidateProfile(path); err != nil {
		return report, errors.New("cannot prepare isolated recovery profile")
	}

	profile, err := local.ProfileJSON()
	if err != nil || len(profile) > defaultProfileBytes {
		return report, errCoreFiles
	}
	defer clear(profile)

	hash := sha256.New()
	hash.Write(raw)
	hash.Write(profile)
	hash.Write([]byte(directory))
	for _, name := range slices.Sorted(maps.Keys(paths.files)) {
		file := paths.files[name]
		if recoveryFile(file) != recoveryPresent {
			return report, errCoreFiles
		}
		contents, err := gateway.ReadLocalFile(file, maxCoreBytes)
		if err != nil {
			return report, errCoreFiles
		}
		sum := sha256.Sum256(contents)
		clear(contents)
		hash.Write(sum[:])
	}
	report = paths.report()
	report.Locked = true
	report.Revision = hex.EncodeToString(hash.Sum(nil))
	if revision == "" {
		return report, nil
	}
	if revision != report.Revision {
		return report, errors.New("review the current locked profile first")
	}
	if cfg.Admin != nil {
		cfg.Admin.CLIBrowser = false
	}
	if err := authorizeAdmin(cmd, cfg); err != nil {
		return report, errors.New("local administrator authorization failed")
	}
	if cfg.APIKeys != nil {
		if _, err := openVault(cmd, cfg.APIKeys); err != nil {
			return report, errors.New("listener vault unlock failed")
		}
	}
	if cfg.ProviderVault != nil {
		if _, err := openProviderVault(cmd, cfg.ProviderVault, false); err != nil {
			return report, errors.New("provider vault unlock failed")
		}
	}
	if cfg.Operations != nil {
		if _, err := cfg.Operations.Open(cfg.BillingCurrency()); err != nil {
			return report, errors.New("operations ledger unlock or validation failed")
		}
	}
	if cfg.AssistantVault != nil {
		if cfg.Sessions == nil {
			return report, errors.New("restore the original session policy before releasing the assistant vault")
		}
		store, err := openAssistantVault(cmd, cfg.AssistantVault, false)
		if err != nil {
			return report, errors.New("assistant vault unlock failed")
		}
		lease, err := store.LockSessions()
		if err != nil {
			return report, err
		}
		defer lease.Close()
		if err := cfg.Sessions.Quarantine(store); err != nil {
			return report, err
		}
	}
	if err := writeCoreFile(path, profile); err != nil {
		return report, err
	}
	report.Applied, report.Locked = true, false
	return report, nil
}

func instanceCommands(parent *cobra.Command) {
	var apply, secret string
	var keep int
	review := &cobra.Command{Use: "release DIRECTORY", Short: "Review a locked restore, then unlock and quarantine recovered actions", Args: cobra.ExactArgs(1), PersistentPreRunE: func(cmd *cobra.Command, _ []string) error {
		if cmd.Flags().Changed("config") || cmd.Flags().Changed("admin-browser") {
			return errors.New("release uses the isolated profile and offline approval only")
		}
		return nil
	}, RunE: func(cmd *cobra.Command, args []string) error {
		report, err := reviewInstance(cmd, args[0], apply)
		if err != nil {
			return err
		}
		return json.NewEncoder(cmd.OutOrStdout()).Encode(report)
	}}
	review.Flags().StringVar(&apply, "apply", "", "Locked profile review revision")
	review.Flags().Bool("passphrase", false, "Prompt for listener passphrase")
	parent.AddCommand(review)
	for _, spec := range []struct {
		use, help string
		count     int
	}{
		{"copy SOURCE DESTINATION", "Copy an authenticated instance archive to or from a mounted directory or HTTPS object", 2},
		{"prune DIRECTORY", "Preview or apply retention for authenticated managed copies", 1},
	} {
		cmd := &cobra.Command{Use: spec.use, Short: spec.help, Args: cobra.ExactArgs(spec.count), PersistentPreRunE: offlineInspection, RunE: func(cmd *cobra.Command, args []string) error {
			pass, err := archivePassphrase(cmd, secret, false)
			if err != nil {
				return err
			}
			defer clear(pass)
			out := json.NewEncoder(cmd.OutOrStdout())
			if len(args) == 1 {
				result, err := recovery.Prune(args[0], keep, pass, apply)
				if err != nil {
					return err
				}
				return out.Encode(result)
			}
			id, err := recovery.Copy(cmd.Context(), args[0], args[1], pass, nil)
			if err != nil {
				return err
			}
			return out.Encode(map[string]string{"sha256": id})
		}}
		cmd.Flags().StringVar(&secret, "passphrase-file", "", "Independent archive passphrase file")
		if spec.count == 1 {
			cmd.Flags().StringVar(&apply, "apply", "", "Exact retention review revision")
			cmd.Flags().IntVar(&keep, "keep", 0, "Number of newest verified copies to preserve")
		}
		parent.AddCommand(cmd)
	}
}
