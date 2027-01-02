package gateway

type WorkflowPermissions struct {
	View   bool `json:"view"`
	Run    bool `json:"run"`
	Toggle bool `json:"toggle"`
	Manage bool `json:"manage"`
}
