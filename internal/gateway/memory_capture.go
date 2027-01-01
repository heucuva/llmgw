package gateway

import (
	"crypto/rand"
	"encoding/json"
	"log"
	"net/http"
	"time"

	"github.com/heucuva/llmgw/internal/apikey"
)

func (handler *Handler) allowCapture(req *http.Request, username string) bool {
	memory := handler.localMemoryPolicy(req, username, scopeMemoryCapture)
	return memory != nil && memory.Capture != nil && req.Context().Value(webChatKey{}) == nil &&
		handler.router.permissions.allows(username, scopeMemoryRead) && handler.router.permissions.allows(username, scopeMemoryWrite)
}

type compactionReceipt struct {
	ContextStart int `json:"context_start"`
	Drafts       int `json:"drafts"`
	Excluded     int `json:"excluded"`
}

func (index sessionIndex) compactSession(session *storedSession, policy MemoryPolicy, now time.Time, capture bool) (compactionReceipt, error) {
	chat := &session.Conversation
	end := max(session.ContextStart, len(chat.Turns)-policy.Capture.KeepTurns)
	result := compactionReceipt{ContextStart: end}
	if end == session.ContextStart {
		return result, nil
	}

	if capture {
		for _, turn := range chat.Turns[session.ContextStart:end] {
			if memorySecret(turn.User) {
				result.Excluded++
				continue
			}

			note := memoryNote{
				NoteOrganization: NoteOrganization{Kind: "daily", Date: now.UTC().Format(time.DateOnly), Agent: chat.Agent},
				ID:               rand.Text(), Revision: rand.Text(), Created: now, Updated: now, Text: turn.User, Draft: true,
			}
			if err := index.saveNote(policy, storedNote{Owner: session.Owner, Username: session.Username, Note: note}, nil); err != nil {
				return compactionReceipt{}, err
			}

			result.Drafts++
		}
	}

	// The encrypted transaction publishes the drafts and context boundary
	// together. The transcript and idempotency records are not truncated.
	session.ContextStart, chat.contextStart = end, end
	session.ResponseID = ""
	chat.Revision = rand.Text()
	return result, nil
}

func (handler *Handler) compactSession(out http.ResponseWriter, req *http.Request) {
	if !handler.beginRequest(out, req) {
		return
	}

	defer handler.finishRequest()
	entry, _ := req.Context().Value(identityKey{}).(apikey.Entry)
	if !handler.allowCapture(req, entry.Username) {
		memoryError(out, errMemoryDenied)
		return
	}

	var input struct {
		Capture *bool `json:"capture"`
	}
	if !handler.readMemory(out, req, &input) {
		return
	}

	if input.Capture == nil {
		memoryError(out, errMemoryInput)
		return
	}

	var result compactionReceipt
	var tag string
	err := handler.withSessions(entry, func(index sessionIndex, owner string, now time.Time, policy SessionPolicy) (bool, error) {
		id := req.PathValue("id")
		session := index.Sessions[id]
		if session == nil || session.Owner != owner || session.Username != entry.Username {
			return false, errSessionMissing
		}

		chat := session.Conversation
		if !sessionMatch(req, chat) || len(req.Header.Values("If-None-Match")) != 0 {
			return false, errSessionChanged
		}

		handler.mu.Lock()
		busy := handler.turns[id] != nil
		handler.mu.Unlock()
		if busy || chat.Parent != "" || chat.Archived || session.Pending != nil {
			return false, errTurnConflict
		}

		var err error
		result, err = index.compactSession(session, *policy.Memory, now, *input.Capture)
		tag = session.Conversation.Revision
		return tag != chat.Revision, err
	})
	if err != nil {
		memoryError(out, err)
		return
	}

	out.Header().Set("Content-Type", "application/json")
	out.Header().Set("ETag", `"`+tag+`"`)
	json.NewEncoder(out).Encode(result)
}

func (index sessionIndex) maintainMemory(policy MemoryPolicy, now time.Time) bool {
	changed := false
	for id, stored := range index.Notes {
		if capture := policy.Capture; capture != nil && stored.Note.Draft && !stored.Note.Created.Add(time.Duration(capture.DraftTTL)).After(now) {
			delete(index.Notes, id)
			changed = true
			continue
		}

		if evidence := policy.Evidence; evidence != nil && stored.Evidence != nil && len(stored.Evidence.History) > evidence.MaxRevisions {
			stored.Evidence.History = stored.Evidence.History[:evidence.MaxRevisions]
			changed = true
		}
	}

	if knowledge := policy.Knowledge; knowledge != nil {
		for _, libraries := range []map[string]knowledgeLibrary{index.Private, index.Groups} {
			for _, library := range libraries {
				for id, fact := range library.Facts {
					if len(fact.History) > knowledge.MaxRevisions {
						fact.History = fact.History[:knowledge.MaxRevisions]
						library.Facts[id] = fact
						changed = true
					}
				}
			}
		}
	}

	return changed
}

func startMemoryMaintenance(policy SessionPolicy, store *apikey.AssistantStore, logger *log.Logger) *assistantWorker {
	worker, ctx := newAssistantWorker()
	go func() {
		defer close(worker.done)
		ticker := time.NewTicker(time.Duration(policy.Memory.MaintenanceInterval))
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				err := policy.access(store, func(index sessionIndex, now time.Time) (bool, error) {
					return index.maintainMemory(*policy.Memory, now), nil
				})
				if err != nil && logger != nil {
					logger.Print("memory maintenance unavailable; retrying at next interval")
				}
			}
		}
	}()
	return worker
}
