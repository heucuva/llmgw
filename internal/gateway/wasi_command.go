package gateway

type WASICommand struct {
	Args       []string          `json:"args,omitempty"`
	Env        map[string]string `json:"env,omitempty"`
	Mounts     []string          `json:"mounts,omitempty"`
	Background bool              `json:"background,omitempty"`
}
