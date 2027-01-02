package compaction

type SpecialistEscalation struct {
	Enabled                 *bool    `json:"enabled,omitempty"`
	LocalOnly               *bool    `json:"local_only,omitempty"`
	Pools                   []string `json:"pools,omitzero"`
	AllowedSourcePools      []string `json:"allowed_source_pools,omitzero"`
	DeniedSourcePools       []string `json:"denied_source_pools,omitzero"`
	AllowedDestinationPools []string `json:"allowed_destination_pools,omitzero"`
	DeniedDestinationPools  []string `json:"denied_destination_pools,omitzero"`
	MaxEdits                int      `json:"max_edits,omitempty"`
	MaxEditsPerRound        int      `json:"max_edits_per_round,omitempty"`
	MaxEditRounds           int      `json:"max_edit_rounds,omitempty"`
	EditProtocol            string   `json:"edit_protocol,omitempty"`
	SummaryLabel            string   `json:"summary_label,omitempty"`
	SummaryMarker           string   `json:"summary_marker,omitempty"`
}
