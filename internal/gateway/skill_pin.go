package gateway

type SkillPin struct {
	SHA256       string            `json:"sha256"`
	Resources    map[string]string `json:"resources,omitempty"`
	Platforms    []string          `json:"platforms,omitempty"`
	Dependencies map[string]string `json:"dependencies,omitempty"`
	Override     bool              `json:"override,omitempty"`
}
