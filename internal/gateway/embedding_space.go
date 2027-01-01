package gateway

import (
	"context"
	"fmt"
	"maps"
	"slices"
	"time"
)

const embeddingPoolPrefix = "embeddings/"

type EmbeddingSpace struct {
	Dimensions int      `json:"dimensions"`
	MaxBatch   int      `json:"max_batch"`
	Replicas   []string `json:"replicas"`
}

func (config Config) validateEmbeddingSpaces(models map[string]Model) error {
	for alias, space := range config.EmbeddingSpaces {
		if !routeName.MatchString(alias) || alias == ModelID || slices.Contains(config.AnthropicAliases, alias) || config.Pool(embeddingPoolPrefix+alias) != nil {
			return fmt.Errorf("embedding_spaces: invalid or reserved alias %q", alias)
		}

		if space.Dimensions < 1 || space.MaxBatch < 1 || len(space.Replicas) == 0 {
			return fmt.Errorf("embedding_spaces.%s requires positive dimensions, max_batch and at least one replica", alias)
		}

		for index, name := range space.Replicas {
			model := models[name]
			if !slices.Contains(model.APIs, EmbeddingsAPI) || slices.Contains(space.Replicas[:index], name) {
				return fmt.Errorf("embedding_spaces.%s: expected unique embedding replicas, got %q", alias, name)
			}
		}
	}

	for name, model := range models {
		if slices.Contains(model.APIs, EmbeddingsAPI) && (model.PlanningAPI != "" || len(model.Specialties) != 0 || model.Capability != 0 || len(model.TaskCapabilities) != 0) {
			return fmt.Errorf("embedding model %q cannot declare generation capabilities", name)
		}
	}

	return nil
}

type embeddingGroup struct {
	EmbeddingSpace
	group *workerGroup
}

func (config Config) embeddingPools() []PoolConfig {
	var groups []PoolConfig
	for _, alias := range slices.Sorted(maps.Keys(config.EmbeddingSpaces)) {
		definition := PoolConfig{Name: embeddingPoolPrefix + alias, Strategy: priorityStrategy}
		for index, name := range config.EmbeddingSpaces[alias].Replicas {
			definition.Members = append(definition.Members, Member{Model: name, Settings: Settings{Priority: new(index)}})
		}

		groups = append(groups, definition)
	}

	return groups
}

func (space embeddingGroup) visible(username string) bool {
	for index := range space.group.slots {
		if space.group.slots[index].worker.accountAllowed(username) {
			return true
		}
	}

	return false
}

func (workers *pool) acquireEmbedding(ctx context.Context, space embeddingGroup, needs requirements) (Endpoint, func(), error) {
	return workers.waitForSlot(ctx, requestFacts{API: EmbeddingsAPI}, reservationMode{}, func(now time.Time) (*workerGroup, int, error) {
		index, err := space.group.choose(EmbeddingsAPI, needs, now)
		return space.group, index, err
	})
}
