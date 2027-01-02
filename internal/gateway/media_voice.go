package gateway

type MediaVoice struct {
	Voice        string `json:"voice"`
	Instructions string `json:"instructions,omitempty"`
}
