package gateway

type WorkflowChange struct {
	Name       string              `json:"name"`
	Action     string              `json:"action"`
	Definition *WorkflowDefinition `json:"definition,omitempty"`
}
