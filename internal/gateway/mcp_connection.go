package gateway

type MCPConnection struct {
	URL         string            `json:"url,omitempty"`
	BearerEnv   string            `json:"bearer_env,omitempty"`
	Account     string            `json:"account,omitempty"`
	Executable  string            `json:"executable,omitempty"`
	SHA256      string            `json:"sha256,omitempty"`
	Args        []string          `json:"args,omitempty"`
	Users       []string          `json:"users"`
	Agents      []string          `json:"agents,omitempty"`
	Tools       []string          `json:"tools,omitempty"`
	Resources   []string          `json:"resources,omitempty"`
	Prompts     []string          `json:"prompts,omitempty"`
	Apps        map[string]string `json:"apps,omitempty"`
	Relay       bool              `json:"relay,omitempty"`
	EventSource string            `json:"event_source,omitempty"`
}
