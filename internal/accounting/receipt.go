package accounting

import (
	"time"
)

type Receipt struct {
	ID       string    `json:"id"`
	Run      string    `json:"run"`
	At       time.Time `json:"at"`
	User     string    `json:"user,omitempty"`
	Provider string    `json:"provider,omitempty"`
	Model    string    `json:"model,omitempty"`
	State    string    `json:"state"`
	Held     float64   `json:"held,omitempty"`
	Totals
}
