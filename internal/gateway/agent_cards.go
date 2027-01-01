package gateway

import (
	"encoding/json"
	"maps"
	"net/http"
	"slices"

	"github.com/heucuva/llmgw/internal/apikey"
)

const agentCardObject = "llmgw.agent-card.v1"

type agentCard struct {
	Object        string   `json:"object"`
	Name          string   `json:"name"`
	Description   string   `json:"description"`
	A2AOperations []string `json:"a2a_operations"`
}

func (handler *Handler) serveAgentCards(out http.ResponseWriter, req *http.Request) {
	if !handler.beginRequest(out, req) {
		return
	}

	defer handler.finishRequest()
	handler.mu.Lock()
	listen, descriptions := handler.config.Listen, handler.config.AgentCards
	handler.mu.Unlock()
	if !directControlRequest(req, listen) {
		writeError(out, http.StatusForbidden, "direct local card access required")
		return
	}

	entry, _ := req.Context().Value(identityKey{}).(apikey.Entry)
	card := func(name string) (agentCard, bool) {
		description, published := descriptions[name]
		if !published || !handler.router.agents[name].allows(entry.Username) {
			return agentCard{}, false
		}

		return agentCard{Object: agentCardObject, Name: name, Description: description, A2AOperations: []string{}}, true
	}

	out.Header().Set("Content-Type", "application/json")
	if name := req.PathValue("name"); name != "" {
		item, ok := card(name)
		if !ok {
			writeError(out, http.StatusNotFound, "unknown agent card")
			return
		}

		json.NewEncoder(out).Encode(item)
		return
	}

	items := make([]agentCard, 0)
	for _, name := range slices.Sorted(maps.Keys(descriptions)) {
		if item, ok := card(name); ok {
			items = append(items, item)
		}
	}

	json.NewEncoder(out).Encode(map[string]any{"data": items})
}
