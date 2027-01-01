package gateway

import (
	"crypto/rand"
	"encoding/json"
	"errors"
	"io"
	"math"
	"net/http"
	"strings"

	"github.com/heucuva/llmgw/internal/openai"
)

var (
	errGeminiInput = errors.New("request cannot be represented by Gemini generateContent")
	errGeminiReply = errors.New("invalid or unsupported Gemini reply")
)

type geminiPart struct {
	Text      string            `json:"text,omitempty"`
	Inline    map[string]string `json:"inlineData,omitempty"`
	Call      *geminiCall       `json:"functionCall,omitempty"`
	Result    *geminiResult     `json:"functionResponse,omitempty"`
	Thought   bool              `json:"thought,omitempty"`
	Signature string            `json:"thoughtSignature,omitempty"`
}

type geminiCall struct {
	ID   string          `json:"id,omitempty"`
	Name string          `json:"name"`
	Args json.RawMessage `json:"args,omitempty"`
}

type geminiResult struct {
	ID       string         `json:"id,omitempty"`
	Name     string         `json:"name"`
	Response map[string]any `json:"response"`
}

type geminiGeneration struct {
	worker    *Endpoint
	tools     nativeTools
	calls     map[string]bool
	streaming bool
}

type geminiContent struct {
	Role  string       `json:"role,omitempty"`
	Parts []geminiPart `json:"parts"`
}

func (needs messagesRequirements) geminiCompatible() bool {
	return !needs.unsupported && !needs.singleTool
}

func geminiContents(messages []nativeMessage) ([]geminiContent, error) {
	var contents []geminiContent
	var pending []geminiCall
	for _, message := range messages {
		content := geminiContent{Role: message.Role}
		if message.Role == "assistant" {
			content.Role = "model"
		}

		blocks := message.Content
		if len(pending) > 0 {
			if len(blocks) < len(pending) {
				return nil, errGeminiInput
			}

			results := make(map[string]messageBlock, len(pending))
			for _, block := range blocks[:len(pending)] {
				results[block.ToolID] = block
			}

			for _, call := range pending {
				block, ok := results[call.ID]
				if !ok {
					return nil, errGeminiInput
				}

				result, err := call.result(block)
				if err != nil {
					return nil, err
				}

				content.Parts = append(content.Parts, geminiPart{Result: result})
			}

			blocks, pending = blocks[len(pending):], nil
		}

		for _, block := range blocks {
			part := geminiPart{Signature: block.Signature}
			switch block.Type {
			case "text":
				part.Text = block.Text
			case "thinking":
				part.Thought = true
				if block.Thinking != nil {
					part.Text = *block.Thinking
				}
			case "tool_use":
				part.Call = &geminiCall{ID: block.ID, Name: block.Name, Args: block.Input}
				pending = append(pending, *part.Call)
			case "image", "document":
				if block.Source["type"] != "base64" {
					return nil, errGeminiInput
				}

				part.Inline = map[string]string{"mimeType": block.Source["media_type"], "data": block.Source["data"]}
			default:
				return nil, errGeminiInput
			}

			content.Parts = append(content.Parts, part)
		}

		contents = append(contents, content)
	}

	return contents, nil
}

func (call geminiCall) result(block messageBlock) (*geminiResult, error) {
	var text string
	if json.Unmarshal(block.Content, &text) != nil {
		var parts []messageBlock
		if json.Unmarshal(block.Content, &parts) != nil {
			return nil, errGeminiInput
		}

		var output strings.Builder
		for _, part := range parts {
			if part.Type != "text" {
				return nil, errGeminiInput
			}

			output.WriteString(part.Text)
		}

		text = output.String()
	}

	key := "output"
	if block.IsError {
		key = "error"
	}

	return &geminiResult{ID: call.ID, Name: call.Name, Response: map[string]any{key: text}}, nil
}

