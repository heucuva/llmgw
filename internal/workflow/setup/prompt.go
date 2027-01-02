package setup

type Prompt struct {
	Flow          string        `json:"flow"`
	Stage         string        `json:"stage"`
	ID            string        `json:"id"`
	Title         string        `json:"title"`
	Default       string        `json:"default,omitempty"`
	ChoiceButtons []Choice      `json:"choice_buttons,omitempty"`
	Multiline     bool          `json:"multiline,omitempty"`
	Models        []modelRow    `json:"models,omitempty"`
	Edit          *modelEdit    `json:"edit,omitempty"`
	Destinations  []Destination `json:"destinations,omitempty"`
	Review        *Review       `json:"review,omitempty"`
}
