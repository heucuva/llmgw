package gateway

import (
	"cmp"
	"context"
	"slices"
	"strings"
	"time"

	"github.com/heucuva/llmgw/internal/apikey"
)

// Suggestions are ephemeral. Recheck the same revision after embedding and
// return names only, never an instruction, resource, or activation token.
func (handler *Handler) suggestSkills(ctx context.Context, entry apikey.Entry, chat conversation, prompt string, policy SkillPolicy) ([]string, error) {
	const (
		maxSuggestions = 3
		minSimilarity  = 0.65
		timeout        = 4 * time.Second
	)

	user := entry.Username
	space, ok := handler.router.workers.embeddings[policy.SuggestionSpace]
	permissions := handler.router.permissions
	if !ok || !permissions.allows(user, scopeSkillRead) || !permissions.allows(user, scopeSkillUse) ||
		!permissions.allows(user, scopeEmbeddings) || !space.visible(user) || memorySecret(prompt) {
		return nil, nil
	}

	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	visible := func() ([]skillView, error) {
		var views []skillView
		err := handler.withSessionContext(ctx, entry, func(index sessionIndex, owner string, _ time.Time, current SessionPolicy) (bool, error) {
			session := index.Sessions[chat.ID]
			if session == nil || session.Owner != owner || session.Username != user || session.Conversation.Revision != chat.Revision ||
				current.Skills == nil || current.Skills.SuggestionSpace != policy.SuggestionSpace || handler.router.checkAgent(chat, user) != nil {
				return false, errSessionChanged
			}

			var err error
			views, err = index.skillViews(*current.Skills, owner, user, chat.Agent, chat.Project)
			return false, err
		})
		return views, err
	}

	views, err := visible()
	if err != nil {
		return nil, err
	}

	var candidates []skillView
	var hits []memoryHit
	for _, view := range views {
		if view.Reason != "" || memorySecret(view.description) || int64(len(planJSON([]skillView{view}))) > int64(policy.ContextBytes) {
			continue
		}

		candidates = append(candidates, view)
		hits = append(hits, memoryHit{Text: strings.TrimSpace(view.Name + " " + view.description)})
		if len(hits) == policy.MaxSkills {
			break
		}
	}

	if len(hits) == 0 {
		return nil, nil
	}

	if err := handler.scoreVectors(ctx, entry, "", prompt, hits, MemoryRecallPolicy{EmbeddingSpace: policy.SuggestionSpace}); err != nil {
		return nil, err
	}

	var ranked []int
	words := strings.FieldsFunc(strings.ToLower(prompt), noteSeparator)
	for i, hit := range hits {
		score := hit.Cosine
		if slices.Contains(words, candidates[i].Name) {
			score++
		}

		if score >= minSimilarity {
			hits[i].Score = score
			ranked = append(ranked, i)
		}
	}

	if len(ranked) == 0 {
		return nil, nil
	}

	slices.SortStableFunc(ranked, func(i, j int) int { return cmp.Compare(hits[j].Score, hits[i].Score) })
	current, err := visible()
	if err != nil {
		return nil, err
	}

	var names []string
	for _, i := range ranked {
		candidate := candidates[i]
		if !slices.Contains(names, candidate.Name) && slices.ContainsFunc(current, func(view skillView) bool {
			return view.Reason == "" && view.skillReference == candidate.skillReference
		}) {
			names = append(names, candidate.Name)
		}
		if len(names) == maxSuggestions {
			break
		}
	}

	return names, nil
}
