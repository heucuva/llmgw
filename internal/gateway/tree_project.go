package gateway

type TreeProject struct {
	Root  string            `json:"root"`
	Files map[string]string `json:"files"`
}
