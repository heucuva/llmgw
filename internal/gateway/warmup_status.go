package gateway

type WarmupStatus struct {
	Samples int  `json:"samples"`
	Target  int  `json:"target"`
	Failed  bool `json:"failed,omitempty"`
	Stale   bool `json:"stale,omitempty"`
}
