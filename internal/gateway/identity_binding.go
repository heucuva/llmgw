package gateway

type IdentityBinding struct {
	Account string `json:"account"`
	Peer    string `json:"peer,omitempty"`
	Thread  string `json:"thread,omitempty"`
	Agent   string `json:"agent"`
	Project string `json:"project,omitempty"`
}
