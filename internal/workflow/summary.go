package workflow

import (
	"time"
)

type Summary struct {
	ID        string    `json:"id"`
	Name      string    `json:"name"`
	Directory string    `json:"directory"`
	State     string    `json:"state"`
	Started   time.Time `json:"started"`
}
