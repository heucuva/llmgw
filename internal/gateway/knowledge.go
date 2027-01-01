package gateway

import (
	"crypto/rand"
	"errors"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/heucuva/llmgw/internal/apikey"
	"github.com/heucuva/llmgw/internal/units"
)

var (
	errFactMissing    = errors.New("knowledge fact unavailable")
	errFactChanged    = errors.New("expected the current fact revision")
	errFactConflict   = errors.New("resolve conflicting claims before deriving a note")
	errKnowledgeQuota = errors.New("knowledge library quota reached")
)

type knowledgeLibrary struct {
	Username string                   `json:"username,omitempty"`
	Facts    map[string]knowledgeFact `json:"facts"`
}

type knowledgeFact struct {
	ID     string `json:"id"`
	Topic  string `json:"topic"`
	Key    string `json:"key"`
	Recall bool   `json:"recall,omitempty"`
	noteRevision
	History []noteRevision `json:"history,omitempty"`
}

type knowledgeInput struct {
	Topic      string             `json:"topic"`
	Key        string             `json:"key"`
	Text       string             `json:"text,omitempty"`
	Sources    noteSources        `json:"sources,omitempty"`
	Attachment *turnNoteReference `json:"attachment,omitempty"`
	Recall     bool               `json:"recall,omitempty"`
}

func validFactVersion(item noteRevision) bool {
	return apikey.ValidName(item.Revision) && !item.Updated.IsZero() && strings.TrimSpace(item.Text) != "" &&
		item.NoteOrganization == (NoteOrganization{}) && len(item.Sources) != 0 && item.Sources.valid()
}

func (library knowledgeLibrary) valid() bool {
	for id, fact := range library.Facts {
		if fact.ID != id || !apikey.ValidName(id) || !routeName.MatchString(fact.Topic) || !routeName.MatchString(fact.Key) ||
			!validFactVersion(fact.noteRevision) {
			return false
		}

		seen := map[string]bool{fact.Revision: true}
		latest := fact.Updated
		for _, item := range fact.History {
			if !validFactVersion(item) || seen[item.Revision] || item.Updated.After(latest) {
				return false
			}

			seen[item.Revision] = true
			latest = item.Updated
		}
	}

	return library.Facts != nil
}

func (library knowledgeLibrary) checkQuota(policy *KnowledgePolicy) error {
	if len(library.Facts) > policy.MaxFacts {
		return errKnowledgeQuota
	}

	remaining := policy.MaxBytes
	for _, fact := range library.Facts {
		remaining -= units.ByteSize(len(fact.Topic)+len(fact.Key)+len(fact.Text)) + fact.Sources.size()
		for _, prior := range fact.History {
			remaining -= units.ByteSize(len(prior.Text)) + prior.Sources.size()
		}

		if remaining < 0 {
			return errKnowledgeQuota
		}
	}

	return nil
}

type claimKey struct {
	Topic string `json:"topic"`
	Key   string `json:"key"`
}

func (fact knowledgeFact) claim() claimKey {
	return claimKey{fact.Topic, fact.Key}
}

// Compute disputes from current claims, never from historical versions or
// timestamps. Removing a claim therefore cannot leave a stale winner.
func (library knowledgeLibrary) conflicts() map[claimKey]bool {
	first := make(map[claimKey]string)
	conflicts := make(map[claimKey]bool)
	for _, fact := range library.Facts {
		key := fact.claim()
		value := strings.TrimSpace(fact.Text)
		if prior, ok := first[key]; ok && prior != value {
			conflicts[key] = true
		}

		first[key] = value
	}

	return conflicts
}

type wikiPage struct {
	claimKey
	Conflict bool            `json:"conflict"`
	Claims   []knowledgeFact `json:"claims"`
}

