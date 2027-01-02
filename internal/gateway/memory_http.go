package gateway

import (
	"context"
	"encoding/json"
	jsonv2 "encoding/json/v2"
	"io"
	"net/http"
	"slices"
	"time"

	"github.com/heucuva/llmgw/internal/apikey"
)

const (
	privateLibraryPath = "/v1/knowledge/private"
	groupLibraryPath   = "/v1/knowledge/groups/{group}"
	memoryRetrievePath = "/v1/memory/retrieve"
	memoryPausePath    = "/v1/memory/pause"
)

func (handler *Handler) registerMemory(register func(string, string, http.HandlerFunc), policy MemoryPolicy) {
	require := handler.router.permissions.require
	if policy.Recall != nil {
		register("GET "+memoryPausePath, scopeMemoryRead, require(scopeMemoryRecall, handler.memoryControl))
		register("PUT "+memoryPausePath, scopeMemoryRead, require(scopeMemoryWrite, require(scopeMemoryRecall, handler.memoryControl)))
		register("POST "+memoryRetrievePath, scopeMemoryRead, handler.retrieveMemory)
		register("GET /v1/sessions/{id}/turns/{turn}/recall", scopeSessionRead, require(scopeMemoryRead, require(scopeMemoryRecall, handler.memoryControl)))
	}

	if policy.Capture != nil {
		register("POST /v1/sessions/{id}/compact", scopeSessionRead, require(scopeSessionWrite, handler.compactSession))
	}

	if policy.Knowledge == nil {
		return
	}

	for _, base := range []string{privateLibraryPath, groupLibraryPath} {
		write := require(scopeKnowledgeWrite, handler.serveKnowledge)
		register("POST "+base+"/ingest", scopeKnowledgeRead, write)
		register("GET "+base+"/wiki", scopeKnowledgeRead, handler.serveKnowledge)
		register("GET "+base+"/wiki/{topic}", scopeKnowledgeRead, handler.serveKnowledge)
		register("GET "+base+"/facts/{id}", scopeKnowledgeRead, handler.serveKnowledge)
		register("PUT "+base+"/facts/{id}", scopeKnowledgeRead, write)
		register("DELETE "+base+"/facts/{id}", scopeKnowledgeRead, write)
		if policy.Recall != nil {
			register("POST "+base+"/search", scopeKnowledgeRead, handler.retrieveMemory)
		}
	}

	register("POST "+privateLibraryPath+"/facts/{id}/derive", scopeKnowledgeRead, require(scopeMemoryRead, require(scopeMemoryWrite, handler.serveKnowledge)))
	if policy.Recall != nil && policy.Recall.AllowActive {
		register("POST "+groupLibraryPath+"/ask", scopeKnowledgeRead, require(scopeChat, handler.retrieveMemory))
	}
}

func (handler *Handler) authorizeLibrary(req *http.Request, username string, edit bool) bool {
	handler.mu.Lock()
	listen, memory := handler.config.Listen, handler.config.Sessions.Memory
	handler.mu.Unlock()
	if req.Context().Value(webChatKey{}) != nil || !directNativeRequest(req, listen) || req.URL.ForceQuery {
		return false
	}

	if req.PathValue("group") == "" {
		return true
	}

	group, ok := memory.Knowledge.Groups[req.PathValue("group")]
	return ok && slices.Contains(group.Readers, username) && (!edit || slices.Contains(group.Editors, username))
}

func (handler *Handler) readMemory(out http.ResponseWriter, req *http.Request, target any) bool {
	data, err := io.ReadAll(http.MaxBytesReader(out, req.Body, int64(handler.Runtime().RequestBytes)))
	defer clear(data)
	if err != nil {
		writeError(out, http.StatusRequestEntityTooLarge, "memory request too large")
		return false
	}

	if jsonv2.Unmarshal(data, target, jsonv2.RejectUnknownMembers(true)) != nil {
		writeError(out, http.StatusBadRequest, errMemoryInput.Error())
		return false
	}

	return true
}

