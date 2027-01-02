package cmd

import (
	"encoding/json"
	"errors"

	"github.com/heucuva/llmgw/internal/adminauth"
	"github.com/spf13/cobra"
)

type policyReport struct {
	Checks   map[string]string `json:"checks"`
	Passed   int               `json:"passed"`
	Warnings int               `json:"warnings"`
	Skipped  int               `json:"skipped"`
	Errors   int               `json:"errors"`
}

func checkPolicies(path string, limit int64) policyReport {
	config, status := offlineProfile(path, limit)
	if status != recoveryPresent {
		return policyReport{Checks: map[string]string{"profile": status}, Errors: 1}
	}

	report := policyReport{Checks: map[string]string{"profile": "pass"}, Passed: 1}
	check := func(name string, applicable, passed bool) {
		switch {
		case !applicable:
			report.Checks[name] = "not_applicable"
			report.Skipped++
		case passed:
			report.Checks[name] = "pass"
			report.Passed++
		default:
			report.Checks[name] = "warning"
			report.Warnings++
		}
	}
	check("listener_authentication", true, config.APIKeys != nil)
	check("listener_scopes", config.APIKeys != nil, config.ListenerAccess != nil)
	var limited, total int
	if config.ListenerAccess != nil {
		limited, total = config.ListenerAccess.InferenceLimitCoverage()
	}

	check("inference_limits", total > 0, limited == total)
	check("persistent_admin", true, config.Admin != nil && config.Admin.WithDefaults().Mode != adminauth.Ephemeral)
	return report
}

func diagnosticsCommand() *cobra.Command {
	var limit int64
	var strict bool
	check := &cobra.Command{
		Use:   "check PROFILE",
		Short: "Check profile validity and access policies offline",
		Long: "Read one explicit local JSON or YAML profile. Global flags are not accepted.\n" +
			"Print redacted JSON without checking stores, contacting providers or changing settings.",
		Args:              cobra.ExactArgs(1),
		PersistentPreRunE: offlineInspection,
		RunE: func(cmd *cobra.Command, args []string) error {
			report := checkPolicies(args[0], limit)
			if err := json.NewEncoder(cmd.OutOrStdout()).Encode(report); err != nil {
				return errors.New("cannot write policy report")
			}

			if report.Errors != 0 {
				return errors.New("profile check failed")
			}

			if strict && report.Warnings != 0 {
				return errors.New("policy check has warnings")
			}

			return nil
		},
	}
	check.Flags().Int64Var(&limit, "profile-bytes", defaultProfileBytes, "Maximum local profile size in bytes")
	check.Flags().BoolVar(&strict, "strict", false, "Exit nonzero on policy warnings")
	check.SetFlagErrorFunc(func(*cobra.Command, error) error {
		return errors.New("invalid diagnostic flags")
	})
	diagnostics := &cobra.Command{Use: "diagnostics", Short: "Inspect gateway policy offline"}
	onboarding := &cobra.Command{
		Use: "onboarding PROFILE", Short: "Report configured accounts, chat clients, pairing and connectors as JSON (offline)",
		Args: cobra.ExactArgs(1), PersistentPreRunE: offlineInspection,
		RunE: func(cmd *cobra.Command, args []string) error {
			config, status := offlineProfile(args[0], limit)
			if status != recoveryPresent {
				return errors.New("onboarding requires a valid readable profile")
			}
			return json.NewEncoder(cmd.OutOrStdout()).Encode(config.Onboarding())
		},
	}
	onboarding.Flags().Int64Var(&limit, "profile-bytes", defaultProfileBytes, "Maximum local profile size in bytes")
	diagnostics.AddCommand(check, onboarding)
	return diagnostics
}
