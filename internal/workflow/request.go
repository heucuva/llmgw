package workflow

type Request struct {
	Name string            `json:"name"`
	Args map[string]string `json:"args,omitempty"`
}