func memoryError(out http.ResponseWriter, err error) {
	switch err {
	case errMemoryInput:
		writeError(out, http.StatusBadRequest, err.Error())
	case errMemoryDenied:
		writeError(out, http.StatusForbidden, err.Error())
	case errFactMissing, errAttachmentMissing:
		writeError(out, http.StatusNotFound, err.Error())
	case errFactChanged, errAttachmentChanged:
		writeError(out, http.StatusPreconditionFailed, err.Error())
	case errFactConflict, errMemoryPaused, errNoteRevision:
		writeError(out, http.StatusConflict, err.Error())
	case errKnowledgeQuota, errNoteQuota:
		writeError(out, http.StatusInsufficientStorage, err.Error())
	case errMemoryEmbedding:
		writeError(out, http.StatusBadGateway, err.Error())
	case errMemoryLimit:
		writeError(out, http.StatusTooManyRequests, err.Error())
	case errMemoryBudget:
		writeError(out, http.StatusRequestEntityTooLarge, err.Error())
	default:
		sessionError(out, err)
	}
}

func (handler *Handler) serveKnowledge(out http.ResponseWriter, req *http.Request) {
	if !handler.beginRequest(out, req) {
		return
	}

	defer handler.finishRequest()
	entry, _ := req.Context().Value(identityKey{}).(apikey.Entry)
	read := req.Method == http.MethodGet || req.Method == http.MethodHead
	derive := req.Pattern == "POST "+privateLibraryPath+"/facts/{id}/derive"
	if !handler.authorizeLibrary(req, entry.Username, !read && !derive) {
		memoryError(out, errMemoryDenied)
		return
	}

	group, id := req.PathValue("group"), req.PathValue("id")
	settings := handler.memorySettings()
	var inputs []knowledgeInput
	if read || derive || req.Method == http.MethodDelete {
		if req.ContentLength != 0 {
			memoryError(out, errMemoryInput)
			return
		}
	} else if id == "" {
		var batch struct {
			Facts []knowledgeInput `json:"facts"`
		}
		if !handler.readMemory(out, req, &batch) {
			return
		}

		inputs = batch.Facts
		if len(inputs) == 0 || len(inputs) > settings.Memory.Knowledge.MaxFacts {
			memoryError(out, errMemoryInput)
			return
		}
	} else {
		var input knowledgeInput
		if !handler.readMemory(out, req, &input) {
			return
		}

		inputs = []knowledgeInput{input}
	}

	for _, input := range inputs {
		if input.Attachment != nil && (settings.Attachments == nil || !handler.router.permissions.allows(entry.Username, scopeAttachmentRead)) ||
			input.Recall && (settings.Memory.Recall == nil || !handler.router.permissions.allows(entry.Username, scopeMemoryRecall)) {
			memoryError(out, errMemoryDenied)
			return
		}
	}

	var result any
	var tag string
	status := http.StatusOK
	err := handler.withSessions(entry, func(index sessionIndex, owner string, now time.Time, policy SessionPolicy) (bool, error) {
		library, err := index.library(group, owner, entry.Username)
		if err != nil {
			return false, err
		}

		fact, found := library.Facts[id]
		if id != "" && !found {
			return false, errFactMissing
		}

		if read {
			if id == "" {
				result = map[string]any{"data": library.wiki(req.PathValue("topic"))}
			} else {
				result, tag = fact, fact.Revision
			}

			return false, nil
		}

		if found {
			match := req.Header.Values("If-Match")
			if len(match) != 1 || match[0] != `"`+fact.Revision+`"` || len(req.Header.Values("If-None-Match")) != 0 {
				return false, errFactChanged
			}
		}

		if derive {
			if library.conflicts()[fact.claim()] {
				return false, errFactConflict
			}

			note, err := index.deriveNote(owner, entry.Username, fact, *policy.Memory, now)
			result, tag = note, note.Revision
			return true, err
		}

		remove := req.Method == http.MethodDelete
		if remove {
			delete(library.Facts, id)
			status = http.StatusNoContent
		} else {
			imported := make([]knowledgeFact, 0, len(inputs))
			for _, input := range inputs {
				current, err := index.ingestFact(input, fact, owner, entry.Username, now, policy.Memory.Knowledge)
				if err != nil {
					return false, err
				}

				library.Facts[current.ID] = current
				imported = append(imported, current)
			}

			if err := library.checkQuota(policy.Memory.Knowledge); err != nil {
				return false, err
			}

			if found {
				fact = imported[0]
				result, tag = fact, fact.Revision
			} else {
				result, status = map[string]any{"data": imported}, http.StatusCreated
			}
		}

		if group != "" {
			index.Groups[group] = library
		} else {
			index.Private[owner] = library
			if found {
				index.forgetReasons(owner, entry.Username, "fact", id)
				if err := index.syncDerived(owner, entry.Username, fact, *policy.Memory, now, remove); err != nil {
					return false, err
				}
			}
		}

		return true, nil
	})
	if err != nil {
		memoryError(out, err)
		return
	}

	if status == http.StatusNoContent {
		out.WriteHeader(status)
		return
	}

	if tag != "" {
		out.Header().Set("ETag", `"`+tag+`"`)
	}

	out.Header().Set("Content-Type", "application/json")
	out.WriteHeader(status)
	json.NewEncoder(out).Encode(result)
}

