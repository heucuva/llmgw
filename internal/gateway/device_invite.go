package gateway

type DeviceInvite struct {
	Role     string   `json:"role"`
	Scopes   []string `json:"scopes"`
	Commands []string `json:"commands,omitempty"`
}
