package memory

import (
	"errors"
	"time"

	"github.com/heucuva/llmgw/internal/units"
)

type Policy struct {
	MaxNotes            int              `json:"max_notes"`
	MaxBytes            units.ByteSize   `json:"max_bytes"`
	Recall              *RecallPolicy    `json:"recall,omitempty"`
	Evidence            *EvidencePolicy  `json:"evidence,omitempty"`
	Capture             *CapturePolicy   `json:"capture,omitempty"`
	Knowledge           *KnowledgePolicy `json:"knowledge,omitempty"`
	MaintenanceInterval units.Duration   `json:"maintenance_interval,omitempty"`
}

func (memory Policy) Validate(quota units.ByteSize) error {
	if recall := memory.Recall; recall != nil && recall.AllowActive && !recall.AllowAttach {
		return errors.New("sessions.memory.recall.allow_active requires allow_attach")
	}

	if memory.MaintenanceInterval != 0 && memory.MaintenanceInterval < units.Duration(time.Minute) ||
		memory.MaintenanceInterval == 0 && (memory.Capture != nil || memory.Knowledge != nil) {
		return errors.New("sessions.memory.maintenance_interval must be at least 1m and is required for capture or knowledge")
	}

	if capture := memory.Capture; capture != nil && (capture.KeepTurns < 1 || capture.DraftTTL < memory.MaintenanceInterval) {
		return errors.New("sessions.memory.capture requires positive keep_turns and draft_ttl >= maintenance_interval")
	}

	if policy := memory.Knowledge; policy != nil && (policy.MaxFacts < 1 || policy.MaxBytes < 1 ||
		policy.MaxBytes > quota || policy.MaxRevisions < 1) {
		return errors.New("sessions.memory.knowledge requires positive max_facts, max_revisions and max_bytes within the assistant quota")
	}

	return nil
}
