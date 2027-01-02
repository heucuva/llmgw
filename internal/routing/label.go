package routing

type Label struct {
	Description string   `json:"description,omitempty"`
	Examples    []string `json:"examples,omitzero"`
	Disabled    bool     `json:"disabled,omitempty"`
}
