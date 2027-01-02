package gateway

import (
	"crypto/rand"
	"encoding/json"
	"time"

	"github.com/heucuva/llmgw/internal/apikey"
)

// RecoveryProfile keeps only local administration, storage and existing owner reads.
// Start from defaults so new integrations cannot silently opt into recovery.
func (config Config) RecoveryProfile() Config {
	local := DefaultConfig()
	local.Listen = config.Listen
	local.APIKeys, local.ProviderVault = config.APIKeys, config.ProviderVault
	local.AssistantVault, local.Operations = config.AssistantVault, config.Operations
	local.Costs = CostPolicy{Enabled: config.Costs.Enabled, Currency: config.BillingCurrency(), UseCatalog: new(false)}
	if config.Admin != nil {
		admin := *config.Admin
		admin.WorkflowDirectory, admin.ConsoleSettingsFile = "", ""
		admin.Web, admin.CLIBrowser, admin.ConsoleOnly = false, false, false
		admin.OIDC, admin.PasskeysFile = nil, ""
		local.Admin = &admin
	}

	if config.APIKeys != nil {
		local.ListenerAccess = &ListenerAccess{Users: make(map[string][]string)}
	}

	if policy := config.Sessions; policy != nil {
		local.Sessions = &SessionPolicy{IdleTTL: policy.IdleTTL, QuotaBytes: policy.QuotaBytes}
		if access := config.ListenerAccess; access != nil {
			for name := range access.Users {
				for _, scope := range access.effectiveScopes(name) {
					if scope == scopeSessionRead {
						local.ListenerAccess.Users[name] = []string{scopeSessionRead}
					}
				}
			}
		}
	}

	return local
}

// Quarantine rebuilds validated in-memory indexes and revokes transferable
// authority before an isolated recovered profile can be served.
func (policy SessionPolicy) Quarantine(store *apikey.AssistantStore) error {
	return policy.access(store, func(index sessionIndex, now time.Time) (bool, error) {
		clear(index.Devices)
		clear(index.Links)
		index.holdPending(now)
		index.recoverCoding(now)
		index.recoverFlows(now)
		index.Work.recover(now)
		for _, session := range index.Sessions {
			session.Thread = nil
			session.ResponseID = ""
			if r := session.Receipt; r != nil && r.State == taskRunning {
				r.finish(taskInterrupted, now)
			}
		}
		for _, run := range index.Flows {
			if run.Gate != nil {
				run.clearGate()
				run.touch(flowExpired)
			}
		}
		for id, item := range index.Reminders {
			if item.Reminder.Interval > 0 {
				item.Reminder.State, item.Reminder.Revision = reminderPaused, rand.Text()
				index.Reminders[id] = item
			}
		}
		for _, report := range index.Reports {
			if report.State == reportRunning {
				report.State, report.Reserve = reportInterrupted, ""
			}
		}
		return true, nil
	})
}

type AssistantRestore struct {
	Flows        int    `json:"hosted_runs,omitempty"`
	Trees        int    `json:"managed_trees,omitempty"`
	Revision     string `json:"revision"`
	Replacing    bool   `json:"replacing"`
	Sessions     int    `json:"sessions"`
	Threads      int    `json:"linked_threads,omitempty"`
	ToolTurns    int    `json:"tool_turns,omitempty"`
	Followups    int    `json:"followups,omitempty"`
	Notes        int    `json:"notes"`
	PrivateFacts int    `json:"private_facts"`
	SharedFacts  int    `json:"shared_facts"`
	WorkItems    int    `json:"work_items"`
	Links        int    `json:"identity_links,omitempty"`
	Decisions    int    `json:"decisions,omitempty"`
	Reminders    int    `json:"reminders"`
	Attachments  int    `json:"attachments"`
	Applied      bool   `json:"applied"`
}

func (policy SessionPolicy) RestoreState(store *apikey.AssistantStore, source, revision, rollback string) (AssistantRestore, error) {
	var result AssistantRestore
	preview, replacing, err := store.RestoreFiltered(int64(policy.QuotaBytes), source, revision, rollback, func(data []byte) ([]byte, error) {
		index, _, err := policy.decode(data, time.Now())
		result.Sessions = len(index.Sessions)
		for _, session := range index.Sessions {
			if session.Thread != nil {
				result.Threads++
			}

			result.ToolTurns += len(session.ToolHistory)
			result.Followups += len(session.Followups)
		}

		result.Notes = len(index.Notes)
		result.WorkItems = len(index.Work)
		result.Trees = len(index.Trees)
		result.Flows = len(index.Flows)
		result.Links = len(index.Links)
		for _, receipts := range index.Decisions {
			result.Decisions += len(receipts)
		}
		for _, library := range index.Private {
			result.PrivateFacts += len(library.Facts)
		}

		for _, library := range index.Groups {
			result.SharedFacts += len(library.Facts)
		}
		result.Reminders = len(index.Reminders)
		result.Attachments = len(index.Attachments)
		if err != nil || len(index.Devices) == 0 {
			return nil, err
		}
		index.Devices = nil
		return json.Marshal(index)
	})
	result.Revision, result.Replacing, result.Applied = preview, replacing, revision != "" && err == nil
	return result, err
}
