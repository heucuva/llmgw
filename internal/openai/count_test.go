package openai

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
)

func TestEstimateInput(t *testing.T) {
	for _, name := range []string{Cl100kCount, O200kCount} {
		t.Run(name, func(t *testing.T) {
			payload := map[string]json.RawMessage{"input": json.RawMessage(`"hello"`)}
			count := func(imageTokens int) int {
				t.Helper()
				tokens, err := EstimateInput(t.Context(), name, payload, imageTokens, 0)
				if err != nil {
					t.Fatal(err)
				}

				return tokens
			}

			plain := count(100)
			payload["tools"] = json.RawMessage(`[{"type":"function","name":"read","parameters":{"type":"object"}}]`)
			withTools := count(100)
			if withTools <= plain {
				t.Fatal("tool schema was not counted")
			}

			payload["input"] = json.RawMessage(`[{"type":"function_call_output","call_id":"id","output":"` + strings.Repeat("result ", 500) + `"}]`)
			if count(100) < withTools+400 {
				t.Fatal("tool result was not counted")
			}

			image := `[{"role":"user","content":[{"type":"input_image","image_url":"data:image/png;base64,AQID"}]}]`
			payload["input"] = json.RawMessage(image)
			short := count(100)
			payload["input"] = json.RawMessage(strings.Replace(image, "AQID", strings.Repeat("AQID", 10000), 1))
			if count(100) != short || count(321) != short+221 {
				t.Fatal("image reserve should be independent of encoded size")
			}

			payload["input"] = json.RawMessage(`[{"type":"item_reference","id":"previous"}]`)
			if _, err := EstimateInput(t.Context(), name, payload, 100, 0); err == nil {
				t.Fatal("estimated an unavailable item")
			}

			ctx, cancel := context.WithCancel(t.Context())
			cancel()
			if _, err := EstimateInput(ctx, name, payload, 100, 0); err != context.Canceled {
				t.Fatal("ignored cancellation")
			}
		})
	}
}

func TestCountPayload(t *testing.T) {
	body := map[string]json.RawMessage{
		"input":             json.RawMessage(`"hello"`),
		"max_output_tokens": json.RawMessage(`256`),
	}
	payload, reserve, err := CountPayload(ResponsesAPI, body)
	if err != nil || reserve != 0 || len(payload) != 1 || string(payload["input"]) != `"hello"` {
		t.Fatalf("Responses count payload: %s, reserve %d: %v",
			payload,
			reserve,
			err)
	}

	delete(body, "input")
	delete(body, "max_output_tokens")
	body["messages"] = json.RawMessage(`[{"role":"user","content":"hello"}]`)
	payload, reserve, err = CountPayload(ChatAPI, body)
	if err != nil || reserve != DefaultChatReserve+DefaultItemReserve || len(payload) != 1 || payload["input"] == nil {
		t.Fatalf("Chat count payload: %s, reserve %d: %v",
			payload,
			reserve,
			err)
	}

	if _, reserve, err := CountWithReserve(ChatAPI, body, new(0), new(3)); err != nil || reserve != 3 {
		t.Fatalf("custom Chat reserve %d: %v", reserve, err)
	}
}
