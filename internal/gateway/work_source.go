package gateway

type WorkSource struct {
	Kind    string   `json:"kind"`
	Users   []string `json:"users"`
	Bridge  string   `json:"bridge,omitempty"`
	KeyName string   `json:"key_name,omitempty"`
}
