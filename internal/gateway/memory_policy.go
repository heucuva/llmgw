package gateway

import (
	"errors"
	"net"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"time"
	"unicode"

	"github.com/heucuva/llmgw/internal/apikey"
	"github.com/heucuva/llmgw/internal/units"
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

type MemoryCapturePolicy struct {
	KeepTurns int            `json:"keep_turns"`
	DraftTTL  units.Duration `json:"draft_ttl"`
}

type KnowledgePolicy struct {
	MaxFacts     int                       `json:"max_facts"`
	MaxBytes     units.ByteSize            `json:"max_bytes"`
	MaxRevisions int                       `json:"max_revisions"`
	Groups       map[string]KnowledgeGroup `json:"groups,omitempty"`
}

type KnowledgeGroup struct {
	Readers []string `json:"readers"`
	Editors []string `json:"editors"`
}

func (memory MemoryPolicy) validate(quota units.ByteSize) error {
	if recall := memory.Recall; recall != nil && recall.AllowActive && !recall.AllowAttach {
		return errors.New("sessions.memory.recall.allow_active requires allow_attach")
	}

	if memory.MaintenanceInterval != 0 && memory.MaintenanceInterval < units.Duration(time.Minute) ||
		memory.MaintenanceInterval == 0 && (memory.Capture != nil || memory.Knowledge != nil) {
		return errors.New("sessions.memory.maintenance_interval must be at least 1m and is required for capture or knowledge")
	}

	if capture := memory.Capture; capture != nil && (capture.KeepTurns < 1 || capture.DraftTTL < memory.MaintenanceInterval) {
		return errors.New("sessions.memory.capture requires positive keep_turns and draft_ttl >= maintenance_interval")
	}

	if policy := memory.Knowledge; policy != nil && (policy.MaxFacts < 1 || policy.MaxBytes < 1 ||
		policy.MaxBytes > quota || policy.MaxRevisions < 1) {
		return errors.New("sessions.memory.knowledge requires positive max_facts, max_revisions and max_bytes within the assistant quota")
	}

	return nil
}

func localEmbeddingURL(raw string) bool {
	target, err := url.Parse(raw)
	return err == nil && (target.Scheme == "http" || target.Scheme == "https") && target.User == nil &&
		net.ParseIP(target.Hostname()).IsLoopback() && target.RawQuery == "" && target.Fragment == ""
}

func (config Config) validateMemory() error {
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
				if !slices.Contains(config.ListenerAccess.Users[user], scopeKnowledgeRead) || slices.Contains(group.Readers[:i], user) {
					return errors.New("knowledge readers must be distinct knowledge:read users")
				}
			}

			for i, user := range group.Editors {
				if !slices.Contains(group.Readers, user) || !slices.Contains(config.ListenerAccess.Users[user], scopeKnowledgeWrite) ||
					slices.Contains(group.Editors[:i], user) {
					return errors.New("knowledge editors must be distinct readers with knowledge:write")
				}
			}
		}
	}

	return nil
}

type NoteOrganization struct {
	Kind     string `json:"kind,omitempty"`
	Date     string `json:"date,omitempty"`
	Category string `json:"category,omitempty"`
	Agent    string `json:"agent,omitempty"`
}

func (fields NoteOrganization) validFilter() bool {
	if fields.Date != "" {
		if _, err := time.Parse(time.DateOnly, fields.Date); err != nil {
			return false
		}
	}

	const maxCategory = 128
	return (fields.Kind == "" || fields.Kind == "daily" || fields.Kind == "preference") &&
		(fields.Agent == "" || routeName.MatchString(fields.Agent)) && len(fields.Category) <= maxCategory &&
		strings.TrimSpace(fields.Category) == fields.Category && !strings.ContainsFunc(fields.Category, unicode.IsControl) &&
		!memorySecret(fields.Category)
}

func (fields NoteOrganization) valid() bool {
	return fields.validFilter() && (fields.Kind == "daily") == (fields.Date != "")
}

func (filter NoteOrganization) matches(fields NoteOrganization) bool {
	return (filter.Kind == "" || filter.Kind == fields.Kind) && (filter.Date == "" || filter.Date == fields.Date) &&
		(filter.Category == "" || strings.EqualFold(filter.Category, fields.Category)) && (filter.Agent == "" || filter.Agent == fields.Agent)
}

// Reject whole entries: replacing just the matching value could leave fragments
// in quotes, history, embeddings or subsequent automatic capture.
var memoryCredential = regexp.MustCompile(`(?i)(-----BEGIN [^-\n]*PRIVATE KEY|bearer\s+[a-z0-9._~+/=-]{6,}|basic\s+[a-z0-9+/]{12,}={0,2}|` +
	`(?:password|passwd|passphrase|api[_ -]?key|authorization|token|secret|cookie|credential)["']?\s*(?:[:=]|\bis\b)\s*\S|` +
	`llmgw_[a-z0-9_-]{6,}|sk-[a-z0-9_-]{8,}|gh[pousr]_[a-z0-9_]{8,}|github_pat_|AKIA[A-Z0-9]{16}|` +
	`eyJ[a-z0-9_-]+\.[a-z0-9_-]+\.[a-z0-9_-]+|://[^/\s:@]+:[^/\s@]+@)`)

func memorySecret(text string) bool {
	return strings.ContainsRune(text, 0) || memoryCredential.MatchString(text)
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
