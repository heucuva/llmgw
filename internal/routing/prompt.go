package routing

import (
	"encoding/json"
	"slices"
)

type Prompt struct {
	Schema
	Messages []map[string]string
}

func (rules *Prompt) AddExample(task, name string) {
	label, _ := json.Marshal(map[string]string{rules.Field: name})
	rules.Messages = append(rules.Messages,
		map[string]string{"role": "user", "content": task},
		map[string]string{"role": "assistant", "content": string(label)})
}

func (rules Prompt) Input(text string, limits Limits) []map[string]string {
	return append(slices.Clip(rules.Messages), map[string]string{"role": "user", "content": limits.Sample(text)})
}
