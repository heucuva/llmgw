package gateway

import (
	"errors"
	"net"
	"net/url"
	"slices"

	"github.com/heucuva/llmgw/internal/apikey"
	"github.com/heucuva/llmgw/internal/memory"
)

type (
	MemoryPolicy         = memory.Policy
	MemoryEvidencePolicy = memory.EvidencePolicy
	MemoryRecallPolicy   = memory.RecallPolicy
	MemoryCapturePolicy  = memory.CapturePolicy
	KnowledgePolicy      = memory.KnowledgePolicy
	KnowledgeGroup       = memory.KnowledgeGroup
	NoteOrganization     = memory.NoteOrganization
)

var (
	errMemoryPaused    = errors.New("memory recall is paused")
	errDerivedNote     = errors.New("correct the source fact or delete this derived note")
	errMemoryDenied    = errors.New("memory access denied")
	errMemoryInput     = errors.New("invalid, sensitive or incomplete memory input")
	errMemoryBudget    = errors.New("memory context exceeds the configured budget")
	errMemoryEmbedding = errors.New("local embedding request failed")
	errMemoryLimit     = errors.New("embedding request limit reached")
)

func memorySecret(text string) bool { return memory.Sensitive(text) }

func localEmbeddingURL(raw string) bool {
	target, err := url.Parse(raw)
	return err == nil && (target.Scheme == "http" || target.Scheme == "https") && target.User == nil &&
		net.ParseIP(target.Hostname()).IsLoopback() && target.RawQuery == "" && target.Fragment == ""
}

func (config Config) validateMemory() error {
	if skills := config.Sessions.Skills; skills != nil && skills.SuggestionSpace != "" {
		replicas := config.EmbeddingSpaces[skills.SuggestionSpace].Replicas
		if len(replicas) == 0 {
			return errors.New("sessions.skills.suggestion_space must name a configured space")
		}

		for _, name := range replicas {
			model := config.Model(name)
			if model == nil || !localEmbeddingURL(model.BaseURL) {
				return errors.New("skill suggestion replicas must all use numeric loopback")
			}
		}
	}

	memory := config.Sessions.Memory
	if memory == nil {
		return nil
	}

	if recall := memory.Recall; recall != nil && recall.EmbeddingSpace != "" {
		replicas := config.EmbeddingSpaces[recall.EmbeddingSpace].Replicas
		if len(replicas) == 0 {
			return errors.New("sessions.memory.recall.embedding_space must name a configured space")
		}

		for _, name := range replicas {
			model := config.Model(name)
			if model == nil || !localEmbeddingURL(model.BaseURL) {
				return errors.New("memory embedding replicas must all use numeric loopback")
			}
		}
	}

	if knowledge := memory.Knowledge; knowledge != nil {
		for name, group := range knowledge.Groups {
			if !routeName.MatchString(name) || len(group.Readers) == 0 {
				return errors.New("knowledge groups require a valid name and readers")
			}

			for i, user := range group.Readers {
				if !slices.Contains(config.ListenerAccess.grantedScopes(user), scopeKnowledgeRead) || slices.Contains(group.Readers[:i], user) {
					return errors.New("knowledge readers must be distinct knowledge:read users")
				}
			}

			for i, user := range group.Editors {
				if !slices.Contains(group.Readers, user) || !slices.Contains(config.ListenerAccess.grantedScopes(user), scopeKnowledgeWrite) ||
					slices.Contains(group.Editors[:i], user) {
					return errors.New("knowledge editors must be distinct readers with knowledge:write")
				}
			}
		}
	}

	return nil
}

func (sources noteSources) sensitive() bool {
	for _, source := range sources {
		if memorySecret(source.Label) || memorySecret(source.Locator) || memorySecret(source.Quote) {
			return true
		}
	}

	return false
}

func (index sessionIndex) paused(owner, username string) bool {
	return index.Paused[owner] == username
}

func (index *sessionIndex) validMemory() bool {
	if index.Paused == nil {
		index.Paused = make(map[string]string)
	}

	for owner, username := range index.Paused {
		if !apikey.ValidName(owner) || !apikey.ValidName(username) {
			return false
		}
	}

	if index.Private == nil {
		index.Private = make(map[string]knowledgeLibrary)
	}

	if index.Groups == nil {
		index.Groups = make(map[string]knowledgeLibrary)
	}

	for owner, library := range index.Private {
		if !apikey.ValidName(owner) || !apikey.ValidName(library.Username) || !library.valid() {
			return false
		}
	}

	for group, library := range index.Groups {
		if !routeName.MatchString(group) || library.Username != "" || !library.valid() {
			return false
		}
	}

	seen := make(map[[2]string]bool)
	for _, stored := range index.Notes {
		note := stored.Note
		if note.FactID == "" {
			continue
		}

		key := [2]string{stored.Owner, note.FactID}
		library := index.Private[stored.Owner]
		fact, ok := library.Facts[note.FactID]
		if !ok || library.Username != stored.Username || seen[key] || stored.Evidence != nil || note.Text != fact.Text ||
			note.Recall && !fact.Recall {
			return false
		}

		seen[key] = true
	}

	return true
}
