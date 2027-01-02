package gateway

type AgentToolPolicy struct {
	Allow []string      `json:"allow"`
	Limit ListenerLimit `json:"limit"`
}
