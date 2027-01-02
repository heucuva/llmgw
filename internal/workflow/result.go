package workflow

type Result struct {
	Name       string   `json:"name"`
	Type       string   `json:"type"`
	Inputs     []string `json:"inputs,omitempty"`
	Calls      []Call   `json:"calls,omitempty"`
	Output     string   `json:"output"`
	Error      string   `json:"error,omitempty"`
	DurationMS int64    `json:"duration_ms"`
	Reused     bool     `json:"reused,omitempty"`
	Approved   string   `json:"approved_digest,omitempty"`
}
