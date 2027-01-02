package gateway

import (
	"context"
	"maps"
	"slices"
	"time"

	"github.com/heucuva/llmgw/internal/apikey"
)

type memoryVector struct {
	Owner  string       `json:"owner"`
	User   string       `json:"user"`
	Group  string       `json:"group,omitempty"`
	Space  string       `json:"space"`
	Reason memoryReason `json:"reference"`
	Values []float32    `json:"values"`
}

// Derived data lives in the same encrypted transaction as its source.
// Never let it outlive a revision or displace primary assistant state.
func (index sessionIndex) pruneVectors(policy SessionPolicy) bool {
	before := len(index.Vectors)
	if before == 0 {
		return false
	}

	if policy.Memory == nil || policy.Memory.Recall == nil || policy.Memory.Recall.IndexBytes == 0 {
		clear(index.Vectors)
		return true
	}

	limits := policy.Memory.Recall
	remaining := int64(limits.IndexBytes) - 2
	for _, key := range slices.Sorted(maps.Keys(index.Vectors)) {
		row := index.Vectors[key]
		size := int64(len(key) + len(planJSON(row)) + 4)
		if size > remaining || row.Space != limits.EmbeddingSpace || index.paused(row.Owner, row.User) ||
			row.Group != "" && (policy.Memory.Knowledge == nil || !slices.Contains(policy.Memory.Knowledge.Groups[row.Group].Readers, row.User)) ||
			len(index.currentReasons(row.Owner, row.User, row.Group, []memoryReason{row.Reason})) == 0 {
			delete(index.Vectors, key)
			continue
		}

		remaining -= size
	}

	return len(index.Vectors) != before
}

func (handler *Handler) vectorSpaceID(alias string) string {
	handler.mu.Lock()
	defer handler.mu.Unlock()
	space := handler.config.EmbeddingSpaces[alias]
	identity := []any{alias, space}
	for _, name := range space.Replicas {
		if model := handler.config.Model(name); model != nil {
			identity = append(identity, model.Model, model.BaseURL)
		}
	}

	return workDigest(identity)
}

func (handler *Handler) memoryVectors(ctx context.Context, entry apikey.Entry, group string, hits []memoryHit, limits MemoryRecallPolicy, values [][]float32, save bool) error {
	spaceID := handler.vectorSpaceID(limits.EmbeddingSpace)
	space := handler.router.workers.embeddings[limits.EmbeddingSpace]
	return handler.withSessionContext(ctx, entry, func(index sessionIndex, owner string, _ time.Time, policy SessionPolicy) (bool, error) {
		if index.paused(owner, entry.Username) {
			return false, errMemoryPaused
		}

		if policy.Memory == nil || policy.Memory.Recall == nil || policy.Memory.Recall.EmbeddingSpace != limits.EmbeddingSpace ||
			policy.Memory.Recall.IndexBytes == 0 {
			return false, errMemoryDenied
		}

		changed := false
		for i, hit := range hits {
			key := workDigest([]any{spaceID, owner, entry.Username, group, hit.reference()})
			if row, ok := index.Vectors[key]; ok && len(row.Values) == space.Dimensions {
				values[i] = row.Values
				continue
			}

			if save {
				index.Vectors[key] = memoryVector{Owner: owner, User: entry.Username, Group: group,
					Space: limits.EmbeddingSpace, Reason: hit.memoryReason, Values: values[i]}
				changed = true
			}
		}

		return changed, nil
	})
}
