package gateway

type DailyPolicy struct {
	Offline bool `json:"offline_drafts,omitempty"`
	Widgets bool `json:"interactive_widgets,omitempty"`
}