func (tools nativeTools) gemini(payload map[string]any) {
	if len(tools.specs) == 0 || tools.mode == "none" {
		return
	}

	mode := strings.ToUpper(tools.mode)
	var declarations []map[string]any
	for _, spec := range tools.specs {
		if mode == "AUTO" && spec.Strict != nil && *spec.Strict {
			mode = "VALIDATED"
		}

		declarations = append(declarations, map[string]any{
			"name": spec.Name, "description": spec.Description, "parametersJsonSchema": spec.Parameters,
		})
	}

	choice := map[string]any{"mode": mode}
	if tools.name != "" {
		choice["mode"], choice["allowedFunctionNames"] = "ANY", []string{tools.name}
	}

	payload["tools"] = []any{map[string]any{"functionDeclarations": declarations}}
	payload["toolConfig"] = map[string]any{"functionCallingConfig": choice}
}

func (worker Endpoint) geminiConfig(api string, body map[string]json.RawMessage) (map[string]any, error) {
	config := make(map[string]any)
	limit, err := worker.nativeLimit(body)
	if err != nil {
		return nil, errGeminiInput
	}

	if limit > 0 {
		config["maxOutputTokens"] = limit
	}

	for key, name := range map[string]string{"temperature": "temperature", "top_p": "topP"} {
		if raw := body[key]; raw != nil && string(raw) != "null" {
			var value float64
			if json.Unmarshal(raw, &value) != nil || value < 0 || value > 2 || key == "top_p" && value > 1 {
				return nil, errGeminiInput
			}

			config[name] = value
		}
	}

	if raw := body["stop"]; raw != nil && string(raw) != "null" {
		const maxStopSequences = 5
		var stops []string
		var stop string
		if json.Unmarshal(raw, &stop) == nil {
			stops = []string{stop}
		} else if json.Unmarshal(raw, &stops) != nil || len(stops) > maxStopSequences {
			return nil, errGeminiInput
		}

		config["stopSequences"] = stops
	}

	schema, err := messagesFormat(api, body)
	if err != nil {
		return nil, errGeminiInput
	}

	if schema != nil {
		config["responseMimeType"], config["responseJsonSchema"] = "application/json", schema
	}

	if raw := body["reasoning"]; raw != nil {
		var fields map[string]json.RawMessage
		if json.Unmarshal(raw, &fields) != nil || len(fields) > 1 || len(fields) == 1 && fields["effort"] == nil {
			return nil, errGeminiInput
		}
	}

	effort, err := requestedEffort(api, body)
	if err != nil {
		return nil, errGeminiInput
	}

	switch effort {
	case "":
	case "none", "off":
		config["thinkingConfig"] = map[string]int{"thinkingBudget": 0}
	case "minimal", "low", "medium", "high", "xhigh":
		config["thinkingConfig"] = map[string]string{"thinkingLevel": strings.ToUpper(effort)}
	default:
		return nil, errGeminiInput
	}

	return config, nil
}

func (generation *geminiGeneration) payload(api string, data []byte) (string, []byte, error) {
	worker := generation.worker
	model := strings.TrimPrefix(worker.Model, "models/")
	var body map[string]json.RawMessage
	if !geminiModelID.MatchString(model) || json.Unmarshal(data, &body) != nil || !messagesNeeds(body).geminiCompatible() {
		return "", nil, errGeminiInput
	}

	if worker.Protocol == VertexGenerateContent {
		if err := worker.validateHostedChat(); err != nil {
			return "", nil, err
		}

		if !worker.nativeTextInput(api, body) {
			return "", nil, errHostedChatInput
		}
	}

	count := api == openai.CountAPI
	api, system, messages, err := worker.nativeInput(api, body)
	if err != nil || generation.tools.parse(api, body) != nil {
		return "", nil, errGeminiInput
	}

	if raw := body["stream"]; raw != nil && json.Unmarshal(raw, &generation.streaming) != nil {
		return "", nil, errGeminiInput
	}

	contents, err := geminiContents(messages)
	if err != nil {
		return "", nil, err
	}

	payload := map[string]any{"contents": contents}
	generation.tools.gemini(payload)
	if len(system) > 0 {
		var instruction geminiContent
		for _, block := range system {
			instruction.Parts = append(instruction.Parts, geminiPart{Text: block.Text})
		}

		payload["systemInstruction"] = instruction
	}

	config, err := worker.geminiConfig(api, body)
	if err != nil {
		return "", nil, err
	}

	if len(config) > 0 {
		payload["generationConfig"] = config
	}

	resource := "models/" + model
	if count {
		payload["model"] = resource
		return resource + ":countTokens", planJSON(map[string]any{"generateContentRequest": payload}), nil
	}

	if generation.streaming {
		return resource + ":streamGenerateContent?alt=sse", planJSON(payload), nil
	}

	return resource + ":generateContent", planJSON(payload), nil
}

