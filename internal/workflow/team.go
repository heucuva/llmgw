package workflow

type Team struct {
	Detect []string        `json:"detect"`
	Verify string          `json:"verify,omitempty"`
	Roles  map[string]Role `json:"roles,omitempty"`
}
