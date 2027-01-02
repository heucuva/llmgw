package gateway

type NodeRoute struct {
	Device  string   `json:"device"`
	Service string   `json:"service"`
	Users   []string `json:"users"`
}
