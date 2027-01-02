package gateway

type ExtensionControl struct {
	Revision uint64 `json:"revision,omitempty"`
	Review   string `json:"review,omitempty"`
	Query    string `json:"query,omitempty"`
}
