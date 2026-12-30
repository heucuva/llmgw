package openai

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"math"
	"sync"

	"github.com/tiktoken-go/tokenizer"
)

const (
	ProviderCount = "provider"
	Cl100kCount   = string(tokenizer.Cl100kBase)
	O200kCount    = string(tokenizer.O200kBase)
)

var counters = map[string]func() (tokenizer.Codec, error){
	Cl100kCount: sync.OnceValues(func() (tokenizer.Codec, error) { return tokenizer.Get(tokenizer.Cl100kBase) }),
	O200kCount:  sync.OnceValues(func() (tokenizer.Codec, error) { return tokenizer.Get(tokenizer.O200kBase) }),
}

func ValidCounter(name string) bool {
	return name == "" || name == ProviderCount || counters[name] != nil
}

func EstimateInput(ctx context.Context, name string, payload map[string]json.RawMessage, imageTokens, marginPercent int) (int, error) {
	load := counters[name]
	if load == nil || imageTokens < 1 || marginPercent < 0 || marginPercent > 100 {
		return 0, errors.New("invalid local token estimate settings")
	}

	if err := ctx.Err(); err != nil {
		return 0, err
	}

	contents := make(map[string]any, len(payload))
	for key, value := range payload {
		contents[key] = value
	}

	var input any
	if err := json.Unmarshal(payload["input"], &input); err != nil || input == nil {
		return 0, errors.New("local token estimation requires inline input")
	}

	images := 0
	if err := stripImages(input, &images); err != nil {
		return 0, err
	}

	contents["input"] = input
	var encoded bytes.Buffer
	encoder := json.NewEncoder(&encoded)
	encoder.SetEscapeHTML(false)
	if err := encoder.Encode(contents); err != nil {
		return 0, errors.New("invalid input for local token estimation")
	}

	counter, err := load()
	if err != nil {
		return 0, errors.New("local tokenizer unavailable")
	}

	tokens, err := counter.Count(encoded.String())
	if err != nil || tokens < 1 {
		return 0, errors.New("local tokenizer failed")
	}

	if images > (math.MaxInt-tokens)/imageTokens {
		return math.MaxInt, nil
	}

	tokens += images * imageTokens
	margin := tokens/100*marginPercent + (tokens%100*marginPercent+99)/100
	return tokens + min(margin, math.MaxInt-tokens), ctx.Err()
}

func stripImages(value any, images *int) error {
	switch item := value.(type) {
	case []any:
		for _, part := range item {
			if err := stripImages(part, images); err != nil {
				return err
			}
		}

	case map[string]any:
		switch item["type"] {
		case "input_image":
			delete(item, "image_url")
			*images++
		case "input_file", "input_audio", "item_reference":
			return errors.New("local token estimation supports inline text, tools and images only")
		}

		if err := stripImages(item["content"], images); err != nil {
			return err
		}

		return stripImages(item["output"], images)
	}

	return nil
}
