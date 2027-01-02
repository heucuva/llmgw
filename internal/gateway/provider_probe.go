package gateway

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strings"
	"time"
)

var errProbeResult = errors.New("provider did not return the expected capability check result")

const probeFunction = "confirm_check"

type ModelProbe struct {
	Capability   string
	OutputTokens int
	Prompt       string
}

func (config Config) ProbeModel(ctx context.Context, name string, probe ModelProbe) error {
	if config.ownsServer(name) || config.Sessions != nil && config.Sessions.Control != nil && config.Sessions.Control.NodeModels[name].Device != "" {
		return errors.New("use the running gateway for dedicated local models")
	}

	if err := config.Validate(); err != nil {
		return err
	}

	model := config.Model(name)
	if model == nil || model.Disabled || model.NPU != nil || model.Remote && !config.AllowRemote {
		return errors.New("capability checks require an enabled, permitted HTTP registration")
	}

	api, mode, suffix := strings.Cut(probe.Capability, "-")
	switch api {
	case "chat":
		api = ChatAPI
	case ResponsesAPI, EmbeddingsAPI:
	default:
		return errors.New("unknown capability check API")
	}

	if !slices.Contains(model.APIs, api) || suffix && (api == EmbeddingsAPI || mode != "stream" && mode != "tools" && mode != "structured") ||
		api != EmbeddingsAPI && probe.OutputTokens <= 0 {
		return errors.New("expected a supported capability and positive output token limit")
	}

	settings := config.Runtime.WithDefaults()
	ctx, cancel := context.WithTimeout(ctx, time.Duration(settings.ProbeTimeout))
	defer cancel()
	worker := PoolConfig{}.endpoint(*model, Member{})
	worker.contract = config.ProviderContracts[name]
	worker.accounts, worker.runtime = config.providerPolicy(), &settings
	if worker.Account != "" && worker.Account != worker.accounts.assignment("") || !worker.accountReady("", time.Now()) {
		return errProviderAccount
	}

	prompts := config.modelPrompts()
	if api == EmbeddingsAPI {
		return config.probeEmbedding(ctx, worker, cmp.Or(probe.Prompt, prompts.ProbeEmbedding))
	}

	body := probe.request(api, mode, prompts)
	if !worker.supports(requirements{messages: messagesNeeds(body), chatTools: mode == "tools" && api == ChatAPI}) {
		return errors.New("capability disabled by the registration")
	}

	if err := worker.prepare(api, body, ""); err != nil {
		return err
	}

	if len(planJSON(body)) > int(settings.RequestBytes) {
		return errors.New("capability check exceeds runtime.request_bytes")
	}

	if _, err := worker.limitTokens(ctx, api, body); err != nil {
		return errors.New("capability check failed token budgeting")
	}

	return worker.probeGeneration(ctx, api, mode, body)
}

func (probe ModelProbe) request(api, mode string, prompts ModelPrompts) map[string]json.RawMessage {
	body := map[string]json.RawMessage{"stream": planJSON(mode == "stream")}
	prompt := prompts.ProbePrompt
	schema := json.RawMessage(`{"type":"object","properties":{"ok":{"type":"boolean"}},"required":["ok"],"additionalProperties":false}`)
	switch mode {
	case "tools":
		prompt = prompts.ProbeToolPrompt
		body["tool_choice"] = planJSON("required")
		if api == ChatAPI {
			body["tools"] = planJSON([]planTool{{Type: "function", Function: functionSpec{Name: probeFunction, Parameters: schema}}})
		} else {
			body["tools"] = planJSON([]map[string]any{{"type": "function", "name": probeFunction, "parameters": schema}})
		}
	case "structured":
		prompt = prompts.ProbeSchemaPrompt
		format := map[string]any{"name": probeFunction, "schema": schema, "strict": true}
		if api == ChatAPI {
			body["response_format"] = planJSON(map[string]any{"type": "json_schema", "json_schema": format})
		} else {
			format["type"] = "json_schema"
			body["text"] = planJSON(map[string]any{"format": format})
		}
	}

	prompt = cmp.Or(probe.Prompt, prompt)
	if api == ChatAPI {
		body["messages"] = planJSON([]planTurn{textTurn("user", prompt)})
		body["max_completion_tokens"] = planJSON(probe.OutputTokens)
	} else {
		body["input"] = planJSON(prompt)
		body["max_output_tokens"] = planJSON(probe.OutputTokens)
		body["store"] = planJSON(false)
	}

	return body
}

