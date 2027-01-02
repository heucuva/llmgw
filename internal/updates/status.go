package updates

type Status struct {
	Installed   uint64   `json:"installed"`
	Previous    uint64   `json:"previous"`
	Candidate   uint64   `json:"candidate,omitempty"`
	Revision    string   `json:"revision,omitempty"`
	Available   bool     `json:"available"`
	Interrupted bool     `json:"interrupted"`
	Extensions  []string `json:"extensions,omitempty"`
}
