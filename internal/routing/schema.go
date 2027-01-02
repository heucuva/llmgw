package routing

import (
	"encoding/json"
)

type Schema struct {
	Format  string
	Field   string
	Choices []string
}

func DecisionFormat[T ~string](name, field string, labels []T) Schema {
	format, _ := json.Marshal(map[string]any{
		"type": "json_schema",
		"json_schema": map[string]any{"name": name, "strict": true, "schema": map[string]any{
			"type": "object", "additionalProperties": false, "required": []string{field},
			"properties": map[string]any{field: map[string]any{"type": "string", "enum": labels}},
		}},
	})
	schema := Schema{Format: string(format), Field: field, Choices: make([]string, len(labels))}
	for index, label := range labels {
		schema.Choices[index] = string(label)
	}

	return schema
}
