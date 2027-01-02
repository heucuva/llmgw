package gateway

type WorkWebhook struct {
	URL    string   `json:"url"`
	KeyEnv string   `json:"key_env"`
	Users  []string `json:"users"`
}
