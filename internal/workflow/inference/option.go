package inference

const ClassifierRoute = "classifier"

type Option struct {
	Value string `json:"value"`
	Label string `json:"label"`
	Pool  string `json:"pool,omitempty"`
	Route string `json:"route,omitempty"`
}

func (option Option) PoolName() string {
	if option.Route == ClassifierRoute || option.Value == "auto" {
		return ""
	}

	if option.Pool != "" {
		return option.Pool
	}

	return option.Value
}
