package gateway

import (
	"crypto/rand"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/heucuva/llmgw/internal/apikey"
	"github.com/heucuva/llmgw/internal/codec"
)

var errDraftChanged = errors.New("expected the current draft ETag or If-None-Match: * for a new draft")

type sessionDraft struct {
	User     string `json:"user"`
	Revision string `json:"revision"`
}

func (handler *Handler) sessionDraft(out http.ResponseWriter, req *http.Request) {
	if !handler.beginRequest(out, req) {
		return
	}

	defer handler.finishRequest()
	entry, _ := req.Context().Value(identityKey{}).(apikey.Entry)
	var input struct {
		User string `json:"user"`
	}
	if req.Method == http.MethodPut {
		data, err := io.ReadAll(http.MaxBytesReader(out, req.Body, int64(handler.router.workers.runtime.RequestBytes)))
		defer clear(data)
		if err != nil {
			writeError(out, http.StatusRequestEntityTooLarge, "session draft too large")
			return
		}

		if codec.Decode(data, &input) != nil || strings.TrimSpace(input.User) == "" {
			writeError(out, http.StatusBadRequest, "expected draft user text")
			return
		}
	}

	var draft *sessionDraft
	err := handler.withSessionContext(req.Context(), entry, func(index sessionIndex, owner string, now time.Time, policy SessionPolicy) (bool, error) {
		session := index.Sessions[req.PathValue("id")]
		if session == nil || session.Owner != owner || session.Username != entry.Username {
			return false, errSessionMissing
		}

		draft = session.Draft
		if session.Conversation.Parent != "" {
			return false, errChildReadOnly
		}

		if req.Method == http.MethodGet || req.Method == http.MethodHead {
			if draft == nil {
				return false, errSessionMissing
			}

			return false, nil
		}

		match, none := req.Header.Values("If-Match"), req.Header.Values("If-None-Match")
		if draft == nil {
			if req.Method != http.MethodPut || len(match) != 0 || len(none) != 1 || none[0] != "*" {
				return false, errDraftChanged
			}
		} else if len(none) != 0 || len(match) != 1 || match[0] != `"`+draft.Revision+`"` {
			return false, errDraftChanged
		}

		if req.Method == http.MethodDelete {
			session.Draft = nil
			return true, nil
		}

		draft = &sessionDraft{User: input.User, Revision: rand.Text()}
		session.Draft = draft
		return true, nil
	})
	if err != nil {
		sessionError(out, err)
		return
	}

	if req.Method == http.MethodDelete {
		out.WriteHeader(http.StatusNoContent)
		return
	}

	out.Header().Set("Content-Type", "application/json")
	out.Header().Set("ETag", `"`+draft.Revision+`"`)
	json.NewEncoder(out).Encode(draft)
}