type geminiUsage struct {
	Prompt     int `json:"promptTokenCount"`
	Cached     int `json:"cachedContentTokenCount"`
	Tools      int `json:"toolUsePromptTokenCount"`
	Thoughts   int `json:"thoughtsTokenCount"`
	Candidates int `json:"candidatesTokenCount"`
	Total      int `json:"totalTokenCount"`
}

func (usage geminiUsage) translated() (*messagesUsage, error) {
	remaining := math.MaxInt
	for _, count := range []int{usage.Prompt, usage.Tools, usage.Thoughts, usage.Candidates} {
		if count < 0 || count > remaining {
			return nil, errGeminiReply
		}

		remaining -= count
	}

	if usage.Cached < 0 || usage.Cached > usage.Prompt || usage.Total != 0 && usage.Total != math.MaxInt-remaining {
		return nil, errGeminiReply
	}

	return &messagesUsage{
		Input: usage.Prompt - usage.Cached + usage.Tools, Read: usage.Cached,
		Output: usage.Candidates + usage.Thoughts, Reasoning: usage.Thoughts,
	}, nil
}

type geminiReply struct {
	ID         string                       `json:"responseId"`
	Usage      *geminiUsage                 `json:"usageMetadata"`
	Feedback   struct{ BlockReason string } `json:"promptFeedback"`
	Candidates []struct {
		Index        int
		Content      geminiContent
		FinishReason string
	}
	Error *geminiError
}

func (generation *geminiGeneration) blocks(response geminiReply) ([]messageBlock, string, error) {
	if response.Error != nil || len(response.Candidates) > 1 {
		return nil, "", errGeminiReply
	}

	if len(response.Candidates) == 0 {
		if reason := response.Feedback.BlockReason; reason != "" && reason != "BLOCK_REASON_UNSPECIFIED" {
			return nil, "refusal", nil
		}

		return nil, "", nil
	}

	candidate := response.Candidates[0]
	if candidate.Index != 0 || candidate.Content.Role != "" && candidate.Content.Role != "model" {
		return nil, "", errGeminiReply
	}

	var stop string
	switch candidate.FinishReason {
	case "", "FINISH_REASON_UNSPECIFIED":
	case "STOP":
		stop = "end_turn"
	case "MAX_TOKENS", "CONTINUATION":
		stop = "max_tokens"
	case "SAFETY", "RECITATION", "BLOCKLIST", "PROHIBITED_CONTENT", "SPII", "IMAGE_SAFETY", "IMAGE_PROHIBITED_CONTENT", "IMAGE_RECITATION", "ESCALATION":
		return nil, "refusal", nil
	default:
		return nil, "", errGeminiReply
	}

	var blocks []messageBlock
	for _, part := range candidate.Content.Parts {
		if part.Inline != nil || part.Result != nil || part.Thought && part.Call != nil {
			return nil, "", errGeminiReply
		}

		block := messageBlock{Signature: part.Signature}
		switch {
		case part.Thought:
			if part.Signature == "" {
				continue
			}

			block.Type, block.Thinking = "thinking", new(part.Text)
		case part.Call != nil:
			call := part.Call
			tools := generation.tools
			if part.Text != "" || !tools.names[call.Name] || tools.mode == "none" || tools.name != "" && tools.name != call.Name {
				return nil, "", errGeminiReply
			}

			if call.ID == "" {
				call.ID = "call_" + rand.Text()
			}

			if len(call.Args) == 0 {
				call.Args = json.RawMessage(`{}`)
			}

			if call.Args[0] != '{' || generation.calls[call.ID] {
				return nil, "", errGeminiReply
			}

			if generation.calls == nil {
				generation.calls = make(map[string]bool)
			}

			generation.calls[call.ID] = true
			block.Type, block.ID, block.Name, block.Input = "tool_use", call.ID, call.Name, call.Args
		case part.Text != "":
			block.Type, block.Text = "text", part.Text
		case part.Signature == "":
			return nil, "", errGeminiReply
		default:
			block.Type = "text"
		}

		blocks = append(blocks, block)
	}

	if stop == "end_turn" {
		if len(generation.calls) > 0 {
			stop = "tool_use"
		} else if generation.tools.mode == "any" || generation.tools.mode == "tool" {
			return nil, "", errGeminiReply
		}
	}

	return blocks, stop, nil
}

