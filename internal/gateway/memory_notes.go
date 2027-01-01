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
	errNoteMissing     = errors.New("memory note unavailable")
	errNoteChanged     = errors.New("expected the current note ETag in If-Match")
	errNoteQuota       = errors.New("memory note quota reached")
	errEvidenceDenied  = errors.New("direct local memory evidence access required")
	errEvidenceSources = errors.New("an enrolled note requires an explicit sources array")
	errEvidenceQuota   = errors.New("memory evidence quota reached")
)

const noteEvidencePath = "/v1/memory/notes/{id}/evidence"

type MemoryPolicy struct {
	MaxNotes            int                   `json:"max_notes"`
	MaxBytes            units.ByteSize        `json:"max_bytes"`
	Recall              *MemoryRecallPolicy   `json:"recall,omitempty"`
	Evidence            *MemoryEvidencePolicy `json:"evidence,omitempty"`
	Capture             *MemoryCapturePolicy  `json:"capture,omitempty"`
	Knowledge           *KnowledgePolicy      `json:"knowledge,omitempty"`
	MaintenanceInterval units.Duration        `json:"maintenance_interval,omitempty"`
}

type MemoryEvidencePolicy struct {
	MaxRevisions int            `json:"max_revisions"`
	MaxBytes     units.ByteSize `json:"max_bytes"`
}

type MemoryRecallPolicy struct {
	MaxResults     int            `json:"max_results"`
	MaxBytes       units.ByteSize `json:"max_bytes"`
	AllowAttach    bool           `json:"allow_attach,omitempty"`
	AllowActive    bool           `json:"allow_active,omitempty"`
	EmbeddingSpace string         `json:"embedding_space,omitempty"`
}

type storedNote struct {
	Owner    string        `json:"owner"`
	Username string        `json:"username"`
	Note     memoryNote    `json:"note"`
	Evidence *noteEvidence `json:"evidence,omitempty"`
}

type noteSource struct {
	Label   string `json:"label"`
	Locator string `json:"locator,omitempty"`
	Quote   string `json:"quote,omitempty"`
}

type noteSources []noteSource

func (sources noteSources) valid() bool {
	return sources != nil && !slices.ContainsFunc(sources, func(source noteSource) bool {
		return strings.TrimSpace(source.Label) == ""
	})
}

func (sources noteSources) size() units.ByteSize {
	var size units.ByteSize
	for _, source := range sources {
		size += units.ByteSize(len(source.Label) + len(source.Locator) + len(source.Quote))
	}

	return size
}

type noteRevision struct {
	NoteOrganization
	Revision string      `json:"revision"`
	Updated  time.Time   `json:"updated_at"`
	Text     string      `json:"text"`
	Sources  noteSources `json:"sources"`
}

type noteEvidence struct {
	Sources noteSources    `json:"sources"`
	History []noteRevision `json:"history"`
}

func (evidence *noteEvidence) size() units.ByteSize {
	size := evidence.Sources.size()
	for _, prior := range evidence.History {
		size += units.ByteSize(len(prior.Text)) + prior.Sources.size()
	}

	return size
}

type memoryNote struct {
	NoteOrganization
	Draft    bool      `json:"draft,omitempty"`
	FactID   string    `json:"fact_id,omitempty"`
	ID       string    `json:"id"`
	Revision string    `json:"revision"`
	Created  time.Time `json:"created_at"`
	Updated  time.Time `json:"updated_at"`
	Text     string    `json:"text,omitempty"`
	Recall   bool      `json:"recall,omitempty"`
}

func (stored storedNote) valid(id string) bool {
	note := stored.Note
	if evidence := stored.Evidence; evidence != nil {
		if !evidence.Sources.valid() || evidence.History == nil {
			return false
		}

		seen := map[string]bool{note.Revision: true}
		latest := note.Updated
		for _, prior := range evidence.History {
			if !apikey.ValidName(prior.Revision) || seen[prior.Revision] || prior.Updated.After(latest) ||
				prior.Updated.Before(note.Created) || strings.TrimSpace(prior.Text) == "" || !prior.Sources.valid() || !prior.NoteOrganization.valid() {
				return false
			}

			seen[prior.Revision] = true
			latest = prior.Updated
		}
	}

	if !note.NoteOrganization.valid() || note.Draft && (note.Kind != "daily" || note.Recall || stored.Evidence != nil || note.FactID != "") {
		return false
	}

	return apikey.ValidName(stored.Owner) && apikey.ValidName(stored.Username) && id == note.ID && apikey.ValidName(id) &&
		apikey.ValidName(note.Revision) && !note.Created.IsZero() && !note.Updated.Before(note.Created) && strings.TrimSpace(note.Text) != ""
}

