package gateway

import (
	"encoding/json"
	"time"

	"github.com/heucuva/llmgw/internal/apikey"
)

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
