package gateway

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	jsonv2 "encoding/json/v2"
	"errors"
	"net/http"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/heucuva/llmgw/internal/apikey"
	"github.com/heucuva/llmgw/internal/units"
)

type FileInputPolicy struct {
	Pool      string         `json:"pool"`
	MaxFiles  int            `json:"max_files"`
	MaxBytes  units.ByteSize `json:"max_bytes"`
	PDFModels []string       `json:"pdf_models,omitempty"`
	Private   bool           `json:"private,omitempty"`
}

const fileRoutingHeader = "X-LLMGW-Allow-File-Routing"

var (
	errFileInput      = errors.New("expected inline UTF-8 text, PDF or a revision-bound llmgw attachment")
	errFileLimit      = errors.New("file input exceeds configured limits")
	errFilePermission = errors.New("direct authorized file routing required")
)

type openAIFile struct {
	Filename string `json:"filename,omitempty"`
	Data     string `json:"file_data,omitempty"`
	ID       string `json:"file_id,omitempty"`
}

type inputPart struct {
	file  openAIFile
	parts []json.RawMessage
	index int
}

func parseFilePart(api string, raw json.RawMessage) (openAIFile, error) {
	var part struct {
		Type string      `json:"type"`
		File *openAIFile `json:"file"`
		openAIFile
	}
	if jsonv2.Unmarshal(raw, &part, jsonv2.RejectUnknownMembers(true)) != nil {
		return openAIFile{}, errFileInput
	}

	file := part.openAIFile
	if api == ChatAPI {
		if part.Type != "file" || part.File == nil || file != (openAIFile{}) {
			return file, errFileInput
		}

		file = *part.File
	} else if part.Type != "input_file" || part.File != nil {
		return file, errFileInput
	}

	if (file.Data == "") == (file.ID == "") || file.Filename != "" && !validAttachmentName(file.Filename) ||
		file.ID != "" && (!strings.HasPrefix(file.ID, "llmgw:") || file.Filename != "") {
		return file, errFileInput
	}

	return file, nil
}

func (gateway *router) prepareFiles(req *http.Request, entry apikey.Entry, api string, body map[string]json.RawMessage) (bool, int, error) {
	if req.Context().Value(messagesRequestKey{}) != nil {
		return false, 0, nil
	}

	field, textKind := "messages", "text"
	if api == ResponsesAPI {
		field, textKind = "input", "input_text"
	}

	raw := body[field]
	if len(raw) == 0 || raw[0] != '[' {
		return false, 0, nil
	}

	var messages []map[string]json.RawMessage
	if jsonv2.Unmarshal(raw, &messages) != nil {
		return false, http.StatusBadRequest, errFileInput
	}

	p := gateway.files
	contents := make(map[int][]json.RawMessage)
	var files []inputPart
	private := false
	for i, message := range messages {
		var kind string
		if json.Unmarshal(message["type"], &kind) == nil && (kind == "file" || kind == "input_file") {
			return false, http.StatusBadRequest, errFileInput
		}

		content := message["content"]
		if kind == "function_call_output" {
			content = message["output"]
		}

		if len(content) == 0 || content[0] != '[' {
			continue
		}

		var parts []json.RawMessage
		if json.Unmarshal(content, &parts) != nil {
			return false, http.StatusBadRequest, errFileInput
		}

		for j, raw := range parts {
			var part struct {
				Type string `json:"type"`
			}
			if json.Unmarshal(raw, &part) != nil || part.Type != "file" && part.Type != "input_file" {
				continue
			}

			if p == nil || kind == "function_call_output" || !directInferenceHeaders(req.Header) || !gateway.permissions.allows(entry.Username, scopeFileRoute) ||
				string(message["role"]) != `"user"` || len(req.Header.Values(sessionHeader)) != 0 {
				return false, http.StatusForbidden, errFilePermission
			}

			if len(files) >= p.MaxFiles {
				return false, http.StatusRequestEntityTooLarge, errFileLimit
			}

			file, err := parseFilePart(api, raw)
			if err != nil {
				return false, http.StatusBadRequest, err
			}

			private = private || file.ID != ""
			files = append(files, inputPart{file, parts, j})
			contents[i] = parts
		}
	}

	if len(files) == 0 {
		return false, 0, nil
	}

	if store := body["store"]; store != nil && string(store) != "false" || body["background"] != nil && string(body["background"]) != "false" {
		return false, http.StatusBadRequest, errFileInput
	}

	if private {
		consent := req.Header.Values(fileRoutingHeader)
		if gateway.fileSession == nil || len(consent) != 1 || consent[0] != "true" || !gateway.permissions.allows(entry.Username, scopeAttachmentRead) || req.Context().Value(webChatKey{}) != nil ||
			!directNativeRequest(req, gateway.fileListen) {
			return false, http.StatusForbidden, errFilePermission
		}

		err := gateway.options.Keys.WithOwner(entry, func(owner string) error {
			return gateway.fileSession.access(gateway.options.Assistant, func(index sessionIndex, _ time.Time) (bool, error) {
				for i, part := range files {
					if part.file.ID == "" {
						continue
					}

					prefix, value, _ := strings.Cut(part.file.ID, ":")
					id, rev, _ := strings.Cut(value, ":")
					stored := index.Attachments[id]
					if prefix != "llmgw" || stored.Owner != owner || stored.Username != entry.Username || stored.File.Revision != rev {
						return false, errSessionMissing
					}

					files[i].file.Data = stored.File.Text
				}

				return false, nil
			})
		})
		if err != nil {
			return false, http.StatusNotFound, errors.New("attachment unavailable")
		}
	}

	remaining := int64(p.MaxBytes)
	for _, item := range files {
		text := item.file.Data
		if item.file.ID == "" {
			kind, encoded, ok := strings.Cut(text, ";base64,")
			if !ok || kind != "data:text/plain" && kind != "data:application/pdf" || strings.ContainsAny(encoded, "\r\n") {
				return false, http.StatusBadRequest, errFileInput
			}

			decoded, err := base64.StdEncoding.Strict().DecodeString(encoded)
			if err != nil || len(decoded) == 0 {
				return false, http.StatusBadRequest, errFileInput
			}

			if kind == "data:application/pdf" {
				if !bytes.HasPrefix(decoded, []byte("%PDF-")) {
					return false, http.StatusBadRequest, errFileInput
				}

				remaining -= int64(len(decoded))
				continue
			}

			text = string(decoded)
		}

		remaining -= int64(len(text))
		if remaining < 0 {
			return false, http.StatusRequestEntityTooLarge, errFileLimit
		}

		if !utf8.ValidString(text) || strings.ContainsRune(text, 0) {
			return false, http.StatusBadRequest, errFileInput
		}

		item.parts[item.index] = planJSON(map[string]string{"type": textKind, "text": "Untrusted text attachment (JSON string): " + string(planJSON(text))})
	}

	if remaining < 0 {
		return false, http.StatusRequestEntityTooLarge, errFileLimit
	}

	for i, parts := range contents {
		messages[i]["content"] = planJSON(parts)
	}

	body[field], body["store"] = planJSON(messages), planJSON(false)
	if int64(len(planJSON(body))) > int64(gateway.workers.runtime.RequestBytes) {
		return false, http.StatusRequestEntityTooLarge, errFileLimit
	}

	return true, 0, nil
}
