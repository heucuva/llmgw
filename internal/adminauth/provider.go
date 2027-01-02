package adminauth

type Provider struct {
	Issuer    string   `json:"issuer"`
	ClientID  string   `json:"client_id"`
	SecretEnv string   `json:"client_secret_env,omitempty"`
	Subjects  []string `json:"subjects"`
}
