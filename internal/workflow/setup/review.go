package setup

// Review exposes only the settings needed for confirmation, not the profile or credentials.
type Review struct {
	Listen      string       `json:"listen"`
	AllowRemote bool         `json:"allow_remote"`
	RequireKeys bool         `json:"require_keys"`
	Passphrase  bool         `json:"passphrase,omitempty"`
	AdminMode   string       `json:"admin_mode,omitempty"`
	Web         bool         `json:"web"`
	KeyEnvs     []string     `json:"key_envs,omitempty"`
	MissingEnvs []string     `json:"missing_envs,omitempty"`
	Notes       []string     `json:"notes,omitempty"`
	Pools       []ReviewPool `json:"pools"`
	Backup      bool         `json:"backup"`
}
