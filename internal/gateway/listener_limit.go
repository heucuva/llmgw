package gateway

import (
	"net/http"
	"strconv"
	"sync"
	"time"

	"github.com/heucuva/llmgw/internal/units"
)

type ListenerLimit struct {
	Requests int            `json:"requests"`
	Window   units.Duration `json:"window"`
}

func retryAfterLimit(out http.ResponseWriter, delay time.Duration) {
	seconds := 1 + (delay-1)/time.Second
	out.Header().Set("Retry-After", strconv.FormatInt(int64(seconds), 10))
}

type listenerGrant struct {
	principal *listenerGrant
	scopes    map[string]bool
	limit     ListenerLimit
	mu        sync.Mutex
	recent    []time.Time
}

func (grant *listenerGrant) admitPrincipal(now time.Time) time.Duration {
	if grant == nil || grant.principal == nil {
		return 0
	}

	return grant.principal.admit(now)
}

func (grant *listenerGrant) admit(now time.Time) time.Duration {
	if grant.limit.Requests == 0 {
		return 0
	}

	grant.mu.Lock()
	defer grant.mu.Unlock()
	if count := len(grant.recent); count > 0 && now.Before(grant.recent[count-1]) {
		now = grant.recent[count-1]
	}

	window := time.Duration(grant.limit.Window)
	for len(grant.recent) > 0 && now.Sub(grant.recent[0]) >= window {
		grant.recent = grant.recent[1:]
	}

	if len(grant.recent) >= grant.limit.Requests {
		return window - now.Sub(grant.recent[0])
	}

	grant.recent = append(grant.recent, now)
	return 0
}