func (library knowledgeLibrary) wiki(topic string) []wikiPage {
	pages := make(map[claimKey]*wikiPage)
	conflicts := library.conflicts()
	for _, id := range slices.Sorted(maps.Keys(library.Facts)) {
		fact := library.Facts[id]
		if topic != "" && fact.Topic != topic {
			continue
		}

		key := fact.claim()
		if pages[key] == nil {
			pages[key] = &wikiPage{claimKey: key, Conflict: conflicts[key]}
		}

		fact.History = nil
		pages[key].Claims = append(pages[key].Claims, fact)
	}

	result := make([]wikiPage, 0, len(pages))
	for _, page := range pages {
		result = append(result, *page)
	}

	slices.SortFunc(result, func(a, b wikiPage) int {
		if a.Topic != b.Topic {
			return strings.Compare(a.Topic, b.Topic)
		}

		return strings.Compare(a.Key, b.Key)
	})
	return result
}

func (index sessionIndex) library(group, owner, username string) (knowledgeLibrary, error) {
	var library knowledgeLibrary
	if group != "" {
		library = index.Groups[group]
	} else {
		library = index.Private[owner]
		if library.Username != "" && library.Username != username {
			return knowledgeLibrary{}, errMemoryDenied
		}

		library.Username = username
	}

	if library.Facts == nil {
		library.Facts = make(map[string]knowledgeFact)
	}

	return library, nil
}

func (index sessionIndex) ingestFact(input knowledgeInput, previous knowledgeFact, owner, username string, now time.Time, policy *KnowledgePolicy) (knowledgeFact, error) {
	if ref := input.Attachment; ref != nil {
		file, ok := index.Attachments[ref.ID]
		if !ok || file.Owner != owner || file.Username != username {
			return knowledgeFact{}, errAttachmentMissing
		}

		if file.File.Revision != ref.Revision {
			return knowledgeFact{}, errAttachmentChanged
		}

		if input.Text != "" {
			return knowledgeFact{}, errMemoryInput
		}

		input.Text = file.File.Text
		input.Sources = append(input.Sources, noteSource{Label: file.File.Name, Locator: "attachment:" + ref.ID + "@" + ref.Revision})
	}

	version := noteRevision{Revision: rand.Text(), Updated: now, Text: input.Text, Sources: input.Sources}
	if !routeName.MatchString(input.Topic) || !routeName.MatchString(input.Key) || !validFactVersion(version) ||
		memorySecret(input.Topic) || memorySecret(input.Key) || memorySecret(input.Text) || input.Sources.sensitive() {
		return knowledgeFact{}, errMemoryInput
	}

	fact := knowledgeFact{ID: rand.Text(), Topic: input.Topic, Key: input.Key, Recall: input.Recall, noteRevision: version}
	if previous.ID != "" {
		if fact.claim() != previous.claim() {
			return knowledgeFact{}, errMemoryInput
		}

		fact.ID = previous.ID
		if previous.Updated.After(now) {
			fact.Updated = previous.Updated
		}

		fact.History = append([]noteRevision{previous.noteRevision}, previous.History[:min(len(previous.History), policy.MaxRevisions-1)]...)
	}

	return fact, nil
}

func (index sessionIndex) deriveNote(owner, username string, fact knowledgeFact, policy MemoryPolicy, now time.Time) (memoryNote, error) {
	for _, stored := range index.Notes {
		if stored.Owner == owner && stored.Username == username && stored.Note.FactID == fact.ID {
			return stored.Note, nil
		}
	}

	note := memoryNote{ID: rand.Text(), Revision: rand.Text(), Created: now, Updated: now, FactID: fact.ID, Text: fact.Text}
	return note, index.saveNote(policy, storedNote{Owner: owner, Username: username, Note: note}, nil)
}

func (index sessionIndex) syncDerived(owner, username string, fact knowledgeFact, policy MemoryPolicy, now time.Time, remove bool) error {
	for id, stored := range index.Notes {
		if stored.Owner != owner || stored.Username != username || stored.Note.FactID != fact.ID {
			continue
		}

		if remove {
			delete(index.Notes, id)
			return nil
		}

		stored.Note.Text, stored.Note.Revision = fact.Text, rand.Text()
		if now.After(stored.Note.Updated) {
			stored.Note.Updated = now
		}

		return index.saveNote(policy, stored, nil)
	}

	return nil
}
