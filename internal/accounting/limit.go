package accounting

import (
	"time"
)

type Limit struct {
	Window       string  `json:"window"`
	User         string  `json:"user,omitempty"`
	Provider     string  `json:"provider,omitempty"`
	Attempts     int64   `json:"attempts,omitempty"`
	Spend        float64 `json:"spend,omitempty"`
	AlertPercent int     `json:"alert_percent,omitempty"`
}

func (limit Limit) matches(user, provider string) bool {
	return (limit.User == "" || limit.User == user) && (limit.Provider == "" || limit.Provider == provider)
}

func (limit Limit) since(now time.Time) time.Time {
	year, month, day := now.UTC().Date()
	if limit.Window == "month" {
		day = 1
	}
	return time.Date(year, month, day, 0, 0, 0, 0, time.UTC)
}
