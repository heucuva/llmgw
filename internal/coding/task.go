package coding

import (
	"time"
)

type Task struct {
	From       string    `json:"from,omitempty"`
	SourceTask string    `json:"source_task,omitempty"`
	ID         string    `json:"id"`
	MessageID  string    `json:"message_id"`
	Prompt     string    `json:"prompt"`
	State      string    `json:"state"`
	Answer     string    `json:"answer,omitempty"`
	Updated    time.Time `json:"updated"`
	Usage      Usage     `json:"usage"`
	Steering   []string  `json:"steering,omitempty"`
}
