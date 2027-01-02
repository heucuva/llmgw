package gateway

import (
	"encoding/json"
	"net/http"
	"strings"
	"time"

	"github.com/heucuva/llmgw/internal/apikey"
	"github.com/heucuva/llmgw/internal/memory"
)

const DoctorNotesHeader = "X-LLMGW-Use-Notes"

func (handler *Handler) doctorRecall(req *http.Request, entry apikey.Entry, agent, query string) ([]memoryHit, error) {
	limits := handler.recallPolicy(req, entry.Username)
	permissions := handler.router.permissions
	selection := memorySelection{Mode: "keyword"}
	if entry.ID == "" || limits == nil || !limits.AllowAttach || !limits.AllowActive ||
		!permissions.allows(entry.Username, scopeMemoryRead) || !permissions.allows(entry.Username, scopeMemoryAttach) ||
		handler.allowSelection(entry.Username, selection) != nil {
		return nil, errMemoryDenied
	}

	if err := selection.validate(query); err != nil {
		return nil, err
	}

	var candidates []memoryHit
	err := handler.withSessionContext(req.Context(), entry, func(index sessionIndex, owner string, _ time.Time, _ SessionPolicy) (bool, error) {
		if index.paused(owner, entry.Username) {
			return false, errMemoryPaused
		}

		candidates = index.noteCandidates(owner, entry.Username, agent, selection)
		return false, nil
	})
	if err != nil {
		return nil, err
	}

	hits, err := handler.rankMemory(req.Context(), entry.Username, query, selection.Mode, candidates, true, agent)
	if err != nil {
		return nil, err
	}

	return hits, handler.checkMemoryHits(entry, "", hits)
}

// Enrich only the transient request, after extracting the routing task.
// Never turn recalled text into system instructions or a stored user turn.
func (handler *Handler) attachDoctorNotes(req *http.Request, entry apikey.Entry, api, agent, query string, body map[string]json.RawMessage) error {
	var hits []memoryHit
	if req.Header.Get(DoctorNotesHeader) == "once" {
		var err error
		hits, err = handler.doctorRecall(req, entry, agent, query)
		if err != nil {
			return err
		}
	}

	// A saved turn may already carry an untrusted reference block.
	_, question, found := strings.Cut(query, "\n\nUser request:\n")
	if !found {
		question = query
	}
	reference := memory.DoctorReference(userRequest(question))
	if reference == "" && len(hits) == 0 {
		return nil
	}

	prefix := memoryPrompt("", hits)
	if reference != "" {
		prefix = "llmgw product reference (general information, not this installation's settings):\n" +
			reference + "\n\nUser request:\n" + prefix
	}

	key := "messages"
	if api == ResponsesAPI {
		key = "input"
	}

	enriched, err := prefixDoctorQuestion(body[key], prefix)
	if err != nil {
		return err
	}

	body[key] = enriched
	if int64(len(planJSON(body))) > int64(handler.router.workers.runtime.RequestBytes) {
		return errMemoryBudget
	}

	return nil
}

func prefixDoctorQuestion(raw json.RawMessage, prefix string) (json.RawMessage, error) {
	var text string
	if json.Unmarshal(raw, &text) == nil {
		return planJSON(prefix + text), nil
	}

	var messages []map[string]json.RawMessage
	if json.Unmarshal(raw, &messages) != nil {
		return nil, errMemoryInput
	}

	for i := len(messages) - 1; i >= 0; i-- {
		item := messages[i]
		if string(item["role"]) != `"user"` {
			continue
		}

		if json.Unmarshal(item["content"], &text) == nil {
			item["content"] = planJSON(prefix + text)
			return planJSON(messages), nil
		}

		var parts []map[string]json.RawMessage
		if json.Unmarshal(item["content"], &parts) != nil {
			return nil, errMemoryInput
		}

		for _, part := range parts {
			if (string(part["type"]) == `"text"` || string(part["type"]) == `"input_text"`) && json.Unmarshal(part["text"], &text) == nil {
				part["text"] = planJSON(prefix + text)
				item["content"] = planJSON(parts)
				return planJSON(messages), nil
			}
		}

		break
	}

	return nil, errMemoryInput
}
