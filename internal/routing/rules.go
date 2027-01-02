package routing

type Rules struct {
	Prompt
	MediaPlaceholder string
	ToolPlaceholder  string
	Labels           []Workload
	Category         *Prompt
}
