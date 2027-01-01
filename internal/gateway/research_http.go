package gateway

import (
	"context"
	"encoding/json"
	"net/http"
	"slices"

	"github.com/heucuva/llmgw/internal/apikey"
)

func (handler *Handler) serveResearch(out http.ResponseWriter, req *http.Request) {
	if !handler.beginRequest(out, req) {
		return
	}

	defer handler.finishRequest()
	handler.mu.Lock()
	listen := handler.config.Listen
	handler.mu.Unlock()
	if !directControlRequest(req, listen) {
		writeError(out, http.StatusForbidden, "direct local research request with no body required")
		return
	}

	entry, _ := req.Context().Value(identityKey{}).(apikey.Entry)
	out.Header().Set("Content-Type", "application/json")
	if req.Method != http.MethodPost {
		names := make([]string, 0)
		for name, source := range handler.research.policy.Sources {
			if slices.Contains(source.Users, entry.Username) {
				names = append(names, name)
			}
		}

		slices.Sort(names)
		json.NewEncoder(out).Encode(map[string]any{"data": names})
		return
	}

	page, err := handler.research.fetch(req.Context(), entry.Username, req.PathValue("name"))
	switch err {
	case nil:
		json.NewEncoder(out).Encode(page)
	case errResearchMissing:
		writeError(out, http.StatusNotFound, err.Error())
	case errResearchBusy:
		writeError(out, http.StatusTooManyRequests, err.Error())
	case context.DeadlineExceeded:
		writeError(out, http.StatusGatewayTimeout, "research request timed out")
	case context.Canceled:
		return
	default:
		writeError(out, http.StatusBadGateway, errResearchPage.Error())
	}
}
