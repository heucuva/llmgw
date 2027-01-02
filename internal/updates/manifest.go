package updates

type Manifest struct {
	Version   int        `json:"version"`
	Channel   string     `json:"channel"`
	Sequence  uint64     `json:"sequence"`
	Platform  string     `json:"platform"`
	Artifacts []Artifact `json:"artifacts"`
}

func (m Manifest) extensions() []string {
	var packages []string
	for _, artifact := range m.Artifacts {
		if artifact.ExtensionAPI != "" {
			packages = append(packages, artifact.File)
		}
	}
	return packages
}
