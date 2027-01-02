package coding

type Runtime struct {
	User        string            `json:"user"`
	Adapter     string            `json:"adapter"`
	Executable  string            `json:"executable,omitempty"`
	SHA256      string            `json:"sha256,omitempty"`
	Args        []string          `json:"args,omitempty"`
	Home        string            `json:"home,omitempty"`
	Workspaces  map[string]string `json:"workspaces,omitempty"`
	URL         string            `json:"url,omitempty"`
	BearerEnv   string            `json:"bearer_env,omitempty"`
	Permissions []string          `json:"permissions,omitempty"`
	Peers       []string          `json:"peers,omitempty"`
}

func (r Runtime) Billing() string {
	if r.Adapter == A2A {
		return "hosted-peer"
	}

	return "cli-managed"
}
