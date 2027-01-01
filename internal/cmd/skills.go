package cmd

import (
	"encoding/json"
	"errors"
	"path/filepath"

	"github.com/heucuva/llmgw/internal/gateway"
	"github.com/spf13/cobra"
)

func skillsCommand() *cobra.Command {
	const skillBytes = 256 << 10
	var checksum string
	var limit int64
	inspect := &cobra.Command{
		Use:               "inspect PATH/TO/SKILL.md",
		Short:             "Check one local skill and report its metadata without loading referenced files",
		Long:              "Print a JSON report without executing, activating or installing the skill. Tool and environment requirements remain unchecked. Profile, administration and vault flags are not accepted.",
		Args:              cobra.ExactArgs(1),
		PersistentPreRunE: offlineInspection,
		RunE: func(cmd *cobra.Command, args []string) error {
			if cmd.Flags().Changed("sha256") && checksum == "" {
				return errors.New("expected a nonempty --sha256 digest")
			}

			path, err := filepath.Abs(args[0])
			if err != nil {
				return err
			}

			report, err := gateway.InspectSkill(path, checksum, limit)
			if err != nil {
				return err
			}

			out := json.NewEncoder(cmd.OutOrStdout())
			out.SetIndent("", "  ")
			return out.Encode(report)
		},
	}
	inspect.Flags().StringVar(&checksum, "sha256", "", "Check this reviewed SHA-256 before parsing the file")
	inspect.Flags().Int64Var(&limit, "skill-bytes", skillBytes, "Maximum SKILL.md size in bytes")
	skills := &cobra.Command{Use: "skills", Short: "Inspect Agent Skills offline"}
	skills.AddCommand(inspect)
	return skills
}
