package gateway

import (
	"crypto/rand"
	"encoding/json"
	jsonv2 "encoding/json/v2"
	"errors"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/heucuva/llmgw/internal/apikey"
)

var (
	errAttachmentMissing = errors.New("attachment unavailable")
	errAttachmentChanged = errors.New("expected the current attachment ETag in If-Match")
)

func (handler *Handler) serveAttachment(out http.ResponseWriter, req *http.Request) {
	if !handler.beginRequest(out, req) {
		return
	}

	defer handler.finishRequest()
	handler.mu.Lock()
	listen := handler.config.Listen
	handler.mu.Unlock()
	if !directNativeRequest(req, listen) {
		writeError(out, http.StatusForbidden, "direct local attachment access required")
		return
	}

	var file attachment
	if req.Method == http.MethodPost {
		data, err := io.ReadAll(http.MaxBytesReader(out, req.Body, int64(handler.Runtime().RequestBytes)))
		defer clear(data)
		if err != nil {
			writeError(out, http.StatusRequestEntityTooLarge, "attachment request too large")
			return
		}

		var input struct {
			Name string  `json:"name"`
			Text *string `json:"text"`
		}
		if jsonv2.Unmarshal(data, &input, jsonv2.RejectUnknownMembers(true)) != nil || !validAttachmentName(input.Name) || input.Text == nil || strings.ContainsRune(*input.Text, 0) {
			writeError(out, http.StatusBadRequest, "expected a filename and UTF-8 text without NUL characters")
			return
		}

		file = attachment{
			attachmentInfo: attachmentInfo{ID: rand.Text(), Revision: rand.Text(), Name: input.Name, Bytes: len(*input.Text)},
			Text:           *input.Text,
		}
	} else if req.ContentLength != 0 {
		writeError(out, http.StatusBadRequest, "expected an empty request body")
		return
	}

	entry, _ := req.Context().Value(identityKey{}).(apikey.Entry)
	id := req.PathValue("id")
	var items []attachmentInfo
	err := handler.withSessions(entry, func(index sessionIndex, owner string, now time.Time, policy SessionPolicy) (bool, error) {
		if req.Method == http.MethodPost {
			file.Created = now
			return true, index.addAttachment(*policy.Attachments, storedAttachment{Owner: owner, Username: entry.Username, File: file})
		}

		if id == "" {
			items = index.listAttachments(owner, entry.Username)
			return false, nil
		}

		stored, exists := index.Attachments[id]
		if !exists || stored.Owner != owner || stored.Username != entry.Username {
			return false, errAttachmentMissing
		}

		file = stored.File
		if req.Method != http.MethodDelete {
			return false, nil
		}

		match := req.Header.Values("If-Match")
		if len(match) != 1 || match[0] != `"`+file.Revision+`"` || len(req.Header.Values("If-None-Match")) != 0 {
			return false, errAttachmentChanged
		}

		delete(index.Attachments, id)
		return true, nil
	})
	if err != nil {
		switch {
		case errors.Is(err, errAttachmentMissing):
			writeError(out, http.StatusNotFound, err.Error())
		case errors.Is(err, errAttachmentChanged):
			writeError(out, http.StatusPreconditionFailed, err.Error())
		case errors.Is(err, errAttachmentExists):
			writeError(out, http.StatusConflict, err.Error())
		case errors.Is(err, errAttachmentLarge):
			writeError(out, http.StatusRequestEntityTooLarge, err.Error())
		case errors.Is(err, errAttachmentQuota):
			writeError(out, http.StatusInsufficientStorage, err.Error())
		default:
			sessionError(out, err)
		}

		return
	}

	if req.Method == http.MethodDelete {
		out.WriteHeader(http.StatusNoContent)
		return
	}

	out.Header().Set("Content-Type", "application/json")
	if items != nil {
		json.NewEncoder(out).Encode(map[string][]attachmentInfo{"data": items})
		return
	}

	out.Header().Set("ETag", `"`+file.Revision+`"`)
	if req.Method == http.MethodPost {
		out.Header().Set("Location", "/v1/attachments/"+file.ID)
		out.WriteHeader(http.StatusCreated)
		json.NewEncoder(out).Encode(file.attachmentInfo)
		return
	}

	json.NewEncoder(out).Encode(file)
}
