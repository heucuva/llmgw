package migration

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestInertExports(t *testing.T) {
	for format, data := range map[string]string{
		"openclaw": `{"type":"message","message":{"role":"user","content":[{"type":"text","text":"selected"},{"type":"toolCall","name":"sensitive"}]}}`,
		"claude":   `[{"chat_messages":[{"sender":"human","text":"selected"}],"uuid":"sensitive"}]`,
		"codex":    `{"type":"response_item","payload":{"type":"message","role":"user","content":[{"type":"input_text","text":"selected"}]}}`,
		"hermes":   `{"messages":[{"role":"tool","content":"sensitive"},{"role":"user","content":"selected"}]}`,
	} {
		preview, stage, err := Preview(format, "jsonl", "target", []byte(data), nil)
		if err != nil || len(stage.Records) != 1 || stage.Records[0].Text != "selected" {
			t.Fatal(format, err)
		}
		raw, err := json.Marshal([]any{preview, stage})
		if err != nil || strings.Contains(string(raw), "sensitive") {
			t.Fatal("unsupported data copied")
		}
	}
	raw := []byte(`{"models":{"providers":{"local":{"apiKey":"sensitive","models":[{"id":"text"}]}}},"agents":{"list":[{"id":"alice"}]},"channels":{"token":"sensitive"}}`)
	r, s, err := Preview("openclaw", "json", "target", raw, []string{"alice"})
	if err != nil || r.Conflicts != 1 || r.Unsupported < 2 || len(s.Records) != 1 || s.Records[0].Name != "local/text" {
		t.Fatal("incorrect mapping", r)
	}
}
