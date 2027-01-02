package gateway

type WorkflowEntry struct {
	Name        string              `json:"name"`
	Builtin     bool                `json:"builtin"`
	Overridden  bool                `json:"overridden"`
	Status      string              `json:"status"`
	Definition  WorkflowDefinition  `json:"definition"`
	Effective   WorkflowDefinition  `json:"effective"`
	Permissions WorkflowPermissions `json:"permissions"`
}
