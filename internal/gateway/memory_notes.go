package gateway

import (
	"cmp"
	"crypto/rand"
	"encoding/json"
	jsonv2 "encoding/json/v2"
	"errors"
	"io"
	"maps"
	"net/http"
	"slices"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/heucuva/llmgw/internal/apikey"
	"github.com/heucuva/llmgw/internal/codec"
	"github.com/heucuva/llmgw/internal/units"
)

var (
	errNoteMissing = errors.New("memory note unavailable")
	errNoteChanged = errors.New("expected the current note ETag in If-Match")
	errNoteQuota   = errors.New("memory note quota reached")
)

type MemoryPolicy struct {
	MaxNotes int                 `json:"max_notes"`
	MaxBytes units.ByteSize      `json:"max_bytes"`
	Recall   *MemoryRecallPolicy `json:"recall,omitempty"`
}

type MemoryRecallPolicy struct {
	MaxResults  int            `json:"max_results"`
	MaxBytes    units.ByteSize `json:"max_bytes"`
	AllowAttach bool           `json:"allow_attach,omitempty"`
}

type storedNote struct {
	Owner    string     `json:"owner"`
	Username string     `json:"username"`
	Note     memoryNote `json:"note"`
}

type memoryNote struct {
	ID       string    `json:"id"`
	Revision string    `json:"revision"`
	Created  time.Time `json:"created_at"`
	Updated  time.Time `json:"updated_at"`
	Text     string    `json:"text,omitempty"`
	Recall   bool      `json:"recall,omitempty"`
}

func (stored storedNote) valid(id string) bool {
	note := stored.Note
	return apikey.ValidName(stored.Owner) && apikey.ValidName(stored.Username) && id == note.ID && apikey.ValidName(id) &&
		apikey.ValidName(note.Revision) && !note.Created.IsZero() && !note.Updated.Before(note.Created) && strings.TrimSpace(note.Text) != ""
}

func compareNotes(left, right memoryNote) int {
	if order := right.Updated.Compare(left.Updated); order != 0 {
		return order
	}

	return strings.Compare(left.ID, right.ID)
}

func (index sessionIndex) listNotes(owner, username, query string) []memoryNote {
	items := make([]memoryNote, 0)
	for _, stored := range index.Notes {
		if stored.Owner != owner || stored.Username != username || query != "" && !strings.Contains(strings.ToLower(stored.Note.Text), query) {
			continue
		}

		metadata := stored.Note
		metadata.Text = ""
		items = append(items, metadata)
	}

	slices.SortFunc(items, compareNotes)
	return items
}

type noteMatch struct {
	memoryNote
	MatchedTerms []string `json:"matched_terms"`
}

func noteSeparator(char rune) bool {
	return !unicode.IsLetter(char) && !unicode.IsNumber(char)
}

func (index sessionIndex) recallNotes(owner, username string, terms map[string]bool, limits MemoryRecallPolicy) []noteMatch {
	matches := make([]noteMatch, 0)
	for _, stored := range index.Notes {
		if stored.Owner != owner || stored.Username != username || !stored.Note.Recall ||
			units.ByteSize(len(stored.Note.Text)) > limits.MaxBytes {
			continue
		}

		found := make(map[string]bool)
		for word := range strings.FieldsFuncSeq(stored.Note.Text, noteSeparator) {
			term := strings.ToLower(word)
			if terms[term] {
				found[term] = true
			}
		}

		if len(found) > 0 {
			matches = append(matches, noteMatch{memoryNote: stored.Note, MatchedTerms: slices.Sorted(maps.Keys(found))})
		}
	}

	slices.SortFunc(matches, func(left, right noteMatch) int {
		if order := cmp.Compare(len(right.MatchedTerms), len(left.MatchedTerms)); order != 0 {
			return order
		}

		return compareNotes(left.memoryNote, right.memoryNote)
	})
	selected := matches[:0]
	remaining := limits.MaxBytes
	for _, match := range matches {
		size := units.ByteSize(len(match.Text))
		if size > remaining {
			continue
		}

		selected = append(selected, match)
		remaining -= size
		if len(selected) == limits.MaxResults || remaining == 0 {
			break
		}
	}

	return selected
}

func (index sessionIndex) saveNote(policy MemoryPolicy, stored storedNote) error {
	previous, exists := index.Notes[stored.Note.ID]
	if !exists || len(stored.Note.Text) > len(previous.Note.Text) {
		count, size := 1, len(stored.Note.Text)
		for id, other := range index.Notes {
			if id != stored.Note.ID && other.Owner == stored.Owner && other.Username == stored.Username {
				count++
				size += len(other.Note.Text)
			}
		}

		if count > policy.MaxNotes || units.ByteSize(size) > policy.MaxBytes {
			return errNoteQuota
		}
	}

	index.Notes[stored.Note.ID] = stored
	return nil
}

