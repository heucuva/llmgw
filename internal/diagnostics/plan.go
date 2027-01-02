package diagnostics

type Plan struct {
	Revision string   `json:"revision"`
	Changes  []string `json:"changes"`
	Applied  bool     `json:"applied"`
	Expected string   `json:"-"`
}
