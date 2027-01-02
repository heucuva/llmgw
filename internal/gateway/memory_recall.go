package gateway

import (
	"cmp"
	"context"
	"errors"
	"maps"
	"math"
	"slices"
	"strings"
	"time"

	"github.com/heucuva/llmgw/internal/apikey"
	"github.com/heucuva/llmgw/internal/units"
)

type memorySelection struct {
	Mode             string `json:"mode"`
	IncludeKnowledge bool   `json:"include_knowledge,omitempty"`
	Category         string `json:"category,omitempty"`
	Kind             string `json:"kind,omitempty"`
	Date             string `json:"date,omitempty"`
}

func (selection memorySelection) filter() NoteOrganization {
	return NoteOrganization{Category: selection.Category, Kind: selection.Kind, Date: selection.Date}
}

func (selection memorySelection) validate(query string) error {
	if !selection.filter().ValidFilter() || memorySecret(query) || strings.TrimSpace(query) == "" ||
		selection.Mode != "keyword" && selection.Mode != "vector" && selection.Mode != "hybrid" ||
		selection.Mode == "keyword" && len(strings.FieldsFunc(query, noteSeparator)) == 0 {
		return errMemoryInput
	}

	return nil
}

type memoryReason struct {
	ID         string  `json:"id"`
	Revision   string  `json:"revision"`
	Source     string  `json:"source"`
	Mode       string  `json:"mode"`
	Keywords   int     `json:"keyword_matches"`
	Cosine     float64 `json:"cosine,omitempty"`
	Preference bool    `json:"preference,omitempty"`
	Phrase     bool    `json:"phrase,omitempty"`
	Score      float64 `json:"score"`
}

func validReasons(reasons []memoryReason) bool {
	for _, match := range reasons {
		if !apikey.ValidName(match.ID) || !apikey.ValidName(match.Revision) ||
			match.Source != "note" && match.Source != "fact" ||
			match.Mode != "keyword" && match.Mode != "vector" && match.Mode != "hybrid" ||
			match.Keywords < 0 || match.Cosine < -1 || match.Cosine > 1 || match.Score <= 0 {
			return false
		}
	}

	return true
}

type memoryHit struct {
	memoryReason
	MatchedTerms []string `json:"matched_terms"`
	Text         string   `json:"text"`
	updated      time.Time
}

type memoryReference struct {
	Source   string `json:"source"`
	ID       string `json:"id"`
	Revision string `json:"revision"`
	Text     string `json:"text"`
}

func (hit memoryHit) reference() memoryReference {
	return memoryReference{Source: hit.Source, ID: hit.ID, Revision: hit.Revision, Text: hit.Text}
}

// Only current authorized candidates participate, including on index hits.
func (index sessionIndex) noteCandidates(owner, username, agent string, selection memorySelection) []memoryHit {
	var hits []memoryHit
	for _, stored := range index.Notes {
		if stored.Owner != owner || stored.Username != username {
			continue
		}

		note := stored.Note
		if note.Draft || !note.Recall || note.FactID != "" || note.Agent != "" && note.Agent != agent ||
			!selection.filter().Matches(note.NoteOrganization) || memorySecret(note.Text) {
			continue
		}

		reason := memoryReason{ID: note.ID, Revision: note.Revision, Source: "note", Preference: note.Kind == "preference"}
		hits = append(hits, memoryHit{memoryReason: reason, Text: note.Text, updated: note.Updated})
	}

	if selection.IncludeKnowledge {
		if library := index.Private[owner]; library.Username == username {
			hits = append(hits, library.candidates()...)
		}
	}

	return hits
}

func (library knowledgeLibrary) candidates() []memoryHit {
	conflicts := library.conflicts()
	var hits []memoryHit
	for _, fact := range library.Facts {
		if !fact.Recall || conflicts[fact.claim()] || memorySecret(fact.Text) {
			continue
		}

		reason := memoryReason{ID: fact.ID, Revision: fact.Revision, Source: "fact"}
		hits = append(hits, memoryHit{memoryReason: reason, Text: fact.Text, updated: fact.Updated})
	}

	return hits
}

func (handler *Handler) memorySettings() SessionPolicy {
	handler.mu.Lock()
	defer handler.mu.Unlock()
	return *handler.config.Sessions
}

func (handler *Handler) allowSelection(username string, selection memorySelection) error {
	policy := handler.memorySettings().Memory
	permissions := handler.router.permissions
	if policy.Recall == nil || !permissions.allows(username, scopeMemoryRecall) ||
		selection.IncludeKnowledge && (policy.Knowledge == nil || !permissions.allows(username, scopeKnowledgeRead)) {
		return errMemoryDenied
	}

	if selection.Mode != "keyword" {
		space, ok := handler.router.workers.embeddings[policy.Recall.EmbeddingSpace]
		if !ok || !permissions.allows(username, scopeEmbeddings) || !space.visible(username) {
			return errMemoryDenied
		}
	}

	return nil
}

func (handler *Handler) embedMemory(ctx context.Context, username string, space embeddingGroup, inputs []string) (*embeddingReply, error) {
	workers := handler.router.workers
	request := embeddingRequest{Input: planJSON(inputs), Encoding: "float"}
	if int64(len(request.Input)) > int64(workers.runtime.RequestBytes) || request.validate(space.EmbeddingSpace) != nil {
		return nil, errMemoryBudget
	}

	if handler.router.permissions[username].admit(time.Now()) > 0 {
		return nil, errMemoryLimit
	}

	needs := requirements{username: username, quotaRetry: &quotaRetry{rejected: make(map[string]bool)}}
	for {
		worker, release, err := workers.acquireEmbedding(ctx, space, needs)
		if err != nil {
			return nil, errMemoryEmbedding
		}

		if !localEmbeddingURL(worker.BaseURL) || worker.managed != nil {
			release()
			return nil, errMemoryDenied
		}

		reply, err := workers.embed(ctx, worker, request, space.Dimensions)
		if errors.Is(err, errInsufficientQuota) {
			workers.coolQuota(worker.Name)
			needs.quotaRetry.rejected[worker.Name] = true
			release()
			continue
		}

		release()
		if err != nil {
			return nil, errMemoryEmbedding
		}

		return reply, nil
	}
}

