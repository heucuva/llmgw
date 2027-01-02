package diagnostics

import (
	"bytes"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"runtime"

	"github.com/heucuva/llmgw/internal/apikey"
	"github.com/heucuva/llmgw/internal/gateway"
	"github.com/heucuva/llmgw/internal/recovery"
)

// CreateWorkspace never creates parents or follows a link to another workspace.
func CreateWorkspace(path string, cfg gateway.Config, limit int64) error {
	dir := cfg.Runtime.WorkflowDirectory
	current, status := recovery.OfflineProfile(path, limit)
	if status != "present" || current.Fingerprint() != cfg.Fingerprint() {
		return errors.New("profile changed; review the workflow directory again")
	}

	parent := filepath.Dir(dir)
	if dir == "" || filepath.Clean(dir) != dir || !filepath.IsLocal(filepath.Base(dir)) ||
		recovery.Path(parent, true) != "present" || cfg.CheckArchivePath(dir) != nil {
		return errors.New("choose an unreserved local directory with an existing, unlinked parent")
	}

	root, err := os.OpenRoot(parent)
	if err != nil {
		return err
	}
	defer root.Close()

	return root.Mkdir(filepath.Base(dir), 0700)
}

type Bundle struct {
	Schema   int                `json:"schema"`
	Platform string             `json:"platform"`
	Policy   PolicyReport       `json:"policy"`
	Stores   recovery.Inventory `json:"stores"`
	Counts   map[string]int     `json:"counts"`
	Actions  []string           `json:"manual_actions,omitempty"`
}

func Doctor(path string, limit int64) Bundle {
	b := Bundle{Schema: 1, Platform: runtime.GOOS + "-" + runtime.GOARCH, Policy: Check(path, limit), Stores: recovery.Inspect(path, limit)}
	if cfg, status := recovery.OfflineProfile(path, limit); status == "present" {
		// Only counts cross the support boundary, never registration keys.
		b.Counts = cfg.Onboarding().Checks
		b.Counts["models"], b.Counts["pools"] = len(cfg.Models), len(cfg.Pools)
		b.Counts["workflows"], b.Counts["providers"] = len(cfg.Workflows), len(cfg.ProviderAccounts)
		if cfg.Operations != nil {
			b.Counts["limits"] = len(cfg.Operations.Limits)
		}
		if cfg.Telemetry != nil && cfg.Telemetry.OTLP != "" {
			b.Actions = append(b.Actions, "review collector destination and sampling")
		}
		if cfg.Sessions != nil && cfg.Sessions.Work != nil {
			b.Actions = append(b.Actions, "inspect work leases and held deliveries before restart")
		}
		if cfg.Sessions != nil && cfg.Sessions.Control != nil {
			b.Actions = append(b.Actions, "verify control certificate and device grants")
		}
		if cfg.AllowRemote {
			b.Actions = append(b.Actions, "review remote accounts and usage limits")
		}
	}
	if b.Stores.Gaps != 0 {
		b.Actions = append(b.Actions, "supply missing stores or unlock material separately")
	}
	if b.Policy.Warnings > 0 {
		b.Actions = append(b.Actions, "review authentication, scopes and request limits")
	}
	return b
}

func Repair(path, apply string, limit int64, authorize func(gateway.Config) error) (Plan, error) {
	return repair(path, apply, limit, authorize, nil)
}

func repair(path, apply string, limit int64, authorize func(gateway.Config) error, access *AccessChange) (plan Plan, err error) {
	absolute, err := filepath.Abs(path)
	if err != nil || recovery.File(absolute) != "present" {
		return plan, errors.New("expected a local profile")
	}
	raw, err := gateway.ReadLocalFile(absolute, limit)
	if err != nil {
		return plan, err
	}
	defer clear(raw)
	cfg, err := gateway.DecodeForSetup(absolute, raw)
	if err != nil || cfg.ValidateProfile(absolute) != nil {
		return plan, errors.New("invalid profile; use guided setup to repair manually")
	}
	original := cfg
	if access != nil {
		plan.Changes, err = access.prepare(absolute, &cfg)
		if err != nil {
			return plan, err
		}
	} else {
		policy := cfg.Runtime.WithDefaults()
		if !*policy.Quiet && !*policy.RequestUsage {
			plan.Changes = append(plan.Changes, "disable request logging")
			cfg.Runtime.Quiet = new(true)
		}

		if cfg.Telemetry != nil {
			plan.Changes = append(plan.Changes, "disable optional telemetry")
			cfg.Telemetry = nil
		}
	}

	if err := cfg.ValidateProfile(absolute); err != nil {
		return plan, err
	}
	plan.Expected = cfg.WithPools().Fingerprint()
	encoded, err := json.Marshal([]any{absolute, recovery.Revision(raw), plan.Expected, plan.Changes})
	if err != nil {
		return plan, err
	}
	plan.Revision = recovery.Revision(encoded)
	if apply == "" {
		return plan, nil
	}
	if plan.Revision != apply || len(plan.Changes) == 0 {
		return plan, errors.New("stale or empty repair plan")
	}
	if authorize == nil {
		return plan, errors.New("repair requires local administrator approval")
	}

	if err := authorize(original); err != nil {
		return plan, err
	}

	backup := absolute + "." + apply + ".bak"
	if err := cfg.CheckArchivePath(backup); err != nil {
		return plan, err
	}

	if access != nil && access.Admin {
		dir := absolute + ".admin"
		if err := os.Mkdir(dir, 0700); err != nil {
			return plan, errors.New("could not create an independent administrator directory")
		}

		defer func() {
			if !plan.Applied {
				err = errors.Join(err, removeNewAdmin(dir))
			}
		}()

		if err := createAdmin(absolute, *cfg.Admin); err != nil {
			return plan, err
		}
	}

	if err := apikey.WriteRecoveryFile(backup, raw); err != nil {
		return plan, err
	}

	current, err := gateway.ReadLocalFile(absolute, limit)
	defer clear(current)
	if err != nil || !bytes.Equal(current, raw) {
		return plan, errors.New("profile changed during repair")
	}

	if err := cfg.Save(absolute); err != nil {
		return plan, err
	}

	plan.Applied = true
	return plan, nil
}