func compareNotes(left, right memoryNote) int {
	if order := right.Updated.Compare(left.Updated); order != 0 {
		return order
	}

	return strings.Compare(left.ID, right.ID)
}

func (index sessionIndex) listNotes(owner, username, query string, filter NoteOrganization, drafts, derived bool) []memoryNote {
	items := make([]memoryNote, 0)
	var conflicts map[claimKey]bool
	for _, stored := range index.Notes {
		if stored.Owner != owner || stored.Username != username || stored.Note.Draft != drafts {
			continue
		}

		if id := stored.Note.FactID; id != "" {
			if !derived {
				continue
			}

			library := index.Private[owner]
			if conflicts == nil {
				conflicts = library.conflicts()
			}

			if conflicts[library.Facts[id].claim()] {
				continue
			}
		}

		if !filter.matches(stored.Note.NoteOrganization) || query != "" && !strings.Contains(strings.ToLower(stored.Note.Text), query) {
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
		if stored.Owner != owner || stored.Username != username || !stored.Note.Recall || stored.Note.FactID != "" || memorySecret(stored.Note.Text) ||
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

func (index sessionIndex) saveNote(policy MemoryPolicy, stored storedNote, sources noteSources) error {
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

	if sources != nil {
		limits := policy.Evidence
		evidence := &noteEvidence{Sources: sources, History: []noteRevision{}}
		// Enrollment never captures text written before the first opt-in.
		if prior := previous.Evidence; prior != nil {
			evidence.History = append(evidence.History, noteRevision{
				NoteOrganization: previous.Note.NoteOrganization,
				Revision:         previous.Note.Revision, Updated: previous.Note.Updated, Text: previous.Note.Text, Sources: prior.Sources,
			})
			keep := min(len(prior.History), limits.MaxRevisions-1)
			evidence.History = append(evidence.History, prior.History[:keep]...)
		}

		size := evidence.size()
		for id, other := range index.Notes {
			if id != stored.Note.ID && other.Owner == stored.Owner && other.Username == stored.Username && other.Evidence != nil {
				size += other.Evidence.size()
			}
		}

		if size > limits.MaxBytes {
			return errEvidenceQuota
		}

		stored.Evidence = evidence
	}

	if exists {
		index.forgetReasons(stored.Owner, stored.Username, "note", stored.Note.ID)
	}

	index.Notes[stored.Note.ID] = stored
	return nil
}

func (handler *Handler) localMemoryPolicy(req *http.Request, username, scope string) *MemoryPolicy {
	handler.mu.Lock()
	listen, memory := handler.config.Listen, handler.config.Sessions.Memory
	handler.mu.Unlock()
	if !handler.router.permissions.allows(username, scope) ||
		req.URL.ForceQuery || !directNativeRequest(req, listen) {
		return nil
	}

	return memory
}

func (handler *Handler) recallPolicy(req *http.Request, username string) *MemoryRecallPolicy {
	memory := handler.localMemoryPolicy(req, username, scopeMemoryRecall)
	if memory == nil {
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
	review := req.Pattern == "GET "+noteEvidencePath
	purge := req.Pattern == "DELETE "+noteEvidencePath
	if (review || purge) && req.ContentLength != 0 {
		writeError(out, http.StatusBadRequest, "expected an empty request body")
		return
	}

	if recall && handler.recallPolicy(req, entry.Username) == nil {
		writeError(out, http.StatusForbidden, "direct local memory recall permission required")
		return
	}

	var text, query string
	var organization NoteOrganization
	var drafts bool
	var eligible bool
	var sources noteSources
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
				NoteOrganization
				Drafts bool   `json:"drafts"`
				Query  string `json:"query"`
			}
			if !utf8.Valid(data) || codec.Decode(data, &input) != nil || !input.NoteOrganization.validFilter() ||
				recall && (input.Drafts || input.NoteOrganization != (NoteOrganization{})) ||
				strings.TrimSpace(input.Query) == "" && !input.Drafts && input.NoteOrganization == (NoteOrganization{}) {
				writeError(out, http.StatusBadRequest, "expected a memory search query")
				return
			}

			query = strings.ToLower(strings.TrimSpace(input.Query))
			organization, drafts = input.NoteOrganization, input.Drafts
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
				NoteOrganization
				Text    string          `json:"text"`
				Recall  bool            `json:"recall"`
				Sources json.RawMessage `json:"sources"`
			}
			if jsonv2.Unmarshal(data, &input, jsonv2.RejectUnknownMembers(true)) != nil || strings.TrimSpace(input.Text) == "" ||
				memorySecret(input.Text) || !input.NoteOrganization.valid() {
				writeError(out, http.StatusBadRequest, "expected memory note text")
				return
			}

			if input.Recall && handler.recallPolicy(req, entry.Username) == nil {
				writeError(out, http.StatusForbidden, "direct local memory recall permission required")
				return
			}

			if input.Sources != nil && (jsonv2.Unmarshal(input.Sources, &sources, jsonv2.RejectUnknownMembers(true)) != nil || !sources.valid() || sources.sensitive()) {
				writeError(out, http.StatusBadRequest, "expected a sources array with a nonblank label per citation")
				return
			}

			text, eligible, organization = input.Text, input.Recall, input.NoteOrganization
		}
	}

	var note memoryNote
	var evidence *noteEvidence
	var items []memoryNote
	var matches []noteMatch
	localEvidence := handler.localMemoryPolicy(req, entry.Username, scopeMemoryEvidence)
	local := handler.localMemoryPolicy(req, entry.Username, scopeMemoryRead)
	allowDerived := local != nil && local.Knowledge != nil && handler.router.permissions.allows(entry.Username, scopeKnowledgeRead)
	if drafts && local == nil || organization.Agent != "" && !search && !handler.router.agents[organization.Agent].allows(entry.Username) {
		writeError(out, http.StatusForbidden, "local draft access or authorized agent required")
		return
	}
	if review || purge || sources != nil {
		if localEvidence == nil || !purge && localEvidence.Evidence == nil {
			writeError(out, http.StatusForbidden, errEvidenceDenied.Error())
			return
		}
	}

	err := handler.withSessions(entry, func(index sessionIndex, owner string, now time.Time, policy SessionPolicy) (bool, error) {
		if recall {
			if index.paused(owner, entry.Username) {
				return false, errMemoryPaused
			}

			matches = index.recallNotes(owner, entry.Username, terms, *policy.Memory.Recall)
			return false, nil
		}

		if id == "" && text == "" {
			items = index.listNotes(owner, entry.Username, query, organization, drafts, allowDerived)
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
			if note.Draft && local == nil {
				return false, errNoteMissing
			}

			if note.FactID != "" {
				if !allowDerived {
					return false, errNoteMissing
				}

				if req.Method == http.MethodPut {
					return false, errDerivedNote
				}

				library := index.Private[owner]
				if req.Method != http.MethodDelete && library.conflicts()[library.Facts[note.FactID].claim()] {
					return false, errFactConflict
				}
			}

			if (review || purge) && stored.Evidence == nil {
				return false, errNoteMissing
			}

			if req.Method == http.MethodGet || req.Method == http.MethodHead {
				if review {
					evidence = stored.Evidence
				}

				return false, nil
			}

			if stored.Evidence != nil && (localEvidence == nil || req.Method == http.MethodPut && localEvidence.Evidence == nil) {
				return false, errEvidenceDenied
			}

			match := req.Header.Values("If-Match")
			if len(match) != 1 || match[0] != `"`+note.Revision+`"` || len(req.Header.Values("If-None-Match")) != 0 {
				return false, errNoteChanged
			}

			if purge {
				text = note.Text
				organization = note.NoteOrganization
			} else if req.Method == http.MethodDelete {
				index.forgetReasons(owner, entry.Username, "note", id)
				delete(index.Notes, id)
				return true, nil
			} else if stored.Evidence != nil && sources == nil {
				return false, errEvidenceSources
			}
		}

		note.Text, note.Recall, note.NoteOrganization, note.Draft = text, eligible, organization, false
		note.Revision = rand.Text()
		if now.After(note.Updated) {
			note.Updated = now
		}

		return true, index.saveNote(*policy.Memory, storedNote{Owner: owner, Username: entry.Username, Note: note}, sources)
	})
	if err != nil {
		switch {
		case errors.Is(err, errNoteMissing):
			writeError(out, http.StatusNotFound, err.Error())
		case errors.Is(err, errNoteChanged):
			writeError(out, http.StatusPreconditionFailed, err.Error())
		case errors.Is(err, errEvidenceDenied):
			writeError(out, http.StatusForbidden, err.Error())
		case errors.Is(err, errEvidenceSources), errors.Is(err, errDerivedNote), errors.Is(err, errMemoryPaused), errors.Is(err, errFactConflict):
			writeError(out, http.StatusConflict, err.Error())
		case errors.Is(err, errNoteQuota), errors.Is(err, errEvidenceQuota):
			writeError(out, http.StatusInsufficientStorage, err.Error())
		default:
			sessionError(out, err)
		}

		return
	}

	if req.Method == http.MethodDelete && !purge {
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
	if review {
		json.NewEncoder(out).Encode(struct {
			memoryNote
			*noteEvidence
		}{note, evidence})
		return
	}

	if req.Method == http.MethodPost {
		out.Header().Set("Location", "/v1/memory/notes/"+note.ID)
		out.WriteHeader(http.StatusCreated)
	}

	json.NewEncoder(out).Encode(note)
}