func (worker Endpoint) probeGeneration(ctx context.Context, api, mode string, body map[string]json.RawMessage) error {
	response, err := worker.post(ctx, api, body)
	if err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}

		return errors.New("provider capability request failed")
	}

	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		return fmt.Errorf("provider capability check returned HTTP %d", response.StatusCode)
	}

	if strings.HasPrefix(response.Header.Get("Content-Type"), "text/event-stream") != (mode == "stream") {
		return errProbeResult
	}

	var reply watchedReply
	data, err := reply.read(response, api, false, worker.settings())
	if err != nil {
		return errProbeResult
	}

	turn, err := probeTurn(api, data, mode == "tools")
	if err != nil {
		return errProbeResult
	}

	var text string
	if mode == "tools" {
		if len(turn.ToolCalls) != 1 {
			return errProbeResult
		}

		call := turn.ToolCalls[0]
		if call.ID == "" || call.Type != "function" || call.Function.Name != probeFunction {
			return errProbeResult
		}

		text = call.Function.Arguments
	} else if len(turn.ToolCalls) != 0 || json.Unmarshal(turn.Content, &text) != nil {
		return errProbeResult
	}

	if mode == "tools" || mode == "structured" {
		var object map[string]bool
		if json.Unmarshal([]byte(text), &object) != nil || len(object) != 1 || !object["ok"] {
			return errProbeResult
		}
	} else if !strings.EqualFold(strings.TrimSpace(text), "OK") {
		return errProbeResult
	}

	return nil
}

func probeTurn(api string, data []byte, tools bool) (planTurn, error) {
	if api == ResponsesAPI {
		return responsesPlanTurn(data)
	}

	var result struct {
		Error   *json.RawMessage
		Choices []struct {
			Message planTurn
			Finish  string `json:"finish_reason"`
		}
	}
	finish := "stop"
	if tools {
		finish = "tool_calls"
	}

	if json.Unmarshal(data, &result) != nil || result.Error != nil || len(result.Choices) != 1 || result.Choices[0].Finish != finish {
		return planTurn{}, errProbeResult
	}

	return result.Choices[0].Message, nil
}

func (config Config) probeEmbedding(ctx context.Context, worker Endpoint, prompt string) error {
	var dimensions int
	for _, space := range config.EmbeddingSpaces {
		if slices.Contains(space.Replicas, worker.Name) {
			if dimensions != 0 && space.Dimensions != dimensions {
				return errors.New("registration belongs to spaces with different dimensions")
			}

			dimensions = space.Dimensions
		}
	}

	if dimensions == 0 {
		return errors.New("expected an embedding space for the registration")
	}

	request := embeddingRequest{Model: worker.Model, Input: planJSON(prompt), Encoding: "float", count: 1}
	if len(planJSON(request)) > int(worker.runtime.RequestBytes) {
		return errors.New("capability check exceeds runtime.request_bytes")
	}

	response, err := worker.post(ctx, EmbeddingsAPI, request)
	if err != nil {
		return errors.New("provider embedding check failed")
	}

	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		return fmt.Errorf("provider capability check returned HTTP %d", response.StatusCode)
	}

	limit := int64(worker.runtime.ReplyBytes)
	data, err := io.ReadAll(io.LimitReader(response.Body, limit+1))
	if err != nil || int64(len(data)) > limit {
		return errEmbeddingReply
	}

	_, err = request.decode(data, dimensions)
	return err
}
