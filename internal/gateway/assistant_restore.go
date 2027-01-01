package gateway

import (
	"time"

	"github.com/heucuva/llmgw/internal/apikey"
)

type AssistantRestore struct {
	Revision    string `json:"revision"`
	Replacing   bool   `json:"replacing"`
	Sessions    int    `json:"sessions"`
	Notes       int    `json:"notes"`
	Reminders   int    `json:"reminders"`
	Attachments int    `json:"attachments"`
	Applied     bool   `json:"applied"`
}

func (policy SessionPolicy) RestoreState(store *apikey.AssistantStore, source, revision, rollback string) (AssistantRestore, error) {
	var result AssistantRestore
	preview, replacing, err := store.Restore(int64(policy.QuotaBytes), source, revision, rollback, func(data []byte) error {
		index, _, err := policy.decode(data, time.Now())
		result.Sessions = len(index.Sessions)
		result.Notes = len(index.Notes)
		result.Reminders = len(index.Reminders)
		result.Attachments = len(index.Attachments)
		return err
	})
	result.Revision, result.Replacing, result.Applied = preview, replacing, revision != "" && err == nil
	return result, err
}
