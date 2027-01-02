package cmd

import (
	"encoding/json"
	"fmt"
	"path/filepath"

	"github.com/heucuva/llmgw/internal/gateway"
	"github.com/spf13/cobra"
)

func offlineInspection(cmd *cobra.Command, _ []string) error {
	for _, name := range []string{"config", "admin-key-file", "admin-browser", "admin-passphrase", "provider-passphrase", "assistant-passphrase"} {
		if cmd.Flags().Changed(name) {
			return fmt.Errorf("--%s cannot be used with offline inspection", name)
		}
	}

	return nil
}

func extensionsCommand() *cobra.Command {
	const (
		manifestBytes = 64 << 10
		moduleBytes   = 8 << 20
		memoryBytes   = 64 << 20
	)

	var options gateway.ExtensionInspection
	inspect := &cobra.Command{
		Use:   "inspect MANIFEST MODULE --sha256 DIGEST",
		Short: "Verify a pinned local manifest and WASI module without running or installing it",
		Long: "Check an independently pinned llmgw.extension.v1 JSON manifest and its local WASI text filter.\n" +
			"Print a registration preview with no users. Profile, administration and vault flags are not accepted.",
		Args:              cobra.ExactArgs(2),
		PersistentPreRunE: offlineInspection,
		RunE: func(cmd *cobra.Command, args []string) error {
			var err error
			options.Manifest, err = filepath.Abs(args[0])
			if err != nil {
				return err
			}

			options.Module, err = filepath.Abs(args[1])
			if err != nil {
				return err
			}

			preview, err := options.Inspect(cmd.Context())
			if err != nil {
				return err
			}

			out := json.NewEncoder(cmd.OutOrStdout())
			out.SetIndent("", "  ")
			return out.Encode(preview)
		},
	}
	flags := inspect.Flags()
	flags.StringVar(&options.SHA256, "sha256", "", "Independently reviewed SHA-256 of the exact manifest file")
	flags.Int64Var(&options.ManifestBytes, "manifest-bytes", manifestBytes, "Maximum manifest size in bytes")
	flags.Int64Var(&options.ModuleBytes, "module-bytes", moduleBytes, "Maximum module size in bytes")
	flags.Int64Var(&options.MemoryBytes, "memory-bytes", memoryBytes, "Guest linear memory limit in bytes for compatibility checks")
	inspect.MarkFlagRequired("sha256")
	extensions := &cobra.Command{Use: "extensions", Short: "Inspect, package and manage native llmgw extensions"}
	extensions.AddCommand(inspect, extensionControl(), extensionPack(), extensionScaffold(), hubCommand())
	return extensions
}