func (handler *Handler) retrieveMemory(out http.ResponseWriter, req *http.Request) {
	if !handler.beginRequest(out, req) {
		return
	}

	defer handler.finishRequest()
	entry, _ := req.Context().Value(identityKey{}).(apikey.Entry)
	if !handler.authorizeLibrary(req, entry.Username, false) {
		memoryError(out, errMemoryDenied)
		return
	}

	var input struct {
		memorySelection
		Query        string `json:"query"`
		Agent        string `json:"agent"`
		AllowRouting bool   `json:"allow_note_routing"`
	}
	if !handler.readMemory(out, req, &input) {
		return
	}

	personal := req.Pattern == "POST "+memoryRetrievePath
	ask := req.Pattern == "POST "+groupLibraryPath+"/ask"
	if input.validate(input.Query) != nil || !personal && (input.IncludeKnowledge || input.filter() != (NoteOrganization{}) || input.Agent != "") ||
		input.AllowRouting != ask || len(req.Header.Values(sessionHeader)) != 0 {
		memoryError(out, errMemoryInput)
		return
	}

	if input.Agent != "" && !handler.router.agents[input.Agent].allows(entry.Username) ||
		ask && !handler.router.permissions.allows(entry.Username, scopeMemoryAttach) || handler.allowSelection(entry.Username, input.memorySelection) != nil {
		memoryError(out, errMemoryDenied)
		return
	}

	var candidates []memoryHit
	group := req.PathValue("group")
	err := handler.withSessions(entry, func(index sessionIndex, owner string, _ time.Time, _ SessionPolicy) (bool, error) {
		if index.paused(owner, entry.Username) {
			return false, errMemoryPaused
		}

		if personal {
			candidates = index.noteCandidates(owner, entry.Username, input.Agent, input.memorySelection)
		} else {
			library, err := index.library(group, owner, entry.Username)
			if err != nil {
				return false, err
			}

			candidates = library.candidates()
		}

		return false, nil
	})
	if err != nil {
		memoryError(out, err)
		return
	}

	ctx, cancel := context.WithTimeout(req.Context(), time.Duration(handler.Runtime().RequestTimeout))
	defer cancel()
	hits, err := handler.rankMemory(ctx, entry, group, input.Query, input.Mode, candidates, ask, input.Agent)
	if err != nil {
		memoryError(out, err)
		return
	}

	if err := handler.checkMemoryHits(entry, group, hits); err != nil {
		memoryError(out, err)
		return
	}

	result := map[string]any{"data": hits}
	if ask {
		if len(hits) == 0 {
			memoryError(out, errFactMissing)
			return
		}

		answer, status := handler.router.sessionAnswer(ctx, conversation{}, handler.router.prompts.memoryPrompt(input.Query, hits), 0)
		if status != http.StatusOK {
			writeError(out, status, "group question failed")
			return
		}

		result["answer"] = answer
	}

	out.Header().Set("Content-Type", "application/json")
	json.NewEncoder(out).Encode(result)
}

