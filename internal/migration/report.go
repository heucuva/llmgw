package migration

type Report struct {
	Format      string         `json:"format"`
	Revision    string         `json:"revision"`
	Mapped      map[string]int `json:"mapped"`
	Unsupported int            `json:"unsupported"`
	Conflicts   int            `json:"conflicts"`
	Reauthorize []string       `json:"reauthorize"`
	Applied     bool           `json:"applied"`
}
