package apikey

import (
	"time"
)

type Metadata struct {
	Username string    `json:"username"`
	Name     string    `json:"name"`
	Created  time.Time `json:"created"`
	Duration string    `json:"duration"`
	Expires  time.Time `json:"expires,omitzero"`
	Status   string    `json:"status"`
}
