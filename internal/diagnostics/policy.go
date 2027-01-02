package diagnostics

import (
	"github.com/heucuva/llmgw/internal/adminauth"
	"github.com/heucuva/llmgw/internal/recovery"
)

type PolicyReport struct {
	Checks   map[string]string `json:"checks"`
	Passed   int               `json:"passed"`
	Warnings int               `json:"warnings"`
	Skipped  int               `json:"skipped"`
	Errors   int               `json:"errors"`
}

func Check(path string, limit int64) PolicyReport {
	config, status := recovery.OfflineProfile(path, limit)
	if status != "present" {
		return PolicyReport{Checks: map[string]string{"profile": status}, Errors: 1}
	}

	report := PolicyReport{Checks: map[string]string{"profile": "pass"}, Passed: 1}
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
