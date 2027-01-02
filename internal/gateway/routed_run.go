package gateway

import (
	"time"
)

type RoutedRun struct {
	ID        string    `json:"id"`
	Name      string    `json:"name"`
	State     string    `json:"state"`
	Updated   time.Time `json:"updated"`
	Tasks     int       `json:"tasks"`
	Completed int       `json:"completed"`
}
