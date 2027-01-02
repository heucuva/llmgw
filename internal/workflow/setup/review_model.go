package setup

type ReviewModel struct {
	Name       string `json:"name"`
	Model      string `json:"model"`
	Rank       int    `json:"rank,omitempty"`
	Capability int    `json:"capability,omitempty"`
}
