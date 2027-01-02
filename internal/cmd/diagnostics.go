package cmd

import (
	"encoding/json"
	"errors"
	"time"

	"github.com/heucuva/llmgw/internal/diagnostics"
	"github.com/heucuva/llmgw/internal/gateway"
	"github.com/spf13/cobra"
)

type policyReport = diagnostics.PolicyReport

func diagnosticsCommand() *cobra.Command {
	parent := &cobra.Command{Use: "diagnostics", Short: "Inspect service policy, health, accounting and offline repairs"}
	for _, action := range []struct{ name, help string }{
		{"check", "Check profile validity and access policies offline"},
		{"onboarding", "Report configured accounts, chat clients, pairing and connectors as JSON (offline)"},
		{"doctor", "Check service policy, dependencies and operational readiness offline"},
		{"bundle", "Write a redacted support bundle as JSON without raw logs, prompts or identifiers"},
		{"repair", "Preview safe privacy changes or apply with a new rollback copy"},
		{"init", "Initialize a separate encrypted operations ledger"},
		{"usage", "Read the encrypted operations ledger and budget alerts"},
	} {
		var limit int64
		var strict, detail bool
		var revision string
		cmd := &cobra.Command{Use: action.name + " PROFILE", Short: action.help, Args: cobra.ExactArgs(1), PersistentPreRunE: offlineInspection,
			RunE: func(cmd *cobra.Command, args []string) error {
				out := json.NewEncoder(cmd.OutOrStdout())
				path := args[0]
				authorize := func(c gateway.Config) error {
					if c.Admin != nil {
						c.Admin.CLIBrowser = false
					}
					return authorizeAdmin(cmd, c)
				}
				switch action.name {
				case "check":
					report := diagnostics.Check(path, limit)
					if err := out.Encode(report); err != nil {
						return errors.New("cannot write policy report")
					}
					if report.Errors != 0 {
						return errors.New("profile check failed")
					}
					if strict && report.Warnings != 0 {
						return errors.New("policy check has warnings")
					}
					return nil
				case "doctor", "bundle":
					report := diagnostics.Doctor(path, limit)
					if err := out.Encode(report); err != nil {
						return err
					}
					if action.name == "doctor" && (report.Stores.Gaps != 0 || report.Policy.Errors != 0) {
						return errors.New("service checks failed")
					}
					return nil
				case "repair":
					report, err := diagnostics.Repair(path, revision, limit, authorize)
					if err != nil {
						return err
					}
					return out.Encode(report)
				}
				cfg, status := offlineProfile(path, limit)
				if status != recoveryPresent {
					return errors.New("expected a valid readable profile")
				}
				if action.name == "onboarding" {
					return out.Encode(cfg.Onboarding())
				}
				if cfg.Operations == nil {
					return errors.New("configure operations first")
				}
				if err := authorize(cfg); err != nil {
					return err
				}
				if action.name == "init" {
					if err := cfg.Operations.Init(cfg.BillingCurrency()); err != nil {
						return err
					}
					return out.Encode(map[string]bool{"initialized": true})
				}
				ledger, err := cfg.Operations.Open(cfg.BillingCurrency())
				if err != nil {
					return err
				}
				report, err := ledger.Report(time.Now(), detail)
				if err != nil {
					return err
				}
				return out.Encode(report)
			}}
		cmd.Flags().Int64Var(&limit, "profile-bytes", defaultProfileBytes, "Maximum local profile size in bytes")
		cmd.SetFlagErrorFunc(func(*cobra.Command, error) error { return errors.New("invalid diagnostic flags") })
		switch action.name {
		case "check":
			cmd.Flags().BoolVar(&strict, "strict", false, "Exit nonzero on policy warnings")
		case "repair", "init", "usage":
			cmd.PersistentPreRunE = func(cmd *cobra.Command, _ []string) error {
				if cmd.Flags().Changed("config") || cmd.Flags().Changed("admin-browser") {
					return errors.New("use an explicit offline profile and local admin proof")
				}
				return nil
			}
			if action.name == "repair" {
				cmd.Flags().StringVar(&revision, "apply", "", "Exact reviewed revision")
			}
			if action.name == "usage" {
				cmd.Flags().BoolVar(&detail, "detail", false, "Include private per-user/provider rollups and retained receipts")
			}
		}
		parent.AddCommand(cmd)
	}
	return parent
}
