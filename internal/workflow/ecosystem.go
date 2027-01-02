package workflow

type Ecosystem struct {
	Knowledge []string           `json:"knowledge"`
	Projects  map[string]Project `json:"projects"`
}