type geminiError struct {
	Code    int
	Details []struct{ Reason string }
}

func (failure geminiError) code(status int) string {
	for _, detail := range failure.Details {
		switch detail.Reason {
		case "BILLING_DISABLED", "BILLING_NOT_ACTIVE", "INSUFFICIENT_QUOTA", "CREDITS_EXHAUSTED", "BUDGET_EXCEEDED":
			return quotaCode
		case "API_KEY_INVALID", "API_KEY_EXPIRED":
			return "authentication_error"
		}
	}

	switch status {
	case http.StatusPaymentRequired:
		return quotaCode
	case http.StatusUnauthorized:
		return "authentication_error"
	case http.StatusForbidden:
		return "permission_error"
	case http.StatusTooManyRequests:
		return "rate_limit_error"
	case http.StatusServiceUnavailable:
		return "overloaded_error"
	case http.StatusBadRequest:
		return "invalid_request_error"
	case http.StatusNotFound:
		return "not_found_error"
	}

	return "upstream_error"
}

func (generation *geminiGeneration) response(api string, response *http.Response) (*http.Response, error) {
	worker := generation.worker
	if response.StatusCode != http.StatusOK {
		defer response.Body.Close()
		var envelope struct{ Error geminiError }
		json.NewDecoder(io.LimitReader(response.Body, int64(worker.settings().ErrorBytes))).Decode(&envelope)
		code := envelope.Error.code(response.StatusCode)
		data := planJSON(map[string]any{"error": map[string]string{"type": code, "code": code, "message": "Gemini: " + code}})
		return providerJSON(response, data), nil
	}

	if api == openai.CountAPI {
		return response, nil
	}

	if generation.streaming {
		if !strings.HasPrefix(response.Header.Get("Content-Type"), "text/event-stream") {
			response.Body.Close()
			return nil, errGeminiReply
		}

		generation.stream(api, response)
		return response, nil
	}

	defer response.Body.Close()
	limit := int64(worker.settings().ReplyBytes)
	data, err := io.ReadAll(io.LimitReader(response.Body, limit+1))
	var native geminiReply
	if err != nil || int64(len(data)) > limit || json.Unmarshal(data, &native) != nil {
		return nil, errGeminiReply
	}

	blocks, stop, err := generation.blocks(native)
	if err != nil || stop == "" {
		return nil, errGeminiReply
	}

	reply := messagesReply{ID: native.ID, Model: worker.Model, Stop: stop}
	for _, block := range blocks {
		if block.Type == "tool_use" || block.Type == "text" && block.Text != "" {
			reply.Content = append(reply.Content, block)
		}
	}

	if stop == "end_turn" && len(reply.Content) == 0 {
		return nil, errGeminiReply
	}

	if reply.ID == "" {
		reply.ID = "gemini_" + rand.Text()
	}

	if native.Usage != nil {
		reply.Usage, err = native.Usage.translated()
		if err != nil {
			return nil, err
		}
	}

	result, err := reply.translated(api, nil)
	if err != nil {
		return nil, errGeminiReply
	}

	worker.messagesTurn.remember(messagesReply{Stop: stop, Content: blocks})
	return providerJSON(response, planJSON(result)), nil
}