func (handler *Handler) recallPolicy(req *http.Request, username string) *MemoryRecallPolicy {
	handler.mu.Lock()
	listen, memory := handler.config.Listen, handler.config.Sessions.Memory
	handler.mu.Unlock()
	if memory == nil || !handler.router.permissions.allows(username, scopeMemoryRecall) ||
		req.URL.ForceQuery || !directNativeRequest(req, listen) {
		return nil
	}

	return memory.Recall
}

func (handler *Handler) serveMemoryNote(out http.ResponseWriter, req *http.Request) {
	if !handler.beginRequest(out, req) {
		return
	}

	defer handler.finishRequest()
	entry, _ := req.Context().Value(identityKey{}).(apikey.Entry)
	id := req.PathValue("id")
	search := req.Pattern == "POST /v1/memory/notes/search"
	recall := req.Pattern == "POST /v1/memory/notes/recall"
	if recall && handler.recallPolicy(req, entry.Username) == nil {
		writeError(out, http.StatusForbidden, "direct local memory recall permission required")
		return
	}

	var text, query string
	var eligible bool
	var terms map[string]bool
	if req.Method == http.MethodPost || req.Method == http.MethodPut {
		data, err := io.ReadAll(http.MaxBytesReader(out, req.Body, int64(handler.Runtime().RequestBytes)))
		defer clear(data)
		if err != nil {
			writeError(out, http.StatusRequestEntityTooLarge, "memory request too large")
			return
		}

		if search || recall {
			var input struct {
				Query string `json:"query"`
			}
			if !utf8.Valid(data) || codec.Decode(data, &input) != nil || strings.TrimSpace(input.Query) == "" {
				writeError(out, http.StatusBadRequest, "expected a memory search query")
				return
			}

			query = strings.ToLower(strings.TrimSpace(input.Query))
			if recall {
				terms = make(map[string]bool)
				for word := range strings.FieldsFuncSeq(query, noteSeparator) {
					terms[word] = true
				}

				if len(terms) == 0 {
					writeError(out, http.StatusBadRequest, "expected at least one word for memory recall")
					return
				}
			}
		} else {
			var input struct {
				Text   string `json:"text"`
				Recall bool   `json:"recall"`
			}
			if jsonv2.Unmarshal(data, &input, jsonv2.RejectUnknownMembers(true)) != nil || strings.TrimSpace(input.Text) == "" {
				writeError(out, http.StatusBadRequest, "expected memory note text")
				return
			}

			if input.Recall && handler.recallPolicy(req, entry.Username) == nil {
				writeError(out, http.StatusForbidden, "direct local memory recall permission required")
				return
			}

			text, eligible = input.Text, input.Recall
		}
	}

	var note memoryNote
	var items []memoryNote
	var matches []noteMatch
	err := handler.withSessions(entry, func(index sessionIndex, owner string, now time.Time, policy SessionPolicy) (bool, error) {
		if recall {
			matches = index.recallNotes(owner, entry.Username, terms, *policy.Memory.Recall)
			return false, nil
		}

		if id == "" && text == "" {
			items = index.listNotes(owner, entry.Username, query)
			return false, nil
		}

		if id == "" {
			note = memoryNote{ID: rand.Text(), Created: now}
		} else {
			stored, exists := index.Notes[id]
			if !exists || stored.Owner != owner || stored.Username != entry.Username {
				return false, errNoteMissing
			}

			note = stored.Note
			if req.Method == http.MethodGet || req.Method == http.MethodHead {
				return false, nil
			}

			match := req.Header.Values("If-Match")
			if len(match) != 1 || match[0] != `"`+note.Revision+`"` || len(req.Header.Values("If-None-Match")) != 0 {
				return false, errNoteChanged
			}

			if req.Method == http.MethodDelete {
				delete(index.Notes, id)
				return true, nil
			}
		}

		note.Text, note.Recall = text, eligible
		note.Revision, note.Updated = rand.Text(), now
		if now.Before(note.Created) {
			note.Updated = note.Created
		}

		return true, index.saveNote(*policy.Memory, storedNote{Owner: owner, Username: entry.Username, Note: note})
	})
	if err != nil {
		switch {
		case errors.Is(err, errNoteMissing):
			writeError(out, http.StatusNotFound, err.Error())
		case errors.Is(err, errNoteChanged):
			writeError(out, http.StatusPreconditionFailed, err.Error())
		case errors.Is(err, errNoteQuota):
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
	if recall {
		json.NewEncoder(out).Encode(map[string][]noteMatch{"data": matches})
		return
	}

	if items != nil {
		json.NewEncoder(out).Encode(map[string][]memoryNote{"data": items})
		return
	}

	out.Header().Set("ETag", `"`+note.Revision+`"`)
	if req.Method == http.MethodPost {
		out.Header().Set("Location", "/v1/memory/notes/"+note.ID)
		out.WriteHeader(http.StatusCreated)
	}

	json.NewEncoder(out).Encode(note)
}
