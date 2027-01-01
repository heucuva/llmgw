package fileops

import (
	"cmp"
	"time"
)

type Retry struct {
	Window     time.Duration
	FirstDelay time.Duration
	MaxDelay   time.Duration
}

func (retry Retry) WithDefaults() Retry {
	const (
		retryWindow = 2 * time.Second
		firstDelay  = 10 * time.Millisecond
		maxDelay    = 160 * time.Millisecond
	)
	retry.Window = cmp.Or(retry.Window, retryWindow)
	retry.FirstDelay = cmp.Or(retry.FirstDelay, firstDelay)
	retry.MaxDelay = cmp.Or(retry.MaxDelay, maxDelay)
	return retry
}

func (retry Retry) Valid() bool {
	return min(retry.Window, retry.FirstDelay, retry.MaxDelay) > 0 && retry.FirstDelay <= retry.MaxDelay
}
