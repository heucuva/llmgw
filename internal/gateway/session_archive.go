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

const sessionArchiveVersion = 1

var (
	errSessionArchive = errors.New("invalid or inaccessible session archive")
	errArchiveLimit   = errors.New("session archive exceeds transfer size limit")
)

type sessionArchive struct {
	Version int           `json:"version"`
	Title   string        `json:"title"`
	Turns   []archiveTurn `json:"turns"`
}

type archiveTurn struct {
	User      string `json:"user"`
	Assistant string `json:"assistant"`
}

func (handler *Handler) transferSession(out http.ResponseWriter, req *http.Request) {
	if !handler.beginRequest(out, req) {
		return
	}

	defer handler.finishRequest()
	entry, _ := req.Context().Value(identityKey{}).(apikey.Entry)
	id := req.PathValue("id")
	settings := handler.router.workers.runtime
	limit := min(int64(settings.RequestBytes), int64(handler.config.Sessions.QuotaBytes))
	var sealed []byte
	if id == "" {
		var err error
		sealed, err = io.ReadAll(http.MaxBytesReader(out, req.Body, limit))
		if err != nil {
			writeError(out, http.StatusRequestEntityTooLarge, errArchiveLimit.Error())
			return
		}
	}

	var receipt conversation
	err := handler.withSessions(entry, func(index sessionIndex, owner string, now time.Time, policy SessionPolicy) (bool, error) {
		box, err := handler.router.options.Assistant.SessionArchiveCipher()
		if err != nil {
			return false, err
		}

		if id != "" {
			session := index.Sessions[id]
			if session == nil || session.Owner != owner || session.Username != entry.Username {
				return false, errSessionMissing
			}

			chat := session.Conversation
			if chat.Parent != "" {
				return false, errChildReadOnly
			}

			if !sessionMatch(req, chat) {
				return false, errSessionChanged
			}

			archive := sessionArchive{Version: sessionArchiveVersion, Title: chat.Title, Turns: make([]archiveTurn, len(chat.Turns))}
			for position, turn := range chat.Turns {
				archive.Turns[position] = archiveTurn{User: turn.User, Assistant: turn.Assistant}
			}

			plain := planJSON(archive)
			defer clear(plain)
			if int64(len(plain)) > min(limit, int64(settings.ReplyBytes))-int64(box.Overhead()) {
				return false, errArchiveLimit
			}

			sealed = box.Seal(nil, nil, plain, []byte(owner))
			return false, nil
		}

		plain, err := box.Open(nil, nil, sealed, []byte(owner))
		defer clear(plain)
		var archive sessionArchive
		if err != nil || codec.Decode(plain, &archive) != nil || archive.Version != sessionArchiveVersion || archive.Turns == nil {
			return false, errSessionArchive
		}

		chat := conversation{ID: rand.Text(), Title: archive.Title, Created: now}
		for _, pair := range archive.Turns {
			if strings.TrimSpace(pair.User) == "" || strings.TrimSpace(pair.Assistant) == "" {
				return false, errSessionArchive
			}

			chat.Turns = append(chat.Turns, sessionTurn{ID: rand.Text(), Cursor: rand.Text(), User: pair.User, Assistant: pair.Assistant})
		}

		chat.touch(now, policy)
		index.Sessions[chat.ID] = &storedSession{Owner: owner, Username: entry.Username, Conversation: chat}
		receipt = chat
		receipt.Turns = nil
		return true, nil
	})
	switch {
	case errors.Is(err, errArchiveLimit):
		writeError(out, http.StatusRequestEntityTooLarge, errArchiveLimit.Error())
	case errors.Is(err, errSessionArchive):
		writeError(out, http.StatusBadRequest, errSessionArchive.Error())
	case err != nil:
		sessionError(out, err)
	case id != "":
		out.Header().Set("Content-Type", "application/octet-stream")
		out.Header().Set("Content-Disposition", `attachment; filename="conversation.llmgw"`)
		out.Write(sealed)
	default:
		out.Header().Set("Location", "/v1/sessions/"+receipt.ID)
		out.Header().Set("Content-Type", "application/json")
		out.Header().Set("ETag", `"`+receipt.Revision+`"`)
		out.WriteHeader(http.StatusCreated)
		json.NewEncoder(out).Encode(receipt)
	}
}
