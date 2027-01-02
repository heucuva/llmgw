package setup

type ReviewPool struct {
	Name    string        `json:"name"`
	Tasks   []string      `json:"tasks,omitempty"`
	Members []ReviewModel `json:"members"`
}