func (index sessionIndex) forgetReasons(owner, username, source, id string) {
	for _, session := range index.Sessions {
		if session.Owner != owner || session.Username != username {
			continue
		}

		for turn, reasons := range session.Recalls {
			session.Recalls[turn] = slices.DeleteFunc(reasons, func(reason memoryReason) bool {
				return reason.Source == source && reason.ID == id
			})
		}
	}
}

func (index sessionIndex) currentReasons(owner, username, group string, reasons []memoryReason) []memoryReason {
	var library knowledgeLibrary
	var conflicts map[claimKey]bool
	result := make([]memoryReason, 0, len(reasons))
	for _, reason := range reasons {
		switch reason.Source {
		case "fact":
			if conflicts == nil {
				if group != "" {
					library = index.Groups[group]
				} else if index.Private[owner].Username == username {
					library = index.Private[owner]
				}

				conflicts = library.conflicts()
			}

			fact := library.Facts[reason.ID]
			if fact.Revision != reason.Revision || !fact.Recall || conflicts[fact.claim()] {
				continue
			}
		case "note":
			if group != "" {
				continue
			}

			stored := index.Notes[reason.ID]
			if stored.Owner != owner || stored.Username != username || stored.Note.Revision != reason.Revision || !stored.Note.Recall {
				continue
			}
		}

		result = append(result, reason)
	}

	return result
}

func (handler *Handler) checkMemoryHits(entry apikey.Entry, group string, hits []memoryHit) error {
	return handler.withSessions(entry, func(index sessionIndex, owner string, _ time.Time, _ SessionPolicy) (bool, error) {
		if index.paused(owner, entry.Username) {
			return false, errMemoryPaused
		}

		var reasons []memoryReason
		for _, hit := range hits {
			reasons = append(reasons, hit.memoryReason)
		}

		if len(index.currentReasons(owner, entry.Username, group, reasons)) != len(reasons) {
			return false, errNoteRevision
		}

		return false, nil
	})
}

func (handler *Handler) memoryControl(out http.ResponseWriter, req *http.Request) {
	if !handler.beginRequest(out, req) {
		return
	}

	defer handler.finishRequest()
	entry, _ := req.Context().Value(identityKey{}).(apikey.Entry)
	if !handler.authorizeLibrary(req, entry.Username, false) {
		memoryError(out, errMemoryDenied)
		return
	}

	var input struct {
		Paused *bool `json:"paused"`
	}
	if req.Method == http.MethodPut {
		if !handler.readMemory(out, req, &input) {
			return
		}

		if input.Paused == nil {
			memoryError(out, errMemoryInput)
			return
		}
	} else if req.ContentLength != 0 {
		memoryError(out, errMemoryInput)
		return
	}

	var result any
	err := handler.withSessions(entry, func(index sessionIndex, owner string, _ time.Time, policy SessionPolicy) (bool, error) {
		if turn := req.PathValue("turn"); turn != "" {
			session := index.Sessions[req.PathValue("id")]
			if session == nil || session.Owner != owner || session.Username != entry.Username || session.Recalls[turn] == nil {
				return false, errSessionMissing
			}

			reasons := session.Recalls[turn]
			if policy.Memory.Knowledge == nil || !handler.router.permissions.allows(entry.Username, scopeKnowledgeRead) {
				reasons = slices.DeleteFunc(slices.Clone(reasons), func(reason memoryReason) bool { return reason.Source == "fact" })
			}

			result = map[string]any{"data": index.currentReasons(owner, entry.Username, "", reasons)}
			return false, nil
		}

		if input.Paused != nil {
			if *input.Paused {
				index.Paused[owner] = entry.Username
			} else {
				delete(index.Paused, owner)
			}
		}

		result = map[string]bool{"paused": index.paused(owner, entry.Username)}
		return input.Paused != nil, nil
	})
	if err != nil {
		memoryError(out, err)
		return
	}

	out.Header().Set("Content-Type", "application/json")
	json.NewEncoder(out).Encode(result)
}