func cosineSimilarity(left, right []float32) (float64, error) {
	var dot, a, b float64
	for i, value := range left {
		x, y := float64(value), float64(right[i])
		dot += x * y
		a += x * x
		b += y * y
	}

	if a == 0 || b == 0 {
		return 0, errMemoryEmbedding
	}

	return min(1, max(-1, dot/math.Sqrt(a*b))), nil
}

func (handler *Handler) scoreVectors(ctx context.Context, entry apikey.Entry, group, query string, hits []memoryHit, limits MemoryRecallPolicy) error {
	space := handler.router.workers.embeddings[limits.EmbeddingSpace]
	values := make([][]float32, len(hits))
	if limits.IndexBytes > 0 {
		if err := handler.memoryVectors(ctx, entry, group, hits, limits, values, false); err != nil {
			return err
		}
	}

	inputs := make([]string, 1, len(hits)+1)
	inputs[0] = query
	var missing []int
	for i, hit := range hits {
		if values[i] == nil {
			inputs = append(inputs, hit.Text)
			missing = append(missing, i)
		}
	}

	var vector []float32
	position := 0
	for batch := range slices.Chunk(inputs, space.MaxBatch) {
		reply, err := handler.embedMemory(ctx, entry.Username, space, batch)
		if err != nil {
			return err
		}

		for _, item := range reply.Data {
			embedding := item.Embedding.([]float32)
			if vector == nil {
				vector = embedding
				continue
			}

			values[missing[position]] = embedding
			position++
		}
	}

	for i, candidate := range values {
		similarity, err := cosineSimilarity(vector, candidate)
		if err != nil {
			return err
		}

		hits[i].Cosine = similarity
	}

	if limits.IndexBytes > 0 && len(missing) > 0 {
		return handler.memoryVectors(ctx, entry, group, hits, limits, values, true)
	}

	return nil
}

func (handler *Handler) rankMemory(ctx context.Context, entry apikey.Entry, group, query, mode string, hits []memoryHit, active bool, agent string) ([]memoryHit, error) {
	limits := *handler.memorySettings().Memory.Recall
	if cap := handler.router.agents[agent].MemoryBytes; cap != nil {
		limits.MaxBytes = min(limits.MaxBytes, *cap)
	}

	hits = slices.DeleteFunc(hits, func(hit memoryHit) bool { return units.ByteSize(len(hit.Text)) > limits.MaxBytes })
	if mode != "keyword" && len(hits) != 0 {
		if err := handler.scoreVectors(ctx, entry, group, query, hits, limits); err != nil {
			return nil, err
		}
	}

	query = strings.ToLower(strings.TrimSpace(query))
	terms := make(map[string]bool)
	for word := range strings.FieldsFuncSeq(query, noteSeparator) {
		terms[word] = true
	}

	ranked := hits[:0]
	for _, hit := range hits {
		hit.Mode = mode
		text := strings.ToLower(hit.Text)
		found := make(map[string]bool)
		for term := range strings.FieldsFuncSeq(text, noteSeparator) {
			if terms[term] {
				found[term] = true
			}
		}

		hit.MatchedTerms = slices.Sorted(maps.Keys(found))
		hit.Keywords = len(found)
		lexical := float64(hit.Keywords) / float64(max(1, len(terms)))
		semantic := max(0, hit.Cosine)
		switch mode {
		case "vector":
			hit.Score = semantic
		case "hybrid":
			hit.Score = (lexical + semantic) / 2
		case "keyword":
			hit.Score = lexical
		}

		if hit.Score == 0 {
			continue
		}

		const phraseBonus, preferenceBonus = 0.1, 0.05
		if hit.Keywords == len(terms) && len(terms) > 1 && strings.Contains(text, query) {
			hit.Phrase = true
			hit.Score += phraseBonus
		}

		if hit.Preference {
			hit.Score += preferenceBonus
		}

		ranked = append(ranked, hit)
	}

	slices.SortFunc(ranked, func(a, b memoryHit) int {
		if order := cmp.Compare(b.Score, a.Score); order != 0 {
			return order
		}

		if order := b.updated.Compare(a.updated); order != 0 {
			return order
		}

		return strings.Compare(a.ID, b.ID)
	})
	selected := make([]memoryHit, 0)
	remaining := int(limits.MaxBytes)
	if active {
		remaining -= len("[]")
	}

	for _, hit := range ranked {
		size := len(hit.Text)
		if active {
			size = len(planJSON(hit.reference()))
			if len(selected) != 0 {
				size++
			}
		}

		if size > remaining {
			continue
		}

		selected = append(selected, hit)
		remaining -= size
		if len(selected) == limits.MaxResults {
			break
		}
	}

	return selected, nil
}

func (p ModelPrompts) memoryPrompt(query string, hits []memoryHit) string {
	if len(hits) == 0 {
		return query
	}

	var refs []memoryReference
	for _, hit := range hits {
		refs = append(refs, hit.reference())
	}

	return p.context(p.MemoryContext, string(planJSON(refs)), query)
}
