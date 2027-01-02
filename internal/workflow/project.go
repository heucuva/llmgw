package workflow

type Project struct {
	Path      string   `json:"path"`
	Type      string   `json:"type,omitempty"`
	DependsOn []string `json:"depends_on,omitempty"`
}
